package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

const gatewayAudience = "sandbox-gateway"

type apiClient struct {
	baseURL   string
	transport *http.Transport
}

func newAPIClient(baseURL string, roots *x509.CertPool) apiClient {
	dialer := &net.Dialer{}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
	}
	return apiClient{baseURL, transport}
}

func (api apiClient) request(ctx context.Context, path, bearer string, input, output any) error {
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		method, body = http.MethodPost, bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, api.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := api.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("API request failed")
	}
	return json.UnmarshalRead(resp.Body, output)
}

type githubTokens struct {
	kube, github          apiClient
	secrets               fs.FS
	appID, installationID int64
	key                   *rsa.PrivateKey
}

func newGitHubTokens(secrets fs.FS, appID, installationID int64, keyPath string) (*githubTokens, error) {
	ca, err := fs.ReadFile(secrets, "kubernetes.io/serviceaccount/ca.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot load Kubernetes CA")
	}
	handler := &githubTokens{
		kube:    newAPIClient("https://kubernetes.default.svc", roots),
		secrets: secrets,
	}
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
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		http.Error(w, "missing sandbox token", http.StatusUnauthorized)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	token, err := fs.ReadFile(handler.secrets, "kubernetes.io/serviceaccount/token")
	if err != nil {
		http.Error(w, "cannot load gateway credentials", http.StatusInternalServerError)
		return
	}
	credential := string(token)
	review := map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "TokenReview",
		"spec":       map[string]any{"token": bearer, "audiences": []string{gatewayAudience}},
	}
	var result struct {
		Status struct {
			Authenticated bool     `json:"authenticated"`
			Audiences     []string `json:"audiences"`
			User          struct {
				Username string              `json:"username"`
				Extra    map[string][]string `json:"extra"`
			} `json:"user"`
		} `json:"status"`
	}
	if err := handler.kube.request(ctx, "/apis/authentication.k8s.io/v1/tokenreviews", credential, review, &result); err != nil {
		http.Error(w, "sandbox token review failed", http.StatusBadGateway)
		return
	}
	status := result.Status
	names := status.User.Extra["authentication.kubernetes.io/pod-name"]
	uids := status.User.Extra["authentication.kubernetes.io/pod-uid"]
	if !status.Authenticated || !slices.Contains(status.Audiences, gatewayAudience) ||
		!strings.HasPrefix(status.User.Username, "system:serviceaccount:sandbox:") ||
		len(names) != 1 || names[0] == "" || len(uids) != 1 || uids[0] == "" {
		http.Error(w, "invalid sandbox identity", http.StatusUnauthorized)
		return
	}

	repositories, err := handler.repositories(ctx, credential, names[0], uids[0])
	if err != nil {
		http.Error(w, "sandbox claim lookup failed", http.StatusBadGateway)
		return
	}
	if repositories == "" {
		http.Error(w, "sandbox claim has no GitHub repositories", http.StatusForbidden)
		return
	}
	if handler.key == nil {
		http.Error(w, "GitHub App is not configured", http.StatusServiceUnavailable)
		return
	}

	accessToken, err := handler.mint(ctx, strings.Split(repositories, ","))
	if err != nil || accessToken == "" {
		http.Error(w, "GitHub token request failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, accessToken)
}

type ownerReference struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Controller bool   `json:"controller"`
}

func (handler *githubTokens) repositories(ctx context.Context, credential, name, uid string) (string, error) {
	for _, resource := range []struct{ path, ownerKind string }{
		{"/api/v1/namespaces/sandbox/pods/", "Sandbox"},
		{"/apis/agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxes/", "SandboxClaim"},
		{"/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxclaims/", ""},
	} {
		var object struct {
			Metadata struct {
				UID         string            `json:"uid"`
				Owners      []ownerReference  `json:"ownerReferences"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := handler.kube.request(ctx, resource.path+name, credential, nil, &object); err != nil {
			return "", err
		}
		if object.Metadata.UID != uid {
			return "", nil
		}
		if resource.ownerKind == "" {
			return object.Metadata.Annotations["sandbox.pandoks.com/github-repositories"], nil
		}

		owner := slices.IndexFunc(object.Metadata.Owners, func(ref ownerReference) bool {
			return ref.Controller && ref.Kind == resource.ownerKind
		})
		if owner < 0 {
			return "", nil
		}
		ref := object.Metadata.Owners[owner]
		name, uid = ref.Name, ref.UID
	}
	return "", nil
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
	err = handler.github.request(ctx, path, message+"."+encode(signature), body, &result)
	return result.Token, err
}
