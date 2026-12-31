package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

var repositoryNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func isValidRepositoryName(name string) bool {
	return name != "." && name != ".." && repositoryNameRe.MatchString(name)
}

type githubTokens struct {
	kube                  *kubeClient
	github                apiClient
	appID, installationID int64
	key                   *rsa.PrivateKey
}

func newGitHubTokens(kube *kubeClient, secrets fs.FS, appID, installationID int64, keyPath string) (*githubTokens, error) {
	handler := &githubTokens{kube: kube}
	if appID == 0 && installationID == 0 && keyPath == "" {
		return handler, nil
	}
	if appID <= 0 || installationID <= 0 || keyPath == "" {
		return nil, errors.New("GitHub requires an App ID, installation ID and private key file")
	}

	data, err := fs.ReadFile(secrets, keyPath)
	block, _ := pem.Decode(data)
	if err != nil || block == nil {
		return nil, errors.New("cannot load GitHub App private key")
	}
	handler.key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid GitHub App RSA private key")
	}
	handler.appID, handler.installationID = appID, installationID
	handler.github = newAPIClient("https://api.github.com", nil)
	return handler, nil
}

func (handler *githubTokens) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	claim, err := handler.kube.authenticate(ctx, r)
	if err != nil {
		writeHTTPError(w, err)
		return
	}
	if !claim.isAgent() {
		http.Error(w, "only agent sandboxes may mint GitHub tokens", http.StatusForbidden)
		return
	}

	annotation := claim.Metadata.Annotations["sandbox.pandoks.com/github-repositories"]
	if annotation == "" {
		http.Error(w, "sandbox claim has no GitHub repositories", http.StatusForbidden)
		return
	}
	repositories := strings.Split(annotation, ",")
	if slices.ContainsFunc(repositories, func(name string) bool { return !isValidRepositoryName(name) }) {
		http.Error(w, "sandbox claim has an invalid GitHub repository name", http.StatusForbidden)
		return
	}
	if handler.key == nil {
		http.Error(w, "GitHub App is not configured", http.StatusServiceUnavailable)
		return
	}

	accessToken, err := handler.mint(ctx, repositories)
	if err != nil || accessToken == "" {
		http.Error(w, "GitHub token request failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, accessToken)
}

func (handler *githubTokens) mint(ctx context.Context, repositories []string) (string, error) {
	now := time.Now().Unix()
	claims := fmt.Sprintf(`{"iss":"%d","iat":%d,"exp":%d}`, handler.appID, now-60, now+540)
	encode := base64.RawURLEncoding.EncodeToString
	message := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode([]byte(claims))
	hash := sha256.Sum256([]byte(message))
	signature, err := rsa.SignPKCS1v15(rand.Reader, handler.key, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}

	path := fmt.Sprintf("/app/installations/%d/access_tokens", handler.installationID)
	body := map[string]any{
		"repositories": repositories,
		"permissions":  map[string]string{"contents": "read"},
	}
	var result struct {
		Token string `json:"token"`
	}
	err = handler.github.request(ctx, http.MethodPost, path, message+"."+encode(signature), body, &result)
	return result.Token, err
}
