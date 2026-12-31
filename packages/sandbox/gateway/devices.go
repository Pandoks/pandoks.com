package main

import (
	"cmp"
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
	"mime"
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
	maxDeviceSlots          = 4
	maxCostPerHour          = 1_000_000
	maxRentalPricePerHour   = 1_000_000
	maxRunsPerOwner         = 4
	maxDeviceRuns           = 8
	deviceLease             = 30 * time.Second
	deviceRunDeadline       = 45 * time.Minute
	deviceRunExpiryInterval = 5 * time.Second
	nextRunWait             = 10 * time.Second
	preferNextRunWait       = "wait=10"

	phaseUploading = "Uploading"
	phasePending   = "Pending"
	phaseRunning   = "Running"
	phaseSucceeded = "Succeeded"
	phaseFailed    = "Failed"

	poolDevices          = "devices"
	poolDevicesOrCluster = "devices-or-cluster"
	targetCluster        = "cluster"
	gpuTool              = "blender-gpu"
)

var (
	deviceTools = []string{"blender", gpuTool, "js-check", "video-frame"}

	deviceNameRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	deviceTokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

	errDeviceUnavailable = httpError{http.StatusForbidden, "the selected device is no longer paired; review the tool's device settings"}
	errDeviceOffline     = httpError{http.StatusServiceUnavailable, "the selected device is offline"}
	errPoolEmpty         = httpError{http.StatusForbidden, "none of your pooled devices offers this tool; add one to the pool or change the tool's assignment"}
	errPoolBusy          = httpError{http.StatusServiceUnavailable, "none of your pooled devices for this tool is online with a free slot"}
	errPoolInput         = httpError{http.StatusBadRequest, "personal devices only accept .blend files, not Python scripts"}
	errDeviceChanged     = httpError{http.StatusConflict, "the device settings changed since you loaded them; reload and try again"}
	errDeviceDenied      = httpError{http.StatusForbidden, "device is not paired or its credential is invalid"}
	errDeviceRunInactive = httpError{http.StatusConflict, "run is not active"}
)

type device struct {
	Owner         string         `json:"owner"`
	Name          string         `json:"name"`
	Tools         []string       `json:"tools"`
	TokenHash     string         `json:"tokenHash"`
	Slots         int            `json:"slots"`
	Pooled        bool           `json:"pooled"`
	CostPerHour   int            `json:"costPerHour"` // in cents
	Draining      bool           `json:"draining"`    // the runner takes no work until its next poll, whatever it still finishes
	RentalPreview *rentalPreview `json:"rentalPreview,omitzero"`
	seenAt        time.Time
	waits         int
	wake          chan struct{} // closed once a queued run can start or the device is removed
}

type rentalPreview struct {
	MaxSlots     int `json:"maxSlots"`     // 0 for automatic
	PricePerHour int `json:"pricePerHour"` // in cents per slot
}

func (dev *device) wakeWaits() {
	if dev.wake != nil {
		close(dev.wake)
		dev.wake = nil
	}
}

func (dev *device) isOnline(now time.Time) bool {
	return !dev.Draining && now.Sub(dev.seenAt) < deviceLease
}

type deviceView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Tools       []string `json:"tools"`
	Online      bool     `json:"online"`
	Pooled      bool     `json:"pooled"`
	CostPerHour int      `json:"costPerHour"`
	Slots       int      `json:"slots"`
	Busy        int      `json:"busy"`

	RentalPreview *rentalPreviewView `json:"rentalPreview,omitzero"`
}

type rentalPreviewView struct {
	MaxSlots     int `json:"maxSlots"`
	PricePerHour int `json:"pricePerHour"`
	SpareSlots   int `json:"spareSlots"`
}

type deviceSettings struct {
	Pooled      *bool `json:"pooled"`
	CostPerHour *int  `json:"costPerHour"`
}

func (settings *deviceSettings) isComplete() bool {
	return settings.Pooled != nil && settings.CostPerHour != nil
}

// deviceRun is guarded by runGateway.mu, except for the fields before resultCtx, which never change.
type deviceRun struct {
	runRecord
	name   string
	job    *job            // nil for a workspace's run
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

func (run *deviceRun) holdsSlot() bool {
	return run.status.Phase == phaseUploading || run.status.Phase == phasePending || run.isActive()
}

func isPool(route string) bool { return route == poolDevices || route == poolDevicesOrCluster }

func (gw *runGateway) deviceHandler() http.Handler {
	mux := http.NewServeMux()
	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request, string) error{
		"GET /api/devices":                        gw.handleListDevices,
		"PUT /api/devices/{id}":                   gw.handleUpdateDevice,
		"DELETE /api/devices/{id}":                gw.handleDeleteDevice,
		"PUT /api/devices/{id}/rental-preview":    gw.handleSaveRentalPreview,
		"DELETE /api/devices/{id}/rental-preview": gw.handleDeleteRentalPreview,
		"POST /api/runner/register":               gw.handleRegisterDevice,
	} {
		mux.HandleFunc(pattern, handleErr(func(w http.ResponseWriter, r *http.Request) error {
			owner, err := authenticateOwner(r)
			if err != nil {
				return err
			}
			return handler(w, r, owner)
		}))
	}

	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request, string) error{
		"POST /api/runner/{id}/next":  gw.handleNextRun,
		"POST /api/runner/{id}/drain": gw.handleDrainDevice,
	} {
		mux.HandleFunc(pattern, handleErr(func(w http.ResponseWriter, r *http.Request) error {
			deviceID, err := gw.authenticateDevice(r)
			if err != nil {
				return err
			}
			return handler(w, r, deviceID)
		}))
	}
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
	gw.registerJobRoutes(mux)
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
	if run.job != nil {
		return nil // only its device's removal revokes it, which ends the run
	}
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
			gw.expireJobs()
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
	for _, dev := range gw.devices {
		if dev.Slots < 1 || dev.Slots > maxDeviceSlots {
			return fmt.Errorf("invalid slot count for %s in %s", dev.Name, devicesFile)
		}
	}
	return nil
}

// loadDeviceRuns restores results and accepted runs, but not submissions that were never acknowledged.
func (gw *runGateway) loadDeviceRuns() error {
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
		if record.Job.Key != "" {
			if err := gw.loadJob(name, record); err != nil {
				return err
			}
			continue
		}
		stored, err := gw.hasOutput(name)
		if err != nil {
			return err
		}
		if stored {
			_ = gw.root.Remove(path.Join(name, "input"))
		}
		_, paired := gw.devices[record.DeviceID]
		if record.DeviceID == "" || (!paired && (record.Pool == "" || !stored)) {
			continue
		}
		unverified, err := gw.hasFile(name, unverifiedFile)
		if err != nil {
			return err
		}
		accepted, err := gw.hasFile(name, "input")
		if err != nil {
			return err
		}

		if !stored && !unverified && (!accepted || record.Phase == "") {
			continue
		}

		run := newDeviceRun(name, record, record.Phase)
		switch {
		case stored:
			run.status = runStatusResponse{Phase: phaseSucceeded, Reason: "Completed"}
			run.cancel()
		case unverified:
			run.status = runStatusResponse{Phase: phaseRunning, Reason: reasonVerifying}
			run.cancel()
		default:
			run.expiresAt, run.leaseUntil = record.ExpiresAt, record.LeaseUntil
			if record.Phase == phasePending {
				run.leaseUntil = time.Now().Add(deviceLease) // for the device to reach the restarted gateway
			}
		}
		gw.deviceRuns[name] = run
	}
	return nil
}

func (gw *runGateway) handleListDevices(w http.ResponseWriter, _ *http.Request, owner string) error {
	views := []deviceView{}
	gw.mu.Lock()
	gw.expireDeviceRuns()
	now := time.Now()
	for id, dev := range gw.devices {
		if dev.Owner == owner {
			busy, _ := gw.countSlots(id, "", (*deviceRun).holdsSlot)
			view := deviceView{
				ID: id, Name: dev.Name, Tools: dev.Tools, Online: dev.isOnline(now),
				Pooled: dev.Pooled, CostPerHour: dev.CostPerHour, Slots: dev.Slots, Busy: busy,
			}
			if preview := dev.RentalPreview; preview != nil {
				view.RentalPreview = &rentalPreviewView{preview.MaxSlots, preview.PricePerHour, gw.estimateSpareSlots(id, busy, now)}
			}
			views = append(views, view)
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
	request := struct {
		Name  string   `json:"name"`
		Tools []string `json:"tools"`
		Slots int      `json:"slots"`
	}{Slots: 1}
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
	if request.Slots < 1 || request.Slots > maxDeviceSlots {
		return httpError{http.StatusBadRequest, fmt.Sprintf("slots must be between 1 and %d", maxDeviceSlots)}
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
	dev := &device{Owner: owner, Name: request.Name, Tools: request.Tools, TokenHash: tokenHash, Slots: request.Slots}
	if err := gw.saveDevice(id, dev); err != nil {
		return err
	}
	log.Printf("device registered id=%q name=%q tools=%q", id, request.Name, request.Tools) // #nosec G706 -- name and tools are validated and quoted
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
	return nil
}

// handleUpdateDevice only affects later placements, so runs a device already accepted still finish.
func (gw *runGateway) handleUpdateDevice(w http.ResponseWriter, r *http.Request, owner string) error {
	var request struct {
		deviceSettings
		Previous *deviceSettings `json:"previous"`
	}
	if err := readSettings(w, r, &request); err != nil {
		return err
	}
	if !request.isComplete() || *request.CostPerHour < 0 || *request.CostPerHour > maxCostPerHour {
		return httpError{http.StatusBadRequest, fmt.Sprintf("pooled and costPerHour are required, and costPerHour must be between 0 and %d cents", maxCostPerHour)}
	}
	previous := request.Previous
	if previous != nil && !previous.isComplete() {
		return httpError{http.StatusBadRequest, "previous needs both pooled and costPerHour"}
	}

	id := r.PathValue("id")
	if err := gw.updateDevice(id, owner, func(dev *device) error {
		if previous != nil && (*previous.Pooled != dev.Pooled || *previous.CostPerHour != dev.CostPerHour) {
			return errDeviceChanged
		}
		dev.Pooled, dev.CostPerHour = *request.Pooled, *request.CostPerHour
		return nil
	}); err != nil {
		return err
	}
	log.Printf("device updated id=%q pooled=%t cost_per_hour=%d", id, *request.Pooled, *request.CostPerHour) // #nosec G706 -- id matched a generated device ID and is quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleSaveRentalPreview(w http.ResponseWriter, r *http.Request, owner string) error {
	var request struct {
		MaxSlots     *int `json:"maxSlots"`
		PricePerHour *int `json:"pricePerHour"`
	}
	if err := readSettings(w, r, &request); err != nil {
		return err
	}
	if request.MaxSlots == nil || request.PricePerHour == nil || *request.PricePerHour < 1 || *request.PricePerHour > maxRentalPricePerHour {
		return httpError{http.StatusBadRequest, fmt.Sprintf("maxSlots and pricePerHour are required, and pricePerHour must be between 1 and %d cents", maxRentalPricePerHour)}
	}

	if err := gw.updateDevice(r.PathValue("id"), owner, func(dev *device) error {
		if *request.MaxSlots < 0 || *request.MaxSlots > dev.Slots {
			return httpError{http.StatusBadRequest, fmt.Sprintf("maxSlots must be between 0 and %d", dev.Slots)}
		}
		dev.RentalPreview = &rentalPreview{*request.MaxSlots, *request.PricePerHour}
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleDeleteRentalPreview(w http.ResponseWriter, r *http.Request, owner string) error {
	if err := gw.updateDevice(r.PathValue("id"), owner, func(dev *device) error {
		dev.RentalPreview = nil
		return nil
	}); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func readSettings(w http.ResponseWriter, r *http.Request, target any) error {
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
		return httpError{http.StatusUnsupportedMediaType, "Content-Type must be application/json"}
	}
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxRegisterBytes), target, json.RejectUnknownMembers(true)); err != nil {
		return httpError{http.StatusBadRequest, "invalid request body"}
	}
	return nil
}

func (gw *runGateway) updateDevice(id, owner string, update func(*device) error) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	dev, ok := gw.devices[id]
	if !ok || dev.Owner != owner {
		return httpError{http.StatusNotFound, "device not found"}
	}
	updated := *dev
	if err := update(&updated); err != nil {
		return err
	}
	return gw.saveDevice(id, &updated)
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
	gw.devices[id].wakeWaits()
	gw.devices = devices
	for name, run := range gw.deviceRuns {
		isAcceptedJob := run.job != nil && run.job.isActive()
		if run.DeviceID == id && !isAcceptedJob && (run.Pool == "" || run.status.Phase != phaseSucceeded) {
			gw.dropDeviceRun(name)
		}
	}
	// This fails the accepted jobs of the device, which keep their records.
	gw.expireDeviceRuns()
	log.Printf("device revoked id=%q", id) // #nosec G706 -- id matched a generated device ID and is quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleDrainDevice(w http.ResponseWriter, _ *http.Request, deviceID string) error {
	if err := gw.setDraining(deviceID, true); err != nil {
		return err
	}
	log.Printf("device draining id=%q", deviceID) // #nosec G706 -- id matched a generated device ID and is quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) setDraining(deviceID string, draining bool) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	dev, ok := gw.devices[deviceID]
	if !ok {
		return errDeviceDenied
	}
	if dev.Draining == draining {
		return nil
	}
	updated := *dev
	updated.Draining = draining
	if err := gw.saveDevice(deviceID, &updated); err != nil {
		return err
	}
	if draining {
		gw.expireDeviceRuns()
	}
	return nil
}

func (gw *runGateway) handleNextRun(w http.ResponseWriter, r *http.Request, deviceID string) error {
	if err := gw.setDraining(deviceID, false); err != nil {
		return err
	}
	for {
		run, wake, err := gw.getNextDeviceRun(deviceID)
		if err != nil {
			return err
		}
		if run == nil {
			if r.Header.Get("Prefer") == preferNextRunWait {
				return gw.waitForRun(w, r, deviceID, wake)
			}
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		if err := gw.checkDeviceRun(r.Context(), run); err != nil {
			if isDenied(err) {
				continue
			}
			return err
		}
		claimed, err := gw.claimDeviceRun(run)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		log.Printf("device run claimed name=%q tool=%q device=%q", run.name, run.Tool, deviceID) // #nosec G706 -- names are generated or validated and quoted
		writeJSON(w, http.StatusOK, map[string]string{"name": run.name, "tool": run.Tool})
		return nil
	}
}

// waitForRun only tells the runner to poll again, because a claim sent over a connection that died while waiting would be lost.
func (gw *runGateway) waitForRun(w http.ResponseWriter, r *http.Request, deviceID string, wake <-chan struct{}) error {
	addWait := func(change int) (waits int, paired bool) {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		dev, paired := gw.devices[deviceID]
		if !paired {
			return 0, false
		}
		dev.waits += change
		return dev.waits, true
	}

	waits, paired := addWait(1)
	woken := false
	if paired && waits <= maxDeviceSlots {
		timeout := time.NewTimer(nextRunWait)
		defer timeout.Stop()
		select {
		case <-wake:
			woken = true
		case <-timeout.C:
		case <-r.Context().Done():
		}
	}
	if _, paired = addWait(-1); !paired {
		return errDeviceDenied
	}
	if woken {
		writeJSON(w, http.StatusOK, struct{}{})
		return nil
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// getNextDeviceRun also returns a channel that closes when a queued run can start after this lookup or the device is removed.
func (gw *runGateway) getNextDeviceRun(deviceID string) (next *deviceRun, wake <-chan struct{}, err error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	dev, ok := gw.devices[deviceID]
	if !ok {
		return nil, nil, errDeviceDenied
	}
	if dev.wake == nil {
		dev.wake = make(chan struct{})
	}
	return gw.findClaimableRun(deviceID), dev.wake, nil
}

// claimDeviceRun saves the claim before the device learns of it, so neither a lost reply nor a restart offers the run again.
func (gw *runGateway) claimDeviceRun(run *deviceRun) (bool, error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	if gw.deviceRuns[run.name] != run || run.status.Phase != phasePending {
		return false, nil
	}
	if _, free := gw.countSlots(run.DeviceID, run.Tool, (*deviceRun).isActive); !free {
		return false, nil
	}
	leaseUntil := time.Now().Add(deviceLease)
	if err := gw.saveDeviceRun(run, phaseRunning, leaseUntil); err != nil {
		return false, err
	}
	run.status.Phase, run.leaseUntil = phaseRunning, leaseUntil
	return true, nil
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
	var saveErr error
	if err := gw.updateActiveRun(run, func() {
		leaseUntil := time.Now().Add(deviceLease)
		if saveErr = gw.saveDeviceRun(run, phaseRunning, leaseUntil); saveErr == nil {
			run.leaseUntil = leaseUntil
		}
	}); err != nil {
		return err
	}
	if saveErr != nil {
		return saveErr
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
	if run.job != nil {
		return gw.receiveJobOutput(w, r, run.job)
	}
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
			gw.wakeForClaimableRun(run.DeviceID)
		}
	}); err != nil {
		return err
	}
	return publishErr
}

func (gw *runGateway) handleRunFailure(w http.ResponseWriter, _ *http.Request, run *deviceRun) error {
	var saveErr error
	if err := gw.updateActiveRun(run, func() {
		if run.job != nil {
			saveErr = gw.finishJob(run.job, phaseFailed, "DeviceFailed", nil)
			return
		}
		gw.finishDeviceRun(run, phaseFailed, "DeviceFailed")
	}); err != nil {
		return err
	}
	if saveErr != nil {
		return saveErr
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// reserveDeviceRun also chooses the device of a pooled run, under the same lock that enforces every limit.
func (gw *runGateway) reserveDeviceRun(name string, record runRecord) (*deviceRun, error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	if record.Pool != "" {
		if record.DeviceID = gw.choosePooledDevice(record.Owner, record.Tool); record.DeviceID == "" {
			return nil, errPoolBusy
		}
	}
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
		if run.Owner == record.Owner {
			owned++
		}
	}
	if owned >= maxRunsPerOwner || total >= maxDeviceRuns {
		return nil, httpError{http.StatusTooManyRequests, "too many active or failed device runs"}
	}

	run := newDeviceRun(name, record, phaseUploading)
	if run.job = gw.jobs[name]; run.job != nil {
		run.job.DeviceID = record.DeviceID
	}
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
	if err := gw.saveDeviceRun(run, phasePending, time.Time{}); err != nil {
		return err
	}
	run.status.Phase = phasePending
	gw.wakeForClaimableRun(run.DeviceID)
	return nil
}

func (gw *runGateway) removeDeviceRun(name string) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.dropDeviceRun(name)
}

// The functions below require gw.mu to be held.

func (gw *runGateway) saveDevice(id string, dev *device) error {
	devices := maps.Clone(gw.devices)
	devices[id] = dev
	if err := gw.saveJSON(devicesFile, devices); err != nil {
		return err
	}
	gw.devices = devices
	return nil
}

// choosePooledDevice returns the cheapest usable device of owner's pool, then the least busy one, or "" without one.
func (gw *runGateway) choosePooledDevice(owner, tool string) string {
	now := time.Now()
	chosen, chosenBusy := "", 0
	for id, dev := range gw.devices {
		if dev.Owner != owner || !dev.Pooled || !dev.isOnline(now) || !slices.Contains(dev.Tools, tool) {
			continue
		}
		busy, free := gw.countSlots(id, tool, (*deviceRun).holdsSlot)
		if !free {
			continue
		}
		if chosen == "" || cmp.Or(cmp.Compare(dev.CostPerHour, gw.devices[chosen].CostPerHour), cmp.Compare(busy, chosenBusy), cmp.Compare(id, chosen)) < 0 {
			chosen, chosenBusy = id, busy
		}
	}
	return chosen
}

// countSlots counts a device's runs that occupy a slot and reports whether tool may take another: a GPU runs one job at a time.
func (gw *runGateway) countSlots(deviceID, tool string, occupies func(*deviceRun) bool) (busy int, free bool) {
	gpuBusy := false
	for _, run := range gw.deviceRuns {
		if run.DeviceID == deviceID && occupies(run) {
			busy++
			gpuBusy = gpuBusy || run.Tool == gpuTool
		}
	}
	return busy, busy < gw.devices[deviceID].Slots && (tool != gpuTool || !gpuBusy)
}

// estimateSpareSlots keeps one slot free for the owner's next run, and every slot while one of their runs is queued.
func (gw *runGateway) estimateSpareSlots(deviceID string, busy int, now time.Time) int {
	dev := gw.devices[deviceID]
	queued, _ := gw.countSlots(deviceID, "", func(run *deviceRun) bool { return run.status.Phase == phasePending })
	if !dev.isOnline(now) || queued > 0 {
		return 0
	}
	spare := max(0, dev.Slots-busy-1)
	if dev.RentalPreview.MaxSlots > 0 {
		spare = min(spare, dev.RentalPreview.MaxSlots)
	}
	return spare
}

// findClaimableRun returns the queued run with the earliest deadline, usually the oldest, that has a free slot on the device.
func (gw *runGateway) findClaimableRun(deviceID string) *deviceRun {
	var next *deviceRun
	for _, run := range gw.deviceRuns {
		if run.DeviceID != deviceID || run.status.Phase != phasePending || (next != nil && !run.expiresAt.Before(next.expiresAt)) {
			continue
		}
		if _, free := gw.countSlots(deviceID, run.Tool, (*deviceRun).isActive); free {
			next = run
		}
	}
	return next
}

// wakeForClaimableRun leaves polls held while queued runs still wait for a slot or the GPU.
func (gw *runGateway) wakeForClaimableRun(deviceID string) {
	if dev, ok := gw.devices[deviceID]; ok && gw.findClaimableRun(deviceID) != nil {
		dev.wakeWaits()
	}
}

func (gw *runGateway) saveDeviceRun(run *deviceRun, phase string, leaseUntil time.Time) error {
	if run.job != nil {
		return gw.updateJob(run.job, func(record *runRecord) {
			record.Phase, record.LeaseUntil = phase, leaseUntil
			if phase == phaseRunning && record.Job.StartedAt.IsZero() {
				record.Job.StartedAt = getJobTime()
			}
		})
	}
	record := run.runRecord
	record.Phase, record.ExpiresAt, record.LeaseUntil = phase, run.expiresAt, leaseUntil
	return gw.saveJSON(path.Join(run.name, recordFile), record)
}

func (gw *runGateway) dropDeviceRun(name string) {
	if run, ok := gw.deviceRuns[name]; ok {
		run.drop()
		delete(gw.deviceRuns, name)
		gw.removeRunFiles(name)
		gw.wakeForClaimableRun(run.DeviceID)
	}
}

// removeRunFiles also syncs the removal, so that a crash cannot bring an ended run back.
func (gw *runGateway) removeRunFiles(name string) {
	_ = gw.root.RemoveAll(name)
	_ = gw.syncDir(".")
}

func (gw *runGateway) finishDeviceRun(run *deviceRun, phase, reason string) {
	if run.job != nil {
		gw.failJob(run.job, reason) // a job succeeds in publishJobOutput
		return
	}
	run.status = runStatusResponse{Phase: phase, Reason: reason}
	run.expiresAt = time.Now().Add(runResultTTLSeconds * time.Second)
	run.cancel()
	gw.wakeForClaimableRun(run.DeviceID)
	if phase == phaseSucceeded {
		_ = gw.root.Remove(path.Join(run.name, "input"))
		return
	}
	gw.removeRunFiles(run.name)
	log.Printf("device run failed name=%q tool=%q device=%q reason=%q", run.name, run.Tool, run.DeviceID, reason) // #nosec G706 -- names are generated or validated and quoted
}

func (gw *runGateway) expireDeviceRuns() {
	now := time.Now()
	for name, run := range gw.deviceRuns {
		dev := gw.devices[run.DeviceID] // nil only for a result that outlived its device or a job that must fail
		switch {
		case run.status.Phase == phaseUploading || run.status.Phase == phaseSucceeded || run.isVerifying():
		case run.status.Phase == phaseFailed:
			if !now.Before(run.expiresAt) {
				gw.dropDeviceRun(name)
			}
		case !now.Before(run.expiresAt):
			gw.finishDeviceRun(run, phaseFailed, "DeadlineExceeded")
		case dev == nil:
			gw.finishDeviceRun(run, phaseFailed, "DeviceRemoved")
		case run.status.Phase == phaseRunning && !now.Before(run.leaseUntil):
			gw.finishDeviceRun(run, phaseFailed, "DeviceLost")
		case run.status.Phase == phasePending && !dev.isOnline(now) && (dev.Draining || !now.Before(run.leaseUntil)):
			gw.finishDeviceRun(run, phaseFailed, "DeviceOffline")
		}
	}
}
