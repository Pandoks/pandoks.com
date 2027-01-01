package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	commandTool          = "command" // runs an owner's program, so no workspace or temporary sandbox may use it
	logsFile             = "logs"
	maxLogBytes          = 64 << 10
	maxJobSeconds        = int(deviceRunDeadline / time.Second)
	jobCheckInterval     = 5 * time.Second
	workerReleaseTimeout = 5 * time.Second
	maxJobWaits          = 4

	phaseCanceled    = "Canceled"
	reasonWorkerLost = "WorkerLost"
)

var (
	jobKeyRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

	errWorkerDenied  = httpError{http.StatusForbidden, "caller is not an authorized worker claim"}
	errJobNotFound   = httpError{http.StatusNotFound, "job not found"}
	errJobInactive   = httpError{http.StatusConflict, "job is not active"}
	errJobActive     = httpError{http.StatusConflict, "job is still active; cancel it first"}
	errJobSubmitting = httpError{http.StatusConflict, "a job with this Idempotency-Key is still being submitted"}
	errKeyReused     = httpError{http.StatusConflict, "this Idempotency-Key belongs to a different job"}
)

type jobRecord struct {
	Key          string    `json:"key"`
	Route        string    `json:"route"`   // the target its owner asked for
	Timeout      int       `json:"timeout"` // in seconds
	InputBytes   int64     `json:"inputBytes"`
	InputSHA256  string    `json:"inputSHA256"`
	SubmittedAt  time.Time `json:"submittedAt"`
	StartedAt    time.Time `json:"startedAt"`
	FinishedAt   time.Time `json:"finishedAt"`
	Reason       string    `json:"reason"`
	ExitCode     *int      `json:"exitCode"`
	OutputBytes  int64     `json:"outputBytes"`
	OutputSHA256 string    `json:"outputSHA256"`
	ClaimUID     string    `json:"claimUID"`
	PodName      string    `json:"podName"`
	PodUID       string    `json:"podUID"`
	HasWorker    bool      `json:"hasWorker"` // a cluster worker may still be running
}

// job is guarded by runGateway.mu, except for name, ctx and cancel.
type job struct {
	runRecord
	name     string
	ctx      context.Context // ends with the job
	cancel   context.CancelFunc
	accepted bool   // its owner may see it, because its submission can no longer be refused
	waiting  string // why Kubernetes has not started the worker yet
	waits    int
}

type jobView struct {
	Name         string    `json:"name"`
	Tool         string    `json:"tool"`
	Phase        string    `json:"phase"`
	Target       string    `json:"target"`
	SubmittedAt  time.Time `json:"submittedAt"`
	Deadline     time.Time `json:"deadline"`
	InputBytes   int64     `json:"inputBytes"`
	Reason       string    `json:"reason,omitzero"`
	ExitCode     *int      `json:"exitCode"`
	StartedAt    time.Time `json:"startedAt,omitzero"`
	FinishedAt   time.Time `json:"finishedAt,omitzero"`
	OutputBytes  *int64    `json:"outputBytes,omitzero"`
	OutputSHA256 string    `json:"outputSHA256,omitzero"`
}

func newJob(name string, record runRecord) *job {
	job := &job{runRecord: record, name: name}
	job.ctx, job.cancel = context.WithCancel(context.Background())
	return job
}

func getJobTime() time.Time { return time.Now().UTC().Truncate(time.Millisecond) }

func (job *job) isActive() bool { return job.Phase == phasePending || job.Phase == phaseRunning }

func (job *job) view() jobView {
	view := jobView{
		Name: job.name, Tool: job.Tool, Phase: job.Phase, Target: cmp.Or(job.DeviceID, targetCluster),
		SubmittedAt: job.Job.SubmittedAt, Deadline: job.ExpiresAt, InputBytes: job.Job.InputBytes,
		Reason: job.Job.Reason, StartedAt: job.Job.StartedAt, FinishedAt: job.Job.FinishedAt,
		OutputSHA256: job.Job.OutputSHA256,
	}
	if job.Phase == phasePending {
		view.Reason = job.waiting
	}
	if !job.isActive() {
		view.ExitCode = job.Job.ExitCode // a command that exited with 0 has yet to upload its output
	}
	if job.Phase == phaseSucceeded {
		view.OutputBytes = &job.Job.OutputBytes
	}
	return view
}

func (gw *runGateway) registerJobRoutes(mux *http.ServeMux) {
	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request, string) error{
		"GET /api/jobs":                gw.handleListJobs,
		"POST /api/jobs/{tool}":        gw.handleSubmitJob,
		"GET /api/jobs/{name}":         gw.handleGetJob,
		"GET /api/jobs/{name}/logs":    gw.handleGetJobLogs,
		"GET /api/jobs/{name}/output":  gw.handleGetJobOutput,
		"POST /api/jobs/{name}/cancel": gw.handleCancelJob,
		"DELETE /api/jobs/{name}":      gw.handleDeleteJob,
	} {
		mux.HandleFunc(pattern, handleErr(func(w http.ResponseWriter, r *http.Request) error {
			owner, err := authenticateOwner(r)
			if err != nil {
				return err
			}
			return handler(w, r, owner)
		}))
	}
}

func readJobRequest(r *http.Request, owner string) (runRecord, error) {
	record := runRecord{Tool: r.PathValue("tool"), Owner: owner, Phase: phaseUploading, Job: jobRecord{
		Key:     r.Header.Get("Idempotency-Key"),
		Route:   cmp.Or(r.Header.Get("X-Compute-Target"), targetCluster),
		Timeout: maxJobSeconds,
	}}
	if timeout := r.Header.Get("X-Compute-Timeout-Seconds"); timeout != "" {
		record.Job.Timeout, _ = strconv.Atoi(timeout) // 0 is refused below
	}
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))

	route := record.Job.Route
	switch {
	case !isValidToolName(record.Tool):
		return record, httpError{http.StatusBadRequest, "invalid tool name"}
	case mediaType != "application/octet-stream":
		return record, httpError{http.StatusUnsupportedMediaType, "Content-Type must be application/octet-stream"}
	case !jobKeyRe.MatchString(record.Job.Key):
		return record, httpError{http.StatusBadRequest, "Idempotency-Key must be 32 lowercase hexadecimal characters"}
	case record.Job.Timeout < 1 || record.Job.Timeout > maxJobSeconds:
		return record, httpError{http.StatusBadRequest, fmt.Sprintf("X-Compute-Timeout-Seconds must be a whole number from 1 to %d", maxJobSeconds)}
	case route == targetCluster:
		return record, nil
	case !isPool(route) && !strings.HasPrefix(route, "dev-"):
		return record, httpError{http.StatusBadRequest, "X-Compute-Target must be cluster, devices, devices-or-cluster or a device ID"}
	case !slices.Contains(deviceTools, record.Tool):
		return record, httpError{http.StatusBadRequest, "personal devices cannot run this tool"}
	case isPool(route):
		record.Pool = route
	default:
		record.DeviceID = route
	}
	return record, nil
}

func (gw *runGateway) handleSubmitJob(w http.ResponseWriter, r *http.Request, owner string) error {
	record, err := readJobRequest(r, owner)
	if err != nil {
		return err
	}
	name := "run-" + strings.ToLower(rand.Text()[:16])
	job, err := gw.reserveJob(name, record)
	if err != nil {
		return err
	}
	if job.name != name {
		return gw.confirmJob(w, r, job)
	}
	defer gw.dropUnacceptedJob(job)

	run, err := gw.placeJob(w, r, record, name)
	if err != nil {
		return refuseJob(w, err)
	}
	uploadCtx := r.Context()
	if run != nil {
		record, uploadCtx = run.runRecord, run.ctx
	}
	if err := gw.createRunDir(name, record); err != nil {
		return err
	}
	digest := sha256.New()
	hashBody(r, digest)
	written, err := gw.writeFileAtomic(w, r.WithContext(uploadCtx), name, "input", nil)
	if err != nil {
		if run != nil && run.ctx.Err() != nil {
			return errDeviceUnavailable
		}
		return err
	}
	if err := gw.acceptJob(job, run, written, digest.Sum(nil)); err != nil {
		return refuseJob(w, err)
	}
	if run == nil {
		if err := gw.startJobWorker(r.Context(), job); err != nil {
			return err
		}
	}

	gw.mu.Lock()
	job.accepted = true
	view := job.view()
	gw.mu.Unlock()
	log.Printf("job submitted name=%q tool=%q target=%q bytes=%d", name, view.Tool, view.Target, written) // #nosec G706 -- tool and target are validated and quoted
	writeJSON(w, http.StatusAccepted, view)
	return nil
}

// refuseJob answers 409 without a usable device, and marks it refused because a 409 for a repeated key may follow a job that started.
func refuseJob(w http.ResponseWriter, err error) error {
	if !errors.Is(err, errPoolBusy) && !errors.Is(err, errDeviceOffline) {
		return err
	}
	writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "refused": true})
	return nil
}

func hashBody(r *http.Request, digest io.Writer) {
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(r.Body, digest), r.Body}
}

// reserveJob counts a job against its owner before the upload, or returns the job that already has its key.
func (gw *runGateway) reserveJob(name string, record runRecord) (*job, error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireJobs()
	held := 0
	for _, other := range gw.jobs {
		if other.Owner != record.Owner {
			continue
		}
		if other.Job.Key == record.Job.Key {
			switch {
			case !other.accepted:
				return nil, errJobSubmitting
			case other.Tool != record.Tool || other.Job.Route != record.Job.Route || other.Job.Timeout != record.Job.Timeout:
				return nil, errKeyReused
			}
			return other, nil
		}
		if !other.accepted || other.isActive() || other.Job.HasWorker {
			held++
		}
	}
	if held >= maxRunsPerOwner {
		return nil, httpError{http.StatusTooManyRequests, fmt.Sprintf("you already have %d active jobs; wait for one to finish or cancel it", held)}
	}
	job := newJob(name, record)
	gw.jobs[name] = job
	return job, nil
}

func (gw *runGateway) confirmJob(w http.ResponseWriter, r *http.Request, job *job) error {
	release, err := gw.startTransfer(w, r)
	if err != nil {
		return err
	}
	digest := sha256.New()
	_, err = receiveBody(w, r, digest)
	release()
	if err != nil {
		return err
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireJobs()
	if gw.jobs[job.name] != job {
		return errJobNotFound
	}
	if job.Job.InputSHA256 != hex.EncodeToString(digest.Sum(nil)) {
		return errKeyReused
	}
	writeJSON(w, http.StatusOK, job.view())
	return nil
}

// placeJob reserves a device for a job, or returns nil for the cluster.
func (gw *runGateway) placeJob(w http.ResponseWriter, r *http.Request, record runRecord, name string) (*deviceRun, error) {
	_, enabled := gw.tools[record.Tool]
	if record.Job.Route == targetCluster {
		if !enabled {
			return nil, httpError{http.StatusNotFound, "tool is not enabled on the cluster"}
		}
		return nil, nil
	}
	if record.DeviceID != "" {
		gw.mu.Lock()
		dev, ok := gw.devices[record.DeviceID]
		gw.mu.Unlock()
		if !ok || dev.Owner != record.Owner {
			return nil, httpError{http.StatusNotFound, "device not found"}
		}
		if !slices.Contains(dev.Tools, record.Tool) {
			return nil, httpError{http.StatusBadRequest, "the device does not offer this tool"}
		}
	}

	forDevice, err := peekDeviceInput(w, r, record.Tool)
	if err != nil {
		return nil, err
	}
	var run *deviceRun
	err = errPoolInput
	if forDevice {
		run, err = gw.reserveDeviceRun(name, record)
	}
	if err != nil && (record.Pool != poolDevicesOrCluster || !enabled) {
		return nil, err
	}
	return run, nil
}

// acceptJob starts the deadline and saves the job, which from then on survives a restart and is never submitted again.
func (gw *runGateway) acceptJob(job *job, run *deviceRun, size int64, digest []byte) error {
	gw.mu.Lock()
	job.Job.InputBytes, job.Job.InputSHA256 = size, hex.EncodeToString(digest)
	job.Job.SubmittedAt = getJobTime()
	job.ExpiresAt = job.Job.SubmittedAt.Add(time.Duration(job.Job.Timeout) * time.Second)
	if run == nil {
		defer gw.mu.Unlock()
		return gw.updateJob(job, func(record *runRecord) { record.Phase, record.Job.HasWorker = phasePending, true })
	}
	run.expiresAt = job.ExpiresAt
	gw.mu.Unlock()
	return gw.queueDeviceRun(run)
}

// startJobWorker fails only if Kubernetes refused the claim. After a lost reply the job stays pending until checkJob finds the claim or gives up on it.
func (gw *runGateway) startJobWorker(ctx context.Context, job *job) error {
	gw.mu.Lock()
	claim := map[string]any{
		"apiVersion": sandboxClaimAPIVersion,
		"kind":       "SandboxClaim",
		"metadata":   map[string]string{"name": job.name, "namespace": sandboxNamespace},
		// The claim outlasts the deadline, so that an overdue job never looks like a lost worker.
		"spec": newWorkerSpec("sandbox-"+job.Tool, job.ExpiresAt.Add(time.Second)),
	}
	gw.mu.Unlock()

	var created sandboxClaim
	if err := gw.kube.do(context.WithoutCancel(ctx), http.MethodPost, sandboxClaimsPath, claim, &created); err != nil {
		log.Printf("job worker create failed name=%q: %v", job.name, err) // #nosec G706 -- name is generated and quoted
		var status statusError
		if errors.As(err, &status) && status < http.StatusInternalServerError {
			return err
		}
		return nil
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	if err := gw.bindJobClaim(job, created.Metadata.UID); err != nil {
		log.Printf("job claim not saved yet name=%q: %v", job.name, err) // #nosec G706 -- name is generated and quoted
	}
	return nil
}

func (gw *runGateway) authorizeJobWorker(r *http.Request, job *job, claim *sandboxClaim, podName, podUID string) error {
	if err := gw.bindJobWorker(job, claim, podName, podUID, r.Method == http.MethodGet); err != nil || r.Method == http.MethodGet {
		return err
	}
	gw.mu.Lock()
	unseen := job.isActive() && job.Job.StartedAt.IsZero()
	gw.mu.Unlock()
	if !unseen {
		return nil
	}
	return gw.checkJob(r.Context(), job) // a short command can end before the periodic check sees it start
}

// bindJobWorker lets only the first pod that asks for the input use the job, so a replacement never runs it again.
func (gw *runGateway) bindJobWorker(job *job, claim *sandboxClaim, podName, podUID string, starts bool) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireJobs()
	_, enabled := gw.tools[job.Tool]
	if !enabled || job.DeviceID != "" || claim.Spec.WarmPoolRef.Name != "sandbox-"+job.Tool ||
		(job.Job.ClaimUID != "" && job.Job.ClaimUID != claim.Metadata.UID) {
		return errWorkerDenied
	}
	switch {
	case job.Job.PodUID == podUID:
		if starts && !job.isActive() {
			return errJobInactive
		}
		return nil
	case job.Job.PodUID != "":
		if job.isActive() {
			gw.failJob(job, reasonWorkerLost)
		}
		return errWorkerDenied
	case !starts:
		return errWorkerDenied
	case job.Phase != phasePending:
		return errJobInactive
	}
	return gw.updateJob(job, func(record *runRecord) {
		record.Job.ClaimUID, record.Job.PodName, record.Job.PodUID = claim.Metadata.UID, podName, podUID
		if record.Tool != commandTool { // whose container starts after the one that asks for the input
			record.Phase, record.Job.StartedAt = phaseRunning, getJobTime()
		}
	})
}

func (gw *runGateway) handleWorkerLogs(w http.ResponseWriter, r *http.Request) error {
	caller, err := gw.authenticateWorker(r)
	if err != nil {
		return err
	}
	if caller.job == nil {
		return errWorkerDenied
	}
	exitCode, err := strconv.Atoi(r.Header.Get("X-Compute-Exit-Code"))
	if err != nil || exitCode < 0 || exitCode > 255 {
		return httpError{http.StatusBadRequest, "X-Compute-Exit-Code must be a whole number from 0 to 255"}
	}
	logs, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLogBytes))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return err
		}
		return httpError{http.StatusBadRequest, "incomplete request body"}
	}
	if err := gw.saveJobLogs(caller.job, logs, exitCode); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// saveJobLogs also ends a job whose command failed, and accepts a repeat after a lost reply.
func (gw *runGateway) saveJobLogs(job *job, logs []byte, exitCode int) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireJobs()
	logsRel := path.Join(job.name, logsFile)
	switch {
	case job.Tool != commandTool:
		return errWorkerDenied
	case job.Job.ExitCode != nil:
		saved, err := gw.root.ReadFile(logsRel)
		if errors.Is(err, fs.ErrNotExist) {
			return errJobInactive // the exit code came from its terminated container
		}
		if err == nil && (*job.Job.ExitCode != exitCode || !bytes.Equal(saved, logs)) {
			return httpError{http.StatusConflict, "logs already uploaded"}
		}
		return err
	case !job.isActive():
		return errJobInactive
	}
	if err := gw.saveFile(logsRel, logs); err != nil {
		return err
	}
	if exitCode == 0 {
		return gw.updateJob(job, func(record *runRecord) { record.Phase, record.Job.ExitCode = phaseRunning, &exitCode })
	}
	return gw.finishJob(job, phaseFailed, "CommandFailed", func(record *jobRecord) {
		record.ExitCode, record.HasWorker = &exitCode, false
	})
}

func (gw *runGateway) receiveJobOutput(w http.ResponseWriter, r *http.Request, job *job) error {
	uploadCtx := job.ctx
	gw.mu.Lock()
	if job.Phase == phaseSucceeded {
		uploadCtx = r.Context() // a repeat after a lost reply
	}
	gw.mu.Unlock()

	digest := sha256.New()
	hashBody(r, digest)
	written, err := gw.receiveFile(w, r.WithContext(uploadCtx), job.name, "output", func(tmpRel string) error {
		return gw.publishJobOutput(job, tmpRel, digest.Sum(nil))
	})
	if err != nil {
		if uploadCtx.Err() != nil || errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) {
			return errJobInactive
		}
		return err
	}
	log.Printf("job output stored name=%q bytes=%d", job.name, written) // #nosec G706 -- name is generated and quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) publishJobOutput(job *job, tmpRel string, digest []byte) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireJobs()
	if !job.isActive() {
		return errJobInactive
	}
	if job.Tool == commandTool && job.Job.ExitCode == nil {
		return httpError{http.StatusConflict, "upload the command's logs and exit code first"}
	}
	info, err := gw.root.Stat(tmpRel)
	if err != nil {
		return err
	}
	outputRel := path.Join(job.name, "output")
	if err := gw.root.Link(tmpRel, outputRel); err != nil {
		return err
	}
	if err = gw.syncDir(job.name); err == nil {
		err = gw.completeJob(job, info.Size(), digest)
	}
	if err != nil {
		_ = gw.root.Remove(outputRel)
	}
	return err
}

func (gw *runGateway) handleListJobs(w http.ResponseWriter, _ *http.Request, owner string) error {
	views := []jobView{}
	gw.mu.Lock()
	gw.expireJobs()
	for _, job := range gw.jobs {
		if job.Owner == owner && job.accepted {
			views = append(views, job.view())
		}
	}
	gw.mu.Unlock()
	slices.SortFunc(views, func(a, b jobView) int {
		return cmp.Or(b.SubmittedAt.Compare(a.SubmittedAt), strings.Compare(a.Name, b.Name))
	})
	writeJSON(w, http.StatusOK, map[string][]jobView{"jobs": views})
	return nil
}

func (gw *runGateway) handleGetJob(w http.ResponseWriter, r *http.Request, owner string) error {
	job, view, err := gw.findJob(r, owner)
	if err != nil {
		return err
	}
	if slices.Equal(r.Header.Values("Prefer"), []string{preferNextRunWait}) && (view.Phase == phasePending || view.Phase == phaseRunning) {
		gw.waitForJob(r.Context(), job)
		if r.Context().Err() != nil {
			return nil
		}
		if _, view, err = gw.findJob(r, owner); err != nil {
			return err
		}
	}
	writeJSON(w, http.StatusOK, view)
	return nil
}

func (gw *runGateway) waitForJob(ctx context.Context, job *job) {
	gw.mu.Lock()
	if !job.isActive() || job.waits >= maxJobWaits {
		gw.mu.Unlock()
		return
	}
	wait := nextRunWait
	clamp := func(at time.Time) {
		if !at.IsZero() {
			wait = min(wait, max(time.Until(at)+time.Millisecond, 0))
		}
	}
	clamp(job.ExpiresAt)
	if run := gw.deviceRuns[job.name]; run != nil {
		switch run.status.Phase {
		case phaseRunning:
			clamp(run.leaseUntil)
		case phasePending:
			if dev := gw.devices[run.DeviceID]; dev != nil {
				offlineAt := dev.seenAt.Add(deviceLease)
				if run.leaseUntil.After(offlineAt) {
					offlineAt = run.leaseUntil
				}
				clamp(offlineAt)
			}
		}
	}
	if wait == 0 {
		gw.mu.Unlock()
		return
	}
	job.waits++
	gw.mu.Unlock()

	defer func() {
		gw.mu.Lock()
		job.waits--
		gw.mu.Unlock()
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-job.ctx.Done():
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (gw *runGateway) handleGetJobLogs(w http.ResponseWriter, r *http.Request, owner string) error {
	job, _, err := gw.findJob(r, owner)
	if err != nil {
		return err
	}
	logs, err := gw.root.ReadFile(path.Join(job.name, logsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return httpError{http.StatusNotFound, "the job has no logs"}
	}
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(logs) // #nosec G705 -- the owner's own logs as text/plain with nosniff
	return nil
}

func (gw *runGateway) handleGetJobOutput(w http.ResponseWriter, r *http.Request, owner string) error {
	job, view, err := gw.findJob(r, owner)
	if err != nil {
		return err
	}
	if view.Phase != phaseSucceeded {
		return httpError{http.StatusConflict, "job output is only available after success"}
	}
	return gw.serveClusterOutput(w, r, &ownedRun{name: job.name})
}

func (gw *runGateway) handleCancelJob(w http.ResponseWriter, r *http.Request, owner string) error {
	if r.ContentLength != 0 {
		return httpError{http.StatusBadRequest, "a request body is not allowed"}
	}
	job, _, err := gw.findJob(r, owner)
	if err != nil {
		return err
	}
	gw.mu.Lock()
	if job.isActive() {
		err = gw.finishJob(job, phaseCanceled, "CanceledByOwner", nil)
	}
	view := job.view()
	gw.mu.Unlock()
	if err != nil {
		return err
	}
	if err := gw.releaseJobWorker(r.Context(), job); err != nil {
		log.Printf("job worker not released yet name=%q: %v", job.name, err)
	}
	writeJSON(w, http.StatusOK, view)
	return nil
}

func (gw *runGateway) handleDeleteJob(w http.ResponseWriter, r *http.Request, owner string) error {
	job, view, err := gw.findJob(r, owner)
	if err != nil {
		return err
	}
	if view.Phase == phasePending || view.Phase == phaseRunning {
		return errJobActive
	}
	if err := gw.releaseJobWorker(r.Context(), job); err != nil {
		return err
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	if err := gw.root.RemoveAll(job.name); err != nil {
		return err
	}
	gw.stopDownloads(job.name)
	delete(gw.jobs, job.name)
	if err := gw.syncDir("."); err != nil {
		return err
	}
	log.Printf("job deleted name=%q", job.name)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) findJob(r *http.Request, owner string) (*job, jobView, error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireJobs()
	job, ok := gw.jobs[r.PathValue("name")]
	if !ok || job.Owner != owner || !job.accepted {
		return nil, jobView{}, errJobNotFound
	}
	return job, job.view(), nil
}

func (gw *runGateway) dropUnacceptedJob(job *job) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if job.accepted {
		return
	}
	job.cancel()
	delete(gw.jobs, job.name)
	gw.dropDeviceRun(job.name)
	gw.removeRunFiles(job.name)
}

func (gw *runGateway) startJobChecks(ctx context.Context) {
	ticker := time.NewTicker(jobCheckInterval)
	defer ticker.Stop()
	for {
		gw.checkJobs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (gw *runGateway) checkJobs(ctx context.Context) {
	gw.mu.Lock()
	gw.expireJobs()
	var jobs []*job
	for _, job := range gw.jobs {
		if job.Job.HasWorker {
			jobs = append(jobs, job)
		}
	}
	gw.mu.Unlock()
	for _, job := range jobs {
		if err := gw.checkJob(ctx, job); err != nil && !errors.Is(err, errUnconfirmed) {
			log.Printf("job check failed name=%q: %v", job.name, err)
		}
	}
}

// checkJob fails a job whose worker ended or vanished without a result, and removes a worker that outlived its job.
func (gw *runGateway) checkJob(ctx context.Context, job *job) error {
	gw.mu.Lock()
	active, before := job.isActive(), job.Job
	gw.mu.Unlock()
	if !active {
		return gw.releaseJobWorker(ctx, job)
	}

	claim, err := gw.kube.getClaim(ctx, job.name)
	missing := errors.Is(err, errNotFound)
	if missing && before.mayStillStart() {
		return nil
	}
	var status runStatusResponse
	if !missing {
		if err != nil {
			return err
		}
		if claim.Status.Sandbox.Name == "" {
			claim.Status.Sandbox.Name = before.PodName // a worker can start before its claim's status names it
		}
		if status, err = gw.claimStatus(ctx, claim); err != nil {
			return err
		}
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	switch {
	case !job.isActive():
		return nil
	case missing && before.ClaimUID == "":
		return gw.finishJob(job, phaseFailed, "WorkerNotStarted", nil)
	case missing || (before.ClaimUID != "" && before.ClaimUID != claim.Metadata.UID) || (before.PodUID != "" && before.PodUID != status.podUID):
		return gw.finishJob(job, phaseFailed, reasonWorkerLost, nil)
	}

	started := job.Job.StartedAt
	if started.IsZero() && status.podUID == job.Job.PodUID {
		started = status.commandStartedAt.UTC()
	}
	if status.Phase == phaseSucceeded || status.Phase == phaseFailed {
		reason := cmp.Or(status.Reason, "WorkerFailed")
		if status.Phase == phaseSucceeded || job.Job.ExitCode != nil {
			reason = "OutputMissing"
		}
		return gw.finishJob(job, phaseFailed, reason, func(record *jobRecord) {
			record.ClaimUID, record.StartedAt, record.HasWorker = claim.Metadata.UID, started, false
			if status.Phase == phaseFailed && record.ExitCode == nil {
				record.ExitCode = status.ExitCode
			}
		})
	}
	job.waiting = status.Reason
	if started != job.Job.StartedAt {
		return gw.updateJob(job, func(record *runRecord) { record.Phase, record.Job.StartedAt = phaseRunning, started })
	}
	return gw.bindJobClaim(job, claim.Metadata.UID)
}

// mayStillStart reports whether a claim that is missing may still appear, because its creation got no reply.
func (record *jobRecord) mayStillStart() bool {
	return record.ClaimUID == "" && time.Since(record.SubmittedAt) < claimSettleTime
}

// releaseJobWorker deletes the claim of an ended job, and until that is certain the worker counts against its owner.
func (gw *runGateway) releaseJobWorker(ctx context.Context, job *job) error {
	gw.mu.Lock()
	deviceID, before := job.DeviceID, job.Job
	gw.mu.Unlock()
	if deviceID != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, workerReleaseTimeout)
	defer cancel()
	err := gw.deleteJobClaim(ctx, job)
	if errors.Is(err, errNotFound) {
		if before.HasWorker && before.mayStillStart() {
			return errUnconfirmed
		}
		err = nil
	}
	if err != nil || !before.HasWorker {
		return err
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.jobs[job.name] != job {
		return nil
	}
	return gw.updateJob(job, func(record *runRecord) { record.Job.HasWorker = false })
}

// deleteJobClaim returns errNotFound once the job's own claim is gone, even if another one has its name.
func (gw *runGateway) deleteJobClaim(ctx context.Context, job *job) error {
	claim, err := gw.kube.getClaim(ctx, job.name)
	if err != nil {
		return err
	}
	gw.mu.Lock()
	err = gw.bindJobClaim(job, claim.Metadata.UID)
	uid := job.Job.ClaimUID
	gw.mu.Unlock()
	if err != nil {
		return err
	}
	if uid != claim.Metadata.UID {
		return errNotFound
	}
	return gw.kube.do(ctx, http.MethodDelete, sandboxClaimsPath+"/"+job.name, map[string]any{
		"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": uid},
	}, nil)
}

// The functions below require gw.mu to be held.

// loadJob restores a job after a restart, but not a submission that was never accepted.
func (gw *runGateway) loadJob(name string, record runRecord) error {
	if record.Phase == phaseUploading {
		return gw.root.RemoveAll(name)
	}
	job := newJob(name, record)
	job.accepted = true
	gw.jobs[name] = job
	if !job.isActive() {
		job.cancel()
		_ = gw.root.Remove(path.Join(name, "input"))
		return nil
	}

	digest, size, err := gw.hashFile(path.Join(name, "output"))
	if err == nil {
		return gw.completeJob(job, size, digest) // the gateway stopped between publishing and recording it
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if record.DeviceID != "" {
		run := newDeviceRun(name, record, record.Phase)
		run.job, run.expiresAt, run.leaseUntil = job, record.ExpiresAt, record.LeaseUntil
		if record.Phase == phasePending {
			run.leaseUntil = time.Now().Add(deviceLease) // for the device to reach the restarted gateway
		}
		gw.deviceRuns[name] = run
	}
	return nil
}

func (gw *runGateway) bindJobClaim(job *job, uid string) error {
	if job.Job.ClaimUID != "" {
		return nil
	}
	return gw.updateJob(job, func(record *runRecord) { record.Job.ClaimUID = uid })
}

// updateJob saves a change before it takes effect, so a restart never undoes what a caller saw.
func (gw *runGateway) updateJob(job *job, change func(*runRecord)) error {
	record := job.runRecord
	change(&record)
	if err := gw.saveJSON(path.Join(job.name, recordFile), record); err != nil {
		return err
	}
	job.runRecord = record
	return nil
}

func (gw *runGateway) completeJob(job *job, size int64, digest []byte) error {
	return gw.finishJob(job, phaseSucceeded, "Completed", func(record *jobRecord) {
		record.OutputBytes, record.OutputSHA256, record.HasWorker = size, hex.EncodeToString(digest), false
	})
}

// finishJob ends an active job for good. If it cannot be saved, the job stays active and the next check tries again.
func (gw *runGateway) finishJob(job *job, phase, reason string, result func(*jobRecord)) error {
	if err := gw.updateJob(job, func(record *runRecord) {
		record.Phase, record.Job.Reason, record.Job.FinishedAt = phase, reason, getJobTime()
		if result != nil {
			result(&record.Job)
		}
	}); err != nil {
		return err
	}
	job.cancel()
	_ = gw.root.Remove(path.Join(job.name, "input"))
	if run, ok := gw.deviceRuns[job.name]; ok {
		run.drop()
		delete(gw.deviceRuns, job.name)
		gw.wakeForClaimableRun(run.DeviceID)
	}
	log.Printf("job finished name=%q tool=%q phase=%q reason=%q", job.name, job.Tool, phase, reason) // #nosec G706 -- tool is validated and quoted
	return nil
}

func (gw *runGateway) failJob(job *job, reason string) {
	if err := gw.finishJob(job, phaseFailed, reason, nil); err != nil {
		log.Printf("job failure not saved yet name=%q reason=%q: %v", job.name, reason, err) // #nosec G706 -- name is generated and quoted
	}
}

// expireJobs also expires device runs, which end the jobs they belong to.
func (gw *runGateway) expireJobs() {
	gw.expireDeviceRuns()
	now := time.Now()
	for _, job := range gw.jobs {
		if job.DeviceID == "" && job.isActive() && !now.Before(job.ExpiresAt) {
			gw.failJob(job, "DeadlineExceeded")
		}
	}
}
