package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

const blendInput = "BLENDER-v300"

func (h *runTestHarness) putDevice(t *testing.T, owner, id, contentType, body string) int {
	t.Helper()
	code, _ := doReq(t, http.MethodPut, h.deviceSrv.URL+"/api/devices/"+id, "", strings.NewReader(body),
		map[string]string{identityHeader: owner, "Content-Type": contentType})
	return code
}

func (h *runTestHarness) setPool(t *testing.T, dev testDevice, pooled bool, cost int) {
	t.Helper()
	if code := h.putDevice(t, dev.owner, dev.id, "application/json", fmt.Sprintf(`{"pooled":%t,"costPerHour":%d}`, pooled, cost)); code != http.StatusNoContent {
		t.Fatalf("device update code=%d want 204", code)
	}
}

func (h *runTestHarness) pairPooled(t *testing.T, owner, name string, cost, slots int, tools ...string) testDevice {
	t.Helper()
	sum := sha256.Sum256([]byte(t.Name() + owner + name))
	dev := testDevice{owner: owner, token: hex.EncodeToString(sum[:])}
	request, err := json.Marshal(map[string]any{"name": name, "tools": tools, "slots": slots})
	if err != nil {
		t.Fatal(err)
	}
	code, body := h.deviceReq(t, http.MethodPost, "/api/runner/register", owner, dev.token, strings.NewReader(string(request)))
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); code != http.StatusCreated || err != nil {
		t.Fatalf("register code=%d body=%s", code, body)
	}
	dev.id = created.ID
	if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("idle next code=%d body=%s", code, body)
	}
	h.setPool(t, dev, true, cost)
	return dev
}

func (h *runTestHarness) wantTarget(t *testing.T, workspace, run, target string) {
	t.Helper()
	field := fmt.Sprintf(`"target":%q}`, target)
	for _, path := range []string{"runs", "runs/" + run} {
		if code, body := h.workspaceReq(t, workspace, http.MethodGet, path); code != http.StatusOK || !strings.Contains(body, field) {
			t.Fatalf("GET %s code=%d body=%s want %s", path, code, body, field)
		}
	}
}

func (h *runTestHarness) wantBusy(t *testing.T, dev testDevice, busy int) {
	t.Helper()
	_, body := h.deviceReq(t, http.MethodGet, "/api/devices", dev.owner, "", nil)
	var list struct {
		Devices []deviceView `json:"devices"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(list.Devices, func(view deviceView) bool { return view.ID == dev.id })
	if index < 0 || list.Devices[index].Busy != busy {
		t.Fatalf("devices=%s want %s with busy=%d", body, dev.id, busy)
	}
}

func TestPoolPicksTheCheapestFreeEligibleDevice(t *testing.T) {
	h := newRunTestHarness(t, "video-frame")
	h.pairPooled(t, bobLogin, "bob-box", 0, 1, "video-frame")
	h.pairPooled(t, aliceLogin, "no-tool", 0, 1, "blender")
	h.setPool(t, h.pairPooled(t, aliceLogin, "opted-out", 0, 1, "video-frame"), false, 0)
	offline := h.pairPooled(t, aliceLogin, "offline", 0, 1, "video-frame")
	h.age(func() { h.gw.devices[offline.id].seenAt = time.Now().Add(-deviceLease) })
	cheap := h.pairPooled(t, aliceLogin, "cheap", 1, 1, "video-frame")
	equals := []testDevice{h.pairPooled(t, aliceLogin, "equal-a", 2, 2, "video-frame"), h.pairPooled(t, aliceLogin, "equal-b", 2, 2, "video-frame")}
	slices.SortFunc(equals, func(a, b testDevice) int { return strings.Compare(a.id, b.id) })

	for i, want := range []testDevice{cheap, equals[0], equals[1], equals[0]} {
		workspace := fmt.Sprintf("ws%d", i)
		h.addOwnedWorkspace(workspace, aliceLogin, "video-frame")
		h.assign(workspace, "video-frame", poolDevices)
		run := h.mustSubmit(t, workspace, "video-frame", "clip")
		h.wantTarget(t, workspace, run, want.id)
	}
	h.wantBusy(t, cheap, 1)
	h.wantBusy(t, equals[0], 2)
	h.wantNoClaims(t)
}

func TestConcurrentPoolSubmissionsNeverOverfillADevice(t *testing.T) {
	h := newRunTestHarness(t, "video-frame")
	devices := []testDevice{h.pairPooled(t, aliceLogin, "one", 0, 1, "video-frame"), h.pairPooled(t, aliceLogin, "two", 0, 1, "video-frame")}
	codes := make(chan int, 8)
	for i := range cap(codes) {
		workspace := fmt.Sprintf("ws%d", i)
		h.addOwnedWorkspace(workspace, aliceLogin, "video-frame")
		h.assign(workspace, "video-frame", poolDevices)
	}
	for i := range cap(codes) {
		go func() {
			code, _ := h.submit(t, fmt.Sprintf("ws%d", i), "video-frame", "clip")
			codes <- code
		}()
	}
	accepted := 0
	for range cap(codes) {
		if code := <-codes; code == http.StatusAccepted {
			accepted++
		} else if code != http.StatusServiceUnavailable {
			t.Errorf("submit to a full pool code=%d want 503", code)
		}
	}
	if accepted != len(devices) {
		t.Errorf("two single slots accepted %d runs", accepted)
	}
	for _, dev := range devices {
		h.wantBusy(t, dev, 1)
	}
	h.wantNoClaims(t)
}

func TestPoolReachesTheClusterOnlyWhenAllowed(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "ardia,blender,js-check")
	submit := func(tool, route, input string, want int) string {
		t.Helper()
		h.assign("ws-a", tool, route)
		code, run := h.submit(t, "ws-a", tool, input)
		if code != want {
			t.Errorf("submit %s to %s code=%d want %d", tool, route, code, want)
		}
		return run
	}
	remove := func(run string) {
		t.Helper()
		if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
			t.Fatalf("delete code=%d want 204", code)
		}
	}

	h.pairPooled(t, bobLogin, "bob-box", 0, 1, "blender")
	submit("blender", poolDevices, blendInput, http.StatusForbidden)
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 1, "blender", "js-check")
	h.setTools("ws-a", "ardia")
	submit("js-check", poolDevices, "let a", http.StatusForbidden)
	if code, body := h.workspaceReq(t, "ws-a", http.MethodGet, "tools"); code != http.StatusOK || strings.Contains(body, "js-check") {
		t.Errorf("ungranted pool tool: code=%d tools=%s", code, body)
	}
	h.setTools("ws-a", "ardia,blender,js-check")
	submit("blender", poolDevices, "import bpy", http.StatusBadRequest)
	for _, route := range []string{poolDevices, poolDevicesOrCluster} {
		submit("ardia", route, "x", http.StatusForbidden)
	}
	setSeen := func(at time.Time) { h.age(func() { h.gw.devices[dev.id].seenAt = at }) }
	setSeen(time.Now().Add(-deviceLease))
	submit("blender", poolDevices, blendInput, http.StatusServiceUnavailable)
	submit("js-check", poolDevicesOrCluster, "let a", http.StatusServiceUnavailable)
	h.wantNoClaims(t)

	fallback := submit("blender", poolDevicesOrCluster, blendInput, http.StatusAccepted)
	h.wantTarget(t, "ws-a", fallback, targetCluster)
	setSeen(time.Now())
	h.gw.gcOnce(context.Background())
	if code, body := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+fallback, nil, nil); code != http.StatusOK || string(body) != blendInput {
		t.Errorf("cluster worker input code=%d body=%q", code, body)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Errorf("a device was offered a cluster run: code=%d", code)
	}
	remove(fallback)

	script := submit("blender", poolDevicesOrCluster, "import bpy", http.StatusAccepted)
	h.wantTarget(t, "ws-a", script, targetCluster)
	h.assign("ws-a", "blender", poolDevices)
	if code, _ := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+script, nil, nil); code != http.StatusForbidden {
		t.Errorf("cluster worker after the cluster was disallowed code=%d want 403", code)
	}
	remove(script)

	for _, magic := range []string{"BLENDER", "\x28\xb5\x2f\xfd", "\x1f\x8b"} {
		run := submit("blender", poolDevicesOrCluster, magic+" scene", http.StatusAccepted)
		h.wantTarget(t, "ws-a", run, dev.id)
		h.mustClaim(t, dev, run, "blender")
		if _, body := h.runnerReq(t, dev, http.MethodGet, "/runs/"+run+"/input", ""); body != magic+" scene" {
			t.Errorf("checking the header changed the input to %q", body)
		}
		remove(run)
	}
}

func TestAcceptedPoolRunNeverMoves(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 1, "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.assign("ws-a", "blender", poolDevicesOrCluster)
	run := h.mustSubmit(t, "ws-a", "blender", blendInput)
	h.mustClaim(t, dev, run, "blender")

	other := h.pairPooled(t, aliceLogin, "laptop", 0, 1, "blender")
	h.start(t, "blender")
	h.age(func() { h.gw.deviceRuns[run].leaseUntil = time.Now() })
	h.wantTarget(t, "ws-a", run, dev.id)
	for _, poller := range []testDevice{dev, other} {
		if code, body := h.runnerReq(t, poller, http.MethodPost, "/next", ""); code != http.StatusNoContent {
			t.Errorf("a lost run was offered again: code=%d body=%s", code, body)
		}
	}
	h.wantNoClaims(t)
}

func TestPoolChangesKeepAcceptedWorkAndResults(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 2, "blender")
	for _, name := range []string{"ws-a", "ws-b", "ws-c"} {
		h.addOwnedWorkspace(name, aliceLogin, "blender")
		h.assign(name, "blender", poolDevices)
	}
	finished, active := h.mustSubmit(t, "ws-a", "blender", blendInput), h.mustSubmit(t, "ws-b", "blender", blendInput)
	h.setPool(t, dev, false, 0)
	h.mustClaim(t, dev, finished, "blender")
	h.mustClaim(t, dev, active, "blender")
	h.gw.gcOnce(context.Background())
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+finished+"/output", "png"); code != http.StatusNoContent {
		t.Fatalf("output after leaving the pool code=%d want 204", code)
	}
	if code, _ := h.submit(t, "ws-c", "blender", blendInput); code != http.StatusForbidden {
		t.Errorf("submit to an empty pool code=%d want 403", code)
	}

	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("revoke code=%d want 204", code)
	}
	h.wantNoFiles(t, active)
	h.annotate("ws-a", annotationDeviceByTool, "{}")
	for range 2 {
		h.gw.gcOnce(context.Background())
		h.wantOutput(t, "ws-a", finished, "png")
		h.start(t, "blender")
	}
	for name, step := range map[string]struct{ lose, restore func() }{
		"grant": {func() { h.setTools("ws-a", "") }, func() { h.setTools("ws-a", "blender") }},
		"owner": {
			func() { h.annotate("ws-a", annotationWorkspaceOwner, bobLogin) },
			func() { h.annotate("ws-a", annotationWorkspaceOwner, aliceLogin) },
		},
	} {
		step.lose()
		if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+finished+"/output"); code != http.StatusForbidden {
			t.Errorf("output without the %s code=%d want 403", name, code)
		}
		h.wantRuns(t, "ws-a")
		step.restore()
	}
	h.wantOutput(t, "ws-a", finished, "png")
	h.wantNoClaims(t)
}

func TestSlotsBoundClaimsAndGPURunsAlone(t *testing.T) {
	h := newRunTestHarness(t)
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 2, "blender-gpu", "video-frame")
	submit := func(workspace, tool, route string, want int) string {
		t.Helper()
		h.addOwnedWorkspace(workspace, aliceLogin, tool)
		h.assign(workspace, tool, route)
		code, run := h.submit(t, workspace, tool, blendInput)
		if code != want {
			t.Fatalf("submit %s to %s code=%d want %d", tool, route, code, want)
		}
		return run
	}
	firstGPU := submit("ws-a", "blender-gpu", poolDevices, http.StatusAccepted)
	submit("ws-b", "blender-gpu", poolDevices, http.StatusServiceUnavailable)
	secondGPU := submit("ws-b", "blender-gpu", dev.id, http.StatusAccepted)
	firstVideo := submit("ws-c", "video-frame", dev.id, http.StatusAccepted)
	secondVideo := submit("ws-d", "video-frame", dev.id, http.StatusAccepted)

	h.mustClaim(t, dev, firstGPU, "blender-gpu")
	h.mustClaim(t, dev, firstVideo, "video-frame")
	wantIdle := func() {
		t.Helper()
		if code, body := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
			t.Fatalf("next beside full slots code=%d body=%s want 204", code, body)
		}
	}
	wantIdle()
	finish := func(run string) {
		t.Helper()
		if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+run+"/output", "png"); code != http.StatusNoContent {
			t.Fatalf("output code=%d want 204", code)
		}
	}
	finish(firstVideo)
	h.mustClaim(t, dev, secondVideo, "video-frame")
	finish(secondVideo)
	wantIdle()
	finish(firstGPU)
	h.mustClaim(t, dev, secondGPU, "blender-gpu")
	h.wantBusy(t, dev, 1)
}

func TestOwnerUpdatesOnlyTheirDeviceSettings(t *testing.T) {
	h := newRunTestHarness(t)
	dev := h.pairOnline(t, aliceLogin, "render-box", "js-check")
	const valid = `{"pooled":true,"costPerHour":1000000}`
	for name, tc := range map[string]struct {
		owner, id, contentType, body string
		want                         int
	}{
		"no identity":    {"", dev.id, "application/json", valid, 401},
		"another owner":  {bobLogin, dev.id, "application/json", valid, 404},
		"unknown device": {aliceLogin, "dev-aaaaaaaaaaaaaaaa", "application/json", valid, 404},
		"form post":      {aliceLogin, dev.id, "text/plain", valid, 415},
		"no pooled":      {aliceLogin, dev.id, "application/json", `{"costPerHour":1}`, 400},
		"no cost":        {aliceLogin, dev.id, "application/json", `{"pooled":true}`, 400},
		"negative cost":  {aliceLogin, dev.id, "application/json", `{"pooled":true,"costPerHour":-1}`, 400},
		"excessive cost": {aliceLogin, dev.id, "application/json", `{"pooled":true,"costPerHour":1000001}`, 400},
		"part snapshot":  {aliceLogin, dev.id, "application/json", `{"pooled":true,"costPerHour":1,"previous":{"pooled":false}}`, 400},
		"slots":          {aliceLogin, dev.id, "application/json", `{"pooled":true,"costPerHour":1,"slots":4}`, 400},
	} {
		if code := h.putDevice(t, tc.owner, tc.id, tc.contentType, tc.body); code != tc.want {
			t.Errorf("%s: code=%d want %d", name, code, tc.want)
		}
	}
	settings := func(want string) {
		t.Helper()
		if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", aliceLogin, "", nil); !strings.Contains(body, want) {
			t.Fatalf("devices=%s want %s", body, want)
		}
	}
	settings(`"online":true,"pooled":false,"costPerHour":0,`)
	if code := h.putDevice(t, aliceLogin, dev.id, "application/json", valid); code != http.StatusNoContent {
		t.Fatalf("update code=%d want 204", code)
	}
	settings(`"online":true,"pooled":true,"costPerHour":1000000,`)
	h.start(t)
	settings(`"online":false,"pooled":true,"costPerHour":1000000,`)
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
		t.Fatalf("next with the original credential code=%d want 204", code)
	}
}

func TestStaleDeviceSettingsNeverUndoAnOptOut(t *testing.T) {
	h := newRunTestHarness(t, "video-frame")
	dev := h.pairPooled(t, aliceLogin, "render-box", 5, 1, "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "video-frame")
	h.assign("ws-a", "video-frame", poolDevices)
	update := func(body string, want int) {
		t.Helper()
		if code := h.putDevice(t, aliceLogin, dev.id, "application/json", body); code != want {
			t.Errorf("update %s code=%d want %d", body, code, want)
		}
	}
	wantSettings := func(want string) {
		t.Helper()
		if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", aliceLogin, "", nil); !strings.Contains(body, want) {
			t.Fatalf("devices=%s want %s", body, want)
		}
	}

	// Two pages load the same settings, then the first opts the device out.
	update(`{"pooled":false,"costPerHour":5,"previous":{"pooled":true,"costPerHour":5}}`, http.StatusNoContent)
	update(`{"pooled":true,"costPerHour":9,"previous":{"pooled":true,"costPerHour":5}}`, http.StatusConflict)
	wantSettings(`"pooled":false,"costPerHour":5,`)
	update(`{"pooled":false,"costPerHour":7,"previous":{"pooled":false,"costPerHour":5}}`, http.StatusNoContent)
	update(`{"pooled":true,"costPerHour":5,"previous":{"pooled":false,"costPerHour":5}}`, http.StatusConflict)
	h.start(t, "video-frame")
	wantSettings(`"pooled":false,"costPerHour":7,`)
	if code, _ := h.submit(t, "ws-a", "video-frame", "clip"); code != http.StatusForbidden {
		t.Errorf("submit after the opt-out code=%d want 403", code)
	}

	update(`{"pooled":true,"costPerHour":7,"previous":{"pooled":false,"costPerHour":7}}`, http.StatusNoContent)
	wantSettings(`"pooled":true,"costPerHour":7,`)
}

func TestDrainingDeviceTakesNoWorkUntilItPollsAgain(t *testing.T) {
	h := newRunTestHarness(t)
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 1, "video-frame")
	other := h.pairPooled(t, aliceLogin, "laptop", 5, 1, "video-frame")
	submit := func(workspace, route string, want int) string {
		t.Helper()
		h.addOwnedWorkspace(workspace, aliceLogin, "video-frame")
		h.assign(workspace, "video-frame", route)
		code, run := h.submit(t, workspace, "video-frame", "clip")
		if code != want {
			t.Fatalf("submit to %s code=%d want %d", route, code, want)
		}
		return run
	}
	runner := func(caller testDevice, path string, want int) {
		t.Helper()
		if code, body := h.runnerReq(t, caller, http.MethodPost, path, ""); code != want {
			t.Fatalf("%s code=%d body=%s want %d", path, code, body, want)
		}
	}
	active := submit("ws-a", poolDevices, http.StatusAccepted)
	h.mustClaim(t, dev, active, "video-frame")
	queued := submit("ws-b", dev.id, http.StatusAccepted)
	// A busy runner only sends heartbeats, which must keep its queue even across a restart.
	heartbeat := func() {
		t.Helper()
		h.age(func() { h.gw.devices[dev.id].seenAt = time.Now().Add(-deviceLease) })
		runner(dev, "/runs/"+active+"/heartbeat", http.StatusNoContent)
	}
	h.start(t)
	heartbeat()
	h.age(func() { h.gw.deviceRuns[queued].leaseUntil = time.Now() })
	h.wantStatus(t, "ws-b", queued, "Pending", "")

	runner(testDevice{dev.id, aliceLogin, other.token}, "/drain", http.StatusForbidden)
	runner(testDevice{dev.id, bobLogin, dev.token}, "/drain", http.StatusForbidden)
	runner(testDevice{dev.id, aliceLogin, ""}, "/drain", http.StatusUnauthorized)
	h.wantStatus(t, "ws-b", queued, "Pending", "")

	h.age(func() { h.gw.deviceRuns[queued].leaseUntil = time.Now().Add(deviceLease) })
	runner(dev, "/drain", http.StatusNoContent)
	h.wantNoFiles(t, queued)
	h.wantStatus(t, "ws-b", queued, "Failed", "DeviceOffline")
	runner(other, "/next", http.StatusNoContent)
	for range 2 {
		heartbeat()
		if _, body := h.deviceReq(t, http.MethodGet, "/api/devices", aliceLogin, "", nil); !strings.Contains(body, `"online":false,"pooled":true,"costPerHour":0,`) {
			t.Fatalf("a heartbeat re-armed a draining device: %s", body)
		}
		submit("ws-c", dev.id, http.StatusServiceUnavailable)
		h.start(t)
	}
	runner(other, "/next", http.StatusNoContent)
	h.wantTarget(t, "ws-c", submit("ws-c", poolDevices, http.StatusAccepted), other.id)
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+active+"/output", "png"); code != http.StatusNoContent {
		t.Fatalf("output while draining code=%d want 204", code)
	}
	h.wantOutput(t, "ws-a", active, "png")

	runner(dev, "/next", http.StatusNoContent)
	again := submit("ws-d", poolDevices, http.StatusAccepted)
	h.wantTarget(t, "ws-d", again, dev.id)
	h.start(t)
	h.mustClaim(t, dev, again, "video-frame")
}

type waitReply struct {
	code int
	body string
}

func (h *runTestHarness) waitNext(ctx context.Context, t *testing.T, dev testDevice, prefer string) <-chan waitReply {
	t.Helper()
	replies := make(chan waitReply, 1)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.deviceSrv.URL+"/api/runner/"+dev.id+"/next", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(identityHeader, dev.owner)
	req.Header.Set("Authorization", "Bearer "+dev.token)
	req.Header.Set("Prefer", prefer)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			replies <- waitReply{body: err.Error()}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		replies <- waitReply{resp.StatusCode, strings.TrimSpace(string(body))}
	}()
	return replies
}

func (h *runTestHarness) waitHeld(t *testing.T, dev testDevice, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		held := 0
		h.age(func() { held = h.gw.devices[dev.id].waits })
		if held == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("held polls=%d want %d", held, want)
		}
	}
}

func wantReply(t *testing.T, replies <-chan waitReply, within time.Duration, want waitReply) {
	t.Helper()
	select {
	case reply := <-replies:
		if reply != want {
			t.Errorf("poll answered %+v want %+v", reply, want)
		}
	case <-time.After(within):
		t.Fatalf("poll was still held after %v", within)
	}
}

func TestHeldPollsWakeWithoutClaiming(t *testing.T) {
	t.Parallel()
	h := newRunTestHarness(t)
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 2, "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "video-frame")
	h.assign("ws-a", "video-frame", poolDevices)

	const soon = nextRunWait / 2
	for _, prefer := range []string{"", "wait=60", "respond-async"} {
		wantReply(t, h.waitNext(t.Context(), t, dev, prefer), soon, waitReply{http.StatusNoContent, ""})
	}

	gone, disconnect := context.WithCancel(t.Context())
	h.waitNext(gone, t, dev, preferNextRunWait)
	h.waitHeld(t, dev, 1)
	disconnect()
	h.waitHeld(t, dev, 0)

	first, second := h.waitNext(t.Context(), t, dev, preferNextRunWait), h.waitNext(t.Context(), t, dev, preferNextRunWait)
	h.waitHeld(t, dev, 2)
	run := h.mustSubmit(t, "ws-a", "video-frame", "clip")
	for _, held := range []<-chan waitReply{first, second} {
		wantReply(t, held, soon, waitReply{http.StatusOK, "{}"})
	}
	h.wantTarget(t, "ws-a", run, dev.id)
	if _, body := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run); !strings.Contains(body, `"phase":"Pending"`) {
		t.Fatalf("a held poll claimed the run: %s", body)
	}
	if claim := <-h.waitNext(t.Context(), t, dev, preferNextRunWait); claim.code != http.StatusOK || !strings.Contains(claim.body, fmt.Sprintf(`"name":%q`, run)) {
		t.Fatalf("poll beside a queued run answered %+v want a claim of %s", claim, run)
	}

	started := time.Now()
	idle := h.waitNext(t.Context(), t, dev, preferNextRunWait)
	wantReply(t, idle, 2*nextRunWait, waitReply{http.StatusNoContent, ""})
	if held := time.Since(started); held < nextRunWait {
		t.Errorf("an idle poll was held for %v want %v", held, nextRunWait)
	}

	revoked := h.waitNext(t.Context(), t, dev, preferNextRunWait)
	h.waitHeld(t, dev, 1)
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("revoke code=%d want 204", code)
	}
	wantReply(t, revoked, soon, waitReply{http.StatusForbidden, errDeviceDenied.Error()})
}

func TestHeldPollsPerDeviceAreBounded(t *testing.T) {
	h := newRunTestHarness(t)
	dev := h.pairOnline(t, aliceLogin, "render-box", "video-frame")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range maxDeviceSlots {
		h.waitNext(ctx, t, dev, preferNextRunWait)
	}
	h.waitHeld(t, dev, maxDeviceSlots)
	wantReply(t, h.waitNext(ctx, t, dev, preferNextRunWait), nextRunWait/2, waitReply{http.StatusNoContent, ""})
	cancel()
	h.waitHeld(t, dev, 0)
}

func TestReleasedSlotWakesOnlyForAClaimableRun(t *testing.T) {
	for name, release := range map[string]func(*testing.T, *runTestHarness, testDevice, string){
		"succeeded": func(t *testing.T, h *runTestHarness, dev testDevice, run string) {
			if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+run+"/output", "png"); code != http.StatusNoContent {
				t.Errorf("output code=%d want 204", code)
			}
		},
		"failed": func(t *testing.T, h *runTestHarness, dev testDevice, run string) {
			if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+run+"/fail", ""); code != http.StatusNoContent {
				t.Errorf("fail code=%d want 204", code)
			}
		},
		"deleted": func(t *testing.T, h *runTestHarness, _ testDevice, run string) {
			if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
				t.Errorf("delete code=%d want 204", code)
			}
		},
		"lost": func(_ *testing.T, h *runTestHarness, _ testDevice, run string) {
			h.age(func() {
				h.gw.deviceRuns[run].leaseUntil = time.Now()
				h.gw.expireDeviceRuns()
			})
		},
		"verifying": func(t *testing.T, h *runTestHarness, dev testDevice, run string) {
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			uploaded := make(chan int, 1)
			go func() {
				code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+run+"/output", dev.owner, dev.token, reader)
				uploaded <- code
			}()
			_, _ = writer.Write([]byte("png"))
			h.waitTransfers(t, 1)
			h.mu.Lock()
			h.failPath = sandboxesPath
			h.mu.Unlock()
			_ = writer.Close()
			if code := <-uploaded; code != http.StatusNoContent {
				t.Errorf("unverified output code=%d want 204", code)
			}
			h.mu.Lock()
			h.failPath = ""
			h.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t)
			dev := h.pairPooled(t, aliceLogin, "render-box", 0, 3, "blender-gpu", "video-frame")
			submit := func(workspace, tool string) string {
				t.Helper()
				h.addOwnedWorkspace(workspace, aliceLogin, tool)
				h.assign(workspace, tool, dev.id)
				return h.mustSubmit(t, workspace, tool, blendInput)
			}
			gpu := submit("ws-a", "blender-gpu")
			h.mustClaim(t, dev, gpu, "blender-gpu")
			video := submit("ws-b", "video-frame")
			h.mustClaim(t, dev, video, "video-frame")

			held := h.waitNext(t.Context(), t, dev, preferNextRunWait)
			h.waitHeld(t, dev, 1)
			var wake chan struct{}
			h.age(func() { wake = h.gw.devices[dev.id].wake })
			queued := submit("ws-c", "blender-gpu")
			if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+video+"/output", "png"); code != http.StatusNoContent {
				t.Fatalf("output code=%d want 204", code)
			}
			select {
			case <-wake:
				t.Fatal("a poll was woken although the GPU is still busy")
			default:
			}

			release(t, h, dev, gpu)
			wantReply(t, held, nextRunWait/2, waitReply{http.StatusOK, "{}"})
			h.mustClaim(t, dev, queued, "blender-gpu")
		})
	}
}

func TestFullPoolSpillsOnlyWhereTheClusterIsAllowed(t *testing.T) {
	const carolLogin = "carol@example.com"
	for name, tc := range map[string]struct {
		slots  int
		owners []string // of the runs that already fill the pool
		want   int
	}{
		"slots":        {1, []string{aliceLogin}, http.StatusServiceUnavailable},
		"owner limit":  {maxDeviceSlots, slices.Repeat([]string{aliceLogin}, maxRunsPerOwner), http.StatusTooManyRequests},
		"global limit": {maxDeviceSlots, slices.Repeat([]string{bobLogin, carolLogin}, maxDeviceRuns/2), http.StatusTooManyRequests},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "video-frame")
			for _, owner := range []string{aliceLogin, bobLogin, carolLogin} {
				h.pairPooled(t, owner, "box", 0, tc.slots, "video-frame")
			}
			if name != "slots" {
				h.pairPooled(t, aliceLogin, "idle", 0, 1, "video-frame")
			}
			for i, owner := range tc.owners {
				workspace := fmt.Sprintf("ws%d", i)
				h.addOwnedWorkspace(workspace, owner, "video-frame")
				h.assign(workspace, "video-frame", poolDevices)
				h.mustSubmit(t, workspace, "video-frame", "clip")
			}

			h.addOwnedWorkspace("ws-a", aliceLogin, "video-frame")
			h.assign("ws-a", "video-frame", poolDevices)
			if code, _ := h.submit(t, "ws-a", "video-frame", "clip"); code != tc.want {
				t.Errorf("submit to devices only code=%d want %d", code, tc.want)
			}
			h.wantNoClaims(t)
			h.assign("ws-a", "video-frame", poolDevicesOrCluster)
			h.wantTarget(t, "ws-a", h.mustSubmit(t, "ws-a", "video-frame", "clip"), targetCluster)
		})
	}
}
