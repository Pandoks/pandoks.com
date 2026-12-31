package main

import (
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

func TestAgentIdentity(t *testing.T) {
	const identity = `{"authenticated":true,"audiences":["sandbox-gateway"],"user":{
		"username":"system:serviceaccount:sandbox:default",
		"extra":{"authentication.kubernetes.io/pod-name":["warm"],"authentication.kubernetes.io/pod-uid":["pod-id"]}}}`
	const pod = `{"metadata":{"uid":"pod-id","ownerReferences":[{"kind":"Sandbox","controller":true,"name":"adopted","uid":"sandbox-id"}]}}`
	const sandbox = `{"metadata":{"uid":"sandbox-id","ownerReferences":[{"kind":"SandboxClaim","controller":true,"name":"request","uid":"claim-id"}]}}`
	const claim = `{"metadata":{"uid":"claim-id"},"spec":{"warmPoolRef":{"name":"sandbox"}},"status":{"sandbox":{"name":"adopted"}}}`
	terminate := func(object string) string {
		return strings.Replace(object, `{"metadata":{`, `{"metadata":{"deletionTimestamp":"2026-01-01T00:00:00Z",`, 1)
	}

	for _, tc := range []struct {
		name                        string
		status, pod, sandbox, claim string
		want                        int
	}{
		{"no token", identity, pod, sandbox, claim, 401},
		{"unauthenticated", strings.Replace(identity, "true", "false", 1), pod, sandbox, claim, 401},
		{"wrong audience", strings.Replace(identity, "sandbox-gateway", "kubernetes", 1), pod, sandbox, claim, 401},
		{"outside namespace", strings.Replace(identity, "sandbox:", "sandbox-system:", 1), pod, sandbox, claim, 401},
		{"not pod bound", strings.Replace(identity, "pod-name", "other", 1), pod, sandbox, claim, 401},
		{"replaced pod", strings.Replace(identity, "pod-id", "old-id", 1), pod, sandbox, claim, 403},
		{"terminating pod", identity, terminate(pod), sandbox, claim, 403},
		{"non-controller owner", identity, strings.Replace(pod, "true", "false", 1), sandbox, claim, 403},
		{"replaced sandbox", identity, strings.Replace(pod, "sandbox-id", "old-id", 1), sandbox, claim, 403},
		{"terminating sandbox", identity, pod, terminate(sandbox), claim, 403},
		{"warm pool", identity, pod, strings.Replace(sandbox, "SandboxClaim", "SandboxWarmPool", 1), claim, 403},
		{"missing claim", identity, pod, sandbox, "", 403},
		{"replaced claim", identity, pod, sandbox, strings.Replace(claim, "claim-id", "new-id", 1), 403},
		{"terminating claim", identity, pod, sandbox, terminate(claim), 403},
		{"detached claim sandbox", identity, pod, sandbox, strings.Replace(claim, "adopted", "other-sandbox", 1), 403},
		{"missing pool", identity, pod, sandbox, strings.Replace(claim, "warmPoolRef", "other", 1), 403},
		{"unknown pool", identity, pod, sandbox, strings.Replace(claim, `"name":"sandbox"`, `"name":"sandbox-other"`, 1), 403},
		{"labeled child claim", identity, pod, sandbox, strings.Replace(claim, `"uid":"claim-id"`, `"uid":"claim-id","labels":{"sandbox.pandoks.com/parent-uid":"parent-1"}`, 1), 403},
		{"claim owned by a claim", identity, pod, sandbox, strings.Replace(claim, `"uid":"claim-id"`, `"uid":"claim-id","ownerReferences":[{"kind":"SandboxClaim","name":"parent","uid":"parent-1"}]`, 1), 403},
		{"sandbox", identity, pod, sandbox, claim, 200},
		{"sandbox-run", identity, pod, sandbox, strings.Replace(claim, `"name":"sandbox"`, `"name":"sandbox-run"`, 1), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kubeSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					if json.UnmarshalRead(r.Body, &review) != nil || !reflect.DeepEqual(review, want) {
						t.Error("incorrect TokenReview")
					}
					_, _ = fmt.Fprintf(w, `{"status":%s}`, tc.status)
				case "GET /api/v1/namespaces/sandbox/pods/warm":
					_, _ = io.WriteString(w, tc.pod)
				case "GET /apis/agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxes/adopted":
					_, _ = io.WriteString(w, tc.sandbox)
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
			defer kubeSrv.Close()

			kube, err := newKubeClient(fstest.MapFS{
				"kubernetes.io/serviceaccount/ca.crt": {Data: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kubeSrv.Certificate().Raw})},
				"kubernetes.io/serviceaccount/token":  {Data: []byte("gateway")},
			})
			if err != nil {
				t.Fatal(err)
			}
			kube.api.baseURL = kubeSrv.URL
			gw, err := newRunGateway(kube, t.TempDir(), map[string]struct{}{"blender": {}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gw.root.Close() }()
			mux := http.NewServeMux()
			gw.registerRunRoutes(mux, gw.authenticateAgent)
			gateway := httptest.NewServer(mux)
			defer gateway.Close()

			token := "projected"
			if tc.name == "no token" {
				token = ""
			}
			if code, body := doReq(t, http.MethodGet, gateway.URL+"/v1/tools", token, nil, nil); code != tc.want {
				t.Fatalf("code=%d want=%d body=%s", code, tc.want, body)
			}
		})
	}
}
