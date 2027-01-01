package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

type runTestHarness struct {
	mu                sync.Mutex
	claims            map[string]sandboxClaim
	podsJSON          map[string]string
	created           map[string]map[string]any
	workspaces        map[string]workspaceSandbox
	tokenPodUIDs      map[string]string
	failPath          string
	claimFault        string
	kubeSrv           *httptest.Server
	secrets           fstest.MapFS
	dataDir           string
	gw                *runGateway
	agentSrv, workSrv *httptest.Server
	workspaceSrv      *httptest.Server
	deviceSrv         *httptest.Server
}

func newRunTestHarness(t *testing.T, tools ...string) *runTestHarness {
	t.Helper()
	h := &runTestHarness{
		claims:     make(map[string]sandboxClaim),
		podsJSON:   make(map[string]string),
		created:    make(map[string]map[string]any),
		workspaces: make(map[string]workspaceSandbox),
		dataDir:    t.TempDir(),

		tokenPodUIDs: make(map[string]string),
	}
	h.kubeSrv = httptest.NewTLSServer(http.HandlerFunc(h.serveKube))
	t.Cleanup(h.kubeSrv.Close)
	h.secrets = fstest.MapFS{
		"kubernetes.io/serviceaccount/ca.crt": {Data: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: h.kubeSrv.Certificate().Raw})},
		"kubernetes.io/serviceaccount/token":  {Data: []byte("gw-token")},
	}
	h.start(t, tools...)
	return h
}

func (h *runTestHarness) start(t *testing.T, tools ...string) {
	t.Helper()
	if h.agentSrv != nil {
		h.agentSrv.Close()
		h.workSrv.Close()
		h.workspaceSrv.Close()
		h.deviceSrv.Close()
		_ = h.gw.root.Close()
	}
	kube, err := newKubeClient(h.secrets)
	if err != nil {
		t.Fatal(err)
	}
	kube.api.baseURL = h.kubeSrv.URL
	toolSet := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		toolSet[tool] = struct{}{}
	}
	gw, err := newRunGateway(kube, h.dataDir, toolSet)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	gw.registerRunRoutes(mux, gw.authenticateAgent)
	h.gw = gw
	h.agentSrv = httptest.NewServer(mux)
	h.workSrv = httptest.NewServer(gw.workerHandler())
	h.workspaceSrv = httptest.NewServer(gw.workspaceHandler())
	h.deviceSrv = httptest.NewServer(gw.deviceHandler())
	t.Cleanup(func() {
		h.agentSrv.Close()
		h.workSrv.Close()
		h.workspaceSrv.Close()
		h.deviceSrv.Close()
		_ = gw.root.Close()
	})
}

func (h *runTestHarness) addParent(name, pool, tools string, ttl time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var c sandboxClaim
	c.Metadata.Name = name
	c.Metadata.UID = "uid-" + name
	c.Metadata.Annotations = map[string]string{annotationTools: tools}
	c.Spec.WarmPoolRef.Name = pool
	c.Spec.Lifecycle.ShutdownTime = time.Now().UTC().Add(ttl).Truncate(time.Second).Format(time.RFC3339)
	c.Status.Sandbox.Name = name
	h.claims[name] = c
}

func (h *runTestHarness) addWorkspace(name, tools string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var workspace workspaceSandbox
	workspace.Metadata.Name = name
	workspace.Metadata.UID = "sbx-" + name
	workspace.Metadata.Labels = map[string]string{
		"app.kubernetes.io/name":       "workspace",
		"app.kubernetes.io/managed-by": "workspace-access",
	}
	workspace.Metadata.Annotations = map[string]string{
		"sandbox.pandoks.com/workspace-owner": name + "@example.com",
		annotationTools:                       tools,
	}
	workspace.Spec.OperatingMode = "Running"
	h.workspaces[name] = workspace
	h.podsJSON[name] = workspacePod(name, "pod-"+name, "")
}

func workspacePod(name, uid, deletionTimestamp string) string {
	return fmt.Sprintf(`{"metadata":{"uid":%q,"deletionTimestamp":%q,"ownerReferences":[{"apiVersion":"agents.x-k8s.io/v1beta1","kind":"Sandbox","controller":true,"name":%q,"uid":"sbx-%s"}]}}`, uid, deletionTimestamp, name, name)
}

func (h *runTestHarness) setTools(name, tools string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	workspace := h.workspaces[name]
	workspace.Metadata.Annotations = maps.Clone(workspace.Metadata.Annotations)
	workspace.Metadata.Annotations[annotationTools] = tools
	h.workspaces[name] = workspace
}

func (h *runTestHarness) replacePod(name, uid string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.podsJSON[name] = workspacePod(name, uid, "")
	h.tokenPodUIDs[name] = uid
}

func (h *runTestHarness) deleteWorkspace(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.workspaces, name)
	h.podsJSON[name] = ""
}

func (h *runTestHarness) expireClaim(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.claims, name)
}

func (h *runTestHarness) hasClaim(name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.claims[name]
	return ok
}

func (h *runTestHarness) waitInFlight(t *testing.T, slot string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		h.gw.mu.Lock()
		_, held := h.gw.inFlight[slot]
		h.gw.mu.Unlock()
		if held {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for in-flight slot %q", slot)
		}
	}
}

func (h *runTestHarness) serveKube(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failPath != "" && strings.HasPrefix(r.URL.Path, h.failPath) {
		http.Error(w, "err", http.StatusInternalServerError)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/apis/authentication.k8s.io/v1/tokenreviews":
		var tr struct {
			Spec struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		_ = json.UnmarshalRead(r.Body, &tr)
		prefix, name, _ := strings.Cut(tr.Spec.Token, "-")
		audience := map[string]string{"tok": "sandbox-gateway", "runs": "workspace-runs"}[prefix]
		if !slices.Contains(tr.Spec.Audiences, audience) {
			_, _ = io.WriteString(w, `{"status":{"authenticated":false}}`)
			return
		}
		uid := h.tokenPodUIDs[name]
		if uid == "" {
			uid = "pod-" + name
		}
		_, _ = fmt.Fprintf(w, `{"status":{"authenticated":true,"audiences":[%q],"user":{"username":"system:serviceaccount:sandbox:default","extra":{"authentication.kubernetes.io/pod-name":[%q],"authentication.kubernetes.io/pod-uid":[%q]}}}}`, audience, name, uid)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/sandbox/pods/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/sandbox/pods/")
		if raw, ok := h.podsJSON[name]; ok {
			if raw == "" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.WriteString(w, raw)
			return
		}
		if _, ok := h.claims[name]; !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"metadata":{"uid":"pod-%s","ownerReferences":[{"kind":"Sandbox","controller":true,"name":%q,"uid":"sbx-%s"}]},"status":{"phase":"Pending"}}`, name, name, name)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxes/"):
		name := strings.TrimPrefix(r.URL.Path, "/apis/agents.x-k8s.io/v1beta1/namespaces/sandbox/sandboxes/")
		if workspace, ok := h.workspaces[name]; ok {
			_ = json.MarshalWrite(w, workspace)
			return
		}
		c, ok := h.claims[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"metadata":{"uid":"sbx-%s","ownerReferences":[{"kind":"SandboxClaim","controller":true,"name":%q,"uid":%q}]}}`, name, name, c.Metadata.UID)
	case r.Method == http.MethodGet && r.URL.Path == sandboxClaimsPath:
		sel := r.URL.Query().Get("labelSelector")
		var items []sandboxClaim
		for _, c := range h.claims {
			k, v, eq := strings.Cut(sel, "=")
			if sel == "" || (eq && c.Metadata.Labels[k] == v) || (!eq && c.Metadata.Labels[k] != "") {
				items = append(items, c)
			}
		}
		_ = json.MarshalWrite(w, map[string]any{"items": items})
	case r.Method == http.MethodPost && r.URL.Path == sandboxClaimsPath:
		if h.claimFault == "rejected" {
			http.Error(w, "exceeded quota", http.StatusForbidden)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if h.claimFault == "request lost" {
			panic(http.ErrAbortHandler)
		}
		var raw map[string]any
		var c sandboxClaim
		_ = json.Unmarshal(body, &raw)
		_ = json.Unmarshal(body, &c)
		c.Metadata.UID = "uid-" + c.Metadata.Name
		c.Status.Sandbox.Name = c.Metadata.Name
		h.claims[c.Metadata.Name] = c
		h.created[c.Metadata.Name] = raw
		if h.claimFault == "reply lost" {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.MarshalWrite(w, c)
	case strings.HasPrefix(r.URL.Path, sandboxClaimsPath+"/"):
		name := strings.TrimPrefix(r.URL.Path, sandboxClaimsPath+"/")
		c, ok := h.claims[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodDelete {
			var options struct {
				Preconditions struct {
					UID string `json:"uid"`
				} `json:"preconditions"`
			}
			_ = json.UnmarshalRead(r.Body, &options)
			if uid := options.Preconditions.UID; uid != "" && uid != c.Metadata.UID {
				http.Error(w, "the UID in the precondition does not match", http.StatusConflict)
				return
			}
			delete(h.claims, name)
			delete(h.podsJSON, name)
			return
		}
		_ = json.MarshalWrite(w, c)
	default:
		http.NotFound(w, r)
	}
}

func doReq(t *testing.T, method, rawURL, token string, body io.Reader, hdr map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Error(err)
		return 0, nil
	}
	return resp.StatusCode, data
}

func submitRun(t *testing.T, rawURL, token string, body io.Reader) (int, string) {
	t.Helper()
	code, data := doReq(t, http.MethodPost, rawURL, token, body, nil)
	var out struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(data, &out)
	return code, out.Name
}

func TestToolValidationAndRoleIsolation(t *testing.T) {
	for _, bad := range []string{"run", "", "-a", "a-", "blender:1", strings.Repeat("a", 56)} {
		if isValidToolName(bad) {
			t.Fatalf("isValidToolName(%q) = true, want false", bad)
		}
	}
	h := newRunTestHarness(t, "blender", "blender-gpu")
	h.addParent("detached-a", "sandbox-run", "blender", 40*time.Minute)
	h.addParent("agent-b", "sandbox", "*,blender-gpu", 3*time.Hour)
	h.addParent("agent-exp", "sandbox", "blender", -time.Minute)
	h.addParent("no-pool", "", "blender", time.Hour)
	h.addParent("unknown-pool", "sandbox-other", "blender", time.Hour)

	code, runA := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-detached-a", strings.NewReader("scene"))
	if code != http.StatusAccepted || !runNameRe.MatchString(runA) {
		t.Fatalf("sandbox-run parent submit: code=%d name=%q", code, runA)
	}
	h.mu.Lock()
	created := h.created[runA]
	wantShutdown := h.claims["detached-a"].Spec.Lifecycle.ShutdownTime
	h.mu.Unlock()
	meta := created["metadata"].(map[string]any)
	spec := created["spec"].(map[string]any)
	lifecycle := spec["lifecycle"].(map[string]any)
	if _, hasAnn := meta["annotations"]; hasAnn || !reflect.DeepEqual(meta["labels"], map[string]any{labelParentUID: "uid-detached-a"}) ||
		spec["warmPoolRef"].(map[string]any)["name"] != "sandbox-blender" ||
		lifecycle["shutdownTime"] != wantShutdown || lifecycle["shutdownPolicy"] != "Delete" || lifecycle["ttlSecondsAfterFinished"] != float64(300) {
		t.Fatalf("unexpected child claim: %v", created)
	}

	if code, got := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+runA, nil, nil); code != 200 || string(got) != "scene" {
		t.Fatalf("worker GET /input code=%d body=%q", code, got)
	}
	if code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+runA, strings.NewReader("png"), nil); code != 204 {
		t.Fatalf("worker PUT /output code=%d want 204", code)
	}
	if _, err := os.Stat(filepath.Join(h.dataDir, runA, "input")); !os.IsNotExist(err) {
		t.Fatalf("expected input deleted after output upload, err=%v", err)
	}

	before := time.Now().UTC().Truncate(time.Second)
	code, runB := submitRun(t, h.agentSrv.URL+"/v1/runs/blender-gpu", "tok-agent-b", strings.NewReader("x"))
	if code != http.StatusAccepted {
		t.Fatalf("agent-b submit code=%d", code)
	}
	h.mu.Lock()
	childShutdown, err := time.Parse(time.RFC3339, h.claims[runB].Spec.Lifecycle.ShutdownTime)
	h.mu.Unlock()
	if err != nil || childShutdown.Before(before.Add(59*time.Minute)) || childShutdown.After(time.Now().UTC().Add(time.Hour+time.Second)) {
		t.Fatalf("child shutdownTime=%v not capped at ~1h", childShutdown)
	}

	for _, tc := range []struct {
		name, srv, method, path, tok string
		want                         int
	}{
		{"no pool rejected", h.agentSrv.URL, http.MethodPost, "/v1/runs/blender", "tok-no-pool", 403},
		{"unknown pool rejected", h.agentSrv.URL, http.MethodPost, "/v1/runs/blender", "tok-unknown-pool", 403},
		{"parent on worker", h.workSrv.URL, http.MethodGet, "/input", "tok-detached-a", 403},
		{"worker on agent submit", h.agentSrv.URL, http.MethodPost, "/v1/runs/blender", "tok-" + runA, 403},
		{"worker on agent get", h.agentSrv.URL, http.MethodGet, "/v1/runs/" + runA, "tok-" + runA, 403},
		{"worker listener hides agent routes", h.workSrv.URL, http.MethodPost, "/v1/runs/blender", "tok-" + runA, 404},
		{"cross-parent get", h.agentSrv.URL, http.MethodGet, "/v1/runs/" + runA, "tok-agent-b", 403},
		{"invalid run name", h.agentSrv.URL, http.MethodDelete, "/v1/runs/detached-a", "tok-detached-a", 400},
		{"query params", h.agentSrv.URL, http.MethodPost, "/v1/runs/blender?x=1", "tok-detached-a", 400},
		{"tool run rejected", h.agentSrv.URL, http.MethodPost, "/v1/runs/run", "tok-detached-a", 400},
		{"disabled tool", h.agentSrv.URL, http.MethodPost, "/v1/runs/ardia", "tok-detached-a", 404},
		{"wildcard does not grant tool", h.agentSrv.URL, http.MethodPost, "/v1/runs/blender", "tok-agent-b", 403},
		{"expired parent", h.agentSrv.URL, http.MethodPost, "/v1/runs/blender", "tok-agent-exp", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, body := doReq(t, tc.method, tc.srv+tc.path, tc.tok, strings.NewReader("x"), nil); code != tc.want {
				t.Fatalf("code=%d want=%d body=%s", code, tc.want, body)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		mutate func(parent, worker *sandboxClaim) bool
	}{
		{"parent terminating", func(p, _ *sandboxClaim) bool {
			p.Metadata.DeletionTimestamp = time.Now().UTC().Format(time.RFC3339)
			return false
		}},
		{"parent UID replaced", func(p, _ *sandboxClaim) bool { p.Metadata.UID = "uid-other"; return false }},
		{"parent tool revoked", func(p, _ *sandboxClaim) bool {
			p.Metadata.Annotations = map[string]string{annotationTools: "ardia"}
			return false
		}},
		{"parent expired", func(p, _ *sandboxClaim) bool {
			p.Spec.Lifecycle.ShutdownTime = time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
			return false
		}},
		{"parent deleted", func(_, _ *sandboxClaim) bool { return true }},
		{"worker disabled tool", func(_, w *sandboxClaim) bool { w.Spec.WarmPoolRef.Name = "sandbox-ardia"; return false }},
		{"worker mismatched label", func(_, w *sandboxClaim) bool {
			w.Metadata.Labels = map[string]string{labelParentUID: "uid-other"}
			return false
		}},
		{"worker expired", func(_, w *sandboxClaim) bool {
			w.Spec.Lifecycle.ShutdownTime = time.Now().UTC().Add(-time.Second).Format(time.RFC3339)
			return false
		}},
		{"worker controlled by its parent", func(_, w *sandboxClaim) bool {
			w.Metadata.Owners = slices.Clone(w.Metadata.Owners)
			w.Metadata.Owners[0].Controller = true
			return false
		}},
		{"worker with two parents", func(_, w *sandboxClaim) bool {
			w.Metadata.Owners = slices.Repeat(w.Metadata.Owners, 2)
			return false
		}},
		{"parent is a worker", func(p, _ *sandboxClaim) bool {
			p.Metadata.Labels = map[string]string{labelParentUID: "uid-other"}
			return false
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.mu.Lock()
			origP, origW := h.claims["detached-a"], h.claims[runA]
			p, w := origP, origW
			if tc.mutate(&p, &w) {
				delete(h.claims, "detached-a")
			} else {
				h.claims["detached-a"], h.claims[runA] = p, w
			}
			h.mu.Unlock()
			defer func() {
				h.mu.Lock()
				h.claims["detached-a"], h.claims[runA] = origP, origW
				h.mu.Unlock()
			}()
			if code, _ := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+runA, nil, nil); code != 403 {
				t.Fatalf("GET /input code=%d want 403", code)
			}
		})
	}
}

func TestRunTransferLimit(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	var run string
	addr := h.workSrv.Listener.Addr().String()
	for i := range maxConcurrentTransfers {
		parent := fmt.Sprintf("agent%d", i)
		h.addParent(parent, "sandbox", "blender", time.Hour)
		var status int
		status, run = submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-"+parent, strings.NewReader("scene"))
		if status != http.StatusAccepted {
			t.Fatalf("submit returned %d", status)
		}

		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = fmt.Fprintf(conn, "PUT /output HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer tok-%s\r\nExpect: 100-continue\r\nContent-Length: 1\r\n\r\n", addr, run)
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "HTTP/1.1 100 ") {
			t.Fatalf("start upload: %q, %v", line, err)
		}
	}

	if code, _ := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+run, nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("download during saturated uploads returned %d, want 503", code)
	}
}

func TestRunConcurrencyAtomicityAndLimits(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addParent("p-a", "sandbox", "blender", time.Hour)
	h.addParent("p-b", "sandbox", "blender", time.Hour)
	h.addParent("p-c", "sandbox", "blender", time.Hour)

	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	firstCh := make(chan int, 1)
	go func() {
		code, _ := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-a", pr)
		firstCh <- code
	}()
	_, _ = pw.Write([]byte("chunk"))
	h.waitInFlight(t, "uid-p-a")
	if code, _ := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-a", strings.NewReader("dup")); code != 409 {
		t.Fatalf("concurrent same-parent submit code=%d want 409", code)
	}
	codeB, runB := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-b", strings.NewReader("b"))
	if codeB != 202 {
		t.Fatalf("concurrent other-parent submit code=%d want 202", codeB)
	}
	_ = pw.Close()
	if code := <-firstCh; code != 202 {
		t.Fatalf("first submit code=%d want 202", code)
	}

	if code := h.putOutput(t, runB, "out-payload"); code != 204 {
		t.Fatalf("PUT /output code=%d want 204", code)
	}
	if code, _ := doReq(t, http.MethodGet, h.agentSrv.URL+"/v1/runs/"+runB+"/output", "tok-p-b", nil, nil); code != 409 {
		t.Fatalf("output while Pending code=%d want 409", code)
	}
	h.mu.Lock()
	h.podsJSON[runB] = `{"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"reason":"Completed"}}}]}}`
	h.mu.Unlock()
	if code, body := doReq(t, http.MethodGet, h.agentSrv.URL+"/v1/runs/"+runB+"/output", "tok-p-b", nil, map[string]string{"Range": "bytes=0-3"}); code != 206 || string(body) != "out-" {
		t.Fatalf("range download code=%d body=%q", code, body)
	}

	sendTruncated := func(rawURL, method, reqPath, tok string) string {
		u, _ := url.Parse(rawURL)
		conn, err := net.Dial("tcp4", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Length: 1000\r\nConnection: close\r\n\r\npart", method, reqPath, u.Host, tok)
		_ = conn.(*net.TCPConn).CloseWrite()
		raw, _ := io.ReadAll(conn)
		_ = conn.Close()
		return string(raw)
	}
	if resp := sendTruncated(h.agentSrv.URL, "POST", "/v1/runs/blender", "tok-p-c"); !strings.HasPrefix(resp, "HTTP/1.1 400 ") {
		t.Fatalf("truncated submit=%q want 400", resp)
	}
	codeC, runC := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-c", strings.NewReader("ok"))
	if codeC != 202 {
		t.Fatalf("submit after truncated request code=%d want 202", codeC)
	}
	if resp := sendTruncated(h.workSrv.URL, "PUT", "/output", "tok-"+runC); !strings.HasPrefix(resp, "HTTP/1.1 400 ") {
		t.Fatalf("truncated output=%q want 400", resp)
	}
	if entries, err := os.ReadDir(filepath.Join(h.dataDir, runC)); err != nil || len(entries) != 1 || entries[0].Name() != "input" {
		t.Fatalf("truncated PUT left unexpected files: %v (err=%v)", entries, err)
	}

	h.addParent("p-big", "sandbox", "blender", time.Hour)
	for _, tc := range []struct {
		name, method, url, tok string
		contentLen             int64
	}{
		{"submit Content-Length", http.MethodPost, h.agentSrv.URL + "/v1/runs/blender", "tok-p-big", maxFileBytes + 1},
		{"submit chunked", http.MethodPost, h.agentSrv.URL + "/v1/runs/blender", "tok-p-big", -1},
		{"output chunked", http.MethodPut, h.workSrv.URL + "/output", "tok-" + runC, -1},
	} {
		req, _ := http.NewRequest(tc.method, tc.url, &zeroReader{remaining: maxFileBytes + 1})
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		req.ContentLength = tc.contentLen
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 413 {
			t.Fatalf("%s status=%d want 413", tc.name, resp.StatusCode)
		}
	}
	if _, err := os.Stat(filepath.Join(h.dataDir, runC, "output")); !os.IsNotExist(err) {
		t.Fatal("oversize output must not commit")
	}
}

type zeroReader struct{ remaining int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.remaining {
		p = p[:z.remaining]
	}
	clear(p)
	z.remaining -= int64(len(p))
	return len(p), nil
}

func TestRunStatusMapping(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addParent("p-a", "sandbox", "blender", time.Hour)
	_, runName := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-a", strings.NewReader("in"))

	for _, tc := range []struct {
		name      string
		claimCond []statusCondition
		claimDel  string
		podJSON   string
		want      string
	}{
		{"claim pending no pod", []statusCondition{{Type: "Ready", Status: "False", Reason: "SandboxNotReady"}}, "", "", `{"phase":"Pending","exitCode":null,"reason":"SandboxNotReady"}`},
		{"pod unschedulable", nil, "", `{"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable"}]}}`, `{"phase":"Pending","exitCode":null,"reason":"Unschedulable"}`},
		{"pod image pull backoff", nil, "", `{"status":{"phase":"Pending","containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}`, `{"phase":"Pending","exitCode":null,"reason":"ImagePullBackOff"}`},
		{"pod running", nil, "", `{"status":{"phase":"Running"}}`, `{"phase":"Running","exitCode":null,"reason":""}`},
		{"pod running terminating", nil, "", `{"metadata":{"deletionTimestamp":"2026-01-01T00:00:00Z"},"status":{"phase":"Running"}}`, `{"phase":"Running","exitCode":null,"reason":"Terminating"}`},
		{"pod succeeded", nil, "", `{"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"reason":"Completed"}}}]}}`, `{"phase":"Succeeded","exitCode":0,"reason":"Completed"}`},
		{"pod oomkilled", nil, "", `{"status":{"phase":"Failed","containerStatuses":[{"state":{"terminated":{"exitCode":137,"reason":"OOMKilled"}}}]}}`, `{"phase":"Failed","exitCode":137,"reason":"OOMKilled"}`},
		{"pod deadline exceeded", nil, "", `{"status":{"phase":"Failed","reason":"DeadlineExceeded"}}`, `{"phase":"Failed","exitCode":null,"reason":"DeadlineExceeded"}`},
		{"sidecar image pull backoff", nil, "", `{"status":{"phase":"Pending","initContainerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}],"containerStatuses":[{"state":{"waiting":{"reason":"PodInitializing"}}}]}}`, `{"phase":"Pending","exitCode":null,"reason":"ImagePullBackOff"}`},
		{"sidecar starting", nil, "", `{"status":{"phase":"Pending","initContainerStatuses":[{"state":{"running":{}}}],"containerStatuses":[{"state":{"waiting":{"reason":"PodInitializing"}}}]}}`, `{"phase":"Pending","exitCode":null,"reason":"PodInitializing"}`},
		{"sidecar and script running", nil, "", `{"status":{"phase":"Running","initContainerStatuses":[{"state":{"running":{}}}],"containerStatuses":[{"state":{"running":{}}}]}}`, `{"phase":"Running","exitCode":null,"reason":""}`},
		{"script succeeded before the sidecar stopped", nil, "", `{"status":{"phase":"Running","initContainerStatuses":[{"state":{"running":{}}}],"containerStatuses":[{"state":{"terminated":{"exitCode":0,"reason":"Completed"}}}]}}`, `{"phase":"Succeeded","exitCode":0,"reason":"Completed"}`},
		{"script failed before the sidecar stopped", nil, "", `{"status":{"phase":"Running","initContainerStatuses":[{"state":{"running":{}}}],"containerStatuses":[{"state":{"terminated":{"exitCode":1,"reason":"Error"}}}]}}`, `{"phase":"Failed","exitCode":1,"reason":"Error"}`},
		{"stopped sidecar does not fail the run", nil, "", `{"status":{"phase":"Succeeded","initContainerStatuses":[{"state":{"terminated":{"exitCode":137,"reason":"Error"}}}],"containerStatuses":[{"state":{"terminated":{"exitCode":0,"reason":"Completed"}}}]}}`, `{"phase":"Succeeded","exitCode":0,"reason":"Completed"}`},
		{"terminating claim pod gone", nil, "2026-01-01T00:00:00Z", "", `{"phase":"Failed","exitCode":null,"reason":"Terminating"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.mu.Lock()
			c := h.claims[runName]
			c.Status.Conditions, c.Metadata.DeletionTimestamp = tc.claimCond, tc.claimDel
			h.claims[runName] = c
			h.podsJSON[runName] = tc.podJSON
			h.mu.Unlock()
			code, body := doReq(t, http.MethodGet, h.agentSrv.URL+"/v1/runs/"+runName, "tok-p-a", nil, nil)
			if code != 200 || strings.TrimSpace(string(body)) != tc.want {
				t.Fatalf("code=%d got=%s want=%s", code, bytes.TrimSpace(body), tc.want)
			}
		})
	}
}

func TestRunGCAndRestart(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addParent("p-a", "sandbox", "blender", time.Hour)
	_, liveRun := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-a", strings.NewReader("live"))

	orphanDir := filepath.Join(h.dataDir, "run-deadbeef0000")
	lostFound := filepath.Join(h.dataDir, "lost+found")
	staleTmp := filepath.Join(h.dataDir, liveRun, ".tmp-crashed")
	for _, dir := range []string{orphanDir, lostFound} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(staleTmp, []byte("part"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.start(t, "blender")
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatal("stale .tmp file must be removed on restart")
	}
	if code, _ := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-a", strings.NewReader("dup")); code != 409 {
		t.Fatalf("second submit after restart code=%d want 409", code)
	}

	h.mu.Lock()
	h.failPath = sandboxClaimsPath
	h.mu.Unlock()
	h.gw.gcOnce(context.Background())
	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("orphan deleted despite K8s error: %v", err)
	}

	h.mu.Lock()
	h.failPath = ""
	h.mu.Unlock()
	h.addParent("p-b", "sandbox", "blender", time.Hour)
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	type result struct {
		code int
		run  string
	}
	uploading := make(chan result, 1)
	go func() {
		code, run := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-b", reader)
		uploading <- result{code, run}
	}()
	_, _ = writer.Write([]byte("sce"))
	h.waitTransfers(t, 1)
	h.gw.gcOnce(context.Background())
	_, _ = writer.Write([]byte("ne"))
	_ = writer.Close()
	uploaded := <-uploading
	if uploaded.code != http.StatusAccepted {
		t.Fatalf("submission during GC code=%d want 202", uploaded.code)
	}
	if code, body := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+uploaded.run, nil, nil); code != http.StatusOK || string(body) != "scene" {
		t.Fatalf("input submitted during GC code=%d body=%q", code, body)
	}

	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatal("expected orphan dir removed by GC")
	}
	for _, keep := range []string{filepath.Join(h.dataDir, liveRun), lostFound} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s preserved by GC: %v", keep, err)
		}
	}

	if code, _ := doReq(t, http.MethodDelete, h.agentSrv.URL+"/v1/runs/"+liveRun, "tok-p-a", nil, nil); code != 204 {
		t.Fatalf("DELETE code=%d want 204", code)
	}
	if _, err := os.Stat(filepath.Join(h.dataDir, liveRun)); !os.IsNotExist(err) {
		t.Fatal("expected run dir removed on DELETE")
	}
	if code, _ := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-p-a", strings.NewReader("next")); code != 202 {
		t.Fatalf("submit after DELETE code=%d want 202", code)
	}
}

func TestWorkspaceRunNeedsALiveGrantedWorkspace(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "ardia,blender")
	h.addWorkspace("ws-b", "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	runs := h.workspaceSrv.URL + "/v1/runs/"

	code, run := submitRun(t, runs+"blender", "runs-ws-a", strings.NewReader("scene"))
	if code != http.StatusAccepted {
		t.Fatalf("submit code=%d want 202", code)
	}
	h.mu.Lock()
	metadata := h.created[run]["metadata"].(map[string]any)
	h.mu.Unlock()
	wantOwners := []any{map[string]any{
		"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox", "name": "ws-a", "uid": "sbx-ws-a", "controller": false, "blockOwnerDeletion": false,
	}}
	if !reflect.DeepEqual(metadata["ownerReferences"], wantOwners) || !reflect.DeepEqual(metadata["labels"], map[string]any{labelParentUID: "sbx-ws-a"}) {
		t.Fatalf("child claim is not bound to the workspace Sandbox: %v", metadata)
	}

	for caller, url := range map[string]string{"runs-ws-b": runs + run, "tok-agent": h.agentSrv.URL + "/v1/runs/" + run} {
		for _, request := range [][2]string{{http.MethodGet, ""}, {http.MethodGet, "/output"}, {http.MethodDelete, ""}} {
			if code, _ := doReq(t, request[0], url+request[1], caller, nil, nil); code != http.StatusForbidden {
				t.Errorf("%s %s%s of another workspace's run code=%d want 403", caller, request[0], request[1], code)
			}
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*workspaceSandbox)
		pod    string
	}{
		{"no grant", func(ws *workspaceSandbox) { delete(ws.Metadata.Annotations, annotationTools) }, ""},
		{"wildcard grant", func(ws *workspaceSandbox) { ws.Metadata.Annotations[annotationTools] = "*" }, ""},
		{"no owner", func(ws *workspaceSandbox) {
			delete(ws.Metadata.Annotations, "sandbox.pandoks.com/workspace-owner")
		}, ""},
		{"not a workspace", func(ws *workspaceSandbox) { ws.Metadata.Labels["app.kubernetes.io/name"] = "sandbox" }, ""},
		{"not API managed", func(ws *workspaceSandbox) { delete(ws.Metadata.Labels, "app.kubernetes.io/managed-by") }, ""},
		{"owned by a claim", func(ws *workspaceSandbox) {
			ws.Metadata.Owners = []ownerReference{{Kind: "SandboxClaim", Name: "agent", UID: "uid-agent", Controller: true}}
		}, ""},
		{"suspending", func(ws *workspaceSandbox) { ws.Spec.OperatingMode = "Suspended" }, ""},
		{"deleting", func(ws *workspaceSandbox) { ws.Metadata.DeletionTimestamp = "2026-01-01T00:00:00Z" }, ""},
		{"replaced sandbox", func(ws *workspaceSandbox) { ws.Metadata.UID = "sbx-other" }, ""},
		{"replaced pod", nil, workspacePod("ws-a", "pod-other", "")},
		{"terminating pod", nil, workspacePod("ws-a", "pod-ws-a", "2026-01-01T00:00:00Z")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.mu.Lock()
			original, originalPod := h.workspaces["ws-a"], h.podsJSON["ws-a"]
			changed := original
			changed.Metadata.Labels = maps.Clone(original.Metadata.Labels)
			changed.Metadata.Annotations = maps.Clone(original.Metadata.Annotations)
			if tc.mutate != nil {
				tc.mutate(&changed)
			} else {
				h.podsJSON["ws-a"] = tc.pod
			}
			h.workspaces["ws-a"] = changed
			h.mu.Unlock()
			defer func() {
				h.mu.Lock()
				h.workspaces["ws-a"], h.podsJSON["ws-a"] = original, originalPod
				h.mu.Unlock()
			}()

			type request struct{ method, url, token string }
			requests := []request{
				{http.MethodPost, runs + "blender", "runs-ws-a"},
				{http.MethodGet, runs + run, "runs-ws-a"},
				{http.MethodGet, runs + run + "/output", "runs-ws-a"},
			}
			if tc.mutate != nil {
				requests = append(requests,
					request{http.MethodGet, h.workSrv.URL + "/input", "tok-" + run},
					request{http.MethodPut, h.workSrv.URL + "/output", "tok-" + run})
			}
			for _, request := range requests {
				if code, body := doReq(t, request.method, request.url, request.token, strings.NewReader("x"), nil); code != http.StatusForbidden {
					t.Errorf("%s %s code=%d want 403, body=%s", request.method, request.url, code, body)
				}
			}
		})
	}

	if code, got := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+run, nil, nil); code != http.StatusOK || string(got) != "scene" {
		t.Fatalf("worker GET /input code=%d body=%q", code, got)
	}
	if code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, strings.NewReader("png"), nil); code != http.StatusNoContent {
		t.Fatalf("worker PUT /output code=%d want 204", code)
	}
	h.mu.Lock()
	h.podsJSON[run] = `{"status":{"phase":"Succeeded"}}`
	h.mu.Unlock()
	if code, got := doReq(t, http.MethodGet, runs+run+"/output", "runs-ws-a", nil, nil); code != http.StatusOK || string(got) != "png" {
		t.Fatalf("workspace GET output code=%d body=%q", code, got)
	}
}

func TestListenersKeepWorkspaceAndSandboxTokensApart(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	_, run := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", strings.NewReader("x"))

	for _, tc := range []struct {
		name, method, url, token string
		want                     int
	}{
		{"workspace token on agent API", http.MethodPost, h.agentSrv.URL + "/v1/runs/blender", "runs-ws-a", 401},
		{"workspace token on worker API", http.MethodGet, h.workSrv.URL + "/input", "runs-ws-a", 401},
		{"agent token on workspace API", http.MethodPost, h.workspaceSrv.URL + "/v1/runs/blender", "tok-agent", 401},
		{"worker token on workspace API", http.MethodGet, h.workspaceSrv.URL + "/v1/runs/" + run, "tok-" + run, 401},
		{"workspace pod with an agent token", http.MethodPost, h.agentSrv.URL + "/v1/runs/blender", "tok-ws-a", 403},
		{"agent pod with a workspace token", http.MethodPost, h.workspaceSrv.URL + "/v1/runs/blender", "runs-agent", 403},
		{"worker pod with a workspace token", http.MethodPost, h.workspaceSrv.URL + "/v1/runs/blender", "runs-" + run, 403},
		{"LLM on workspace API", http.MethodPost, h.workspaceSrv.URL + "/v1/messages", "runs-ws-a", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, body := doReq(t, tc.method, tc.url, tc.token, strings.NewReader("x"), nil); code != tc.want {
				t.Fatalf("code=%d want=%d body=%s", code, tc.want, body)
			}
		})
	}
}

func TestWorkspaceRunsOncePerTool(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	h.addWorkspace("ws-a", "ardia,blender")
	submit := func(tool string, body io.Reader) (int, string) {
		return submitRun(t, h.workspaceSrv.URL+"/v1/runs/"+tool, "runs-ws-a", body)
	}

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	type result struct {
		code int
		run  string
	}
	uploading := make(chan result, 1)
	go func() {
		code, run := submit("blender", reader)
		uploading <- result{code, run}
	}()
	_, _ = writer.Write([]byte("scene"))
	h.waitInFlight(t, "sbx-ws-a/blender")
	if code, _ := submit("blender", strings.NewReader("x")); code != http.StatusConflict {
		t.Fatalf("same tool during upload code=%d want 409", code)
	}
	if code, _ := submit("ardia", strings.NewReader("x")); code != http.StatusAccepted {
		t.Fatalf("other tool during upload code=%d want 202", code)
	}
	_ = writer.Close()
	blender := <-uploading
	if blender.code != http.StatusAccepted {
		t.Fatalf("first upload code=%d want 202", blender.code)
	}

	h.start(t, "ardia", "blender")
	for _, tool := range []string{"ardia", "blender"} {
		if code, _ := submit(tool, strings.NewReader("x")); code != http.StatusConflict {
			t.Fatalf("%s with a retained run code=%d want 409", tool, code)
		}
	}
	if code, _ := doReq(t, http.MethodDelete, h.workspaceSrv.URL+"/v1/runs/"+blender.run, "runs-ws-a", nil, nil); code != http.StatusNoContent {
		t.Fatalf("DELETE code=%d want 204", code)
	}
	if code, _ := submit("blender", strings.NewReader("x")); code != http.StatusAccepted {
		t.Fatalf("submit after DELETE code=%d want 202", code)
	}
}

func TestRevokedDuringUploadCreatesNoWorker(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	done := make(chan int, 1)
	go func() {
		code, _ := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", reader)
		done <- code
	}()
	_, _ = writer.Write([]byte("scene"))
	h.waitInFlight(t, "sbx-ws-a/blender")
	h.setTools("ws-a", "")
	_ = writer.Close()

	if code := <-done; code != http.StatusForbidden {
		t.Fatalf("submit code=%d want 403", code)
	}
	h.mu.Lock()
	created := len(h.created)
	h.mu.Unlock()
	entries, err := os.ReadDir(h.dataDir)
	if created != 0 || err != nil || len(entries) != 0 {
		t.Fatalf("revoked upload left claims=%d files=%v err=%v", created, entries, err)
	}
}

func TestGCCancelsRevokedAndOrphanedWorkspaceRuns(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	_, agentRun := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("x"))
	runs := make(map[string]string)
	for _, name := range []string{"ws-granted", "ws-revoked", "ws-suspended", "ws-deleted", "ws-fileless"} {
		h.addWorkspace(name, "blender")
		_, runs[name] = submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-"+name, strings.NewReader("x"))
	}

	h.setTools("ws-revoked", "ardia")
	h.mu.Lock()
	agent := h.claims["agent"]
	agent.Metadata.Annotations = nil
	h.claims["agent"] = agent
	suspended := h.workspaces["ws-suspended"]
	suspended.Spec.OperatingMode = "Suspended"
	h.workspaces["ws-suspended"] = suspended
	h.failPath = sandboxesPath
	h.mu.Unlock()
	h.deleteWorkspace("ws-deleted")

	h.gw.gcOnce(context.Background())
	for name, run := range runs {
		if !h.hasClaim(run) {
			t.Fatalf("GC canceled the %s run while the Sandbox API was failing", name)
		}
	}

	h.mu.Lock()
	h.failPath = ""
	h.mu.Unlock()
	if err := os.RemoveAll(filepath.Join(h.dataDir, runs["ws-fileless"])); err != nil {
		t.Fatal(err)
	}
	h.gw.gcOnce(context.Background())
	for name, run := range runs {
		if want := name == "ws-granted"; h.hasClaim(run) != want {
			t.Errorf("%s run kept=%t want %t", name, !want, want)
		}
	}
	if !h.hasClaim(agentRun) {
		t.Error("GC canceled a temporary sandbox's run")
	}

	h.settle(t)
	h.gw.gcOnce(context.Background())
	if _, err := os.Stat(filepath.Join(h.dataDir, runs["ws-revoked"])); !os.IsNotExist(err) {
		t.Errorf("canceled run files were kept: %v", err)
	}
}
