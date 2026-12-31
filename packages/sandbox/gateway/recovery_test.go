package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const clusterSucceeded = `{"phase":"Succeeded","exitCode":0,"reason":"Completed"}`

func (h *runTestHarness) putOutput(t *testing.T, run, output string) int {
	t.Helper()
	code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, strings.NewReader(output), nil)
	return code
}

// finishClusterRun stores a run's output and then loses its claim, as the claim's TTL does.
func (h *runTestHarness) finishClusterRun(t *testing.T, run, output string) {
	t.Helper()
	if code := h.putOutput(t, run, output); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	h.expireClaim(run)
}

// settle ages every run past the time a claim creation with a lost reply can still take effect.
func (h *runTestHarness) settle(t *testing.T) {
	t.Helper()
	inputs, err := filepath.Glob(filepath.Join(h.dataDir, "run-*", "input"))
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range inputs {
		if err := os.Chtimes(input, time.Time{}, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}

func (h *runTestHarness) wantOutput(t *testing.T, workspace, run, want string) {
	t.Helper()
	if code, body := h.workspaceReq(t, workspace, http.MethodGet, "runs/"+run+"/output"); code != http.StatusOK || body != want {
		t.Fatalf("output code=%d body=%q want %q", code, body, want)
	}
}

// openOutput starts a download that stalls once the socket buffers fill, until the result is read.
func (h *runTestHarness) openOutput(t *testing.T, baseURL, token, run string) io.Reader {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/v1/runs/"+run+"/output", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp.Body
}

func (h *runTestHarness) wantRuns(t *testing.T, workspace string, want ...runView) {
	t.Helper()
	code, body := h.workspaceReq(t, workspace, http.MethodGet, "runs")
	if code != http.StatusOK || strings.Count(body, `"name"`) != len(want) {
		t.Fatalf("runs of %s code=%d body=%s want %v", workspace, code, body, want)
	}
	for _, view := range want {
		wanted := fmt.Sprintf(`{"name":%q,"tool":%q,"phase":%q}`, view.Name, view.Tool, view.Phase)
		if !strings.Contains(body, wanted) {
			t.Fatalf("runs of %s=%s want %v", workspace, body, view)
		}
	}
}

func TestClusterRunOutlivesPodGatewayAndWorker(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	run := h.mustSubmit(t, "ws-a", "blender", "scene")

	h.mu.Lock()
	h.podsJSON["ws-a"] = ""
	h.mu.Unlock()
	h.gw.gcOnce(context.Background())
	h.start(t, "blender")
	if code, body := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+run, nil, nil); code != http.StatusOK || string(body) != "scene" {
		t.Fatalf("worker input without a workspace pod code=%d body=%q", code, body)
	}
	h.replacePod("ws-a", "pod-replacement")
	h.wantRuns(t, "ws-a", runView{run, "blender", "Pending", ""})

	h.finishClusterRun(t, run, "png")
	h.start(t, "blender")
	h.gw.gcOnce(context.Background())
	if code, body := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run); code != http.StatusOK || body != clusterSucceeded {
		t.Fatalf("status after the worker was reclaimed code=%d body=%s", code, body)
	}
	h.wantRuns(t, "ws-a", runView{run, "blender", "Succeeded", ""})
	h.wantOutput(t, "ws-a", run, "png")
}

func TestUncollectedResultsLastAsLongAsTheirWorkspace(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	clusterRun, deviceRun := h.mustSubmit(t, "ws-a", "blender", "scene"), h.mustSubmit(t, "ws-a", "video-frame", "clip")
	h.finishClusterRun(t, clusterRun, "png")
	h.mustClaim(t, dev, deviceRun, "video-frame")
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+deviceRun+"/output", "frame"); code != http.StatusNoContent {
		t.Fatalf("device output code=%d want 204", code)
	}

	setMode := func(mode string) {
		h.editWorkspace("ws-a", func(workspace *workspaceSandbox) { workspace.Spec.OperatingMode = mode })
	}
	setAPI := func(failPath string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.failPath = failPath
	}
	for name, step := range map[string]struct{ lose, restore func() }{
		"revoked":     {func() { h.setTools("ws-a", "") }, func() { h.setTools("ws-a", "blender,video-frame") }},
		"suspended":   {func() { setMode("Suspended") }, func() { setMode("Running") }},
		"API failing": {func() { setAPI(sandboxesPath) }, func() { setAPI("") }},
		"past the device retention": {func() {
			h.age(func() { h.gw.deviceRuns[deviceRun].expiresAt = time.Now().Add(-time.Hour) })
		}, func() {}},
		"other owner": {
			func() { h.annotate("ws-a", annotationWorkspaceOwner, bobLogin) },
			func() { h.annotate("ws-a", annotationWorkspaceOwner, aliceLogin) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			step.lose()
			h.gw.gcOnce(context.Background())
			if name == "other owner" {
				for _, run := range []string{clusterRun, deviceRun} {
					if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+"/output"); code != http.StatusForbidden {
						t.Errorf("another owner read %s: code=%d want 403", run, code)
					}
				}
				h.wantRuns(t, "ws-a")
			}
			step.restore()
			h.wantOutput(t, "ws-a", clusterRun, "png")
			h.wantOutput(t, "ws-a", deviceRun, "frame")
		})
	}

	h.deleteWorkspace("ws-a")
	h.gw.gcOnce(context.Background())
	h.wantNoFiles(t, clusterRun)
	h.wantNoFiles(t, deviceRun)
}

func TestSuspensionBetweenChecksEndsWorkButKeepsResults(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender-gpu", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "ardia,blender,blender-gpu,video-frame")
	h.annotate("ws-a", annotationDeviceByTool, fmt.Sprintf(`{"blender-gpu":%[1]q,"video-frame":%[1]q}`, dev.id))
	suspendAndResume := func(id string) {
		h.annotate("ws-a", annotationSuspensionID, id)
		h.replacePod("ws-a", "pod-"+id)
	}
	suspendAndResume("first")

	clusterResult, deviceResult := h.mustSubmit(t, "ws-a", "blender", "x"), h.mustSubmit(t, "ws-a", "video-frame", "x")
	h.finishClusterRun(t, clusterResult, "png")
	h.mustClaim(t, dev, deviceResult, "video-frame")
	if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+deviceResult+"/output", "frame"); code != http.StatusNoContent {
		t.Fatalf("device output code=%d want 204", code)
	}
	replaced, collected := h.mustSubmit(t, "ws-a", "blender", "x"), h.mustSubmit(t, "ws-a", "ardia", "x")
	running := h.mustSubmit(t, "ws-a", "video-frame", "x")
	h.mustClaim(t, dev, running, "video-frame")
	pending := h.mustSubmit(t, "ws-a", "blender-gpu", "x")

	suspendAndResume("second")
	if code := h.putOutput(t, replaced, "stale"); code != http.StatusForbidden {
		t.Errorf("worker output after a suspension code=%d want 403", code)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+running+"/heartbeat", ""); code != http.StatusForbidden {
		t.Errorf("device heartbeat after a suspension code=%d want 403", code)
	}
	next := h.mustSubmit(t, "ws-a", "blender", "x")
	nextDevice := h.mustSubmit(t, "ws-a", "blender-gpu", "x")
	if h.hasClaim(replaced) {
		t.Error("a new submission left the stale worker running")
	}
	h.gw.gcOnce(context.Background())
	h.settle(t)
	h.gw.gcOnce(context.Background())
	if h.hasClaim(collected) || !h.hasClaim(next) {
		t.Errorf("claims after gc: stale=%t current=%t", h.hasClaim(collected), h.hasClaim(next))
	}
	for _, run := range []string{replaced, collected, running, pending} {
		h.wantNoFiles(t, run)
	}

	h.wantOutput(t, "ws-a", clusterResult, "png")
	h.wantOutput(t, "ws-a", deviceResult, "frame")
	h.mustClaim(t, dev, nextDevice, "blender-gpu")
	h.wantRuns(t, "ws-a",
		runView{clusterResult, "blender", "Succeeded", ""}, runView{deviceResult, "video-frame", "Succeeded", ""},
		runView{next, "blender", "Pending", ""}, runView{nextDevice, "blender-gpu", "Running", ""})
}

func TestSuspensionDuringAnUploadDiscardsIt(t *testing.T) {
	for _, onDevice := range []bool{false, true} {
		t.Run(fmt.Sprintf("device=%t", onDevice), func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			if onDevice {
				h.assign("ws-a", "blender", dev.id)
			}
			run := h.mustSubmit(t, "ws-a", "blender", "x")
			if onDevice {
				h.mustClaim(t, dev, run, "blender")
			}

			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			uploaded := make(chan int, 1)
			go func() {
				if onDevice {
					code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+run+"/output", dev.owner, dev.token, reader)
					uploaded <- code
					return
				}
				code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, reader, nil)
				uploaded <- code
			}()
			_, _ = writer.Write([]byte("stale"))
			h.waitTransfers(t, 1)
			h.annotate("ws-a", annotationSuspensionID, "during-upload")
			_ = writer.Close()
			if code := <-uploaded; code != http.StatusForbidden {
				t.Errorf("upload finished after a suspension code=%d want 403", code)
			}
			if _, err := os.Stat(filepath.Join(h.dataDir, run, "output")); !os.IsNotExist(err) {
				t.Errorf("a stale output was published: %v", err)
			}
		})
	}
}

func TestOnlyTheOriginalOwnerDeletesARun(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "ardia,blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	finished, active, deviceRun := h.mustSubmit(t, "ws-a", "blender", "x"), h.mustSubmit(t, "ws-a", "ardia", "x"), h.mustSubmit(t, "ws-a", "video-frame", "x")
	h.finishClusterRun(t, finished, "png")

	h.setTools("ws-a", "")
	h.annotate("ws-a", annotationWorkspaceOwner, bobLogin)
	for _, run := range []string{finished, active, deviceRun} {
		if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusForbidden {
			t.Errorf("another owner deleting %s code=%d want 403", run, code)
		}
	}
	if !h.hasClaim(active) {
		t.Error("another owner stopped an active run")
	}
	h.annotate("ws-a", annotationWorkspaceOwner, aliceLogin)
	for _, run := range []string{finished, active, deviceRun} {
		if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
			t.Errorf("owner without the grant deleting %s code=%d want 204", run, code)
		}
		h.wantNoFiles(t, run)
	}
}

func TestGCStopsRevokedResultStreamsButKeepsTheResult(t *testing.T) {
	const size = 32 << 20
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	clusterRun, deviceRun := h.mustSubmit(t, "ws-a", "blender", "scene"), h.mustSubmit(t, "ws-a", "video-frame", "clip")
	if code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+clusterRun, &zeroReader{remaining: size}, nil); code != http.StatusNoContent {
		t.Fatalf("cluster output code=%d want 204", code)
	}
	h.expireClaim(clusterRun)
	h.mustClaim(t, dev, deviceRun, "video-frame")
	if code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+deviceRun+"/output", dev.owner, dev.token, &zeroReader{remaining: size}); code != http.StatusNoContent {
		t.Fatalf("device output code=%d want 204", code)
	}

	for name, tc := range map[string]struct {
		change, restore func()
		stopped         bool
	}{
		"grant": {func() { h.setTools("ws-a", "") }, func() { h.setTools("ws-a", "blender,video-frame") }, true},
		"route": {func() { h.assign("ws-a", "blender", dev.id) }, func() { h.assign("ws-a", "video-frame", dev.id) }, true},
		"owner": {
			func() { h.annotate("ws-a", annotationWorkspaceOwner, bobLogin) },
			func() { h.annotate("ws-a", annotationWorkspaceOwner, aliceLogin) }, true,
		},
		"resumed": {func() { h.annotate("ws-a", annotationSuspensionID, "earlier") }, func() {}, false},
		"API outage": {
			func() { h.mu.Lock(); h.failPath = sandboxesPath; h.mu.Unlock() },
			func() { h.mu.Lock(); h.failPath = ""; h.mu.Unlock() }, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			streams := make(map[string]io.Reader)
			for _, run := range []string{clusterRun, deviceRun} {
				streams[run] = h.openOutput(t, h.workspaceSrv.URL, "runs-ws-a", run)
			}
			h.waitTransfers(t, 2)
			tc.change()
			h.gw.gcOnce(context.Background())
			if tc.stopped {
				h.waitTransfers(t, 0)
			}
			for run, stream := range streams {
				if read, err := io.Copy(io.Discard, stream); (err != nil || read < size) != tc.stopped {
					t.Errorf("stream on device=%t delivered %d of %d bytes, err=%v, want stopped=%t", run == deviceRun, read, size, err, tc.stopped)
				}
			}

			tc.restore()
			for run := range streams {
				if read, err := io.Copy(io.Discard, h.openOutput(t, h.workspaceSrv.URL, "runs-ws-a", run)); err != nil || read != size {
					t.Errorf("permitted read on device=%t got %d of %d bytes, err=%v", run == deviceRun, read, size, err)
				}
			}
			h.waitTransfers(t, 0)
		})
	}
}

func TestDeletedClusterResultStopsItsDownload(t *testing.T) {
	const size = 32 << 20
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	if code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, &zeroReader{remaining: size}, nil); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}

	stream := h.openOutput(t, h.workspaceSrv.URL, "runs-ws-a", run)
	h.waitTransfers(t, 1)
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
		t.Fatalf("delete code=%d want 204", code)
	}
	h.waitTransfers(t, 0)
	if read, err := io.Copy(io.Discard, stream); err == nil || read >= size {
		t.Errorf("a deleted result was delivered in full: %d bytes", read)
	}
	h.wantNoFiles(t, run)
}

func TestExpiredTemporaryResultIsKeptUntilItsDownloadEnds(t *testing.T) {
	const size = 32 << 20
	h := newRunTestHarness(t, "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	_, run := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("scene"))
	if code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, &zeroReader{remaining: size}, nil); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	h.mu.Lock()
	h.podsJSON[run] = `{"status":{"phase":"Succeeded"}}`
	h.mu.Unlock()

	stream := h.openOutput(t, h.agentSrv.URL, "tok-agent", run)
	h.waitTransfers(t, 1)
	h.expireClaim(run)
	h.gw.gcOnce(context.Background())
	if _, err := os.Stat(filepath.Join(h.dataDir, run, "output")); err != nil {
		t.Errorf("the result stopped counting as stored during its download: %v", err)
	}
	if read, err := io.Copy(io.Discard, stream); err != nil || read != size {
		t.Errorf("download got %d of %d bytes, err=%v", read, size, err)
	}
	h.agentSrv.Close() // waits for the handler to return
	h.gw.gcOnce(context.Background())
	h.wantNoFiles(t, run)
}

func TestStaleSubmissionNeverReplacesANewerRun(t *testing.T) {
	for _, onDevice := range []bool{false, true} {
		for lookup, newerCode := range map[int64]int{1: http.StatusAccepted, 2: http.StatusConflict} {
			t.Run(fmt.Sprintf("device=%t,held lookup=%d", onDevice, lookup), func(t *testing.T) {
				h := newRunTestHarness(t, "blender")
				var untilHeld atomic.Int64
				held, release := make(chan struct{}), make(chan struct{})
				h.kubeSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != sandboxesPath+"/ws-a" || untilHeld.Add(-1) != 0 {
						h.serveKube(w, r)
						return
					}
					snapshot := httptest.NewRecorder()
					h.serveKube(snapshot, r)
					close(held)
					<-release
					_, _ = w.Write(snapshot.Body.Bytes())
				})
				h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
				if onDevice {
					h.assign("ws-a", "blender", h.pairOnline(t, aliceLogin, "render-box", "blender").id)
				}

				untilHeld.Store(lookup)
				stale := make(chan int, 1)
				go func() {
					code, _ := h.submit(t, "ws-a", "blender", "stale")
					stale <- code
				}()
				waitFor(t, held)
				h.annotate("ws-a", annotationSuspensionID, "later")
				code, newer := h.submit(t, "ws-a", "blender", "newer")
				close(release)
				if code != newerCode {
					t.Errorf("newer submission code=%d want %d", code, newerCode)
				}
				if code := <-stale; code != http.StatusForbidden {
					t.Errorf("stale submission code=%d want 403", code)
				}
				if newerCode != http.StatusAccepted {
					newer = h.mustSubmit(t, "ws-a", "blender", "newer")
				}
				h.wantRuns(t, "ws-a", runView{newer, "blender", "Pending", ""})
			})
		}
	}
}

func TestLostClaimReplyKeepsTheRun(t *testing.T) {
	for fault, want := range map[string]struct{ code, files int }{
		"reply lost":   {http.StatusBadGateway, 1},
		"request lost": {http.StatusBadGateway, 1},
		"rejected":     {http.StatusBadGateway, 0},
	} {
		t.Run(fault, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			h.addWorkspace("ws-a", "blender")
			h.mu.Lock()
			h.claimFault = fault
			h.mu.Unlock()
			if code, _ := h.submit(t, "ws-a", "blender", "scene"); code != want.code {
				t.Fatalf("submit code=%d want %d", code, want.code)
			}
			// The API server may still commit the claim, so an absent one proves nothing yet.
			h.gw.gcOnce(context.Background())
			dirs, _ := filepath.Glob(filepath.Join(h.dataDir, "run-*"))
			if len(dirs) != want.files {
				t.Fatalf("run directories=%v want %d", dirs, want.files)
			}
			if want.files == 0 {
				return
			}

			run := filepath.Base(dirs[0])
			h.mu.Lock()
			h.claimFault = ""
			h.mu.Unlock()
			for range 2 {
				h.wantRuns(t, "ws-a", runView{run, "blender", "Pending", ""})
				if code, body := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run); code != http.StatusOK || !strings.Contains(body, `"phase":"Pending"`) {
					t.Errorf("status of an unsettled run code=%d body=%s", code, body)
				}
				if code, _ := h.submit(t, "ws-a", "blender", "again"); code != http.StatusConflict {
					t.Fatalf("submit beside an unsettled run code=%d want 409", code)
				}
				h.start(t, "blender")
			}

			h.settle(t)
			h.gw.gcOnce(context.Background())
			if fault == "request lost" {
				h.wantNoFiles(t, run)
				h.mustSubmit(t, "ws-a", "blender", "again")
				return
			}
			h.wantRuns(t, "ws-a", runView{run, "blender", "Pending", ""})
			if code, body := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+run, nil, nil); code != http.StatusOK || string(body) != "scene" {
				t.Fatalf("input code=%d body=%q", code, body)
			}
			h.finishClusterRun(t, run, "png")
			h.gw.gcOnce(context.Background())
			h.wantOutput(t, "ws-a", run, "png")
		})
	}
}

func TestCanceledRunFreesItsSlotEvenIfItsClaimAppearsLate(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	deleted := h.mustSubmit(t, "ws-a", "blender", "x")
	h.mu.Lock()
	lateClaim := h.claims[deleted]
	h.mu.Unlock()
	h.expireClaim(deleted)
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+deleted); code != http.StatusNoContent {
		t.Fatalf("delete of an unsettled run code=%d want 204", code)
	}
	h.mu.Lock()
	h.claims[deleted] = lateClaim
	h.mu.Unlock()
	if code, _ := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+deleted, nil, nil); code != http.StatusNotFound {
		t.Errorf("deleted run's late worker code=%d want 404", code)
	}
	revoked := h.mustSubmit(t, "ws-a", "blender", "x")
	if h.hasClaim(deleted) {
		t.Error("the deleted run's late worker was kept")
	}

	h.setTools("ws-a", "")
	h.gw.gcOnce(context.Background())
	h.setTools("ws-a", "blender")
	h.wantRuns(t, "ws-a")
	h.mustSubmit(t, "ws-a", "blender", "x")
	h.gw.gcOnce(context.Background())
	h.wantNoFiles(t, revoked)
}

func TestOneUploadAtATimeWritesARunsOutput(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	clusterRun, deviceRun := h.mustSubmit(t, "ws-a", "blender", "x"), h.mustSubmit(t, "ws-a", "video-frame", "x")
	h.mustClaim(t, dev, deviceRun, "video-frame")

	for name, upload := range map[string]func(io.Reader) int{
		"worker": func(body io.Reader) int {
			code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+clusterRun, body, nil)
			return code
		},
		"device": func(body io.Reader) int {
			code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+deviceRun+"/output", dev.owner, dev.token, body)
			return code
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			first := make(chan int, 1)
			go func() { first <- upload(reader) }()
			_, _ = writer.Write([]byte("pn"))
			h.waitTransfers(t, 1)
			if code := upload(strings.NewReader("png")); code != http.StatusConflict {
				t.Errorf("second simultaneous upload code=%d want 409", code)
			}
			_, _ = writer.Write([]byte("g"))
			_ = writer.Close()
			if code := <-first; code != http.StatusNoContent {
				t.Errorf("first upload code=%d want 204", code)
			}
			for output, want := range map[string]int{"png": http.StatusNoContent, "jpg": http.StatusConflict} {
				if code := upload(strings.NewReader(output)); code != want {
					t.Errorf("later upload of %q code=%d want %d", output, code, want)
				}
			}
		})
	}
}

func TestFinishedWorkerFreesItsToolButAnActiveOneDoesNot(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	first := h.mustSubmit(t, "ws-a", "blender", "one")
	code, body := doReq(t, http.MethodPost, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", strings.NewReader("two"), nil)
	if code != http.StatusConflict || !strings.Contains(string(body), "sandbox-run delete "+first) {
		t.Fatalf("submit beside an active run code=%d body=%s", code, body)
	}
	if !h.hasClaim(first) {
		t.Fatal("a refused submission stopped the active run")
	}

	if code := h.putOutput(t, first, "png-1"); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	second := h.mustSubmit(t, "ws-a", "blender", "two")
	if h.hasClaim(first) || !h.hasClaim(second) {
		t.Fatalf("claims kept: finished=%t active=%t", h.hasClaim(first), h.hasClaim(second))
	}
	h.wantRuns(t, "ws-a", runView{first, "blender", "Succeeded", ""}, runView{second, "blender", "Pending", ""})

	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+first); code != http.StatusNoContent {
		t.Fatalf("delete of a reclaimed run code=%d want 204", code)
	}
	h.wantNoFiles(t, first)
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+first); code != http.StatusNotFound {
		t.Fatalf("deleted run code=%d want 404", code)
	}
}

func TestRepeatedOutputUploadIsAcceptedOnlyWhenIdentical(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	clusterRun, deviceRun := h.mustSubmit(t, "ws-a", "blender", "scene"), h.mustSubmit(t, "ws-a", "video-frame", "clip")
	h.mustClaim(t, dev, deviceRun, "video-frame")

	upload := func(output string, want int) {
		t.Helper()
		if code := h.putOutput(t, clusterRun, output); code != want {
			t.Errorf("worker upload of %q code=%d want %d", output, code, want)
		}
		if code, _ := h.runnerReq(t, dev, http.MethodPut, "/runs/"+deviceRun+"/output", output); code != want {
			t.Errorf("device upload of %q code=%d want %d", output, code, want)
		}
	}
	upload("png", http.StatusNoContent)
	upload("png", http.StatusNoContent)
	upload("jpg", http.StatusConflict)

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	repeated := make(chan int, 1)
	go func() {
		code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+clusterRun, reader, nil)
		repeated <- code
	}()
	_, _ = writer.Write([]byte("pn"))
	h.waitTransfers(t, 1)
	if spools, _ := filepath.Glob(filepath.Join(h.dataDir, "run-*", ".tmp-*")); len(spools) != 0 {
		t.Errorf("a repeated upload was spooled: %v", spools)
	}
	_, _ = writer.Write([]byte("g"))
	_ = writer.Close()
	if code := <-repeated; code != http.StatusNoContent {
		t.Errorf("streamed repeat code=%d want 204", code)
	}
	h.start(t, "blender")
	upload("png", http.StatusNoContent)
	upload("jpg", http.StatusConflict)
	h.wantOutput(t, "ws-a", clusterRun, "png")
	h.wantOutput(t, "ws-a", deviceRun, "png")
}

func TestDeviceResultSurvivesRestartAndAnAPIOutage(t *testing.T) {
	for _, suspended := range []bool{false, true} {
		t.Run(fmt.Sprintf("suspended=%t", suspended), func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			h.assign("ws-a", "blender", dev.id)
			run := h.mustSubmit(t, "ws-a", "blender", "scene")
			h.mustClaim(t, dev, run, "blender")
			h.replacePod("ws-a", "pod-replacement")
			h.gw.gcOnce(context.Background())
			setAPI := func(failPath string) {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.failPath = failPath
			}

			// Let the upload pass its first check, then fail the one made before it is published.
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			uploaded := make(chan int, 1)
			go func() {
				code, _ := h.deviceReq(t, http.MethodPut, "/api/runner/"+dev.id+"/runs/"+run+"/output", dev.owner, dev.token, reader)
				uploaded <- code
			}()
			_, _ = writer.Write([]byte("png"))
			h.waitTransfers(t, 1)
			setAPI(sandboxesPath)
			if suspended {
				h.annotate("ws-a", annotationSuspensionID, "during-the-outage")
			}
			_ = writer.Close()
			if code := <-uploaded; code != http.StatusNoContent {
				t.Fatalf("output during an API outage code=%d want 204", code)
			}
			h.gw.gcOnce(context.Background())
			setAPI("")

			for range 2 {
				h.wantStatus(t, "ws-a", run, "Running", "VerifyingOutput")
				if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+"/output"); code != http.StatusConflict {
					t.Fatalf("unverified output code=%d want 409", code)
				}
				h.age(func() {
					h.gw.deviceRuns[run].leaseUntil = time.Now().Add(-time.Hour)
					h.gw.deviceRuns[run].expiresAt = time.Now().Add(-time.Hour)
				})
				h.start(t, "blender")
			}
			if !suspended {
				if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+run+"/fail", ""); code != http.StatusConflict {
					t.Errorf("failing a stored output code=%d want 409", code)
				}
			}
			h.gw.gcOnce(context.Background())
			if suspended {
				h.wantNoFiles(t, run)
				h.wantRuns(t, "ws-a")
				return
			}

			h.wantStatus(t, "ws-a", run, "Succeeded", "Completed")
			h.start(t, "blender")
			setAPI(sandboxesPath)
			h.gw.gcOnce(context.Background())
			setAPI("")
			h.wantOutput(t, "ws-a", run, "png")
			h.wantRuns(t, "ws-a", runView{run, "blender", "Succeeded", ""})
			if code, _ := h.runnerReq(t, dev, http.MethodPost, "/next", ""); code != http.StatusNoContent {
				t.Fatalf("a finished run was offered again: code=%d", code)
			}
			h.mustClaim(t, dev, h.mustSubmit(t, "ws-a", "blender", "again"), "blender")

			if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
				t.Fatalf("delete code=%d want 204", code)
			}
			h.wantNoFiles(t, run)
		})
	}
}

func TestRunListShowsOnlyTheCallersGrantedRuns(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "video-frame")
	h.addOwnedWorkspace("ws-a", aliceLogin, "ardia,blender,video-frame")
	h.assign("ws-a", "video-frame", dev.id)
	h.addOwnedWorkspace("ws-sibling", aliceLogin, "blender")
	h.addOwnedWorkspace("ws-b", bobLogin, "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	_, _ = submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("x"))

	failed, active := h.mustSubmit(t, "ws-a", "blender", "x"), h.mustSubmit(t, "ws-a", "ardia", "x")
	bobRun := h.mustSubmit(t, "ws-b", "blender", "x")
	h.mu.Lock()
	h.podsJSON[failed] = `{"status":{"phase":"Failed"}}`
	h.podsJSON[active] = `{"status":{"phase":"Running"}}`
	h.mu.Unlock()
	deviceRun := h.mustSubmit(t, "ws-a", "video-frame", "x")
	h.mustClaim(t, dev, deviceRun, "video-frame")
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+deviceRun+"/fail", ""); code != http.StatusNoContent {
		t.Fatalf("fail code=%d want 204", code)
	}

	ardia := runView{active, "ardia", "Running", ""}
	h.wantRuns(t, "ws-a", runView{failed, "blender", "Failed", ""}, ardia, runView{deviceRun, "video-frame", "Failed", ""})
	h.wantRuns(t, "ws-b", runView{bobRun, "blender", "Pending", ""})
	h.wantRuns(t, "ws-sibling")
	h.setTools("ws-a", "ardia")
	h.wantRuns(t, "ws-a", ardia)

	if code, _ := doReq(t, http.MethodGet, h.agentSrv.URL+"/v1/runs", "tok-agent", nil, nil); code != http.StatusNotFound {
		t.Errorf("temporary sandboxes can list runs: code=%d", code)
	}
}

func TestOwnerLimitCountsActiveAndUploadingRuns(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	accepted := 0
	for i := range maxStoredBytesPerOwner/maxFileBytes + 1 {
		name := fmt.Sprintf("ws%d", i)
		h.addOwnedWorkspace(name, aliceLogin, "blender")
		if code, _ := h.submit(t, name, "blender", "x"); code == http.StatusAccepted {
			accepted++
		} else if code != http.StatusInsufficientStorage {
			t.Fatalf("submit code=%d", code)
		}
	}
	// Each one-byte input still reserves a full output, and admission also reserves a full input.
	if want := (maxStoredBytesPerOwner-2*maxFileBytes)/(maxFileBytes+1) + 1; accepted != want {
		t.Fatalf("one owner got %d concurrent runs, want %d", accepted, want)
	}
	h.addOwnedWorkspace("ws-b", bobLogin, "blender")
	h.mustSubmit(t, "ws-b", "blender", "x")

	h = newRunTestHarness(t, "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.addOwnedWorkspace("ws-sibling", aliceLogin, "blender")
	finished := h.mustSubmit(t, "ws-a", "blender", "x")
	h.finishClusterRun(t, finished, "png")
	if err := os.Truncate(filepath.Join(h.dataDir, finished, "output"), maxStoredBytesPerOwner-4*maxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	uploaded := make(chan int, 1)
	go func() {
		code, _ := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", reader)
		uploaded <- code
	}()
	_, _ = writer.Write([]byte("x"))
	h.waitTransfers(t, 1)
	if code, _ := h.submit(t, "ws-sibling", "blender", "x"); code != http.StatusInsufficientStorage {
		t.Errorf("submit beside an unfinished upload code=%d want 507", code)
	}
	_ = writer.Close()
	if code := <-uploaded; code != http.StatusAccepted {
		t.Fatalf("admitted upload code=%d want 202", code)
	}
}

func TestFullStorageRefusesRunsAndKeepsResults(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.addOwnedWorkspace("ws-sibling", aliceLogin, "blender")
	h.addOwnedWorkspace("ws-b", bobLogin, "blender")
	run := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.finishClusterRun(t, run, "png")

	// Sparse files stand in for real results.
	resize := func(size int64) {
		t.Helper()
		if err := os.Truncate(filepath.Join(h.dataDir, run, "output"), size); err != nil {
			t.Fatal(err)
		}
	}
	wantSubmit := func(workspace string, want int) {
		t.Helper()
		code, next := h.submit(t, workspace, "blender", "x")
		if code != want {
			t.Fatalf("submit from %s code=%d want %d", workspace, code, want)
		}
		if code == http.StatusAccepted {
			if code, _ := h.workspaceReq(t, workspace, http.MethodDelete, "runs/"+next); code != http.StatusNoContent {
				t.Fatalf("delete code=%d want 204", code)
			}
		}
	}

	resize(maxStoredBytesPerOwner - 2*maxFileBytes)
	wantSubmit("ws-sibling", http.StatusAccepted)
	resize(maxStoredBytesPerOwner - 2*maxFileBytes + 1)
	wantSubmit("ws-sibling", http.StatusInsufficientStorage)
	wantSubmit("ws-b", http.StatusAccepted)
	resize(maxStoredBytes - 2*maxFileBytes + 1)
	wantSubmit("ws-b", http.StatusInsufficientStorage)
	resize(maxStoredBytes - 2*maxFileBytes)
	wantSubmit("ws-b", http.StatusAccepted)

	resize(3)
	for i := range maxStoredRunsPerOwner - 1 {
		if err := os.CopyFS(filepath.Join(h.dataDir, fmt.Sprintf("run-copy%d", i)), os.DirFS(filepath.Join(h.dataDir, run))); err != nil {
			t.Fatal(err)
		}
	}
	wantSubmit("ws-sibling", http.StatusInsufficientStorage)
	h.gw.gcOnce(context.Background())
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/run-copy0"); code != http.StatusNoContent {
		t.Fatalf("delete code=%d want 204", code)
	}
	wantSubmit("ws-sibling", http.StatusAccepted)
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run+"/output"); code != http.StatusOK {
		t.Fatalf("full storage lost a result: code=%d", code)
	}
}

func TestCanceledRunsReserveNoStorage(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	h.addOwnedWorkspace("ws-b", bobLogin, "blender")
	var canceled []string
	for i := range maxStoredBytes / (2 * maxFileBytes) {
		h.annotate("ws-a", annotationSuspensionID, fmt.Sprintf("suspension-%d", i))
		canceled = append(canceled, h.mustSubmit(t, "ws-a", "blender", "x"))
	}
	h.annotate("ws-a", annotationSuspensionID, "last")
	h.gw.gcOnce(context.Background())
	for _, run := range canceled {
		if h.hasClaim(run) {
			t.Fatalf("stale run %s kept its worker", run)
		}
	}
	h.mustSubmit(t, "ws-a", "blender", "x")
	h.mustSubmit(t, "ws-b", "blender", "x")
}

func TestLostClaimReplyKeepsATemporarySandboxRun(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	h.claimFault = "reply lost"
	submit := func() (int, string) {
		code, body := doReq(t, http.MethodPost, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("scene"), nil)
		return code, string(body)
	}
	code, reply := submit()
	h.mu.Lock()
	h.claimFault = ""
	run := ""
	for name := range h.created {
		run = name
	}
	lateClaim := h.claims[run]
	h.mu.Unlock()
	if code != http.StatusBadGateway || !strings.Contains(reply, "sandbox-run status "+run) {
		t.Fatalf("submit with a lost reply code=%d body=%s want %s named", code, reply, run)
	}

	h.expireClaim(run)
	h.gw.gcOnce(context.Background())
	h.mu.Lock()
	h.claims[run] = lateClaim
	h.mu.Unlock()
	if code, conflict := submit(); code != http.StatusConflict || !strings.Contains(conflict, "sandbox-run delete "+run) {
		t.Errorf("submit beside the recovered run code=%d body=%s", code, conflict)
	}
	if code, body := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+run, nil, nil); code != http.StatusOK || string(body) != "scene" {
		t.Errorf("input code=%d body=%q", code, body)
	}

	h.expireClaim(run)
	h.settle(t)
	h.gw.gcOnce(context.Background())
	h.wantNoFiles(t, run)
}

func TestStoredOutputOutranksAFailedTemporaryWorker(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addParent("agent", "sandbox", "blender", time.Hour)
	_, run := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("scene"))
	get := func(path string) (int, string) {
		code, body := doReq(t, http.MethodGet, h.agentSrv.URL+"/v1/runs/"+run+path, "tok-agent", nil, nil)
		return code, strings.TrimSpace(string(body))
	}

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	uploaded := make(chan int, 1)
	go func() {
		code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, reader, nil)
		uploaded <- code
	}()
	_, _ = writer.Write([]byte("png"))
	h.waitTransfers(t, 1)
	failWorker(h, run)
	if code, body := get(""); code != http.StatusOK || !strings.Contains(body, `"phase":"Running"`) {
		t.Errorf("status during the upload code=%d body=%s want Running", code, body)
	}
	_ = writer.Close()
	if code := <-uploaded; code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}
	if code, body := get(""); code != http.StatusOK || body != clusterSucceeded {
		t.Errorf("status code=%d body=%s want %s", code, body, clusterSucceeded)
	}
	if code, body := get("/output"); code != http.StatusOK || body != "png" {
		t.Errorf("output code=%d body=%q", code, body)
	}
}

func TestOutputStoredDuringAStatusLookupOutranksTheWorkersEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		managed    bool
		lookupPath string
		end        func(h *runTestHarness, run string)
	}{
		"workspace worker failed": {true, podsPath, failWorker},
		"temporary worker failed": {false, podsPath, failWorker},
		"workspace claim expired": {true, sandboxClaimsPath, (*runTestHarness).expireClaim},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			var heldPath atomic.Value
			heldPath.Store("")
			h.kubeSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && heldPath.CompareAndSwap(r.URL.Path, "") {
					run := filepath.Base(r.URL.Path)
					if code := h.putOutput(t, run, "png"); code != http.StatusNoContent {
						t.Errorf("output during the lookup code=%d want 204", code)
					}
					tc.end(h, run)
				}
				h.serveKube(w, r)
			})
			h.addWorkspace("ws-a", "blender")
			h.addParent("agent", "sandbox", "blender", time.Hour)
			url, token := h.agentSrv.URL, "tok-agent"
			if tc.managed {
				url, token = h.workspaceSrv.URL, "runs-ws-a"
			}
			_, run := submitRun(t, url+"/v1/runs/blender", token, strings.NewReader("scene"))

			heldPath.Store(tc.lookupPath + "/" + run)
			if code, body := doReq(t, http.MethodGet, url+"/v1/runs/"+run, token, nil, nil); code != http.StatusOK || strings.TrimSpace(string(body)) != clusterSucceeded {
				t.Errorf("status code=%d body=%s want %s", code, body, clusterSucceeded)
			}
			if heldPath.Load() != "" {
				t.Error("the status never looked up the worker")
			}
		})
	}
}

func TestCompleteOutputOutlivesItsWorkerButNotItsRun(t *testing.T) {
	for name, tc := range map[string]struct {
		during     func(t *testing.T, h *runTestHarness, run string)
		wantStatus int
	}{
		"worker failed": {func(_ *testing.T, h *runTestHarness, run string) { failWorker(h, run) }, http.StatusOK},
		"claim expired": {func(t *testing.T, h *runTestHarness, run string) {
			h.expireClaim(run)
			h.settle(t)
		}, http.StatusOK},
		"deleted": {func(t *testing.T, h *runTestHarness, run string) {
			if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
				t.Errorf("delete code=%d want 204", code)
			}
		}, http.StatusNotFound},
		"suspended": {func(_ *testing.T, h *runTestHarness, _ string) {
			h.annotate("ws-a", annotationSuspensionID, "during-publication")
		}, http.StatusNotFound},
		"revoked": {func(_ *testing.T, h *runTestHarness, _ string) { h.setTools("ws-a", "") }, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			holdNextLookup := h.interceptLookups(t)
			hungUp := make(chan struct{})
			worker := h.workSrv.Config.Handler
			h.workSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				context.AfterFunc(r.Context(), func() { close(hungUp) })
				worker.ServeHTTP(w, r)
			})
			h.addWorkspace("ws-a", "blender")
			run := h.mustSubmit(t, "ws-a", "blender", "scene")

			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, h.workSrv.URL+"/output", reader)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer tok-"+run)
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_ = resp.Body.Close()
				}
			}()
			_, _ = writer.Write([]byte("png"))
			h.waitTransfers(t, 1)
			publishing, publish := holdNextLookup()
			_ = writer.Close()
			waitFor(t, publishing)
			hangUp()
			<-hungUp

			tc.during(t, h, run)
			h.gw.gcOnce(context.Background())
			if tc.wantStatus == http.StatusOK {
				h.wantStatus(t, "ws-a", run, "Running", "VerifyingOutput")
			} else if code, body := h.workspaceReq(t, "ws-a", http.MethodGet, "runs/"+run); code != tc.wantStatus {
				t.Errorf("status of an ended run code=%d body=%s want %d", code, body, tc.wantStatus)
			}
			publish()
			h.waitTransfers(t, 0)
			h.gw.gcOnce(context.Background())
			if tc.wantStatus == http.StatusOK {
				h.wantOutput(t, "ws-a", run, "png")
			} else {
				h.wantNoFiles(t, run)
			}
		})
	}
}

func failWorker(h *runTestHarness, run string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.podsJSON[run] = `{"status":{"phase":"Failed","containerStatuses":[{"state":{"terminated":{"exitCode":52,"reason":"Error"}}}]}}`
}

func TestDeleteCannotOvertakeASubmission(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	type result struct {
		code int
		run  string
	}
	submitted := make(chan result, 1)
	go func() {
		code, run := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", reader)
		submitted <- result{code, run}
	}()
	_, _ = writer.Write([]byte("scene"))
	h.waitTransfers(t, 1)
	dirs, _ := filepath.Glob(filepath.Join(h.dataDir, "run-*"))
	if len(dirs) != 1 {
		t.Fatalf("run directories=%v want 1", dirs)
	}
	run := filepath.Base(dirs[0])
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusConflict {
		t.Errorf("delete during the submission code=%d want 409", code)
	}
	_ = writer.Close()
	if got := <-submitted; got != (result{http.StatusAccepted, run}) {
		t.Fatalf("submission=%v want 202 for %s", got, run)
	}
	h.wantRuns(t, "ws-a", runView{run, "blender", "Pending", ""})
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
		t.Errorf("delete after the submission code=%d want 204", code)
	}
}

func TestSuspensionHidesAnUnsettledRun(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	h.claimFault = "request lost"
	if code, _ := h.submit(t, "ws-a", "blender", "x"); code != http.StatusBadGateway {
		t.Fatalf("submit code=%d want 502", code)
	}
	h.mu.Lock()
	h.claimFault = ""
	h.mu.Unlock()
	h.annotate("ws-a", annotationSuspensionID, "later")
	h.wantRuns(t, "ws-a")
	next := h.mustSubmit(t, "ws-a", "blender", "x")
	h.wantRuns(t, "ws-a", runView{next, "blender", "Pending", ""})
}

func TestConflictExplainsWhatHoldsTheTool(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairOnline(t, aliceLogin, "render-box", "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	wantConflict := func(want string) {
		t.Helper()
		code, body := doReq(t, http.MethodPost, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", strings.NewReader("x"), nil)
		if code != http.StatusConflict || !strings.Contains(string(body), want) {
			t.Errorf("submit code=%d body=%s want 409 with %q", code, body, want)
		}
	}
	remove := func(run string) {
		t.Helper()
		if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusNoContent {
			t.Fatalf("delete code=%d want 204", code)
		}
	}

	clusterRun := h.mustSubmit(t, "ws-a", "blender", "x")
	h.assign("ws-a", "blender", dev.id)
	h.wantRuns(t, "ws-a")
	wantConflict(clusterRun + " started under the tool's previous assignment")
	remove(clusterRun)

	deviceRun := h.mustSubmit(t, "ws-a", "blender", "x")
	h.annotate("ws-a", annotationDeviceByTool, "{}")
	wantConflict(deviceRun + " started under the tool's previous assignment")
	remove(deviceRun)

	stopping := h.mustSubmit(t, "ws-a", "blender", "x")
	h.mu.Lock()
	claim := h.claims[stopping]
	claim.Metadata.DeletionTimestamp = "2026-01-01T00:00:00Z"
	h.mu.Unlock()
	remove(stopping)
	h.mu.Lock()
	h.claims[stopping] = claim
	h.mu.Unlock()
	wantConflict(stopping + " is still stopping")
}

func TestUnsettledTemporaryRunBlocksARetryAndExpires(t *testing.T) {
	h := newRunTestHarness(t, "ardia", "blender")
	h.addParent("agent", "sandbox", "ardia,blender", time.Hour)
	h.addParent("other", "sandbox", "blender", time.Hour)
	h.claimFault = "reply lost"
	if code, _ := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("scene")); code != http.StatusBadGateway {
		t.Fatalf("submit with a lost reply code=%d want 502", code)
	}
	dirs, _ := filepath.Glob(filepath.Join(h.dataDir, "run-*"))
	if len(dirs) != 1 {
		t.Fatalf("run directories=%v want 1", dirs)
	}
	run := filepath.Base(dirs[0])
	h.mu.Lock()
	h.claimFault = ""
	lateClaim := h.claims[run]
	h.mu.Unlock()
	h.expireClaim(run)
	wantStatus := func(token string, wantCode int, wantBody string) {
		t.Helper()
		code, body := doReq(t, http.MethodGet, h.agentSrv.URL+"/v1/runs/"+run, token, nil, nil)
		if code != wantCode || !strings.Contains(string(body), wantBody) {
			t.Errorf("status for %s code=%d body=%s want %d %s", token, code, body, wantCode, wantBody)
		}
	}

	for range 2 {
		h.gw.gcOnce(context.Background())
		wantStatus("tok-agent", http.StatusOK, `"phase":"Pending"`)
		wantStatus("tok-other", http.StatusForbidden, "not owned by this sandbox claim")
		for _, tool := range []string{"ardia", "blender"} {
			code, body := doReq(t, http.MethodPost, h.agentSrv.URL+"/v1/runs/"+tool, "tok-agent", strings.NewReader("again"), nil)
			if code != http.StatusConflict || !strings.Contains(string(body), run) {
				t.Fatalf("%s retry code=%d body=%s want 409 naming %s", tool, code, body, run)
			}
		}
		h.start(t, "ardia", "blender")
	}

	h.mu.Lock()
	h.claims[run] = lateClaim
	parent := h.claims["agent"]
	delete(h.claims, "agent")
	h.mu.Unlock()
	wantStatus("tok-agent", http.StatusForbidden, "")
	if code, _ := doReq(t, http.MethodGet, h.workSrv.URL+"/input", "tok-"+run, nil, nil); code != http.StatusForbidden {
		t.Errorf("worker input without its parent code=%d want 403", code)
	}
	h.mu.Lock()
	h.claims["agent"] = parent
	h.mu.Unlock()

	h.finishClusterRun(t, run, "png")
	wantStatus("tok-agent", http.StatusNotFound, "")
	h.gw.gcOnce(context.Background())
	h.wantNoFiles(t, run)
	if code, _ := submitRun(t, h.agentSrv.URL+"/v1/runs/blender", "tok-agent", strings.NewReader("next")); code != http.StatusAccepted {
		t.Errorf("submit after the run expired code=%d want 202", code)
	}
}

func TestRunLimitCountsEmptyResultsButNotCanceledRuns(t *testing.T) {
	for name, want := range map[string]int{"canceled": http.StatusAccepted, "empty result": http.StatusInsufficientStorage} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			run := h.mustSubmit(t, "ws-a", "blender", "x")
			if name == "canceled" {
				h.annotate("ws-a", annotationSuspensionID, "later")
				h.gw.gcOnce(context.Background())
			} else {
				h.finishClusterRun(t, run, "")
			}
			for i := range maxStoredRunsPerOwner - 1 {
				if err := os.CopyFS(filepath.Join(h.dataDir, fmt.Sprintf("run-copy%d", i)), os.DirFS(filepath.Join(h.dataDir, run))); err != nil {
					t.Fatal(err)
				}
			}
			if code, _ := h.submit(t, "ws-a", "blender", "x"); code != want {
				t.Errorf("submit code=%d want %d", code, want)
			}
		})
	}
}

func TestEndedRunReservesAnOutputStillUploading(t *testing.T) {
	for name, want := range map[string]int{"suspended": http.StatusForbidden, "revoked, then granted again": http.StatusNotFound, "deleted": http.StatusNotFound} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			h.addOwnedWorkspace("ws-sibling", aliceLogin, "blender")
			finished := h.mustSubmit(t, "ws-a", "blender", "x")
			h.finishClusterRun(t, finished, "png")
			ended := h.mustSubmit(t, "ws-a", "blender", "x")
			h.start(t, "blender")
			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			uploaded := make(chan int, 1)
			go func() {
				code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+ended, reader, nil)
				uploaded <- code
			}()
			_, _ = writer.Write([]byte("pn"))
			h.waitTransfers(t, 1)
			switch name {
			case "suspended":
				h.annotate("ws-a", annotationSuspensionID, "during-upload")
			case "deleted":
				if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+ended); code != http.StatusNoContent {
					t.Fatalf("delete code=%d want 204", code)
				}
			default:
				h.setTools("ws-a", "")
			}
			h.gw.gcOnce(context.Background())
			h.setTools("ws-a", "blender")
			h.gw.gcOnce(context.Background())

			// The sparse result leaves room for a new run, but not beside a full upload.
			if err := os.Truncate(filepath.Join(h.dataDir, finished, "output"), maxStoredBytesPerOwner-3*maxFileBytes+1); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if code, _ := h.submit(t, "ws-sibling", "blender", "x"); code != http.StatusInsufficientStorage {
					t.Errorf("submit beside the ended run's upload code=%d want 507", code)
				}
			}
			_ = writer.Close()
			if code := <-uploaded; code != want {
				t.Errorf("ended run's upload code=%d want %d", code, want)
			}
			h.mustSubmit(t, "ws-sibling", "blender", "x")
			h.gw.gcOnce(context.Background())
			h.wantNoFiles(t, ended)
		})
	}
}

func TestDeleteWaitsForAnUnconfirmedClaim(t *testing.T) {
	for _, managed := range []bool{true, false} {
		for _, appears := range []bool{true, false} {
			t.Run(fmt.Sprintf("managed=%t,appears=%t", managed, appears), func(t *testing.T) {
				h := newRunTestHarness(t, "blender")
				h.addWorkspace("ws-a", "blender")
				h.addParent("agent", "sandbox", "blender", time.Hour)
				request := func(method, path string) int {
					url, token := h.agentSrv.URL, "tok-agent"
					if managed {
						url, token = h.workspaceSrv.URL, "runs-ws-a"
					}
					code, _ := doReq(t, method, url+"/v1/runs/"+path, token, strings.NewReader("scene"), nil)
					return code
				}
				h.claimFault = "reply lost"
				if code := request(http.MethodPost, "blender"); code != http.StatusBadGateway {
					t.Fatalf("submit with a lost reply code=%d want 502", code)
				}
				h.mu.Lock()
				h.claimFault = ""
				var run string
				for name := range h.created {
					run = name
				}
				lateClaim := h.claims[run]
				h.mu.Unlock()
				h.expireClaim(run)
				h.start(t, "blender")

				if code := request(http.MethodDelete, run); code != http.StatusConflict {
					t.Errorf("delete before the claim appears code=%d want 409", code)
				}
				if appears {
					h.mu.Lock()
					h.claims[run] = lateClaim
					h.mu.Unlock()
				} else {
					h.settle(t)
				}
				if code := request(http.MethodDelete, run); code != http.StatusNoContent {
					t.Errorf("later delete code=%d want 204", code)
				}
				h.wantNoFiles(t, run)
				if h.hasClaim(run) {
					t.Error("the deleted run kept its worker")
				}
				if code := request(http.MethodPost, "blender"); code != http.StatusAccepted {
					t.Errorf("submit after the delete code=%d want 202", code)
				}
			})
		}
	}
}

func TestSettlingStartsWhenTheClaimIsRequested(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.addWorkspace("ws-a", "blender")
	h.claimFault = "request lost"
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	submitted := make(chan int, 1)
	go func() {
		code, _ := submitRun(t, h.workspaceSrv.URL+"/v1/runs/blender", "runs-ws-a", reader)
		submitted <- code
	}()
	_, _ = writer.Write([]byte("scene"))

	var upload string
	for deadline := time.Now().Add(5 * time.Second); upload == ""; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the uploaded bytes")
		}
		uploads, _ := filepath.Glob(filepath.Join(h.dataDir, "run-*", ".tmp-*"))
		if len(uploads) == 1 {
			if info, err := os.Stat(uploads[0]); err == nil && info.Size() == int64(len("scene")) {
				upload = uploads[0]
			}
		}
	}
	if err := os.Chtimes(upload, time.Time{}, time.Now().Add(-2*claimSettleTime)); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	if code := <-submitted; code != http.StatusBadGateway {
		t.Fatalf("submit code=%d want 502", code)
	}

	run := filepath.Base(filepath.Dir(upload))
	h.gw.gcOnce(context.Background())
	h.wantRuns(t, "ws-a", runView{run, "blender", "Pending", ""})
	if code, _ := h.workspaceReq(t, "ws-a", http.MethodDelete, "runs/"+run); code != http.StatusConflict {
		t.Errorf("delete of an unsettled run code=%d want 409", code)
	}
}

// startHeldGC starts a gc pass that waits for release after choosing its candidates. It must precede any request.
func (h *runTestHarness) startHeldGC(t *testing.T) func(during func()) {
	t.Helper()
	listing, release := make(chan struct{}, 1), make(chan struct{})
	h.kubeSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("labelSelector") == labelParentUID {
			listing <- struct{}{}
			<-release
		}
		h.serveKube(w, r)
	})
	return func(during func()) {
		done := make(chan struct{})
		go func() { defer close(done); h.gw.gcOnce(context.Background()) }()
		<-listing
		during()
		close(release)
		<-done
	}
}

func TestGCThatBeganBeforeAnUploadSparesIt(t *testing.T) {
	for name, want := range map[string]int{"replaced": http.StatusForbidden, "worker expired": http.StatusNoContent} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			holdGC := h.startHeldGC(t)
			h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
			h.addOwnedWorkspace("ws-sibling", aliceLogin, "blender")
			finished := h.mustSubmit(t, "ws-a", "blender", "x")
			h.finishClusterRun(t, finished, "png")
			run := h.mustSubmit(t, "ws-a", "blender", "x")
			h.start(t, "blender")

			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			uploaded := make(chan int, 1)
			holdGC(func() {
				go func() {
					code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+run, reader, nil)
					uploaded <- code
				}()
				_, _ = writer.Write([]byte("late"))
				h.waitTransfers(t, 1)
				if name == "replaced" {
					h.annotate("ws-a", annotationSuspensionID, "during-upload")
					h.mustSubmit(t, "ws-a", "blender", "x")
				} else {
					h.expireClaim(run)
					h.settle(t)
				}
			})

			if name == "replaced" {
				// Room for one more run beside the result and the replacement, but not beside the upload too.
				if err := os.Truncate(filepath.Join(h.dataDir, finished, "output"), maxStoredBytesPerOwner-4*maxFileBytes); err != nil {
					t.Fatal(err)
				}
				if code, _ := h.submit(t, "ws-sibling", "blender", "x"); code != http.StatusInsufficientStorage {
					t.Errorf("submit beside the replaced run's upload code=%d want 507", code)
				}
			}
			_ = writer.Close()
			if code := <-uploaded; code != want {
				t.Fatalf("upload code=%d want %d", code, want)
			}
			if name == "replaced" {
				h.mustSubmit(t, "ws-sibling", "blender", "x")
				return
			}
			h.wantOutput(t, "ws-a", run, "late")
		})
	}
}
