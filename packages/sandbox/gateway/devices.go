package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	identityHeader          = "Tailscale-User-Login"
	devicesFile             = "devices.json"
	unverifiedFile          = "unverified"
	reasonVerifying         = "VerifyingOutput"
	maxRegisterBytes        = 4 << 10
	maxDevicesPerOwner      = 16
	maxRunsPerOwner         = 4
	maxDeviceRuns           = 8
	deviceLease             = 30 * time.Second
	deviceRunDeadline       = 45 * time.Minute
	deviceRunExpiryInterval = 5 * time.Second

	phaseUploading = "Uploading"
	phasePending   = "Pending"
	phaseRunning   = "Running"
	phaseSucceeded = "Succeeded"
	phaseFailed    = "Failed"
)

var (
	deviceTools = []string{"blender", "blender-gpu", "video-frame"}

	deviceNameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	deviceTokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

	errDeviceUnavailable = httpError{http.StatusForbidden, "the device assigned to this tool is not paired; assign another device or clear the assignment"}
	errDeviceOffline     = httpError{http.StatusServiceUnavailable, "the device assigned to this tool is offline"}
	errDeviceDenied      = httpError{http.StatusForbidden, "device is not paired or its credential is invalid"}
	errDeviceRunInactive = httpError{http.StatusConflict, "run is not active"}
)

type device struct {
	Owner     string   `json:"owner"`
	Name      string   `json:"name"`
	Tools     []string `json:"tools"`
	TokenHash string   `json:"tokenHash"`
	seenAt    time.Time
}

func (dev *device) isOnline(now time.Time) bool { return now.Sub(dev.seenAt) < deviceLease }

type deviceView struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Tools  []string `json:"tools"`
	Online bool     `json:"online"`
}

// deviceRun is guarded by runGateway.mu, except for the fields before resultCtx, which never change.
type deviceRun struct {
	runRecord
	name   string
	ctx    context.Context // ends when the run finishes or is dropped
	cancel context.CancelFunc

	resultCtx  context.Context // ends when the run is dropped or its result may no longer be read
	drop       context.CancelFunc
	status     runStatusResponse
	expiresAt  time.Time
	leaseUntil time.Time
}

func newDeviceRun(name string, record runRecord, phase string) *deviceRun {
	run := &deviceRun{runRecord: record, name: name, status: runStatusResponse{Phase: phase}}
	run.resultCtx, run.drop = context.WithCancel(context.Background())
	run.ctx, run.cancel = context.WithCancel(run.resultCtx)
	return run
}

// isVerifying reports whether the device is done but its output waits for the Kubernetes API to confirm the grant.
func (run *deviceRun) isVerifying() bool { return run.status.Reason == reasonVerifying }

func (run *deviceRun) isActive() bool { return run.status.Phase == phaseRunning && !run.isVerifying() }

func (gw *runGateway) deviceHandler() http.Handler {
	mux := http.NewServeMux()
	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request, string) error{
		"GET /api/devices":          gw.handleListDevices,
		"DELETE /api/devices/{id}":  gw.handleDeleteDevice,
		"POST /api/runner/register": gw.handleRegisterDevice,
	} {
		mux.HandleFunc(pattern, handleErr(func(w http.ResponseWriter, r *http.Request) error {
			owner, err := authenticateOwner(r)
			if err != nil {
				return err
			}
			return handler(w, r, owner)
		}))
	}

	mux.HandleFunc("POST /api/runner/{id}/next", handleErr(func(w http.ResponseWriter, r *http.Request) error {
		deviceID, err := gw.authenticateDevice(r)
		if err != nil {
			return err
		}
		return gw.handleNextRun(w, r, deviceID)
	}))
	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request, *deviceRun) error{
		"POST /api/runner/{id}/runs/{name}/heartbeat": gw.handleRunHeartbeat,
		"GET /api/runner/{id}/runs/{name}/input":      gw.handleRunInput,
		"PUT /api/runner/{id}/runs/{name}/output":     gw.handleRunOutput,
		"POST /api/runner/{id}/runs/{name}/fail":      gw.handleRunFailure,
	} {
		mux.HandleFunc(pattern, handleErr(func(w http.ResponseWriter, r *http.Request) error {
			run, err := gw.authenticateDeviceRun(r)
			if err != nil {
				return err
			}
			return handler(w, r, run)
		}))
	}
	return mux
}

func authenticateOwner(r *http.Request) (string, error) {
	logins := r.Header.Values(identityHeader)
	if len(logins) != 1 || logins[0] == "" {
		return "", httpError{http.StatusUnauthorized, "a Tailscale user identity is required"}
	}
	if r.URL.RawQuery != "" {
		return "", httpError{http.StatusBadRequest, "query parameters are not allowed"}
	}
	return logins[0], nil
}

func hashDeviceToken(r *http.Request) (string, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !deviceTokenRe.MatchString(token) {
		return "", httpError{http.StatusUnauthorized, "a device credential is required"}
	}
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:]), nil
}

func (gw *runGateway) authenticateDevice(r *http.Request) (string, error) {
	owner, err := authenticateOwner(r)
	if err != nil {
		return "", err
	}
	tokenHash, err := hashDeviceToken(r)
	if err != nil {
		return "", err
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	dev, ok := gw.devices[r.PathValue("id")]
	if !ok || dev.Owner != owner || subtle.ConstantTimeCompare([]byte(dev.TokenHash), []byte(tokenHash)) != 1 {
		return "", errDeviceDenied
	}
	gw.expireDeviceRuns()
	dev.seenAt = time.Now()
	return r.PathValue("id"), nil
}

func (gw *runGateway) authenticateDeviceRun(r *http.Request) (*deviceRun, error) {
	deviceID, err := gw.authenticateDevice(r)
	if err != nil {
		return nil, err
	}

	gw.mu.Lock()
	run, ok := gw.deviceRuns[r.PathValue("name")]
	found := ok && run.DeviceID == deviceID
	// A finished run still accepts a repeat of the output it already stored.
	active := found && (run.isActive() || (run.status.Phase == phaseSucceeded && r.Method == http.MethodPut))
	gw.mu.Unlock()
	if !found {
		return nil, errRunNotFound
	}
	if !active {
		return nil, errDeviceRunInactive
	}
	return run, gw.checkDeviceRun(r.Context(), run)
}

func (gw *runGateway) checkDeviceRun(ctx context.Context, run *deviceRun) error {
	parent, err := gw.getWorkspaceParent(ctx, run.Parent.Name, run.Parent.UID)
	resultErr := err
	if err == nil {
		err, resultErr = gw.checkActiveRun(parent, run.runRecord), gw.checkRun(parent, run.runRecord)
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	// The run may have succeeded during the lookup, and results outlive a suspension.
	if run.status.Phase == phaseSucceeded {
		err = resultErr
	}
	if !isDenied(err) {
		return err
	}
	if gw.deviceRuns[run.name] != run {
		return err
	}
	if run.status.Phase == phaseSucceeded && !errors.Is(err, errWorkspaceGone) {
		run.drop()
		run.resultCtx, run.drop = context.WithCancel(context.Background())
		return err
	}
	gw.dropDeviceRun(run.name)
	log.Printf("device run canceled name=%q tool=%q device=%q: %v", run.name, run.Tool, run.DeviceID, err) // #nosec G706 -- names are generated or validated and quoted
	return err
}

// verifyDeviceRun checks a run and publishes an output that was already waiting for that check.
func (gw *runGateway) verifyDeviceRun(ctx context.Context, run *deviceRun) error {
	gw.mu.Lock()
	verifying := run.isVerifying()
	gw.mu.Unlock()
	if err := gw.checkDeviceRun(ctx, run); err != nil || !verifying {
		return err
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.deviceRuns[run.name] != run {
		return nil
	}
	if err := gw.root.Rename(path.Join(run.name, unverifiedFile), path.Join(run.name, "output")); err != nil {
		return err
	}
	gw.finishDeviceRun(run, phaseSucceeded, "Completed")
	return gw.syncDir(run.name)
}

func (gw *runGateway) startDeviceRunExpiry(ctx context.Context) {
	ticker := time.NewTicker(deviceRunExpiryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gw.mu.Lock()
			gw.expireDeviceRuns()
			gw.mu.Unlock()
		}
	}
}

func (gw *runGateway) loadDevices() error {
	data, err := gw.root.ReadFile(devicesFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &gw.devices); err != nil {
		return fmt.Errorf("parse %s: %w", devicesFile, err)
	}
	return nil
}

func (gw *runGateway) loadDeviceResults() error {
	names, err := gw.listRunDirs()
	if err != nil {
		return err
	}
	for _, name := range names {
		record, err := gw.readRecord(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		stored, err := gw.hasOutput(name)
		if err != nil {
			return err
		}
		if stored {
			_ = gw.root.Remove(path.Join(name, "input"))
		}
		if _, paired := gw.devices[record.DeviceID]; !paired {
			continue
		}

		run := newDeviceRun(name, record, phaseSucceeded)
		run.status.Reason = "Completed"
		if !stored {
			if _, err := gw.root.Stat(path.Join(name, unverifiedFile)); errors.Is(err, fs.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			run.status = runStatusResponse{Phase: phaseRunning, Reason: reasonVerifying}
		}
		run.cancel()
		gw.deviceRuns[name] = run
	}
	return nil
}

func (gw *runGateway) handleListDevices(w http.ResponseWriter, _ *http.Request, owner string) error {
	now := time.Now()
	views := []deviceView{}
	gw.mu.Lock()
	for id, dev := range gw.devices {
		if dev.Owner == owner {
			views = append(views, deviceView{ID: id, Name: dev.Name, Tools: dev.Tools, Online: dev.isOnline(now)})
		}
	}
	gw.mu.Unlock()
	slices.SortFunc(views, func(a, b deviceView) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, map[string][]deviceView{"devices": views})
	return nil
}

func (gw *runGateway) handleRegisterDevice(w http.ResponseWriter, r *http.Request, owner string) error {
	tokenHash, err := hashDeviceToken(r)
	if err != nil {
		return err
	}
	var request struct {
		Name  string   `json:"name"`
		Tools []string `json:"tools"`
	}
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxRegisterBytes), &request, json.RejectUnknownMembers(true)); err != nil {
		return httpError{http.StatusBadRequest, "invalid request body"}
	}
	if !deviceNameRe.MatchString(request.Name) {
		return httpError{http.StatusBadRequest, "name must be a lowercase DNS label of at most 32 characters"}
	}
	slices.Sort(request.Tools)
	if len(request.Tools) == 0 || len(slices.Compact(slices.Clone(request.Tools))) != len(request.Tools) ||
		slices.ContainsFunc(request.Tools, func(tool string) bool { return !slices.Contains(deviceTools, tool) }) {
		return httpError{http.StatusBadRequest, "tools must be a unique, non-empty subset of " + strings.Join(deviceTools, ", ")}
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	owned := 0
	for _, dev := range gw.devices {
		if dev.Owner != owner {
			continue
		}
		if dev.Name == request.Name {
			return httpError{http.StatusConflict, "you already have a device with this name; remove it first or choose another name"}
		}
		owned++
	}
	if owned >= maxDevicesPerOwner {
		return httpError{http.StatusConflict, "you have too many devices; remove one first"}
	}

	id := "dev-" + strings.ToLower(rand.Text()[:16])
	devices := maps.Clone(gw.devices)
	devices[id] = &device{Owner: owner, Name: request.Name, Tools: request.Tools, TokenHash: tokenHash}
	if err := gw.saveJSON(devicesFile, devices); err != nil {
		return err
	}
	gw.devices = devices
	log.Printf("device registered id=%q name=%q tools=%q", id, request.Name, request.Tools) // #nosec G706 -- name and tools are validated and quoted
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
	return nil
}

func (gw *runGateway) handleDeleteDevice(w http.ResponseWriter, r *http.Request, owner string) error {
	id := r.PathValue("id")
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if dev, ok := gw.devices[id]; !ok || dev.Owner != owner {
		return httpError{http.StatusNotFound, "device not found"}
	}
	devices := maps.Clone(gw.devices)
	delete(devices, id)
	if err := gw.saveJSON(devicesFile, devices); err != nil {
		return err
	}
	gw.devices = devices
	for name, run := range gw.deviceRuns {
		if run.DeviceID == id {
			gw.dropDeviceRun(name)
		}
	}
	log.Printf("device revoked id=%q", id) // #nosec G706 -- id matched a generated device ID and is quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleNextRun(w http.ResponseWriter, r *http.Request, deviceID string) error {
	for {
		run := gw.getNextDeviceRun(deviceID)
		if run == nil {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		if err := gw.checkDeviceRun(r.Context(), run); err != nil {
			if isDenied(err) {
				continue
			}
			return err
		}
		if !gw.claimDeviceRun(run) {
			continue
		}
		log.Printf("device run claimed name=%q tool=%q device=%q", run.name, run.Tool, deviceID) // #nosec G706 -- names are generated or validated and quoted
		writeJSON(w, http.StatusOK, map[string]string{"name": run.name, "tool": run.Tool})
		return nil
	}
}

func (gw *runGateway) getNextDeviceRun(deviceID string) *deviceRun {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	var next *deviceRun
	for _, run := range gw.deviceRuns {
		if run.DeviceID != deviceID {
			continue
		}
		if run.isActive() {
			return nil
		}
		if run.status.Phase == phasePending && (next == nil || run.expiresAt.Before(next.expiresAt)) {
			next = run
		}
	}
	return next
}

func (gw *runGateway) claimDeviceRun(run *deviceRun) bool {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	for _, other := range gw.deviceRuns {
		if other.DeviceID == run.DeviceID && other.isActive() {
			return false
		}
	}
	if gw.deviceRuns[run.name] != run || run.status.Phase != phasePending {
		return false
	}
	run.status.Phase, run.leaseUntil = phaseRunning, time.Now().Add(deviceLease)
	return true
}

func (gw *runGateway) updateActiveRun(run *deviceRun, update func()) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	if gw.deviceRuns[run.name] != run {
		return errRunNotFound
	}
	if !run.isActive() {
		return errDeviceRunInactive
	}
	update()
	return nil
}

func (gw *runGateway) handleRunHeartbeat(w http.ResponseWriter, _ *http.Request, run *deviceRun) error {
	if err := gw.updateActiveRun(run, func() { run.leaseUntil = time.Now().Add(deviceLease) }); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleRunInput(w http.ResponseWriter, r *http.Request, run *deviceRun) error {
	if err := gw.updateActiveRun(run, func() {}); err != nil {
		return err
	}
	return gw.serveRunFile(w, r.WithContext(run.ctx), run.name, "input")
}

func (gw *runGateway) handleRunOutput(w http.ResponseWriter, r *http.Request, run *deviceRun) error {
	gw.mu.Lock()
	uploadCtx := run.ctx
	if run.status.Phase == phaseSucceeded {
		uploadCtx = run.resultCtx
	}
	gw.mu.Unlock()

	verified := true
	written, err := gw.receiveFile(w, r.WithContext(uploadCtx), run.name, "output", func(tmpRel string) error {
		err := gw.checkDeviceRun(r.Context(), run)
		if isDenied(err) {
			return err
		}
		// The runner never retries, so keep its output until gc can check the grant.
		verified = err == nil
		return gw.publishDeviceOutput(run, tmpRel, verified)
	})
	if err != nil {
		switch {
		case isDenied(err):
			return err
		case uploadCtx.Err() != nil || errors.Is(err, os.ErrExist):
			return errDeviceRunInactive
		case errors.Is(err, os.ErrNotExist):
			return errRunNotFound
		default:
			return err
		}
	}

	log.Printf("device run output stored name=%q device=%q bytes=%d verified=%t", run.name, run.DeviceID, written, verified) // #nosec G706 -- names are generated and quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// publishDeviceOutput links an output and updates its run under one lock, so the files a restart loads match the run's status.
func (gw *runGateway) publishDeviceOutput(run *deviceRun, tmpRel string, verified bool) error {
	fileName := "output"
	if !verified {
		fileName = unverifiedFile
	}
	fileRel := path.Join(run.name, fileName)
	var publishErr error
	if err := gw.updateActiveRun(run, func() {
		if publishErr = gw.root.Link(tmpRel, fileRel); publishErr != nil {
			return
		}
		if publishErr = gw.syncDir(run.name); publishErr != nil {
			_ = gw.root.Remove(fileRel)
			return
		}
		if verified {
			gw.finishDeviceRun(run, phaseSucceeded, "Completed")
		} else {
			run.status.Reason = reasonVerifying
		}
	}); err != nil {
		return err
	}
	return publishErr
}

func (gw *runGateway) handleRunFailure(w http.ResponseWriter, _ *http.Request, run *deviceRun) error {
	if err := gw.updateActiveRun(run, func() { gw.finishDeviceRun(run, phaseFailed, "DeviceFailed") }); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) reserveDeviceRun(name string, record runRecord) (*deviceRun, error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	dev, ok := gw.devices[record.DeviceID]
	if !ok {
		return nil, errDeviceUnavailable
	}
	if !dev.isOnline(time.Now()) {
		return nil, errDeviceOffline
	}
	owned, total := 0, 0
	for _, run := range gw.deviceRuns {
		if run.status.Phase == phaseSucceeded {
			continue
		}
		total++
		if gw.devices[run.DeviceID].Owner == dev.Owner {
			owned++
		}
	}
	if owned >= maxRunsPerOwner || total >= maxDeviceRuns {
		return nil, httpError{http.StatusTooManyRequests, "too many active or failed device runs"}
	}

	run := newDeviceRun(name, record, phaseUploading)
	run.expiresAt = time.Now().Add(deviceRunDeadline)
	gw.deviceRuns[name] = run
	return run, nil
}

func (gw *runGateway) queueDeviceRun(run *deviceRun) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if gw.deviceRuns[run.name] != run {
		return errDeviceUnavailable
	}
	if !gw.devices[run.DeviceID].isOnline(time.Now()) {
		return errDeviceOffline
	}
	run.status.Phase = phasePending
	return nil
}

func (gw *runGateway) removeDeviceRun(name string) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.dropDeviceRun(name)
}

// The functions below require gw.mu to be held.

func (gw *runGateway) dropDeviceRun(name string) {
	if run, ok := gw.deviceRuns[name]; ok {
		run.drop()
		delete(gw.deviceRuns, name)
		_ = gw.root.RemoveAll(name)
	}
}

func (gw *runGateway) finishDeviceRun(run *deviceRun, phase, reason string) {
	run.status = runStatusResponse{Phase: phase, Reason: reason}
	run.expiresAt = time.Now().Add(runResultTTLSeconds * time.Second)
	run.cancel()
	if phase == phaseSucceeded {
		_ = gw.root.Remove(path.Join(run.name, "input"))
		return
	}
	_ = gw.root.RemoveAll(run.name)
	log.Printf("device run failed name=%q tool=%q device=%q reason=%q", run.name, run.Tool, run.DeviceID, reason) // #nosec G706 -- names are generated or validated and quoted
}

func (gw *runGateway) expireDeviceRuns() {
	now := time.Now()
	for name, run := range gw.deviceRuns {
		switch {
		case run.status.Phase == phaseUploading || run.status.Phase == phaseSucceeded || run.isVerifying():
		case run.status.Phase == phaseFailed:
			if !now.Before(run.expiresAt) {
				gw.dropDeviceRun(name)
			}
		case !now.Before(run.expiresAt):
			gw.finishDeviceRun(run, phaseFailed, "DeadlineExceeded")
		case run.status.Phase == phaseRunning && !now.Before(run.leaseUntil):
			gw.finishDeviceRun(run, phaseFailed, "DeviceLost")
		case run.status.Phase == phasePending && !gw.devices[run.DeviceID].isOnline(now):
			gw.finishDeviceRun(run, phaseFailed, "DeviceOffline")
		}
	}
}
