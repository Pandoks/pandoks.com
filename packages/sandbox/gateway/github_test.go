package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func verifyGitHubRequest(t *testing.T, r *http.Request, publicKey *rsa.PublicKey) {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.RequestURI() != "/app/installations/456/access_tokens" {
		t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL)
	}
	var body map[string]any
	want := map[string]any{
		"repositories": []any{"one", "two.test"},
		"permissions":  map[string]any{"contents": "read"},
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, want) {
		t.Error("GitHub request must grant only contents:read on the claim's repositories")
	}

	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(bearer, ".")
	if !ok || len(parts) != 3 {
		t.Error("missing App JWT")
		return
	}
	decode := base64.RawURLEncoding.DecodeString
	header, err := decode(parts[0])
	var algorithm struct{ Alg string }
	if err != nil || json.Unmarshal(header, &algorithm) != nil || algorithm.Alg != "RS256" {
		t.Error("expected an RS256 JWT")
	}
	payload, err := decode(parts[1])
	var claims struct {
		Iss      string
		Iat, Exp int64
	}
	now := time.Now().Unix()
	if err != nil || json.Unmarshal(payload, &claims) != nil || claims.Iss != "123" ||
		claims.Iat > now || claims.Iat < now-120 || claims.Exp <= now || claims.Exp > now+600 {
		t.Error("invalid App JWT issuer or lifetime")
	}
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	signature, err := decode(parts[2])
	if err != nil || rsa.VerifyPKCS1v15(publicKey, crypto.SHA256, hash[:], signature) != nil {
		t.Error("invalid App JWT signature")
	}
}

func TestGitHubTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const identity = `{"authenticated":true,"audiences":["sandbox-gateway"],"user":{
		"username":"system:serviceaccount:sandbox:default",
		"extra":{"authentication.kubernetes.io/pod-name":["warm"],"authentication.kubernetes.io/pod-uid":["pod-id"]}}}`
	const pod = `{"metadata":{"uid":"pod-id","ownerReferences":[{"kind":"Sandbox","controller":true,"name":"adopted","uid":"sandbox-id"}]}}`
	const claim = `{"metadata":{"uid":"claim-id","annotations":{"sandbox.pandoks.com/github-repositories":"one,two.test"}},"spec":{"warmPoolRef":{"name":"sandbox"}}}`

	for _, tc := range []struct {
		name       string
		status     string
		pod        string
		sandbox    string
		claim      string
		configured bool
		want       int
	}{
		{"no token", identity, pod, "", claim, true, 401},
		{"unauthenticated", strings.Replace(identity, "true", "false", 1), pod, "", claim, true, 401},
		{"wrong audience", strings.Replace(identity, "sandbox-gateway", "kubernetes", 1), pod, "", claim, true, 401},
		{"outside namespace", strings.Replace(identity, "sandbox:", "sandbox-system:", 1), pod, "", claim, true, 401},
		{"not pod bound", strings.Replace(identity, "pod-name", "other", 1), pod, "", claim, true, 401},
		{"replaced pod", strings.Replace(identity, "pod-id", "old-id", 1), pod, "", claim, true, 403},
		{"terminating pod", identity, strings.Replace(pod, `"uid":"pod-id"`, `"uid":"pod-id","deletionTimestamp":"2026-01-01T00:00:00Z"`, 1), "", claim, true, 403},
		{"replaced sandbox", identity, strings.Replace(pod, "sandbox-id", "old-id", 1), "", claim, true, 403},
		{"terminating sandbox", identity, pod, `{"metadata":{"uid":"sandbox-id","deletionTimestamp":"2026-01-01T00:00:00Z","ownerReferences":[{"kind":"SandboxClaim","controller":true,"name":"request","uid":"claim-id"}]}}`, claim, true, 403},
		{"non-controller owner", identity, strings.Replace(pod, "true", "false", 1), "", claim, true, 403},
		{"warm pool", identity, pod, "", claim, true, 403},
		{"replaced claim", identity, pod, "", strings.Replace(claim, "claim-id", "new-id", 1), true, 403},
		{"terminating claim", identity, pod, "", strings.Replace(claim, `"uid":"claim-id"`, `"uid":"claim-id","deletionTimestamp":"2026-01-01T00:00:00Z"`, 1), true, 403},
		{"detached claim sandbox", identity, pod, "", `{"metadata":{"uid":"claim-id","annotations":{"sandbox.pandoks.com/github-repositories":"one,two.test"}},"spec":{"warmPoolRef":{"name":"sandbox"}},"status":{"sandbox":{"name":"other-sandbox"}}}`, true, 403},
		{"missing claim", identity, pod, "", "", true, 403},
		{"missing pool", identity, pod, "", `{"metadata":{"uid":"claim-id","annotations":{"sandbox.pandoks.com/github-repositories":"one,two.test"}}}`, true, 403},
		{"unknown pool", identity, pod, "", strings.Replace(claim, `"sandbox"`, `"sandbox-other"`, 1), true, 403},
		{"labeled child claim", identity, pod, "", strings.Replace(claim, `"uid":"claim-id"`, `"uid":"claim-id","labels":{"sandbox.pandoks.com/parent-uid":"parent-1"}`, 1), true, 403},
		{"claim owned by a claim", identity, pod, "", strings.Replace(claim, `"uid":"claim-id"`, `"uid":"claim-id","ownerReferences":[{"kind":"SandboxClaim","name":"parent","uid":"parent-1"}]`, 1), true, 403},
		{"no repositories", identity, pod, "", `{"metadata":{"uid":"claim-id"},"spec":{"warmPoolRef":{"name":"sandbox"}}}`, false, 403},
		{"repository with owner", identity, pod, "", strings.Replace(claim, "two.test", "owner/two", 1), true, 403},
		{"empty repository name", identity, pod, "", strings.Replace(claim, "one,", "one,,", 1), true, 403},
		{"dot repository name", identity, pod, "", strings.Replace(claim, "two.test", ".", 1), true, 403},
		{"dot-dot repository name", identity, pod, "", strings.Replace(claim, "two.test", "..", 1), true, 403},
		{"unconfigured", identity, pod, "", claim, false, 503},
		{"GitHub error", identity, pod, "", claim, true, 502},
		{"mint sandbox-run", identity, pod, "", strings.Replace(claim, `"sandbox"`, `"sandbox-run"`, 1), true, 200},
		{"mint", identity, pod, "", claim, true, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kube := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer gateway" || tc.name == "no token" {
					t.Error("unexpected Kubernetes request or credential")
				}
				switch r.Method + " " + r.URL.RequestURI() {
				case "POST /apis/authentication.k8s.io/v1/tokenreviews":
					var review map[string]any
					want := map[string]any{
						"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview",
						"spec": map[string]any{"token": "projected", "audiences": []any{"sandbox-gateway"}},
					}
					if json.NewDecoder(r.Body).Decode(&review) != nil || !reflect.DeepEqual(review, want) {
						t.Error("incorrect TokenReview")
					}
					_, _ = fmt.Fprintf(w, `{"status":%s}`, tc.status)
				case "GET /api/v1/namespaces/sandbox/pods/warm":
					_, _ = io.WriteString(w, tc.pod)
				case "GET /apis/agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxes/adopted":
					if tc.sandbox != "" {
						_, _ = io.WriteString(w, tc.sandbox)
						break
					}
					ownerKind := "SandboxClaim"
					if tc.name == "warm pool" {
						ownerKind = "SandboxWarmPool"
					}
					_, _ = fmt.Fprintf(w, `{"metadata":{"uid":"sandbox-id","ownerReferences":[{"kind":%q,"controller":true,"name":"request","uid":"claim-id"}]}}`, ownerKind)
				case "GET /apis/extensions.agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxclaims/request":
					if tc.claim == "" {
						http.NotFound(w, r)
						break
					}
					_, _ = io.WriteString(w, tc.claim)
				default:
					t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer kube.Close()

			github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.want != 200 && tc.want != 502 {
					t.Error("unexpected GitHub request")
				}
				verifyGitHubRequest(t, r, &key.PublicKey)
				if tc.want == 502 {
					w.WriteHeader(http.StatusForbidden)
				} else {
					w.WriteHeader(http.StatusCreated)
				}
				_, _ = io.WriteString(w, `{"token":"installation","other":"internal"}`)
			}))
			defer github.Close()

			secrets := fstest.MapFS{
				"kubernetes.io/serviceaccount/ca.crt": {Data: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kube.Certificate().Raw})},
				"kubernetes.io/serviceaccount/token":  {Data: []byte("gateway")},
				"github/private-key.pem":              {Data: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})},
			}
			kubeClient, err := newKubeClient(secrets)
			if err != nil {
				t.Fatal(err)
			}
			kubeClient.api.baseURL = kube.URL
			var handler *githubTokens
			if tc.configured {
				handler, err = newGitHubTokens(kubeClient, secrets, 123, 456, "github/private-key.pem")
			} else {
				handler, err = newGitHubTokens(kubeClient, secrets, 0, 0, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			handler.github.baseURL = github.URL
			gateway := httptest.NewServer(handler)
			defer gateway.Close()
			req, err := http.NewRequest(http.MethodPost, gateway.URL+"/github/token", strings.NewReader(`{"repositories":["unlisted"]}`))
			if err != nil {
				t.Fatal(err)
			}
			if tc.name != "no token" {
				req.Header.Set("Authorization", "Bearer projected")
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d, read error = %v", resp.StatusCode, tc.want, err)
			}
			if tc.want == 200 {
				if resp.Header.Get("Cache-Control") != "no-store" {
					t.Error("expected Cache-Control: no-store")
				}
				if string(body) != "installation" || resp.Header.Get("Content-Type") != "text/plain" {
					t.Error("expected just the installation token as plain text")
				}
			} else if strings.Contains(string(body), "installation") || strings.Contains(string(body), "internal") {
				t.Error("GitHub response leaked on failure")
			}
		})
	}
}
