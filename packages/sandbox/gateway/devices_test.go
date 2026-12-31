package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	aliceLogin = "alice@example.com"
	bobLogin   = "bob@example.com"
)

type testDevice struct{ id, owner, token string }

func (h *runTestHarness) deviceReq(t *testing.T, method, path, owner, token string, body io.Reader) (int, string) {
	t.Helper()
	headers := map[string]string{}
	if owner != "" {
		headers[identityHeader] = owner
	}
	code, data := doReq(t, method, h.deviceSrv.URL+path, token, body, headers)
	return code, strings.TrimSpace(string(data))
}

func (h *runTestHarness) runnerReq(t *testing.T, dev testDevice, method, path, body string) (int, string) {
	t.Helper()
	return h.deviceReq(t, method, "/api/runner/"+dev.id+path, dev.owner, dev.token, strings.NewReader(body))
}

func (h *runTestHarness) register(t *testing.T, owner, name, token string, tools ...string) (int, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"name": name, "tools": tools})
	if err != nil {
		t.Fatal(err)
	}
	return h.deviceReq(t, http.MethodPost, "/api/runner/register", owner, token, strings.NewReader(string(body)))
}

func (h *runTestHarness) pair(t *testing.T, owner, name string, tools ...string) testDevice {
	t.Helper()
	sum := sha256.Sum256([]byte(t.Name() + owner + name))
	token := hex.EncodeToString(sum[:])
	code, body := h.register(t, owner, name, token, tools...)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); code != http.StatusCreated || err != nil {
		t.Fatalf("register code=%d body=%s", code, body)
	}
	if !regexp.MustCompile(`^dev-[a-z0-9]{16}$`).MatchString(created.ID) {
		t.Fatalf("device id %q does not match the contract", created.ID)
	}
	return testDevice{created.ID, owner, token}
}

// pairOnline also polls once, which is what marks a device online.
func (h *runTestHarness) pairOnline(t *testing.T, owner, name string, tools ...string) testDevice {
	t.Helper()
	dev := h.pair(t, owner, name, tools...)
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("idle next code=%d body=%s", code, body)
	}
	return dev
}

func (h *runTestHarness) editWorkspace(name string, edit func(*workspaceSandbox)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	workspace := h.workspaces[name]
	workspace.Metadata.Annotations = maps.Clone(workspace.Metadata.Annotations)
	edit(&workspace)
	h.workspaces[name] = workspace
}

func (h *runTestHarness) annotate(name, key, value string) {
	h.editWorkspace(name, func(workspace *workspaceSandbox) { workspace.Metadata.Annotations[key] = value })
}

func (h *runTestHarness) assign(name, tool, deviceID string) {
	h.annotate(name, annotationDeviceByTool, fmt.Sprintf(`{%q:%q}`, tool, deviceID))
}

func (h *runTestHarness) addOwnedWorkspace(name, owner, tools string) {
	h.addWorkspace(name, tools)
	h.annotate(name, annotationWorkspaceOwner, owner)
}

func (h *runTestHarness) submit(t *testing.T, workspace, tool, input string) (int, string) {
	t.Helper()
	return submitRun(t, h.workspaceSrv.URL+"/v1/runs/"+tool, "runs-"+workspace, strings.NewReader(input))
}

func (h *runTestHarness) mustSubmit(t *testing.T, workspace, tool, input string) string {
	t.Helper()
	code, run := h.submit(t, workspace, tool, input)
	if code != http.StatusAccepted {
		t.Fatalf("submit %s from %s code=%d want 202", tool, workspace, code)
	}
	return run
}

func (h *runTestHarness) mustClaim(t *testing.T, dev testDevice, run, tool string) {
	t.Helper()
	code, body := h.runnerReq(t, dev, http.MethodPost, "/next", "")
	var got map[string]string
	_ = json.Unmarshal([]byte(body), &got)
	if code != http.StatusOK || !maps.Equal(got, map[string]string{"name": run, "tool": tool}) {
		t.Fatalf("next code=%d body=%s want run %s of %s", code, body, run, tool)
	}
}

func (h *runTestHarness) workspaceReq(t *testing.T, workspace, method, path string) (int, string) {
	t.Helper()
	code, data := doReq(t, method, h.workspaceSrv.URL+"/v1/"+path, "runs-"+workspace, nil, nil)
	return code, strings.TrimSpace(string(data))
}

func (h *runTestHarness) wantStatus(t *testing.T, workspace, run, phase, reason string) {
	t.Helper()
	want := fmt.Sprintf(`{"phase":%q,"exitCode":null,"reason":%q}`, phase, reason)
	if code, body := h.workspaceReq(t, workspace, http.MethodGet, "runs/"+run); code != http.StatusOK || body != want {
		t.Fatalf("status code=%d body=%s want %s", code, body, want)
	}
}

func (h *runTestHarness) wantNoClaims(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.created) != 0 {
		t.Fatalf("a device assignment fell back to the cluster: %v", h.created)
	}
}

func (h *runTestHarness) wantNoFiles(t *testing.T, run string) {
	t.Helper()
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	if _, err := os.Stat(filepath.Join(h.dataDir, run)); !os.IsNotExist(err) {
		t.Fatalf("files of %s were kept: %v", run, err)
	}
}

// age rewinds the gateway's clocks for one device or run instead of sleeping through a lease.
func (h *runTestHarness) age(edit func()) {
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	edit()
}

func (h *runTestHarness) waitTransfers(t *testing.T, want int) {
	t.Helper()
	for deadline := time.Now().Add(2 * deviceRunExpiryInterval); len(h.gw.sem) != want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("transfer slots in use=%d want %d", len(h.gw.sem), want)
		}
	}
}

// interceptLookups must precede any request; each call of holdNext makes one workspace lookup wait for release, after closing held.
func (h *runTestHarness) interceptLookups(t *testing.T) (holdNext func() (held <-chan struct{}, release func())) {
	t.Helper()
	type hold struct{ held, released chan struct{} }
	holds := make(chan hold, 1)
	h.kubeSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, sandboxesPath) {
			select {
			case next := <-holds:
				close(next.held)
				<-next.released
			default:
			}
		}
		h.serveKube(w, r)
	})
	return func() (<-chan struct{}, func()) {
		next := hold{make(chan struct{}), make(chan struct{})}
		release := sync.OnceFunc(func() { close(next.released) })
		t.Cleanup(release)
		holds <- next
		return next.held, release
	}
}

func waitFor(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(5 * time.Second):
		t.Fatal("the expected Kubernetes request never started")
	}
}

func TestDeviceRunLifecycle(t *testing.T) {
	h := newRunTestHarness(t, "blender", "video-frame")
	dev := h.pair(t, aliceLogin, "render-box", "video-frame", "blender")
	view := func(online bool) string {
		return fmt.Sprintf(`{"devices":[{"id":%q,"name":"render-box","tools":["blender","video-frame"],"online":%t,"pooled":false,"costPerHour":0,"slots":1,"busy":0}]}`, dev.id, online)
	}
	if code, body := h.deviceReq(t, http.MethodGet, "/api/devices", aliceLogin, "", nil); code != http.StatusOK || body != view(false) {
		t.Fatalf("devices before the first poll: code=%d body=%s", code, body)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("idle next code=%d want 204", code)
	}
	if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", aliceLogin, "", nil); body != view(true) {
		t.Fatalf("devices after a poll: %s", body)
	}

	h.addOwnedWorkspace("ws-a", aliceLogin, "blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	run := h.mustSubmit(t, "ws-a", "video-frame", "clip")
	h.wantNoClaims(t)
	h.wantStatus(t, "ws-a", run, "Pending", "")
	path := "/runs/" + run
	if code, _ := h.runnerReq(t, dev, http.MethodGet, path+"/input", ""); code != http.StatusConflict {
		t.Fatalf("input before the claim code=%d want 409", code)
	}

	h.mustClaim(t, dev, run, "video-frame")
	h.wantStatus(t, "ws-a", run, "Running", "")
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("next while busy code=%d want 204", code)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, path+"/heartbeat", ""); code != http.StatusNoContent {
		t.Fatalf("heartbeat code=%d want 204", code)
	}
	if code, body := h.runnerReq(t, dev, http.MethodGet, path+"/input", ""); code != http.StatusOK || body != "clip" {
		t.Fatalf("input code=%d body=%q", code, body)
	}
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+"/output"); code != http.StatusConflict {
		t.Fatalf("output while running code=%d want 409", code)
	}
	if code, body := h.runnerReq(t, dev, http.MethodPut, path+"/output", "png"); code != http.StatusNoContent {
		t.Fatalf("output upload code=%d body=%s", code, body)
	}
	for _, request := range [][2]string{{http.MethodPut, "/output"}, {http.MethodPost, "/fail"}, {http.MethodPost, "/heartbeat"}, {http.MethodGet, "/input"}} {
		if code, _ := h.runnerReq(t, dev, request[0], path+request[1], "late"); code != http.StatusConflict {
			t.Errorf("%s %s after success code=%d want 409", request[0], request[1], code)
		}
	}
	h.wantStatus(t, "ws-a", run, "Succeeded", "Completed")
	if code, body := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+"/output"); code != http.StatusOK || body != "png" {
		t.Fatalf("workspace output code=%d body=%q", code, body)
	}
	if _, err := os.Stat(filepath.Join(h.dataDir, run, "input")); !os.IsNotExist(err) {
		t.Fatalf("input was kept after success: %v", err)
	}
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
		t.Fatalf("delete code=%d want 204", code)
	}
	h.wantNoFiles(t, run)

	failed := h.mustSubmit(t, "ws-a", "video-frame", "clip")
	h.mustClaim(t, dev, failed, "video-frame")
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+failed+"/fail", ""); code != http.StatusNoContent {
		t.Fatalf("fail code=%d want 204", code)
	}
	h.wantStatus(t, "ws-a", failed, "Failed", "DeviceFailed")
	h.wantNoFiles(t, failed)
}

func TestDeviceRegistryStoresOnlyHashesAndSurvivesRestart(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pair(t, aliceLogin, "render-box", "blender")
	data, err := os.ReadFile(filepath.Join(h.dataDir, devicesFile))
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(dev.token))
	if strings.Contains(string(data), dev.token) || !strings.Contains(string(data), hex.EncodeToString(hash[:])) {
		t.Fatal("the registry must hold the credential's SHA-256 and never the credential")
	}
	if info, err := os.Stat(filepath.Join(h.dataDir, devicesFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("registry mode=%v err=%v want 0600", info.Mode(), err)
	}

	h.start(t, "blender")
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("next after restart code=%d want 204", code)
	}
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("revoke code=%d want 204", code)
	}
	h.start(t, "blender")
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusForbidden {
		t.Fatalf("revoked device after restart code=%d want 403", code)
	}

	for _, invalid := range []string{"{", `{"dev-0123456789abcdef":{"name":"render-box"}}`} {
		if err := os.WriteFile(filepath.Join(h.dataDir, devicesFile), []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := newRunGateway(h.gw.kube, h.dataDir, nil); err == nil {
			t.Fatalf("accepted invalid registry %s", invalid)
		}
	}
}

func TestDeviceRegistryKeepsStateWhenStorageFails(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pair(t, aliceLogin, "render-box", "blender")
	registry := filepath.Join(h.dataDir, devicesFile)
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(registry, 0o700); err != nil {
		t.Fatal(err)
	}

	if code, _ := h.register(t, aliceLogin, "laptop", dev.token, "blender"); code != http.StatusInternalServerError {
		t.Fatalf("register without storage code=%d want 500", code)
	}
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusInternalServerError {
		t.Fatalf("revoke without storage code=%d want 500", code)
	}
	if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", aliceLogin, "", nil); strings.Contains(body, "laptop") || !strings.Contains(body, dev.id) {
		t.Fatalf("a failed write changed the registry: %s", body)
	}
	if err := os.Remove(registry); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("retried revoke code=%d want 204", code)
	}
}

func TestDeviceRegistrationLimits(t *testing.T) {
	h := newRunTestHarness(t)
	token := strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		owner, token, body string
		want               int
	}{
		"no identity":       {"", token, `{"name":"box","tools":["blender"]}`, 401},
		"no credential":     {aliceLogin, "", `{"name":"box","tools":["blender"]}`, 401},
		"short credential":  {aliceLogin, "abc", `{"name":"box","tools":["blender"]}`, 401},
		"upper case hex":    {aliceLogin, strings.Repeat("A", 64), `{"name":"box","tools":["blender"]}`, 401},
		"no tools":          {aliceLogin, token, `{"name":"box","tools":[]}`, 400},
		"repeated tool":     {aliceLogin, token, `{"name":"box","tools":["blender","blender"]}`, 400},
		"cluster-only tool": {aliceLogin, token, `{"name":"box","tools":["ardia"]}`, 400},
		"upper case name":   {aliceLogin, token, `{"name":"Box","tools":["blender"]}`, 400},
		"long name":         {aliceLogin, token, `{"name":"` + strings.Repeat("a", 33) + `","tools":["blender"]}`, 400},
		"no slots":          {aliceLogin, token, `{"name":"box","tools":["blender"],"slots":0}`, 400},
		"too many slots":    {aliceLogin, token, `{"name":"box","tools":["blender"],"slots":5}`, 400},
		"chosen id":         {aliceLogin, token, `{"id":"dev-aaaaaaaaaaaaaaaa","name":"box","tools":["blender"]}`, 400},
		"oversized body":    {aliceLogin, token, `{"name":"box","tools":["blender"]}` + strings.Repeat(" ", maxRegisterBytes), 400},
	} {
		if code, body := h.deviceReq(t, http.MethodPost, "/api/runner/register", tc.owner, tc.token, strings.NewReader(tc.body)); code != tc.want {
			t.Errorf("%s: code=%d want %d body=%s", name, code, tc.want, body)
		}
	}

	for i := range maxDevicesPerOwner {
		h.pair(t, aliceLogin, fmt.Sprintf("box-%d", i), "blender")
	}
	if code, _ := h.register(t, aliceLogin, "one-more", token, "blender"); code != http.StatusConflict {
		t.Fatalf("registration over the limit code=%d want 409", code)
	}
	h.pair(t, bobLogin, "box-0", "blender")
}

func TestDeviceCredentialsAreBoundToOwnerAndDevice(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	sibling := h.pairOnline(t, aliceLogin, "laptop", "blender")
	bob := h.pairOnline(t, bobLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, dev, run, "blender")

	runnerRoutes := [][2]string{
		{http.MethodPost, "/next"},
		{http.MethodPost, "/runs/" + run + "/heartbeat"},
		{http.MethodGet, "/runs/" + run + "/input"},
		{http.MethodPut, "/runs/" + run + "/output"},
		{http.MethodPost, "/runs/" + run + "/fail"},
	}
	for name, tc := range map[string]struct {
		caller testDevice
		want   int
	}{
		"other owner with the credential":    {testDevice{dev.id, bobLogin, dev.token}, 403},
		"owner with another device's secret": {testDevice{dev.id, aliceLogin, sibling.token}, 403},
		"other owner with their own secret":  {testDevice{dev.id, bobLogin, bob.token}, 403},
		"unknown device":                     {testDevice{"dev-aaaaaaaaaaaaaaaa", aliceLogin, dev.token}, 403},
		"no credential":                      {testDevice{dev.id, aliceLogin, ""}, 401},
		"no identity":                        {testDevice{dev.id, "", dev.token}, 401},
	} {
		for _, route := range runnerRoutes {
			if code, body := h.runnerReq(t, tc.caller, route[0], route[1], "x"); code != tc.want {
				t.Errorf("%s: %s %s code=%d want %d body=%s", name, route[0], route[1], code, tc.want, body)
			}
		}
	}
	for _, other := range []testDevice{sibling, bob} {
		for _, route := range runnerRoutes[1:] {
			if code, _ := h.runnerReq(t, other, route[0], route[1], "x"); code != http.StatusNotFound {
				t.Errorf("%s %s of another device's run code=%d want 404", route[0], route[1], code)
			}
		}
	}

	req, err := http.NewRequest(http.MethodGet, h.deviceSrv.URL+"/api/devices", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header[identityHeader] = []string{aliceLogin, bobLogin}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("two identities code=%d want 401", resp.StatusCode)
	}

	if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", "carol@example.com", "", nil); body != `{"devices":[]}` {
		t.Errorf("devices of an owner without any: %s", body)
	}
	if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", bobLogin, "", nil); !strings.Contains(body, bob.id) || strings.Contains(body, dev.id) {
		t.Errorf("devices of another owner leaked: %s", body)
	}
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, bobLogin, "", nil); code != http.StatusNotFound {
		t.Errorf("revoking another owner's device code=%d want 404", code)
	}

	h.addOwnedWorkspace("ws-b", bobLogin, "blender")
	for _, request := range [][2]string{{http.MethodGet, ""}, {http.MethodGet, "/output"}, {http.MethodDelete, ""}} {
		if code, _ := h.workspaceReq(t, "ws-b", request[0], "runs/"+run+request[1]); code != http.StatusForbidden {
			t.Errorf("%s %s of another workspace's device run code=%d want 403", request[0], request[1], code)
		}
	}
	for _, server := range []string{h.agentSrv.URL, h.workSrv.URL, h.workspaceSrv.URL} {
		if code, _ := doReq(t, http.MethodGet, server+"/api/devices", "", nil, map[string]string{identityHeader: aliceLogin}); code != http.StatusNotFound {
			t.Errorf("a sandbox-facing listener serves the device API: code=%d", code)
		}
	}
	h.wantStatus(t, "ws-a", run, "Running", "")
}

func TestInvalidDeviceAssignmentNeverFallsBack(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	noBlender := h.pairOnline(t, aliceLogin, "laptop", "video-frame")
	bob := h.pairOnline(t, bobLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "ardia,blender")

	for name, tc := range map[string]struct{ tool, routes string }{
		"unknown device":          {"blender", `{"blender":"dev-aaaaaaaaaaaaaaaa"}`},
		"another owner's device":  {"blender", `{"blender":"` + bob.id + `"}`},
		"device without the tool": {"blender", `{"blender":"` + noBlender.id + `"}`},
		"cluster-only tool":       {"ardia", `{"ardia":"` + dev.id + `"}`},
		"empty id":                {"blender", `{"blender":""}`},
		"null id":                 {"blender", `{"blender":null}`},
		"null mapping":            {"blender", `null`},
		"empty annotation":        {"blender", ``},
		"malformed mapping":       {"blender", `{"blender"`},
		"wrong type":              {"blender", `["` + dev.id + `"]`},
		"repeated tool":           {"blender", `{"blender":"` + dev.id + `","blender":"` + dev.id + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			h.annotate("ws-a", annotationDeviceByTool, tc.routes)
			if code, _ := h.submit(t, "ws-a", tc.tool, "x"); code != http.StatusForbidden {
				t.Errorf("submit code=%d want 403", code)
			}
			if _, body := h.workspaceReq(t, "ws-a", http.MethodGet, "tools"); strings.Contains(body, `"`+tc.tool+`"`) {
				t.Errorf("tools lists an unusable assignment: %s", body)
			}
			h.wantNoClaims(t)
		})
	}

	h.assign("ws-a", "blender", dev.id)
	h.age(func() { h.gw.devices[dev.id].seenAt = time.Now().Add(-deviceLease) })
	if code, _ := h.submit(t, "ws-a", "blender", "x"); code != http.StatusServiceUnavailable {
		t.Errorf("submit to an offline device code=%d want 503", code)
	}
	h.wantNoClaims(t)

	h.addOwnedWorkspace("ws-forged", bobLogin, "blender")
	h.assign("ws-forged", "blender", dev.id)
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("poll code=%d body=%s want 204", code, body)
	}
	if code, _ := h.submit(t, "ws-forged", "blender", "x"); code != http.StatusForbidden {
		t.Errorf("Bob's workspace submitting to Alice's online device code=%d want 403", code)
	}
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Errorf("Alice's device was offered Bob's forged run: code=%d body=%s", code, body)
	}
	h.wantNoClaims(t)

	h.annotate("ws-a", annotationDeviceByTool, `{}`)
	h.mustSubmit(t, "ws-a", "blender", "x")
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.created) != 1 {
		t.Fatalf("a cleared assignment created %d cluster runs, want 1", len(h.created))
	}
}

func TestDeviceGPUIsIndependentOfTheCluster(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender-gpu")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender,blender-gpu")
	if code, _ := h.submit(t, "ws-a", "blender-gpu", "x"); code != http.StatusNotFound {
		t.Fatalf("unassigned GPU run code=%d want 404", code)
	}
	h.assign("ws-a", "blender-gpu", dev.id)
	if _, body := h.workspaceReq(t, "ws-a", http.MethodGet, "tools"); body != `{"tools":["blender","blender-gpu"]}` {
		t.Fatalf("tools=%s", body)
	}
	h.mustClaim(t, dev, h.mustSubmit(t, "ws-a", "blender-gpu", "x"), "blender-gpu")
	h.wantNoClaims(t)

	h.setTools("ws-a", "blender")
	if code, _ := h.submit(t, "ws-a", "blender-gpu", "x"); code != http.StatusForbidden {
		t.Fatalf("assigned but ungranted GPU run code=%d want 403", code)
	}
}

func TestRepairedDeviceNeverInheritsAssignments(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	old := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", old.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, old, run, "blender")

	// A runner that never received its id retries with the same name and secret.
	if code, _ := h.register(t, aliceLogin, "render-box", old.token, "blender"); code != http.StatusConflict {
		t.Fatalf("repeated registration code=%d want 409", code)
	}
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+old.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("revoke code=%d want 204", code)
	}
	h.wantNoFiles(t, run)
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+old.id, aliceLogin, "", nil); code != http.StatusNotFound {
		t.Fatalf("second revoke code=%d want 404", code)
	}

	repaired := h.pairOnline(t, aliceLogin, "render-box", "blender")
	if repaired.id == old.id || repaired.token != old.token {
		t.Fatalf("re-pairing with the same secret must issue a new id: old=%s new=%s", old.id, repaired.id)
	}
	for _, route := range [][2]string{{http.MethodPost, "/next"}, {http.MethodPut, "/runs/" + run + "/output"}} {
		if code, _ := h.runnerReq(t, old, route[0], route[1], "x"); code != http.StatusForbidden {
			t.Errorf("%s with the revoked id code=%d want 403", route[1], code)
		}
	}
	if code, _ := h.runnerReq(t, repaired, http.MethodPut, "/runs/"+run+"/output", "x"); code != http.StatusNotFound {
		t.Errorf("re-paired device finishing the old run code=%d want 404", code)
	}
	if code, _ := h.submit(t, "ws-a", "blender", "x"); code != http.StatusForbidden {
		t.Errorf("submit through the revoked assignment code=%d want 403", code)
	}
	h.wantNoClaims(t)

	h.assign("ws-a", "blender", repaired.id)
	h.mustClaim(t, repaired, h.mustSubmit(t, "ws-a", "blender", "x"), "blender")
}

func TestLostAuthorizationCancelsDeviceRuns(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	other := h.pairOnline(t, aliceLogin, "laptop", "blender")

	revocations := map[string]func(){
		"grant revoked":      func() { h.setTools("ws-a", "") },
		"assigned elsewhere": func() { h.assign("ws-a", "blender", other.id) },
		"assignment cleared": func() { h.annotate("ws-a", annotationDeviceByTool, "{}") },
		"assignment broken":  func() { h.annotate("ws-a", annotationDeviceByTool, "{") },
		"owner changed":      func() { h.annotate("ws-a", annotationWorkspaceOwner, bobLogin) },
		"suspended":          func() { h.editWorkspace("ws-a", func(ws *workspaceSandbox) { ws.Spec.OperatingMode = "Suspended" }) },
		"workspace deleted":  func() { h.deleteWorkspace("ws-a") },
	}
	setup := func(t *testing.T) string {
		h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
		h.assign("ws-a", "blender", dev.id)
		return h.mustSubmit(t, "ws-a", "blender", "scene")
	}
	wantCanceled := func(t *testing.T, revoke func(), method, route string) {
		run := setup(t)
		h.mustClaim(t, dev, run, "blender")
		revoke()
		if code, _ := h.runnerReq(t, dev, method, "/runs/"+run+route, "x"); code != http.StatusForbidden {
			t.Errorf("%s code=%d want 403", route, code)
		}
		h.wantNoFiles(t, run)
	}
	for _, route := range [][2]string{{http.MethodGet, "/input"}, {http.MethodPut, "/output"}, {http.MethodPost, "/fail"}} {
		wantCanceled(t, revocations["grant revoked"], route[0], route[1])
	}
	for name, revoke := range revocations {
		t.Run(name+" while running", func(t *testing.T) { wantCanceled(t, revoke, http.MethodPost, "/heartbeat") })
		t.Run(name+" while pending", func(t *testing.T) {
			run := setup(t)
			revoke()
			if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
				t.Errorf("next code=%d body=%s want 204", code, body)
			}
			h.wantNoFiles(t, run)
		})
		t.Run(name+" noticed by gc", func(t *testing.T) {
			run := setup(t)
			h.mu.Lock()
			h.failPath = sandboxesPath
			h.mu.Unlock()
			revoke()
			h.gw.gcOnce(context.Background())
			if _, err := os.Stat(filepath.Join(h.dataDir, run)); err != nil {
				t.Errorf("gc canceled a run it could not check: %v", err)
			}
			h.mu.Lock()
			h.failPath = ""
			h.mu.Unlock()
			h.gw.gcOnce(context.Background())
			h.wantNoFiles(t, run)
		})
	}
}

func TestAPIOutageKeepsClaimedWorkButAllowsNoNewAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		report string
		during func(*runTestHarness)
	}{
		"output":                    {"/output", func(*runTestHarness) {}},
		"output of a lost grant":    {"/output", func(h *runTestHarness) { h.setTools("ws-a", "") }},
		"failure":                   {"/fail", func(*runTestHarness) {}},
		"heartbeat of a lost grant": {"/heartbeat", func(h *runTestHarness) { h.setTools("ws-a", "") }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
			other := h.pairOnline(t, aliceLogin, "laptop", "blender")
			for _, workspace := range []string{"ws-a", "ws-b"} {
				h.addOwnedWorkspace(workspace, aliceLogin, "blender")
				h.assign(workspace, "blender", dev.id)
			}
			run := h.mustSubmit(t, "ws-a", "blender", "scene")
			h.mustClaim(t, dev, run, "blender")
			queued := h.mustSubmit(t, "ws-b", "blender", "next")
			setAPI := func(failPath string) {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.failPath = failPath
			}
			request := func(dev testDevice, method, route string, want int) {
				t.Helper()
				if code, body := h.runnerReq(t, dev, method, "/runs/"+run+route, "png"); code != want {
					t.Errorf("%s %s code=%d body=%s want %d", method, route, code, body, want)
				}
			}

			setAPI(sandboxesPath)
			tc.during(h)
			h.age(func() { h.gw.deviceRuns[run].leaseUntil = time.Now().Add(deviceLease / 2) })
			request(dev, http.MethodPost, "/heartbeat", http.StatusNoContent)
			h.age(func() {
				if left := time.Until(h.gw.deviceRuns[run].leaseUntil); left <= deviceLease/2 {
					t.Errorf("a heartbeat during the outage left a lease of %s", left)
				}
			})
			request(dev, http.MethodGet, "/input", http.StatusBadGateway)
			request(dev, http.MethodHead, "/input", http.StatusBadGateway)
			for _, route := range [][2]string{{http.MethodPost, "/heartbeat"}, {http.MethodPut, "/output"}, {http.MethodPost, "/fail"}} {
				request(other, route[0], route[1], http.StatusNotFound)
				request(testDevice{dev.id, bobLogin, dev.token}, route[0], route[1], http.StatusForbidden)
				request(testDevice{dev.id, dev.owner, other.token}, route[0], route[1], http.StatusForbidden)
			}

			method := http.MethodPost
			if tc.report == "/output" {
				method = http.MethodPut
			}
			request(dev, method, tc.report, http.StatusNoContent)
			if tc.report != "/heartbeat" {
				if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusBadGateway {
					t.Errorf("claim during the outage code=%d body=%s want 502", code, body)
				}
			}
			setAPI("")

			switch name {
			case "output":
				h.wantStatus(t, "ws-a", run, "Running", "VerifyingOutput")
				if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+"/output"); code != http.StatusConflict {
					t.Errorf("unverified output code=%d want 409", code)
				}
				h.gw.gcOnce(context.Background())
				h.wantOutput(t, "ws-a", run, "png")
				setAPI(sandboxesPath)
				request(dev, http.MethodPut, "/output", http.StatusNoContent)
				setAPI("")
				h.wantOutput(t, "ws-a", run, "png")
			case "output of a lost grant":
				h.gw.gcOnce(context.Background())
				h.wantNoFiles(t, run)
			case "failure":
				h.wantStatus(t, "ws-a", run, "Failed", "DeviceFailed")
				h.wantNoFiles(t, run)
			case "heartbeat of a lost grant":
				request(dev, http.MethodPost, "/heartbeat", http.StatusForbidden)
				h.wantNoFiles(t, run)
			}
			h.mustClaim(t, dev, queued, "blender")
		})
	}
}

func TestAPIOutageNeverRevivesAnEndedRun(t *testing.T) {
	for _, route := range [][2]string{{http.MethodPost, "/heartbeat"}, {http.MethodPut, "/output"}, {http.MethodPost, "/fail"}} {
		t.Run(route[1], func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			h.assign("ws-a", "blender", dev.id)
			lost := h.mustSubmit(t, "ws-a", "blender", "scene")
			h.mustClaim(t, dev, lost, "blender")
			setAPI := func(failPath string) {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.failPath = failPath
			}

			setAPI(sandboxesPath)
			h.age(func() { h.gw.deviceRuns[lost].leaseUntil = time.Now() })
			if code, _ := h.runnerReq(t, dev, route[0], "/runs/"+lost+route[1], "png"); code != http.StatusConflict {
				t.Errorf("report after the lease code=%d want 409", code)
			}
			setAPI("")
			h.wantStatus(t, "ws-a", lost, "Failed", "DeviceLost")

			h.addOwnedWorkspace("ws-b", aliceLogin, "blender")
			h.assign("ws-b", "blender", dev.id)
			revoked := h.mustSubmit(t, "ws-b", "blender", "scene")
			h.mustClaim(t, dev, revoked, "blender")
			setAPI(sandboxesPath)
			if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
				t.Fatalf("revoke code=%d want 204", code)
			}
			if code, _ := h.runnerReq(t, dev, route[0], "/runs/"+revoked+route[1], "png"); code != http.StatusForbidden {
				t.Errorf("report of a revoked device code=%d want 403", code)
			}
			h.wantNoFiles(t, revoked)
		})
	}
}

func TestHangingAPIAnswersReportsBeforeTheRunnerGivesUp(t *testing.T) {
	const runnerCallTimeout = 15 * time.Second
	for _, route := range []string{"/heartbeat", "/fail"} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			h := newRunTestHarness(t, "blender")
			holdNextLookup := h.interceptLookups(t)
			dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			h.assign("ws-a", "blender", dev.id)
			run := h.mustSubmit(t, "ws-a", "blender", "scene")
			h.mustClaim(t, dev, run, "blender")

			holdNextLookup()
			sentAt := time.Now()
			code, body := h.runnerReq(t, dev, http.MethodPost, "/runs/"+run+route, "")
			if took := time.Since(sentAt); code != http.StatusNoContent || took >= runnerCallTimeout {
				t.Errorf("code=%d body=%s after %s, want 204 within %s", code, body, took, runnerCallTimeout)
			}
		})
	}
}

func TestLostAuthorizationHidesFinishedDeviceOutput(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, dev, run, "blender")
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+run+"/output", "png"); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	h.annotate("ws-a", annotationDeviceByTool, "{}")
	for _, path := range []string{"", "/output"} {
		if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+path); code != http.StatusForbidden {
			t.Errorf("GET %s after reassignment code=%d want 403", path, code)
		}
	}
	if _, body := h.workspaceReq(t, "ws-a", http.MethodGet, "runs"); body != `{"runs":[]}` {
		t.Errorf("runs after reassignment: %s", body)
	}
	clusterRun := h.mustSubmit(t, "ws-a", "blender", "x")
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
		t.Errorf("delete after reassignment code=%d want 204", code)
	}

	h.assign("ws-a", "blender", dev.id)
	if code, _ := h.submit(t, "ws-a", "blender", "x"); code != http.StatusConflict {
		t.Errorf("device submit beside a retained cluster run code=%d want 409", code)
	}
	if code, _ := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+clusterRun, nil, nil); code != http.StatusForbidden {
		t.Errorf("cluster worker of a tool moved to a device code=%d want 403", code)
	}
	h.gw.gcOnce(context.Background())
	if h.hasClaim(clusterRun) {
		t.Error("gc kept the cluster run of a tool moved to a device")
	}
}

func TestStalledTransfersEndWithTheRun(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *runTestHarness, testDevice, string){
		"lease during a stuck gc": func(t *testing.T, h *runTestHarness, _ testDevice, run string) {
			h.mu.Lock()
			t.Cleanup(h.mu.Unlock)
			h.age(func() { h.gw.deviceRuns[run].leaseUntil = time.Now().Add(time.Second) })
			go h.gw.startGC(t.Context())
		},
		"revoked": func(t *testing.T, h *runTestHarness, dev testDevice, _ string) {
			if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
				t.Fatalf("revoke code=%d want 204", code)
			}
		},
	} {
		for _, direction := range []string{"output", "input"} {
			t.Run(name+" "+direction, func(t *testing.T) {
				t.Parallel()
				h := newRunTestHarness(t, "blender")
				go h.gw.startDeviceRunExpiry(t.Context())
				dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
				h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
				h.assign("ws-a", "blender", dev.id)
				code, run := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", &zeroReader{remaining: 32 << 20})
				if code != http.StatusAccepted {
					t.Fatalf("submit code=%d want 202", code)
				}
				h.mustClaim(t, dev, run, "blender")

				conn, err := net.Dial("tcp", h.deviceSrv.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(4 * deviceRunExpiryInterval))
				method, body := http.MethodGet, ""
				if direction == "output" {
					method, body = http.MethodPut, "Content-Length: 1000\r\n"
				}
				_, _ = fmt.Fprintf(conn, "%s /api/runner/%s/runs/%s/%s HTTP/1.1\r\nHost: x\r\n%s: %s\r\nAuthorization: Bearer %s\r\n%s\r\n",
					method, dev.id, run, direction, identityHeader, aliceLogin, dev.token, body)
				if direction == "output" {
					_, _ = io.WriteString(conn, "part")
				}
				h.waitTransfers(t, 1)
				end(t, h, dev, run)
				h.waitTransfers(t, 0)
				h.wantNoFiles(t, run)

				raw, err := io.ReadAll(conn)
				if direction == "output" && !strings.HasPrefix(string(raw), "HTTP/1.1 409 ") {
					t.Errorf("canceled upload answered %q want 409", raw)
				}
				if direction == "input" && len(raw) >= 32<<20 {
					t.Errorf("canceled download still delivered %d bytes, err=%v", len(raw), err)
				}
			})
		}
	}
}

func TestRunEndingDuringPublicationLeavesTheSharedConnectionUsable(t *testing.T) {
	for name, tc := range map[string]struct {
		end      func(*testing.T, *runTestHarness, testDevice, string)
		wantCode int
	}{
		"lease expired": {func(_ *testing.T, h *runTestHarness, _ testDevice, run string) {
			h.age(func() {
				h.gw.deviceRuns[run].leaseUntil = time.Now()
				h.gw.expireDeviceRuns()
			})
		}, http.StatusConflict},
		"revoked": {func(t *testing.T, h *runTestHarness, dev testDevice, _ string) {
			if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
				t.Fatalf("revoke code=%d want 204", code)
			}
		}, http.StatusForbidden},
	} {
		for _, output := range []string{"png", ""} {
			t.Run(fmt.Sprintf("%s with %d bytes", name, len(output)), func(t *testing.T) {
				h := newRunTestHarness(t, "blender")
				holdNextLookup := h.interceptLookups(t)
				claim := func(workspace, owner string) (testDevice, string) {
					dev := h.pairOnline(t, owner, "render-box", "blender")
					h.addOwnedWorkspace(workspace, owner, "blender")
					h.assign(workspace, "blender", dev.id)
					run := h.mustSubmit(t, workspace, "blender", "scene")
					h.mustClaim(t, dev, run, "blender")
					return dev, run
				}
				alice, aliceRun := claim("ws-a", aliceLogin)
				bob, bobRun := claim("ws-b", bobLogin)

				authenticating, authenticate := holdNextLookup()
				uploaded := make(chan int, 1)
				go func() {
					code, _ := h.runnerReq(t, alice, http.MethodPut, "/runs/"+aliceRun+"/output", output)
					uploaded <- code
				}()
				waitFor(t, authenticating)
				publishing, publish := holdNextLookup()
				authenticate()
				waitFor(t, publishing)
				tc.end(t, h, alice, aliceRun)
				h.wantNoFiles(t, aliceRun)
				publish()
				if code := <-uploaded; code != tc.wantCode {
					t.Errorf("output of an ended run code=%d want %d", code, tc.wantCode)
				}
				h.wantNoFiles(t, aliceRun)

				for range 2 {
					if code, body := h.runnerReq(t, bob, http.MethodPost, "/runs/"+bobRun+"/heartbeat", ""); code != http.StatusNoContent {
						t.Errorf("another user's heartbeat on the shared connection code=%d body=%s want 204", code, body)
					}
				}
			})
		}
	}
}

func TestRejectedDuplicateNeverReplacesAnUnverifiedOutput(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	holdNextLookup := h.interceptLookups(t)
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, dev, run, "blender")
	setAPI := func(failPath string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.failPath = failPath
	}
	upload := func(body io.Reader) <-chan int {
		uploaded := make(chan int, 1)
		go func() {
			code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+run+"/output", dev.owner, dev.token, body)
			uploaded <- code
		}()
		return uploaded
	}

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	first := upload(reader)
	_, _ = writer.Write([]byte("first"))
	h.waitTransfers(t, 1)
	authenticating, authenticate := holdNextLookup()
	duplicate := upload(strings.NewReader("duplicate"))
	waitFor(t, authenticating)
	setAPI(sandboxesPath)
	_ = writer.Close()
	if code := <-first; code != http.StatusNoContent {
		t.Fatalf("output during an API outage code=%d want 204", code)
	}
	setAPI("")
	authenticate()
	if code := <-duplicate; code != http.StatusConflict {
		t.Errorf("duplicate output code=%d want 409", code)
	}

	h.start(t, "blender")
	h.wantStatus(t, "ws-a", run, "Running", "VerifyingOutput")
	h.gw.gcOnce(context.Background())
	h.wantOutput(t, "ws-a", run, "first")
	h.start(t, "blender")
	h.wantOutput(t, "ws-a", run, "first")
}

func TestCheckFromBeforeSuccessKeepsAResultDownload(t *testing.T) {
	const size = 32 << 20
	h := newRunTestHarness(t, "blender")
	holdNextLookup := h.interceptLookups(t)
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, dev, run, "blender")

	checking, check := holdNextLookup()
	heartbeat := make(chan int, 1)
	go func() {
		code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+run+"/heartbeat", "")
		heartbeat <- code
	}()
	waitFor(t, checking)
	if code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+run+"/output", dev.owner, dev.token, &zeroReader{remaining: size}); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	h.annotate("ws-a", annotationSuspensionID, "after-success")

	req, err := http.NewRequest(http.MethodGet, h.workspaceSrv.URL+"/v1/runs/"+run+"/output", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer runs-ws-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	h.waitTransfers(t, 1)
	check()
	if code := <-heartbeat; code != http.StatusConflict {
		t.Errorf("heartbeat of a finished run code=%d want 409", code)
	}
	if read, err := io.Copy(io.Discard, resp.Body); err != nil || read != size {
		t.Errorf("download got %d of %d bytes, err=%v", read, size, err)
	}
}

func TestRevokedDeviceStopsAResultDownload(t *testing.T) {
	const size = 32 << 20
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, dev, run, "blender")
	if code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+run+"/output", dev.owner, dev.token, &zeroReader{remaining: size}); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	// Restored results must stay just as revocable.
	h.start(t, "blender")

	req, err := http.NewRequest(http.MethodGet, h.workspaceSrv.URL+"/v1/runs/"+run+"/output", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer runs-ws-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	h.waitTransfers(t, 1)
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("revoke code=%d want 204", code)
	}
	h.waitTransfers(t, 0)
	if read, err := io.Copy(io.Discard, resp.Body); err == nil || read >= size {
		t.Errorf("a revoked device's result was delivered in full: %d bytes", read)
	}
	h.wantNoFiles(t, run)
}

func TestRevokedDeviceStopsAnUploadingSubmission(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	done := make(chan int, 1)
	go func() {
		code, _ := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", reader)
		done <- code
	}()
	_, _ = writer.Write([]byte("scene"))
	h.waitTransfers(t, 1)
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("next offered an unfinished upload: code=%d", code)
	}
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("revoke code=%d want 204", code)
	}
	select {
	case code := <-done:
		if code != http.StatusForbidden {
			t.Fatalf("submit code=%d want 403", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled submission outlived its device")
	}
	h.wantNoClaims(t)
	if matches, _ := filepath.Glob(filepath.Join(h.dataDir, "run-*")); len(matches) != 0 {
		t.Fatalf("the stopped submission left %v", matches)
	}
}

func TestDeviceLeasesAndDeadlinesFreeBusySlots(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	for _, name := range []string{"ws-a", "ws-b", "ws-c"} {
		h.addOwnedWorkspace(name, aliceLogin, "blender")
		h.assign(name, "blender", dev.id)
	}
	lost, late, waiting := h.mustSubmit(t, "ws-a", "blender", "a"), h.mustSubmit(t, "ws-b", "blender", "b"), h.mustSubmit(t, "ws-c", "blender", "c")

	h.mustClaim(t, dev, lost, "blender")
	h.age(func() { h.gw.deviceRuns[lost].leaseUntil = time.Now().Add(time.Second) })
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+lost+"/heartbeat", ""); code != http.StatusNoContent {
		t.Fatalf("heartbeat code=%d want 204", code)
	}
	h.age(func() {
		if left := time.Until(h.gw.deviceRuns[lost].leaseUntil); left < deviceLease-5*time.Second {
			t.Errorf("heartbeat left %v of the lease", left)
		}
		h.gw.deviceRuns[lost].leaseUntil = time.Now()
	})
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+lost+"/heartbeat", ""); code != http.StatusConflict {
		t.Fatalf("heartbeat after the lease code=%d want 409", code)
	}
	h.wantStatus(t, "ws-a", lost, "Failed", "DeviceLost")

	var queuedUntil time.Time
	h.age(func() {
		deadline := h.gw.deviceRuns[late].expiresAt
		if left := time.Until(deadline); left <= 44*time.Minute || left > 45*time.Minute {
			t.Errorf("a newly queued run has %v left, want 45m", left)
		}
		queuedUntil = deadline.Add(-40 * time.Minute)
		h.gw.deviceRuns[late].expiresAt = queuedUntil
	})
	h.mustClaim(t, dev, late, "blender")
	h.age(func() {
		if got := h.gw.deviceRuns[late].expiresAt; !got.Equal(queuedUntil) {
			t.Errorf("claiming moved the deadline from %v to %v", queuedUntil, got)
		}
		h.gw.deviceRuns[late].expiresAt = time.Now()
	})
	h.wantBusy(t, dev, 1)
	h.wantStatus(t, "ws-b", late, "Failed", "DeadlineExceeded")
	h.age(func() { h.gw.devices[dev.id].seenAt = time.Now().Add(-deviceLease) })
	h.wantStatus(t, "ws-c", waiting, "Failed", "DeviceOffline")

	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("a failed run was offered again: code=%d", code)
	}
	if code, _ := h.submit(t, "ws-a", "blender", "x"); code != http.StatusConflict {
		t.Fatalf("submit beside a retained failure code=%d want 409", code)
	}
	h.age(func() { h.gw.deviceRuns[lost].expiresAt = time.Now() })
	h.mustClaim(t, dev, h.mustSubmit(t, "ws-a", "blender", "again"), "blender")
}

func TestRunExpiringDuringASlowClaimIsNotHandedOut(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")

	h.mu.Lock()
	h.age(func() { h.gw.deviceRuns[run].expiresAt = time.Now().Add(300 * time.Millisecond) })
	time.AfterFunc(600*time.Millisecond, h.mu.Unlock)
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("next code=%d body=%s want 204", code, body)
	}
	h.wantStatus(t, "ws-a", run, "Failed", "DeadlineExceeded")
}

func TestRunExpiringDuringASlowInputLookupIsNotServed(t *testing.T) {
	for reason, expire := range map[string]func(*deviceRun, time.Time){
		"DeviceLost":       func(run *deviceRun, at time.Time) { run.leaseUntil = at },
		"DeadlineExceeded": func(run *deviceRun, at time.Time) { run.expiresAt = at },
	} {
		t.Run(reason, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			h.assign("ws-a", "blender", dev.id)
			run := h.mustSubmit(t, "ws-a", "blender", "scene")
			h.mustClaim(t, dev, run, "blender")

			h.mu.Lock()
			h.age(func() { expire(h.gw.deviceRuns[run], time.Now().Add(300*time.Millisecond)) })
			time.AfterFunc(600*time.Millisecond, h.mu.Unlock)
			if code, body := h.runnerReq(t, dev, http.MethodGet, "/runs/"+run+"/input", ""); code != http.StatusConflict {
				t.Fatalf("input code=%d body=%s want 409", code, body)
			}
			h.wantStatus(t, "ws-a", run, "Failed", reason)
		})
	}
}

func TestDeviceRunsAreBoundedAndClaimedOnce(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	other := h.pairOnline(t, aliceLogin, "laptop", "blender")
	for i := range maxRunsPerOwner + 1 {
		name := fmt.Sprintf("ws%d", i)
		h.addOwnedWorkspace(name, aliceLogin, "blender")
		target, want := dev.id, http.StatusAccepted
		if i == maxRunsPerOwner {
			target, want = other.id, http.StatusTooManyRequests
		}
		h.assign(name, "blender", target)
		if code, _ := h.submit(t, name, "blender", "x"); code != want {
			t.Fatalf("submission %d code=%d want %d", i, code, want)
		}
	}

	bob := h.pairOnline(t, bobLogin, "bob-box", "blender")
	h.addOwnedWorkspace("ws-bob", bobLogin, "blender")
	h.assign("ws-bob", "blender", bob.id)
	h.mustSubmit(t, "ws-bob", "blender", "x")

	codes := make(chan int, 8)
	for range cap(codes) {
		go func() {
			code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", "")
			codes <- code
		}()
	}
	claimed := 0
	for range cap(codes) {
		if code := <-codes; code == http.StatusOK {
			claimed++
		} else if code != http.StatusNoContent {
			t.Errorf("concurrent next code=%d", code)
		}
	}
	if claimed != 1 {
		t.Fatalf("concurrent polls claimed %d runs, want 1", claimed)
	}
}

func TestRestartResumesAcceptedDeviceRunsWithoutReplay(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	names := []string{"ws-a", "ws-b", "ws-c", "ws-d"}
	for _, name := range names {
		h.addOwnedWorkspace(name, aliceLogin, "blender")
		h.assign(name, "blender", dev.id)
	}
	claimed, pending, expired := h.mustSubmit(t, "ws-a", "blender", "a"), h.mustSubmit(t, "ws-b", "blender", "b"), h.mustSubmit(t, "ws-c", "blender", "c")
	// The device never hears of this claim, just as when the reply is lost.
	h.mustClaim(t, dev, claimed, "blender")
	var deadline time.Time
	h.age(func() {
		deadline = h.gw.deviceRuns[claimed].expiresAt
		h.gw.deviceRuns[expired].expiresAt = time.Now()
	})
	h.wantStatus(t, "ws-c", expired, "Failed", "DeadlineExceeded")

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	unfinished := make(chan int, 1)
	go func() {
		code, _ := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-d", reader)
		unfinished <- code
	}()
	_, _ = writer.Write([]byte("d"))
	h.waitTransfers(t, 1)
	uploading := ""
	h.age(func() {
		for name, run := range h.gw.deviceRuns {
			if run.status.Phase == phaseUploading {
				uploading = name
			}
		}
	})
	record, err := os.ReadFile(filepath.Join(h.dataDir, uploading, recordFile))
	if err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	if code := <-unfinished; code != http.StatusAccepted {
		t.Fatalf("submit code=%d want 202", code)
	}
	// A crash before the submission was accepted leaves the record without a phase.
	if err := os.WriteFile(filepath.Join(h.dataDir, uploading, recordFile), record, 0o600); err != nil {
		t.Fatal(err)
	}

	h.start(t, "blender")
	for workspace, run := range map[string]string{"ws-c": expired, "ws-d": uploading} {
		if code, _ := h.workspaceReq(t, workspace, http.MethodGet, "runs/"+run); code != http.StatusNotFound {
			t.Errorf("run of %s came back after a restart: code=%d want 404", workspace, code)
		}
	}
	h.wantStatus(t, "ws-a", claimed, "Running", "")
	h.wantStatus(t, "ws-b", pending, "Pending", "")
	h.age(func() {
		if got := h.gw.deviceRuns[claimed].expiresAt; !got.Equal(deadline) {
			t.Errorf("a restart moved the deadline from %v to %v", deadline, got)
		}
	})
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("next beside a resumed run code=%d body=%s want 204", code, body)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+claimed+"/heartbeat", ""); code != http.StatusNoContent {
		t.Fatalf("heartbeat after a restart code=%d want 204", code)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+claimed+"/output", "png"); code != http.StatusNoContent {
		t.Fatalf("output after a restart code=%d want 204", code)
	}
	h.wantOutput(t, "ws-a", claimed, "png")
	h.mustClaim(t, dev, pending, "blender")

	h.start(t, "blender")
	h.age(func() { h.gw.deviceRuns[pending].leaseUntil = time.Now() })
	h.wantStatus(t, "ws-b", pending, "Failed", "DeviceLost")
	h.start(t, "blender")
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("a lost run was offered again: code=%d body=%s", code, body)
	}
	h.gw.gcOnce(context.Background())
	h.wantNoFiles(t, pending)
	h.wantNoFiles(t, uploading)
	h.wantNoClaims(t)
}

func TestRestartNeverRenewsAClaimedLease(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", dev.id)
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.mustClaim(t, dev, run, "blender")
	path := filepath.Join(h.dataDir, run, recordFile)
	expireSavedLease := func() {
		t.Helper()
		var record map[string]any
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &record)
		}
		if err != nil {
			t.Fatal(err)
		}
		record["leaseUntil"] = time.Now().Add(-time.Second)
		if data, err = json.Marshal(record); err == nil {
			err = os.WriteFile(path, data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	expireSavedLease()
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+run+"/heartbeat", ""); code != http.StatusNoContent {
		t.Fatalf("heartbeat code=%d want 204", code)
	}
	h.start(t, "blender")
	h.wantStatus(t, "ws-a", run, "Running", "")

	expireSavedLease()
	h.start(t, "blender")
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+run+"/output", "png"); code != http.StatusConflict {
		t.Errorf("output after the lease and a restart code=%d want 409", code)
	}
	h.wantStatus(t, "ws-a", run, "Failed", "DeviceLost")
	h.wantNoFiles(t, run)
}
