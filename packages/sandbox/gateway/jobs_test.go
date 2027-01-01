package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	commandWaiting = `{"phase":"Pending","initContainerStatuses":[{"name":"fetch","state":{"running":{"startedAt":"2026-01-02T03:04:04Z"}}},{"name":"command","state":{"waiting":{"reason":"PodInitializing"}}}],"containerStatuses":[{"name":"sandbox","state":{"waiting":{"reason":"PodInitializing"}}}]}`
	commandRunning = `{"phase":"Pending","initContainerStatuses":[{"name":"fetch","state":{"terminated":{"exitCode":0,"reason":"Completed","startedAt":"2026-01-02T03:04:04Z"}}},{"name":"command","state":{"running":{"startedAt":"2026-01-02T03:04:05Z"}}}],"containerStatuses":[{"name":"sandbox","state":{"waiting":{"reason":"PodInitializing"}}}]}`
	commandEnded   = `{"phase":"Running","initContainerStatuses":[{"name":"fetch","state":{"terminated":{"exitCode":0,"reason":"Completed","startedAt":"2026-01-02T03:04:04Z"}}},{"name":"command","state":{"terminated":{"exitCode":0,"reason":"Completed","startedAt":"2026-01-02T03:04:05Z"}}}],"containerStatuses":[{"name":"sandbox","state":{"running":{"startedAt":"2026-01-02T03:04:06Z"}}}]}`
)

func jobKey(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:16])
}

func (h *runTestHarness) jobReq(t *testing.T, owner, method, path string, body io.Reader, headers map[string]string) (int, string) {
	t.Helper()
	all := map[string]string{"Content-Type": "application/octet-stream"}
	if owner != "" {
		all[identityHeader] = owner
	}
	for name, value := range headers {
		all[name] = value
	}
	code, data := doReq(t, method, h.deviceSrv.URL+"/api/jobs"+path, "", body, all)
	return code, strings.TrimSpace(string(data))
}

func (h *runTestHarness) submitJob(t *testing.T, owner, tool, key, target, input string) (int, jobView) {
	t.Helper()
	code, body := h.jobReq(t, owner, http.MethodPost, "/"+tool, strings.NewReader(input), map[string]string{"Idempotency-Key": jobKey(key), "X-Compute-Target": target})
	var view jobView
	_ = json.Unmarshal([]byte(body), &view)
	return code, view
}

func (h *runTestHarness) mustSubmitJob(t *testing.T, owner, tool, key, target string) string {
	t.Helper()
	code, view := h.submitJob(t, owner, tool, key, target, "input of "+key)
	if code != http.StatusAccepted || view.Phase != phasePending {
		t.Fatalf("submit %s code=%d job=%+v want 202 and Pending", key, code, view)
	}
	return view.Name
}

func (h *runTestHarness) wantJob(t *testing.T, owner, name, phase, reason string) jobView {
	t.Helper()
	code, body := h.jobReq(t, owner, http.MethodGet, "/"+name, nil, nil)
	var view jobView
	if err := json.Unmarshal([]byte(body), &view); code != http.StatusOK || err != nil || view.Phase != phase || view.Reason != reason {
		t.Fatalf("job code=%d body=%s want %s %q", code, body, phase, reason)
	}
	return view
}

func (h *runTestHarness) wantJobCode(t *testing.T, want int, owner, method, path string) string {
	t.Helper()
	code, body := h.jobReq(t, owner, method, path, nil, nil)
	if code != want {
		t.Fatalf("%s %s code=%d want %d body=%s", method, path, code, want, body)
	}
	return body
}

func (h *runTestHarness) workerReq(t *testing.T, job, method, path, body string, exitCode string) (int, string) {
	t.Helper()
	headers := map[string]string{}
	if exitCode != "" {
		headers["X-Compute-Exit-Code"] = exitCode
	}
	code, data := doReq(t, method, h.workSrv.URL+path, "tok-"+job, strings.NewReader(body), headers)
	return code, strings.TrimSpace(string(data))
}

func (h *runTestHarness) wantWorker(t *testing.T, want int, job, method, path, body, exitCode string) {
	t.Helper()
	if code, got := h.workerReq(t, job, method, path, body, exitCode); code != want {
		t.Fatalf("worker %s %s code=%d want %d body=%s", method, path, code, want, got)
	}
}

func (h *runTestHarness) setWorkerPod(job, uid, status string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.podsJSON[job] = fmt.Sprintf(`{"metadata":{"uid":%q,"ownerReferences":[{"kind":"Sandbox","controller":true,"name":%q,"uid":"sbx-%s"}]},"status":%s}`, uid, job, job, status)
}

func (h *runTestHarness) editClaim(name string, edit func(*sandboxClaim)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	claim := h.claims[name]
	edit(&claim)
	h.claims[name] = claim
}

func replaceClaim(claim *sandboxClaim) { claim.Metadata.UID = "uid-imposter" }

func (h *runTestHarness) setFault(failPath, claimFault string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failPath, h.claimFault = failPath, claimFault
}

func (h *runTestHarness) countCreated() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.created)
}

func TestCommandJobLifecycle(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	code, view := h.submitJob(t, aliceLogin, commandTool, "first", "", "tar with a secret")
	if code != http.StatusAccepted || view.Phase != phasePending || view.Target != targetCluster || view.InputBytes != 17 ||
		view.Deadline.Sub(view.SubmittedAt) != 45*time.Minute || !view.StartedAt.IsZero() {
		t.Fatalf("submit code=%d job=%+v", code, view)
	}
	job := view.Name
	h.mu.Lock()
	claim := h.created[job]
	h.mu.Unlock()
	want := map[string]any{
		"apiVersion": "extensions.agents.x-k8s.io/v1beta1", "kind": "SandboxClaim",
		"metadata": map[string]any{"name": job, "namespace": "sandbox"},
		"spec": map[string]any{
			"warmPoolRef": map[string]any{"name": "sandbox-command"},
			"lifecycle": map[string]any{
				"shutdownTime": view.Deadline.Add(time.Second).Format(time.RFC3339), "shutdownPolicy": "Delete", "ttlSecondsAfterFinished": 300.0,
			},
		},
	}
	if !reflect.DeepEqual(claim, want) {
		t.Fatalf("claim=%v want %v", claim, want)
	}

	if code, input := h.workerReq(t, job, http.MethodGet, "/input", "", ""); code != http.StatusOK || input != "tar with a secret" {
		t.Fatalf("input code=%d body=%q", code, input)
	}
	h.setWorkerPod(job, "pod-"+job, commandWaiting)
	h.gw.checkJobs(context.Background())
	if view := h.wantJob(t, aliceLogin, job, phasePending, "PodInitializing"); !view.StartedAt.IsZero() {
		t.Fatalf("a waiting command has a start time: %+v", view)
	}
	h.setWorkerPod(job, "pod-"+job, commandRunning)
	h.gw.checkJobs(context.Background())
	if view := h.wantJob(t, aliceLogin, job, phaseRunning, ""); view.StartedAt.Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
		t.Fatalf("startedAt=%s want the command container's", view.StartedAt)
	}

	h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/output", "result", "")
	for _, exitCode := range []string{"", "-1", "256", "x"} {
		h.wantWorker(t, http.StatusBadRequest, job, http.MethodPut, "/logs", "ok", exitCode)
	}
	h.wantWorker(t, http.StatusRequestEntityTooLarge, job, http.MethodPut, "/logs", strings.Repeat("x", maxLogBytes+1), "0")
	for range 2 {
		h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/logs", "", "0")
	}
	if view := h.wantJob(t, aliceLogin, job, phaseRunning, ""); view.ExitCode != nil {
		t.Fatalf("a job without its output reports exit code %d", *view.ExitCode)
	}
	h.wantJobCode(t, http.StatusConflict, aliceLogin, http.MethodGet, "/"+job+"/output")
	for range 2 {
		h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/output", "", "")
	}
	h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/output", "other", "")

	h.expireClaim(job)
	h.start(t, commandTool)
	h.gw.gcOnce(context.Background())
	h.gw.checkJobs(context.Background())
	code, body := h.jobReq(t, aliceLogin, http.MethodGet, "/"+job, nil, nil)
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); code != http.StatusOK || err != nil {
		t.Fatalf("job after restart code=%d body=%s", code, body)
	}
	emptySHA256 := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	for name, value := range map[string]any{
		"name": job, "tool": commandTool, "phase": "Succeeded", "target": "cluster", "inputBytes": 17.0, "exitCode": 0.0,
		"reason": "Completed", "startedAt": "2026-01-02T03:04:05Z", "outputBytes": 0.0, "outputSHA256": emptySHA256,
	} {
		if raw[name] != value {
			t.Errorf("%s=%v want %v in %s", name, raw[name], value, body)
		}
	}
	for _, name := range []string{"submittedAt", "deadline", "finishedAt"} {
		if text, _ := raw[name].(string); !strings.HasSuffix(text, "Z") {
			t.Errorf("%s=%v want a UTC time", name, raw[name])
		}
	}
	if len(raw) != 13 {
		t.Errorf("job has undocumented fields: %s", body)
	}
	if output := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "/"+job+"/output"); output != "" {
		t.Fatalf("output=%q want an empty file", output)
	}

	h.wantJobCode(t, http.StatusNoContent, aliceLogin, http.MethodDelete, "/"+job)
	h.wantNoFiles(t, job)
	h.wantJobCode(t, http.StatusNotFound, aliceLogin, http.MethodGet, "/"+job)
	h.start(t, commandTool)
	if body := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, ""); body != `{"jobs":[]}` {
		t.Fatalf("jobs after delete and restart: %s", body)
	}
	for _, private := range []string{aliceLogin, "secret", jobKey("first")} {
		if strings.Contains(logged.String(), private) {
			t.Errorf("the gateway logged %q", private)
		}
	}
}

func TestFailedCommandKeepsItsLogs(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	job := h.mustSubmitJob(t, aliceLogin, commandTool, "failing", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	h.setWorkerPod(job, "pod-"+job, commandEnded)
	for range 2 {
		h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/logs", "1 test failed", "3")
	}
	h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/logs", "all tests passed", "0")
	h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/output", "result", "")

	h.expireClaim(job)
	h.start(t, commandTool)
	h.gw.gcOnce(context.Background())
	h.gw.checkJobs(context.Background())
	view := h.wantJob(t, aliceLogin, job, phaseFailed, "CommandFailed")
	if view.ExitCode == nil || *view.ExitCode != 3 || view.OutputBytes != nil || view.FinishedAt.IsZero() ||
		view.StartedAt.Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
		t.Fatalf("job=%+v", view)
	}
	if logs := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "/"+job+"/logs"); logs != "1 test failed" {
		t.Fatalf("logs=%q", logs)
	}
	h.wantJobCode(t, http.StatusConflict, aliceLogin, http.MethodGet, "/"+job+"/output")
	next := h.mustSubmitJob(t, aliceLogin, commandTool, "next", "")
	var list struct{ Jobs []jobView }
	if err := json.Unmarshal([]byte(h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "")), &list, json.MatchCaseInsensitiveNames(true)); err != nil ||
		len(list.Jobs) != 2 || list.Jobs[0].Name != next || list.Jobs[1].Name != job {
		t.Fatalf("jobs=%+v err=%v want %s before %s", list.Jobs, err, next, job)
	}
}

func TestUnsavedJobResultIsNotAcknowledged(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	job := h.mustSubmitJob(t, aliceLogin, "blender", "job", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	blocker := filepath.Join(h.dataDir, job, recordFile+".tmp")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	h.wantWorker(t, http.StatusInternalServerError, job, http.MethodPut, "/output", "png", "")
	h.wantJobCode(t, http.StatusInternalServerError, aliceLogin, http.MethodPost, "/"+job+"/cancel")
	h.wantJob(t, aliceLogin, job, phaseRunning, "")
	h.wantJobCode(t, http.StatusConflict, aliceLogin, http.MethodGet, "/"+job+"/output")

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/output", "png", "")
	h.wantJob(t, aliceLogin, job, phaseSucceeded, "Completed")

	dev := h.pairOnline(t, aliceLogin, "render-box", "js-check")
	job = h.mustSubmitJob(t, aliceLogin, "js-check", "device job", dev.id)
	h.mustClaim(t, dev, job, "js-check")
	blocker = filepath.Join(h.dataDir, job, recordFile+".tmp")
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+job+"/fail", ""); code != http.StatusInternalServerError {
		t.Fatalf("unsaved device failure code=%d want 500", code)
	}
	h.wantJob(t, aliceLogin, job, phaseRunning, "")

	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+job+"/fail", ""); code != http.StatusNoContent {
		t.Fatalf("repeated device failure code=%d want 204", code)
	}
	h.start(t, "blender")
	h.wantJob(t, aliceLogin, job, phaseFailed, "DeviceFailed")
}

func TestJobRequestsAreValidated(t *testing.T) {
	h := newRunTestHarness(t, commandTool, "blender", "ardia")
	bobs := h.pairOnline(t, bobLogin, "box", "blender")
	alices := h.pairOnline(t, aliceLogin, "box", "video-frame")
	for name, tc := range map[string]struct {
		tool    string
		headers map[string]string
		want    int
	}{
		"no identity":              {commandTool, map[string]string{identityHeader: ""}, 401},
		"JSON body":                {commandTool, map[string]string{"Content-Type": "application/json"}, 415},
		"no key":                   {commandTool, map[string]string{"Idempotency-Key": ""}, 400},
		"upper case key":           {commandTool, map[string]string{"Idempotency-Key": strings.Repeat("A", 32)}, 400},
		"long key":                 {commandTool, map[string]string{"Idempotency-Key": strings.Repeat("a", 33)}, 400},
		"no time":                  {commandTool, map[string]string{"X-Compute-Timeout-Seconds": "0"}, 400},
		"too much time":            {commandTool, map[string]string{"X-Compute-Timeout-Seconds": "2701"}, 400},
		"fractional time":          {commandTool, map[string]string{"X-Compute-Timeout-Seconds": "1.5"}, 400},
		"unknown target":           {commandTool, map[string]string{"X-Compute-Target": "laptop"}, 400},
		"command on the pool":      {commandTool, map[string]string{"X-Compute-Target": "devices"}, 400},
		"command near the cluster": {commandTool, map[string]string{"X-Compute-Target": "devices-or-cluster"}, 400},
		"command on a device":      {commandTool, map[string]string{"X-Compute-Target": alices.id}, 400},
		"cluster tool on the pool": {"ardia", map[string]string{"X-Compute-Target": "devices"}, 400},
		"another owner's device":   {"blender", map[string]string{"X-Compute-Target": bobs.id}, 404},
		"device without the tool":  {"blender", map[string]string{"X-Compute-Target": alices.id}, 400},
		"tool the cluster lacks":   {"js-check", nil, 404},
		"reserved tool":            {"run", nil, 400},
	} {
		headers := map[string]string{"Idempotency-Key": jobKey(name)}
		for header, value := range tc.headers {
			headers[header] = value
		}
		if code, body := h.jobReq(t, aliceLogin, http.MethodPost, "/"+tc.tool, strings.NewReader("BLENDER"), headers); code != tc.want {
			t.Errorf("%s: code=%d want %d body=%s", name, code, tc.want, body)
		}
	}
	if created, body := h.countCreated(), h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, ""); created != 0 || body != `{"jobs":[]}` {
		t.Fatalf("refused requests left claims=%d jobs=%s", created, body)
	}
}

func TestRepeatedKeyNeverStartsAnotherJob(t *testing.T) {
	h := newRunTestHarness(t, commandTool, "blender")
	reader, writer := io.Pipe()
	uploaded := make(chan string, 1)
	go func() {
		_, body := h.jobReq(t, aliceLogin, http.MethodPost, "/blender", reader, map[string]string{"Idempotency-Key": jobKey("same")})
		uploaded <- body
	}()
	_, _ = io.WriteString(writer, "input of ")
	h.waitTransfers(t, 1)
	if code, body := h.jobReq(t, aliceLogin, http.MethodPost, "/blender", strings.NewReader("input of same"), map[string]string{"Idempotency-Key": jobKey("same")}); code != http.StatusConflict || body != errJobSubmitting.msg {
		t.Fatalf("repeat during the upload code=%d body=%s want 409 and only %q", code, body, errJobSubmitting.msg)
	}
	if body := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, ""); body != `{"jobs":[]}` {
		t.Fatalf("an unfinished submission is listed: %s", body)
	}
	_, _ = io.WriteString(writer, "same")
	_ = writer.Close()
	var first jobView
	if err := json.Unmarshal([]byte(<-uploaded), &first); err != nil {
		t.Fatal(err)
	}

	wantRepeat := func(phase string) {
		t.Helper()
		code, view := h.submitJob(t, aliceLogin, "blender", "same", "", "input of same")
		if code != http.StatusOK || view.Name != first.Name || view.Phase != phase || !view.Deadline.Equal(first.Deadline) {
			t.Fatalf("repeat code=%d job=%+v want 200 and %s in %s", code, view, first.Name, phase)
		}
	}
	wantRepeat(phasePending)
	for name, change := range map[string]struct {
		tool, input string
		headers     map[string]string
	}{
		"input":   {"blender", "input of sama", nil},
		"tool":    {commandTool, "input of same", nil},
		"timeout": {"blender", "input of same", map[string]string{"X-Compute-Timeout-Seconds": "60"}},
		"target":  {"blender", "input of same", map[string]string{"X-Compute-Target": "devices-or-cluster"}},
	} {
		headers := map[string]string{"Idempotency-Key": jobKey("same")}
		for header, value := range change.headers {
			headers[header] = value
		}
		if code, body := h.jobReq(t, aliceLogin, http.MethodPost, "/"+change.tool, strings.NewReader(change.input), headers); code != http.StatusConflict || body != errKeyReused.msg {
			t.Errorf("repeat with another %s code=%d body=%s want 409 and only %q", name, code, body, errKeyReused.msg)
		}
	}
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+first.Name+"/cancel")
	wantRepeat(phaseCanceled)
	h.start(t, commandTool, "blender")
	wantRepeat(phaseCanceled)
	if created := h.countCreated(); created != 1 {
		t.Fatalf("one key created %d workers", created)
	}
	if other := h.mustSubmitJob(t, bobLogin, "blender", "same", ""); other == first.Name {
		t.Fatal("two owners share a job")
	}
}

func TestSlowRepeatNeverConfirmsADeletedJob(t *testing.T) {
	for name, reused := range map[string]bool{"key unused": false, "key reused": true} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			deleted := h.mustSubmitJob(t, aliceLogin, "blender", "same", "")
			h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+deleted+"/cancel")

			reader, writer := io.Pipe()
			defer func() { _ = writer.Close() }()
			type response struct {
				code int
				body string
			}
			repeated := make(chan response, 1)
			go func() {
				code, body := h.jobReq(t, aliceLogin, http.MethodPost, "/blender", reader, map[string]string{"Idempotency-Key": jobKey("same")})
				repeated <- response{code, body}
			}()
			_, _ = io.WriteString(writer, "input of ")
			h.waitTransfers(t, 1)
			h.wantJobCode(t, http.StatusNoContent, aliceLogin, http.MethodDelete, "/"+deleted)
			var current string
			if reused {
				current = h.mustSubmitJob(t, aliceLogin, "blender", "same", "")
			}

			_, _ = io.WriteString(writer, "same")
			_ = writer.Close()
			if got := <-repeated; got.code != http.StatusNotFound || !strings.Contains(got.body, errJobNotFound.msg) {
				t.Errorf("repeat of deleted %s code=%d body=%s want 404", deleted, got.code, got.body)
			}
			if !reused {
				current = h.mustSubmitJob(t, aliceLogin, "blender", "same", "")
			}
			if code, view := h.submitJob(t, aliceLogin, "blender", "same", "", "input of same"); code != http.StatusOK || view.Name != current || current == deleted {
				t.Errorf("repeat after reuse code=%d job=%+v want 200 and %s", code, view, current)
			}
			if created := h.countCreated(); created != 2 {
				t.Errorf("two submissions created %d workers", created)
			}
		})
	}
}

func TestSubmissionIsHiddenUntilKubernetesAnswers(t *testing.T) {
	for fault, want := range map[string]int{"rejected": http.StatusBadGateway, "reply lost": http.StatusAccepted} {
		t.Run(fault, func(t *testing.T) {
			h := newRunTestHarness(t, "blender")
			requested, answer := make(chan struct{}), make(chan struct{})
			request, release := sync.OnceFunc(func() { close(requested) }), sync.OnceFunc(func() { close(answer) })
			t.Cleanup(release)
			h.kubeSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == sandboxClaimsPath {
					request()
					<-answer
				}
				h.serveKube(w, r)
			})
			h.setFault("", fault)

			submitted := make(chan int, 1)
			go func() {
				code, _ := h.submitJob(t, aliceLogin, "blender", "job", "", "x")
				submitted <- code
			}()
			waitFor(t, requested)
			if code, view := h.submitJob(t, aliceLogin, "blender", "job", "", "x"); code != http.StatusConflict {
				t.Errorf("repeat before the answer code=%d job=%+v want 409", code, view)
			}
			if body := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, ""); body != `{"jobs":[]}` {
				t.Errorf("an unanswered submission is listed: %s", body)
			}
			var name string
			h.age(func() {
				for name = range h.gw.jobs {
				}
			})
			for _, request := range [][2]string{{http.MethodGet, ""}, {http.MethodPost, "/cancel"}, {http.MethodDelete, ""}} {
				if code, _ := h.jobReq(t, aliceLogin, request[0], "/"+name+request[1], nil, nil); code != http.StatusNotFound {
					t.Errorf("%s %s before the answer code=%d want 404", request[0], request[1], code)
				}
			}

			release()
			if code := <-submitted; code != want {
				t.Fatalf("submit code=%d want %d", code, want)
			}
			h.setFault("", "")
			repeated, view := h.submitJob(t, aliceLogin, "blender", "job", "", "x")
			if want == http.StatusAccepted && (repeated != http.StatusOK || view.Name != name) {
				t.Errorf("repeat after a lost reply code=%d job=%+v want 200 and %s", repeated, view, name)
			}
			if want != http.StatusAccepted && (repeated != http.StatusAccepted || view.Name == name) {
				t.Errorf("repeat after a refusal code=%d job=%+v want 202 and a new job", repeated, view)
			}
			if created := h.countCreated(); created != 1 {
				t.Errorf("one key created %d workers", created)
			}
		})
	}
}

func TestCommandToolIsOnlyForDirectOwners(t *testing.T) {
	h := newRunTestHarness(t, commandTool, "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "command,blender")
	h.addParent("agent", "sandbox", "command,blender", time.Hour)
	for name, caller := range map[string]struct{ url, token string }{
		"workspace": {h.workspaceSrv.URL, "runs-ws-a"},
		"agent":     {h.agentSrv.URL, "tok-agent"},
	} {
		if _, body := doReq(t, http.MethodGet, caller.url+"/v1/tools", caller.token, nil, nil); strings.TrimSpace(string(body)) != `{"tools":["blender"]}` {
			t.Errorf("%s tools=%s", name, body)
		}
		if code, _ := submitRun(t, caller.url+"/v1/runs/command", caller.token, strings.NewReader("tar")); code != http.StatusForbidden {
			t.Errorf("%s command run code=%d want 403", name, code)
		}
	}

	// A worker that names a workspace or an agent as its parent stays refused too.
	for run, parent := range map[string]ownerReference{
		"run-workspace": {APIVersion: sandboxAPIVersion, Kind: "Sandbox", Name: "ws-a", UID: "sbx-ws-a"},
		"run-agent":     {APIVersion: sandboxClaimAPIVersion, Kind: "SandboxClaim", Name: "agent", UID: "uid-agent"},
	} {
		h.addWorkerClaim(run, "sandbox-command", parent)
		if err := os.MkdirAll(filepath.Join(h.dataDir, run), 0o700); err != nil {
			t.Fatal(err)
		}
		record := fmt.Sprintf(`{"tool":"command","owner":%q,"parent":{"kind":%q,"name":%q,"uid":%q}}`, aliceLogin, parent.Kind, parent.Name, parent.UID)
		for file, data := range map[string]string{recordFile: record, "input": "tar"} {
			if err := os.WriteFile(filepath.Join(h.dataDir, run, file), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		h.wantWorker(t, http.StatusForbidden, run, http.MethodGet, "/input", "", "")
		h.wantWorker(t, http.StatusForbidden, run, http.MethodPut, "/logs", "", "0")
	}

	blender := h.mustSubmit(t, "ws-a", "blender", "scene")
	h.wantWorker(t, http.StatusForbidden, blender, http.MethodPut, "/logs", "", "0")
	job := h.mustSubmitJob(t, aliceLogin, "blender", "fixed tool", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	h.wantWorker(t, http.StatusForbidden, job, http.MethodPut, "/logs", "", "0")
}

func (h *runTestHarness) addWorkerClaim(name, pool string, parents ...ownerReference) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var claim sandboxClaim
	claim.Metadata.Name, claim.Metadata.UID, claim.Metadata.Owners = name, "uid-"+name, parents
	for _, parent := range parents {
		claim.Metadata.Labels = map[string]string{labelParentUID: parent.UID}
	}
	claim.Spec.WarmPoolRef.Name = pool
	claim.Status.Sandbox.Name = name
	h.claims[name] = claim
}

func TestJobsStayWithTheirOwner(t *testing.T) {
	h := newRunTestHarness(t, commandTool, "blender")
	h.addOwnedWorkspace("ws-a", aliceLogin, "blender")
	job := h.mustSubmitJob(t, aliceLogin, "blender", "private", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/output", "png", "")
	command := h.mustSubmitJob(t, aliceLogin, commandTool, "private command", "")
	h.wantWorker(t, http.StatusOK, command, http.MethodGet, "/input", "", "")
	h.wantWorker(t, http.StatusNoContent, command, http.MethodPut, "/logs", "private logs", "0")
	h.wantWorker(t, http.StatusNoContent, command, http.MethodPut, "/output", "", "")

	for _, name := range []string{job, command} {
		for _, request := range [][2]string{{http.MethodGet, ""}, {http.MethodGet, "/logs"}, {http.MethodGet, "/output"}, {http.MethodPost, "/cancel"}, {http.MethodDelete, ""}} {
			h.wantJobCode(t, http.StatusNotFound, bobLogin, request[0], "/"+name+request[1])
			h.wantJobCode(t, http.StatusUnauthorized, "", request[0], "/"+name+request[1])
		}
	}
	if logs := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "/"+command+"/logs"); logs != "private logs" {
		t.Fatalf("logs=%q", logs)
	}
	if body := h.wantJobCode(t, http.StatusOK, bobLogin, http.MethodGet, ""); body != `{"jobs":[]}` {
		t.Fatalf("another owner lists %s", body)
	}
	for _, request := range [][2]string{{http.MethodGet, ""}, {http.MethodGet, "/output"}, {http.MethodDelete, ""}} {
		if code, _ := h.workspaceReq(t, "ws-a", request[0], "runs/"+job+request[1]); code != http.StatusForbidden {
			t.Errorf("%s %s from the owner's workspace code=%d want 403", request[0], request[1], code)
		}
	}
	h.wantRuns(t, "ws-a")
	if output := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "/"+job+"/output"); output != "png" {
		t.Fatalf("output=%q", output)
	}
}

func TestOnlyTheFirstWorkerPodUsesAJob(t *testing.T) {
	h := newRunTestHarness(t, commandTool, "blender")
	h.addWorkerClaim("run-unknown", "sandbox-blender")
	h.wantWorker(t, http.StatusForbidden, "run-unknown", http.MethodGet, "/input", "", "")

	job := h.mustSubmitJob(t, aliceLogin, "blender", "job", "")
	other := h.mustSubmitJob(t, bobLogin, "blender", "other", "")
	h.wantWorker(t, http.StatusForbidden, job, http.MethodPut, "/output", "png", "")
	if _, input := h.workerReq(t, other, http.MethodGet, "/input", "", ""); input != "input of other" {
		t.Fatalf("another job's worker read %q", input)
	}

	h.mu.Lock()
	original := h.claims[job]
	h.mu.Unlock()
	for name, change := range map[string]func(*sandboxClaim){
		"recreated claim": func(claim *sandboxClaim) { claim.Metadata.UID = "uid-imposter" },
		"another pool":    func(claim *sandboxClaim) { claim.Spec.WarmPoolRef.Name = "sandbox-command" },
	} {
		claim := original
		change(&claim)
		h.mu.Lock()
		h.claims[job] = claim
		h.mu.Unlock()
		if code, _ := h.workerReq(t, job, http.MethodGet, "/input", "", ""); code != http.StatusForbidden {
			t.Errorf("%s code=%d want 403", name, code)
		}
	}
	h.mu.Lock()
	h.claims[job] = original
	h.mu.Unlock()

	for range 2 {
		h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	}
	h.start(t, commandTool, "blender")
	h.setWorkerPod(job, "pod-replacement", `{"phase":"Running"}`)
	h.mu.Lock()
	h.tokenPodUIDs[job] = "pod-replacement"
	h.mu.Unlock()
	h.wantWorker(t, http.StatusForbidden, job, http.MethodGet, "/input", "", "")
	h.wantJob(t, aliceLogin, job, phaseFailed, reasonWorkerLost)
	h.wantWorker(t, http.StatusForbidden, job, http.MethodPut, "/output", "png", "")
	h.gw.checkJobs(context.Background())
	if h.hasClaim(job) || !h.hasClaim(other) {
		t.Fatal("only the lost job's worker should be removed")
	}
}

func TestLateClaimStatusIsNotALostWorker(t *testing.T) {
	for name, pod := range map[string]string{
		"replaced pod": `{"metadata":{"uid":"pod-replacement"},"status":{"phase":"Running"}}`,
		"deleted pod":  "",
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, commandTool)
			job := h.mustSubmitJob(t, aliceLogin, commandTool, "job", "")
			h.editClaim(job, func(claim *sandboxClaim) { claim.Status.Sandbox.Name = "" })
			h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
			h.setWorkerPod(job, "pod-"+job, commandWaiting)
			h.gw.checkJobs(context.Background())
			h.wantJob(t, aliceLogin, job, phasePending, "PodInitializing")

			h.start(t, commandTool)
			h.setWorkerPod(job, "pod-"+job, commandEnded)
			h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/logs", "done", "0")
			if view := h.wantJob(t, aliceLogin, job, phaseRunning, ""); view.StartedAt.Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
				t.Fatalf("startedAt=%s want the command container's", view.StartedAt)
			}

			h.mu.Lock()
			h.podsJSON[job] = pod
			h.mu.Unlock()
			h.gw.checkJobs(context.Background())
			h.wantJob(t, aliceLogin, job, phaseFailed, reasonWorkerLost)
		})
	}
}

func TestEndedJobRemovesOnlyItsOwnClaim(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	var replacedAfterLookup atomic.Value
	replacedAfterLookup.Store("")
	h.kubeSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.serveKube(w, r)
		if name, ok := strings.CutPrefix(r.URL.Path, sandboxClaimsPath+"/"); ok && r.Method == http.MethodGet && replacedAfterLookup.CompareAndSwap(name, "") {
			h.editClaim(name, replaceClaim)
		}
	})
	wantClaimKept := func(job string) {
		t.Helper()
		h.gw.checkJobs(context.Background())
		h.wantJobCode(t, http.StatusNoContent, aliceLogin, http.MethodDelete, "/"+job)
		if !h.hasClaim(job) {
			t.Error("the job removed a claim that had replaced its own")
		}
	}

	lost := h.mustSubmitJob(t, aliceLogin, "blender", "lost", "")
	h.editClaim(lost, replaceClaim)
	h.gw.checkJobs(context.Background())
	h.wantJob(t, aliceLogin, lost, phaseFailed, reasonWorkerLost)
	wantClaimKept(lost)

	canceled := h.mustSubmitJob(t, aliceLogin, "blender", "canceled", "")
	replacedAfterLookup.Store(canceled)
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+canceled+"/cancel")
	wantClaimKept(canceled)
}

func TestCanceledJobPublishesNothing(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	job := h.mustSubmitJob(t, aliceLogin, "blender", "canceled", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	h.wantJobCode(t, http.StatusConflict, aliceLogin, http.MethodDelete, "/"+job)

	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	uploaded := make(chan int, 1)
	go func() {
		code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+job, reader, nil)
		uploaded <- code
	}()
	_, _ = io.WriteString(writer, "part")
	h.waitTransfers(t, 1)
	h.setFault(sandboxClaimsPath, "")
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+job+"/cancel")
	h.wantJob(t, aliceLogin, job, phaseCanceled, "CanceledByOwner")
	if _, err := os.Stat(filepath.Join(h.dataDir, job, "input")); !os.IsNotExist(err) {
		t.Fatalf("the canceled job kept its input: %v", err)
	}
	h.waitTransfers(t, 0)
	if code := <-uploaded; code != http.StatusConflict {
		t.Fatalf("upload canceled midway code=%d want 409", code)
	}
	h.wantJobCode(t, http.StatusBadGateway, aliceLogin, http.MethodDelete, "/"+job)
	h.setFault("", "")
	if !h.hasClaim(job) {
		t.Fatal("the failing API deleted the worker")
	}
	h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/output", "png", "")
	h.wantWorker(t, http.StatusConflict, job, http.MethodGet, "/input", "", "")

	h.start(t, "blender")
	h.gw.checkJobs(context.Background())
	if h.hasClaim(job) {
		t.Fatal("the canceled worker survived a restart")
	}
	if view := h.wantJob(t, aliceLogin, job, phaseCanceled, "CanceledByOwner"); view.FinishedAt.IsZero() || view.OutputBytes != nil || view.ExitCode != nil {
		t.Fatalf("job=%+v", view)
	}

	done := h.mustSubmitJob(t, aliceLogin, "blender", "done", "")
	h.wantWorker(t, http.StatusOK, done, http.MethodGet, "/input", "", "")
	h.wantWorker(t, http.StatusNoContent, done, http.MethodPut, "/output", "png", "")
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+done+"/cancel")
	h.wantJob(t, aliceLogin, done, phaseSucceeded, "Completed")
}

func TestDeletedJobStopsItsDownload(t *testing.T) {
	const size = 32 << 20
	h := newRunTestHarness(t, "blender")
	job := h.mustSubmitJob(t, aliceLogin, "blender", "scene", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
	if code, _ := doReq(t, http.MethodPut, h.workSrv.URL+"/output", "tok-"+job, &zeroReader{remaining: size}, nil); code != http.StatusNoContent {
		t.Fatalf("output code=%d want 204", code)
	}

	download := func() io.Reader {
		req, err := http.NewRequest(http.MethodGet, h.deviceSrv.URL+"/api/jobs/"+job+"/output", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(identityHeader, aliceLogin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		h.waitTransfers(t, 1)
		return resp.Body
	}

	stream := download()
	h.gw.gcOnce(context.Background())
	if read, err := io.Copy(io.Discard, stream); err != nil || read != size {
		t.Fatalf("download during gc got %d of %d bytes, err=%v", read, size, err)
	}
	h.waitTransfers(t, 0)

	stream = download()
	h.wantJobCode(t, http.StatusNoContent, aliceLogin, http.MethodDelete, "/"+job)
	h.waitTransfers(t, 0)
	if read, err := io.Copy(io.Discard, stream); err == nil || read >= size {
		t.Errorf("a deleted result was delivered in full: %d bytes", read)
	}
	h.wantNoFiles(t, job)
}

func TestJobLimitsPerOwner(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	codes := make(chan int, 3*maxRunsPerOwner)
	var submissions sync.WaitGroup
	for i := range cap(codes) {
		submissions.Go(func() {
			code, _ := h.submitJob(t, aliceLogin, "blender", fmt.Sprint(i), "", "x")
			codes <- code
		})
	}
	submissions.Wait()
	close(codes)
	counts := map[int]int{}
	for code := range codes {
		counts[code]++
	}
	if counts[http.StatusAccepted] != maxRunsPerOwner || counts[http.StatusTooManyRequests] != 2*maxRunsPerOwner {
		t.Fatalf("codes=%v want %d accepted", counts, maxRunsPerOwner)
	}
	h.mustSubmitJob(t, bobLogin, "blender", "bob", "")

	h.gw.mu.Lock()
	var held string
	for name, job := range h.gw.jobs {
		if job.Owner == aliceLogin {
			held = name
		}
	}
	h.gw.mu.Unlock()
	h.setFault(sandboxClaimsPath+"/", "")
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+held+"/cancel")
	if code, _ := h.submitJob(t, aliceLogin, "blender", "early", "", "x"); code != http.StatusTooManyRequests {
		t.Fatalf("submit beside a canceled worker that still runs code=%d want 429", code)
	}
	h.setFault("", "")
	h.gw.checkJobs(context.Background())
	h.mustSubmitJob(t, aliceLogin, "blender", "early", "")

	h = newRunTestHarness(t, "blender")
	held = h.mustSubmitJob(t, aliceLogin, "blender", "ended", "")
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+held+"/cancel")
	for i := range maxStoredRunsPerOwner - 1 {
		if err := os.CopyFS(filepath.Join(h.dataDir, fmt.Sprintf("run-copy%d", i)), os.DirFS(filepath.Join(h.dataDir, held))); err != nil {
			t.Fatal(err)
		}
	}
	h.start(t, "blender")
	if code, _ := h.submitJob(t, aliceLogin, "blender", "one more", "", "x"); code != http.StatusInsufficientStorage {
		t.Fatalf("submit beside %d records code=%d want 507", maxStoredRunsPerOwner, code)
	}
	h.wantJobCode(t, http.StatusNoContent, aliceLogin, http.MethodDelete, "/"+held)
	h.mustSubmitJob(t, aliceLogin, "blender", "one more", "")
}

func TestLogsCountTowardsStorage(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	finished := h.mustSubmitJob(t, aliceLogin, commandTool, "finished", "")
	h.wantWorker(t, http.StatusOK, finished, http.MethodGet, "/input", "", "")
	h.wantWorker(t, http.StatusNoContent, finished, http.MethodPut, "/logs", strings.Repeat("x", 1000), "0")
	h.wantWorker(t, http.StatusNoContent, finished, http.MethodPut, "/output", "", "")
	h.mustSubmitJob(t, aliceLogin, commandTool, "active", "")

	const (
		finishedLogs = 1000
		activeJob    = int64(len("input of active")) + maxFileBytes + maxLogBytes
		nextJob      = 2*maxFileBytes + maxLogBytes
	)
	for _, tc := range []struct {
		owner string
		limit int64
	}{{aliceLogin, maxStoredBytesPerOwner}, {bobLogin, maxStoredBytes}} {
		for _, excess := range []int64{1, 0} {
			// A sparse file stands in for a real result.
			if err := os.Truncate(filepath.Join(h.dataDir, finished, "output"), tc.limit-finishedLogs-activeJob-nextJob+excess); err != nil {
				t.Fatal(err)
			}
			code, view := h.submitJob(t, tc.owner, commandTool, "next", "", "x")
			if want := map[int64]int{0: http.StatusAccepted, 1: http.StatusInsufficientStorage}[excess]; code != want {
				t.Fatalf("submit of %s with %d bytes too many code=%d want %d", tc.owner, excess, code, want)
			}
			if code == http.StatusAccepted {
				h.wantJobCode(t, http.StatusOK, tc.owner, http.MethodPost, "/"+view.Name+"/cancel")
				h.wantJobCode(t, http.StatusNoContent, tc.owner, http.MethodDelete, "/"+view.Name)
			}
		}
	}
}

func TestLogsNeverCostAnOwnerAnActiveJob(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	failed := h.mustSubmitJob(t, aliceLogin, commandTool, "failed", "")
	h.wantWorker(t, http.StatusOK, failed, http.MethodGet, "/input", "", "")
	h.wantWorker(t, http.StatusNoContent, failed, http.MethodPut, "/logs", strings.Repeat("x", maxLogBytes), "1")
	for i := range maxStoredRunsPerOwner - maxRunsPerOwner - 1 {
		if err := os.CopyFS(filepath.Join(h.dataDir, fmt.Sprintf("run-copy%d", i)), os.DirFS(filepath.Join(h.dataDir, failed))); err != nil {
			t.Fatal(err)
		}
	}
	h.start(t, commandTool)
	for i := range maxRunsPerOwner {
		job := h.mustSubmitJob(t, aliceLogin, commandTool, fmt.Sprint(i), "")
		if err := os.Truncate(filepath.Join(h.dataDir, job, "input"), maxFileBytes); err != nil {
			t.Fatal(err)
		}
	}
}

func TestJobDeadlineStartsAtSubmission(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	code, body := h.jobReq(t, aliceLogin, http.MethodPost, "/command", strings.NewReader("tar"), map[string]string{
		"Idempotency-Key": jobKey("short"), "X-Compute-Timeout-Seconds": "60",
	})
	var view jobView
	if err := json.Unmarshal([]byte(body), &view); err != nil || code != http.StatusAccepted || view.Deadline.Sub(view.SubmittedAt) != time.Minute {
		t.Fatalf("submit code=%d body=%s", code, body)
	}
	h.wantWorker(t, http.StatusOK, view.Name, http.MethodGet, "/input", "", "")
	h.setWorkerPod(view.Name, "pod-"+view.Name, commandEnded)
	h.wantWorker(t, http.StatusNoContent, view.Name, http.MethodPut, "/logs", "done", "0")
	h.start(t, commandTool)
	if restarted := h.wantJob(t, aliceLogin, view.Name, phaseRunning, ""); !restarted.Deadline.Equal(view.Deadline) {
		t.Fatalf("a restart moved the deadline from %s to %s", view.Deadline, restarted.Deadline)
	}

	h.age(func() { h.gw.jobs[view.Name].ExpiresAt = time.Now() })
	h.wantWorker(t, http.StatusConflict, view.Name, http.MethodPut, "/output", "late", "")
	h.wantJob(t, aliceLogin, view.Name, phaseFailed, "DeadlineExceeded")
	h.gw.checkJobs(context.Background())
	if h.hasClaim(view.Name) {
		t.Fatal("an overdue worker was left running")
	}
}

func TestWorkerFailuresEndTheirJob(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	for name, tc := range map[string]struct {
		status, reason string
		exitCode       int
		started        bool
	}{
		"fetch failed":          {`{"phase":"Failed","initContainerStatuses":[{"name":"fetch","state":{"terminated":{"exitCode":125,"reason":"Error"}}},{"name":"command","state":{"waiting":{"reason":"PodInitializing"}}}],"containerStatuses":[{"state":{"waiting":{"reason":"PodInitializing"}}}]}`, "Error", 125, false},
		"command out of memory": {`{"phase":"Failed","initContainerStatuses":[{"name":"fetch","state":{"terminated":{"exitCode":0}}},{"name":"command","state":{"terminated":{"exitCode":137,"reason":"OOMKilled","startedAt":"2026-01-02T03:04:05Z"}}}],"containerStatuses":[{"state":{"waiting":{"reason":"PodInitializing"}}}]}`, "OOMKilled", 137, true},
		"upload failed":         {`{"phase":"Failed","initContainerStatuses":[{"name":"command","state":{"terminated":{"exitCode":0,"startedAt":"2026-01-02T03:04:05Z"}}}],"containerStatuses":[{"state":{"terminated":{"exitCode":125,"reason":"Error"}}}]}`, "Error", 125, true},
		"no output":             {`{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"exitCode":0,"reason":"Completed"}}}]}`, "OutputMissing", 0, false},
		"evicted":               {`{"phase":"Failed","reason":"Evicted"}`, "Evicted", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			job := h.mustSubmitJob(t, aliceLogin, commandTool, name, "")
			h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
			h.setWorkerPod(job, "pod-"+job, tc.status)
			h.gw.checkJobs(context.Background())
			view := h.wantJob(t, aliceLogin, job, phaseFailed, tc.reason)
			if (view.ExitCode == nil) != (tc.exitCode == 0) || (view.ExitCode != nil && *view.ExitCode != tc.exitCode) || view.StartedAt.IsZero() == tc.started {
				t.Fatalf("job=%+v", view)
			}
			h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/logs", "late", "0")
		})
	}

	job := h.mustSubmitJob(t, aliceLogin, commandTool, "vanished", "")
	h.setFault(podsPath, "")
	h.gw.checkJobs(context.Background())
	h.setFault("", "")
	h.wantJob(t, aliceLogin, job, phasePending, "")
	h.expireClaim(job)
	h.gw.checkJobs(context.Background())
	h.wantJob(t, aliceLogin, job, phaseFailed, reasonWorkerLost)
}

func TestFailedOutputTransferKeepsTheCommandsExitCode(t *testing.T) {
	for name, terminated := range map[string]string{
		"refused": `{"exitCode":125,"reason":"Error"}`,
		"killed":  `{"exitCode":137,"reason":"OOMKilled"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newRunTestHarness(t, commandTool)
			job := h.mustSubmitJob(t, aliceLogin, commandTool, "job", "")
			h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")
			h.setWorkerPod(job, "pod-"+job, commandEnded)
			h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/logs", "tests passed", "0")
			h.setWorkerPod(job, "pod-"+job, `{"phase":"Failed","containerStatuses":[{"state":{"terminated":`+terminated+`}}]}`)
			h.gw.checkJobs(context.Background())
			h.start(t, commandTool)

			view := h.wantJob(t, aliceLogin, job, phaseFailed, "OutputMissing")
			if view.ExitCode == nil || *view.ExitCode != 0 || view.OutputBytes != nil {
				t.Fatalf("job=%+v want the command's exit code 0 and no output", view)
			}
			if logs := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "/"+job+"/logs"); logs != "tests passed" {
				t.Fatalf("logs=%q", logs)
			}
			h.wantWorker(t, http.StatusConflict, job, http.MethodPut, "/output", "late", "")
		})
	}
}

func TestUnansweredClaimIsNeitherLostNorRepeated(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	h.setFault("", "rejected")
	if code, _ := h.submitJob(t, aliceLogin, "blender", "job", "", "x"); code != http.StatusBadGateway {
		t.Fatalf("refused claim code=%d want 502", code)
	}
	for range 2 {
		if body := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, ""); body != `{"jobs":[]}` {
			t.Fatalf("a refused claim left %s", body)
		}
		h.start(t, "blender")
	}

	h.setFault("", "reply lost")
	job := h.mustSubmitJob(t, aliceLogin, "blender", "job", "")
	h.setFault("", "")
	h.start(t, "blender")
	h.gw.checkJobs(context.Background())
	h.editClaim(job, replaceClaim)
	h.wantWorker(t, http.StatusForbidden, job, http.MethodGet, "/input", "", "")
	h.gw.checkJobs(context.Background())
	h.wantJob(t, aliceLogin, job, phaseFailed, reasonWorkerLost)

	h.setFault("", "request lost")
	missing := h.mustSubmitJob(t, aliceLogin, "blender", "missing", "")
	canceled := h.mustSubmitJob(t, aliceLogin, "blender", "canceled", "")
	h.setFault("", "")
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+canceled+"/cancel")
	h.gw.checkJobs(context.Background())
	h.wantJob(t, aliceLogin, missing, phasePending, "")
	h.wantJobCode(t, http.StatusConflict, aliceLogin, http.MethodDelete, "/"+canceled)

	h.addWorkerClaim(canceled, "sandbox-blender")
	h.wantWorker(t, http.StatusConflict, canceled, http.MethodGet, "/input", "", "")
	h.gw.checkJobs(context.Background())
	if h.hasClaim(canceled) {
		t.Fatal("a worker that appeared after the cancel kept running")
	}
	h.wantJobCode(t, http.StatusNoContent, aliceLogin, http.MethodDelete, "/"+canceled)
	h.age(func() { h.gw.jobs[missing].Job.SubmittedAt = time.Now().Add(-claimSettleTime) })
	h.gw.checkJobs(context.Background())
	h.wantJob(t, aliceLogin, missing, phaseFailed, "WorkerNotStarted")
	if created := h.countCreated(); created != 1 {
		t.Fatalf("lost replies created %d workers, want 1", created)
	}
}

func TestRestartFinishesInterruptedJobWrites(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	published := h.mustSubmitJob(t, aliceLogin, "blender", "published", "")
	h.wantWorker(t, http.StatusOK, published, http.MethodGet, "/input", "", "")
	uploading := h.mustSubmitJob(t, aliceLogin, "blender", "uploading", "")
	h.age(func() {
		if err := h.gw.updateJob(h.gw.jobs[uploading], func(record *runRecord) { record.Phase = phaseUploading }); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.WriteFile(filepath.Join(h.dataDir, published, "output"), []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.start(t, "blender")
	sum := sha256.Sum256([]byte("png"))
	if view := h.wantJob(t, aliceLogin, published, phaseSucceeded, "Completed"); view.OutputSHA256 != hex.EncodeToString(sum[:]) || *view.OutputBytes != 3 {
		t.Fatalf("job=%+v", view)
	}
	h.wantJobCode(t, http.StatusNotFound, aliceLogin, http.MethodGet, "/"+uploading)
	h.wantNoFiles(t, uploading)
}

func TestDeviceJobs(t *testing.T) {
	h := newRunTestHarness(t, commandTool, "blender")
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 2, "blender", "js-check")
	job := h.mustSubmitJob(t, aliceLogin, "js-check", "pinned", dev.id)
	h.wantNoClaims(t)
	h.start(t, commandTool, "blender")
	h.mustClaim(t, dev, job, "js-check")
	running := h.wantJob(t, aliceLogin, job, phaseRunning, "")
	if running.Target != dev.id || running.StartedAt.IsZero() {
		t.Fatalf("job=%+v want target %s and a start time", running, dev.id)
	}
	h.start(t, commandTool, "blender")
	for _, request := range [][3]string{{http.MethodPost, "/heartbeat", ""}, {http.MethodGet, "/input", ""}, {http.MethodPut, "/output", "valid"}} {
		if code, body := h.runnerReq(t, dev, request[0], "/runs/"+job+request[1], request[2]); code >= 300 {
			t.Fatalf("%s %s code=%d body=%s", request[0], request[1], code, body)
		}
	}
	if view := h.wantJob(t, aliceLogin, job, phaseSucceeded, "Completed"); !view.StartedAt.Equal(running.StartedAt) || view.ExitCode != nil {
		t.Fatalf("job=%+v", view)
	}

	submitScene := func(key string) string {
		t.Helper()
		code, view := h.submitJob(t, aliceLogin, "blender", key, "devices", "BLENDER")
		if code != http.StatusAccepted || view.Target != dev.id {
			t.Fatalf("submit %s code=%d job=%+v want it on %s", key, code, view, dev.id)
		}
		return view.Name
	}
	failed := submitScene("failed")
	h.mustClaim(t, dev, failed, "blender")
	if code, _ := h.runnerReq(t, dev, http.MethodPost, "/runs/"+failed+"/fail", ""); code != http.StatusNoContent {
		t.Fatalf("fail code=%d want 204", code)
	}
	lost := submitScene("lost")
	h.mustClaim(t, dev, lost, "blender")
	h.age(func() { h.gw.deviceRuns[lost].leaseUntil = time.Now() })
	h.wantJob(t, aliceLogin, lost, phaseFailed, "DeviceLost")

	canceled := submitScene("canceled")
	h.mustClaim(t, dev, canceled, "blender")
	h.wantBusy(t, dev, 1)
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+canceled+"/cancel")
	h.wantBusy(t, dev, 0)
	for _, request := range [][2]string{{http.MethodPost, "/heartbeat"}, {http.MethodPut, "/output"}} {
		if code, _ := h.runnerReq(t, dev, request[0], "/runs/"+canceled+request[1], "png"); code != http.StatusNotFound {
			t.Fatalf("%s %s after a cancel code=%d want 404", request[0], request[1], code)
		}
	}

	if code, _ := h.submitJob(t, aliceLogin, "blender", "script", "devices", "import bpy"); code != http.StatusBadRequest {
		t.Fatalf("script on the pool code=%d want 400", code)
	}
	script := h.mustSubmitJob(t, aliceLogin, "blender", "script", "devices-or-cluster")
	if view := h.wantJob(t, aliceLogin, script, phasePending, ""); view.Target != targetCluster || !h.hasClaim(script) {
		t.Fatalf("script ran on %s", view.Target)
	}

	removed := submitScene("removed")
	h.mustClaim(t, dev, removed, "blender")
	queued := submitScene("queued")
	if code, _ := h.deviceReq(t, http.MethodDelete, "/api/devices/"+dev.id, aliceLogin, "", nil); code != http.StatusNoContent {
		t.Fatalf("remove device code=%d want 204", code)
	}
	h.start(t, commandTool, "blender")
	h.gw.gcOnce(context.Background())
	for name, reason := range map[string]string{failed: "DeviceFailed", lost: "DeviceLost", removed: "DeviceRemoved", queued: "DeviceRemoved"} {
		h.wantJob(t, aliceLogin, name, phaseFailed, reason)
	}
	h.wantJob(t, aliceLogin, canceled, phaseCanceled, "CanceledByOwner")
	if output := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, "/"+job+"/output"); output != "valid" {
		t.Fatalf("output after the device was removed=%q", output)
	}
}

func TestUnavailableDeviceRefusesTheJob(t *testing.T) {
	h := newRunTestHarness(t, "blender")
	dev := h.pairPooled(t, aliceLogin, "render-box", 0, 1, "blender", "js-check")
	setSeen := func(at time.Time) { h.age(func() { h.gw.devices[dev.id].seenAt = at }) }
	submit := func(tool, target string, input io.Reader) (int, string) {
		return h.jobReq(t, aliceLogin, http.MethodPost, "/"+tool, input, map[string]string{"Idempotency-Key": jobKey("same"), "X-Compute-Target": target})
	}
	wantRefused := func(name string, code int, body, message string) {
		t.Helper()
		var answer struct {
			Error   string `json:"error"`
			Refused bool   `json:"refused"`
		}
		if err := json.Unmarshal([]byte(body), &answer); err != nil || code != http.StatusConflict || answer.Error != message || !answer.Refused {
			t.Errorf("%s: code=%d body=%s want 409, %q and refused", name, code, body, message)
		}
	}
	const offline, busy = "the selected device is offline", "none of your pooled devices for this tool is online with a free slot"

	setSeen(time.Now().Add(-deviceLease))
	for _, tc := range []struct{ tool, target, message string }{
		{"js-check", dev.id, offline},
		{"js-check", poolDevices, busy},
		{"js-check", poolDevicesOrCluster, busy}, // the cluster lacks this tool
	} {
		code, body := submit(tc.tool, tc.target, strings.NewReader("let a"))
		wantRefused(tc.tool+" on "+tc.target, code, body, tc.message)
	}

	setSeen(time.Now())
	reader, writer := io.Pipe()
	type response struct {
		code int
		body string
	}
	uploaded := make(chan response, 1)
	go func() {
		code, body := submit("js-check", dev.id, reader)
		uploaded <- response{code, body}
	}()
	_, _ = io.WriteString(writer, "let a")
	h.waitTransfers(t, 1)
	setSeen(time.Now().Add(-deviceLease))
	_ = writer.Close()
	late := <-uploaded
	wantRefused("offline during the upload", late.code, late.body, offline)
	if body := h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodGet, ""); body != `{"jobs":[]}` {
		t.Fatalf("refused submissions left %s", body)
	}
	h.wantNoClaims(t)

	if code, body := submit("blender", poolDevicesOrCluster, strings.NewReader("BLENDER")); code != http.StatusAccepted || h.countCreated() != 1 {
		t.Fatalf("cluster fallback with the refused key code=%d body=%s want 202 and one claim", code, body)
	}
}

func TestRestartFailsJobsOfARemovedDevice(t *testing.T) {
	h := newRunTestHarness(t)
	dev := h.pairOnline(t, aliceLogin, "render-box", "js-check")
	job := h.mustSubmitJob(t, aliceLogin, "js-check", "queued", dev.id)
	if err := os.Remove(filepath.Join(h.dataDir, devicesFile)); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	h.wantJob(t, aliceLogin, job, phaseFailed, "DeviceRemoved")
}

func TestJobStatusWait(t *testing.T) {
	h := newRunTestHarness(t, commandTool)
	job := h.mustSubmitJob(t, aliceLogin, commandTool, "held", "")
	h.wantWorker(t, http.StatusOK, job, http.MethodGet, "/input", "", "")

	waitJob := func(ctx context.Context, owner, name, prefer string) <-chan waitReply {
		replies := make(chan waitReply, 1)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.deviceSrv.URL+"/api/jobs/"+name, nil)
		if err != nil {
			t.Fatal(err)
		}
		if owner != "" {
			req.Header.Set(identityHeader, owner)
		}
		if prefer != "" {
			req.Header.Set("Prefer", prefer)
		}
		go func() {
			resp, err := h.deviceSrv.Client().Do(req)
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
	waitWaits := func(name string, want int) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			var count int
			h.age(func() { count = h.gw.jobs[name].waits })
			if count == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("job %s waits=%d want %d", name, count, want)
			}
		}
	}
	wantPhase := func(replies <-chan waitReply, phase string) {
		t.Helper()
		select {
		case reply := <-replies:
			var view jobView
			if reply.code != http.StatusOK || json.Unmarshal([]byte(reply.body), &view) != nil || view.Phase != phase {
				t.Fatalf("reply=%+v want 200 %s", reply, phase)
			}
		case <-time.After(nextRunWait / 2):
			t.Fatalf("wait did not return %s promptly", phase)
		}
	}

	for _, tc := range []struct {
		owner, prefer string
		want          int
	}{
		{"", preferNextRunWait, http.StatusUnauthorized},
		{bobLogin, preferNextRunWait, http.StatusNotFound},
		{aliceLogin, "", http.StatusOK},
		{aliceLogin, "wait=60", http.StatusOK},
		{aliceLogin, "respond-async", http.StatusOK},
	} {
		select {
		case reply := <-waitJob(t.Context(), tc.owner, job, tc.prefer):
			if reply.code != tc.want {
				t.Errorf("%q prefer=%q code=%d want %d body=%s", tc.owner, tc.prefer, reply.code, tc.want, reply.body)
			}
		case <-time.After(nextRunWait / 2):
			t.Fatalf("%q prefer=%q was held", tc.owner, tc.prefer)
		}
	}

	cancelCtx, cancelOne := context.WithCancel(t.Context())
	defer cancelOne()
	held := make([]<-chan waitReply, maxJobWaits)
	held[0] = waitJob(cancelCtx, aliceLogin, job, preferNextRunWait)
	for i := 1; i < maxJobWaits; i++ {
		held[i] = waitJob(t.Context(), aliceLogin, job, preferNextRunWait)
	}
	waitWaits(job, maxJobWaits)
	wantPhase(waitJob(t.Context(), aliceLogin, job, preferNextRunWait), phasePending)

	cancelOne()
	<-held[0]
	waitWaits(job, maxJobWaits-1)
	held[0] = waitJob(t.Context(), aliceLogin, job, preferNextRunWait)
	waitWaits(job, maxJobWaits)

	h.setWorkerPod(job, "pod-"+job, commandEnded)
	h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/logs", "ok\n", "0")
	h.wantWorker(t, http.StatusNoContent, job, http.MethodPut, "/output", "done", "")
	for _, replies := range held {
		wantPhase(replies, phaseSucceeded)
	}
	waitWaits(job, 0)
	wantPhase(waitJob(t.Context(), aliceLogin, job, preferNextRunWait), phaseSucceeded)

	canceled := h.mustSubmitJob(t, aliceLogin, commandTool, "canceled", "")
	canceledWait := waitJob(t.Context(), aliceLogin, canceled, preferNextRunWait)
	waitWaits(canceled, 1)
	h.wantJobCode(t, http.StatusOK, aliceLogin, http.MethodPost, "/"+canceled+"/cancel")
	wantPhase(canceledWait, phaseCanceled)
}

func TestJobStatusWaitTimers(t *testing.T) {
	poll := func(t *testing.T, handler http.Handler, name string) (int, jobView) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/jobs/"+name, nil)
		req.Header.Set(identityHeader, aliceLogin)
		req.Header.Set("Prefer", preferNextRunWait)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		var view jobView
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatalf("status=%d body=%s err=%v", rec.Code, rec.Body.String(), err)
		}
		return rec.Code, view
	}

	t.Run("idle hold ends at nextRunWait", func(t *testing.T) {
		h := newRunTestHarness(t, commandTool)
		job := h.mustSubmitJob(t, aliceLogin, commandTool, "idle", "")
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			h.age(func() { h.gw.jobs[job].ExpiresAt = started.Add(time.Hour) })
			code, view := poll(t, h.gw.deviceHandler(), job)
			if code != http.StatusOK || view.Phase != phasePending || time.Since(started) != nextRunWait {
				t.Fatalf("got %d %+v after %v, want 200 Pending at %v", code, view, time.Since(started), nextRunWait)
			}
		})
	})

	t.Run("wakes on deadline expiry", func(t *testing.T) {
		h := newRunTestHarness(t, commandTool)
		job := h.mustSubmitJob(t, aliceLogin, commandTool, "deadline", "")
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			h.age(func() { h.gw.jobs[job].ExpiresAt = started.Add(3 * time.Second) })
			code, view := poll(t, h.gw.deviceHandler(), job)
			if code != http.StatusOK || view.Phase != phaseFailed || view.Reason != "DeadlineExceeded" || time.Since(started) != 3*time.Second+time.Millisecond {
				t.Fatalf("got %d %+v after %v, want Failed DeadlineExceeded at 3.001s", code, view, time.Since(started))
			}
		})
	})

	t.Run("wakes on device lease expiry", func(t *testing.T) {
		h := newRunTestHarness(t)
		dev := h.pairOnline(t, aliceLogin, "render-box", "js-check")
		job := h.mustSubmitJob(t, aliceLogin, "js-check", "lease", dev.id)
		h.mustClaim(t, dev, job, "js-check")
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			h.age(func() {
				h.gw.jobs[job].ExpiresAt = started.Add(time.Hour)
				h.gw.deviceRuns[job].expiresAt = started.Add(time.Hour)
				h.gw.deviceRuns[job].leaseUntil = started.Add(4 * time.Second)
				h.gw.devices[dev.id].seenAt = started
			})
			code, view := poll(t, h.gw.deviceHandler(), job)
			if code != http.StatusOK || view.Phase != phaseFailed || view.Reason != "DeviceLost" || time.Since(started) != 4*time.Second+time.Millisecond {
				t.Fatalf("got %d %+v after %v, want Failed DeviceLost at 4.001s", code, view, time.Since(started))
			}
		})
	})

	t.Run("wakes on pending device going offline", func(t *testing.T) {
		h := newRunTestHarness(t)
		dev := h.pairOnline(t, aliceLogin, "render-box", "js-check")
		job := h.mustSubmitJob(t, aliceLogin, "js-check", "offline", dev.id)
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			h.age(func() {
				h.gw.jobs[job].ExpiresAt = started.Add(time.Hour)
				h.gw.deviceRuns[job].expiresAt = started.Add(time.Hour)
				h.gw.devices[dev.id].seenAt = started.Add(-deviceLease + 4*time.Second)
			})
			code, view := poll(t, h.gw.deviceHandler(), job)
			if code != http.StatusOK || view.Phase != phaseFailed || view.Reason != "DeviceOffline" || time.Since(started) != 4*time.Second+time.Millisecond {
				t.Fatalf("got %d %+v after %v, want Failed DeviceOffline at 4.001s", code, view, time.Since(started))
			}
		})
	})
}
