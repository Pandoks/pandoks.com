package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	runDataDir             = "/data"
	recordFile             = "run.json"
	maxFileBytes           = 256 << 20
	maxStoredBytes         = 7<<29 + maxStoredLogBytes // of the 4Gi volume
	maxStoredBytesPerOwner = 2<<30 + maxStoredLogBytes
	maxStoredRunsPerOwner  = 64
	maxStoredLogBytes      = maxStoredRunsPerOwner * maxLogBytes // so that logs never cost an owner an active job
	maxRunLifetime         = time.Hour
	runResultTTLSeconds    = 300
	transferTimeout        = 10 * time.Minute
	gcInterval             = time.Minute
	claimSettleTime        = 2 * time.Minute
	maxConcurrentTransfers = 8
)

type containerStatus struct {
	Name  string `json:"name"`
	State struct {
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
		Running *struct {
			StartedAt time.Time `json:"startedAt"`
		} `json:"running"`
		Terminated *struct {
			ExitCode  int       `json:"exitCode"`
			Reason    string    `json:"reason"`
			StartedAt time.Time `json:"startedAt"`
		} `json:"terminated"`
	} `json:"state"`
}

type runStatusResponse struct {
	Phase    string `json:"phase"`
	ExitCode *int   `json:"exitCode"`
	Reason   string `json:"reason"`
	Target   string `json:"target,omitzero"`

	podUID           string
	commandStartedAt time.Time
}

var (
	errToolNotGranted      = httpError{http.StatusForbidden, "workspace is not authorized for tool"}
	errInvalidDeviceRoutes = httpError{http.StatusForbidden, "workspace has invalid device assignments"}
	errOwnerChanged        = httpError{http.StatusForbidden, "the workspace owner changed after the run started"}
	errSuspended           = httpError{http.StatusForbidden, "the workspace was suspended after the run started"}
	errRunNotFound         = httpError{http.StatusNotFound, "run not found"}
	errUploadInProgress    = httpError{http.StatusConflict, "another upload of this file is in progress"}
	errStorageFull         = httpError{http.StatusInsufficientStorage, "run storage is full; try again after finished runs are deleted"}
	errOwnerStorageFull    = httpError{http.StatusInsufficientStorage, "you have too many active and finished runs; save finished outputs, then delete them with sandbox-run delete, or compute delete for your own jobs"}
	errSubmitting          = httpError{http.StatusConflict, "a run is still being submitted; try again after its submission ends"}
	errUnconfirmed         = httpError{http.StatusConflict, "the run may still start; try deleting it again in a few minutes"}
	errRouteChanged        = httpError{http.StatusForbidden, "the device assignment for this tool changed after the run started"}
)

type runParent struct {
	ref          ownerReference
	annotations  map[string]string
	shutdownTime string
	deviceByTool map[string]string
}

func (parent *runParent) isWorkspace() bool { return parent.ref.Kind == "Sandbox" }

type runGateway struct {
	kube     *kubeClient
	root     *os.Root
	tools    map[string]struct{}
	sem      chan struct{}
	mu       sync.Mutex
	inFlight map[string]string
	writing  map[string]string // run owner by file being uploaded, which can outlast the run's directory

	devices    map[string]*device
	deviceRuns map[string]*deviceRun
	jobs       map[string]*job
	downloads  map[*ownedRun]context.CancelFunc // of cluster outputs
}

// runRecord is stored beside a run's files, but for a temporary sandbox only until its claim is known to exist.
type runRecord struct {
	Tool         string         `json:"tool"`
	DeviceID     string         `json:"deviceID"`
	Owner        string         `json:"owner"`
	Parent       ownerReference `json:"parent"`
	SuspensionID string         `json:"suspensionID"`
	Unconfirmed  bool           `json:"unconfirmed"` // Kubernetes has not acknowledged the claim
	Pool         string         `json:"pool"`        // policy that chose DeviceID, or the cluster when that is empty
	Phase        string         `json:"phase"`       // of an accepted device run without output
	ExpiresAt    time.Time      `json:"expiresAt"`
	LeaseUntil   time.Time      `json:"leaseUntil"`
	Job          jobRecord      `json:"job,omitzero"` // of a run its owner submitted without a workspace
}

// target names where a pool placed a run, and is empty without a pool.
func (record *runRecord) target() string {
	if record.Pool == "" {
		return ""
	}
	return cmp.Or(record.DeviceID, targetCluster)
}

type ownedRun struct {
	runRecord
	name         string
	claim        *sandboxClaim
	deviceRun    *deviceRun
	deviceStatus runStatusResponse
	resultCtx    context.Context
}

type runView struct {
	Name   string `json:"name"`
	Tool   string `json:"tool"`
	Phase  string `json:"phase"`
	Target string `json:"target,omitzero"`
}

func newRunGateway(kube *kubeClient, dataDir string, tools map[string]struct{}) (*runGateway, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, fmt.Errorf("open run data dir %q: %w", dataDir, err)
	}
	matches, _ := fs.Glob(root.FS(), "run-*/.tmp-*")
	for _, rel := range matches {
		_ = root.Remove(rel)
	}
	gw := &runGateway{
		kube:       kube,
		root:       root,
		tools:      tools,
		sem:        make(chan struct{}, maxConcurrentTransfers),
		inFlight:   make(map[string]string),
		writing:    make(map[string]string),
		devices:    make(map[string]*device),
		deviceRuns: make(map[string]*deviceRun),
		jobs:       make(map[string]*job),
		downloads:  make(map[*ownedRun]context.CancelFunc),
	}
	if err := gw.loadDevices(); err != nil {
		return nil, fmt.Errorf("load devices: %w", err)
	}
	if err := gw.loadDeviceRuns(); err != nil {
		return nil, fmt.Errorf("load device runs: %w", err)
	}
	return gw, nil
}

func handleErr(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeHTTPError(w, err)
		}
	}
}

type runHandler func(http.ResponseWriter, *http.Request, *runParent) error

func handleCaller(authenticate func(*http.Request) (*runParent, error), handler runHandler) http.HandlerFunc {
	return handleErr(func(w http.ResponseWriter, r *http.Request) error {
		caller, err := authenticate(r)
		if err != nil {
			return err
		}
		if r.URL.RawQuery != "" {
			return httpError{http.StatusBadRequest, "query parameters are not allowed"}
		}
		return handler(w, r, caller)
	})
}

func (gw *runGateway) registerRunRoutes(mux *http.ServeMux, authenticate func(*http.Request) (*runParent, error)) {
	for pattern, handler := range map[string]runHandler{
		"GET /v1/tools":              gw.handleListTools,
		"POST /v1/runs/{tool}":       gw.handleSubmitRun,
		"GET /v1/runs/{name}":        gw.handleGetRun,
		"GET /v1/runs/{name}/output": gw.handleGetOutput,
		"DELETE /v1/runs/{name}":     gw.handleDeleteRun,
	} {
		mux.HandleFunc(pattern, handleCaller(authenticate, handler))
	}
}

func (gw *runGateway) workspaceHandler() http.Handler {
	mux := http.NewServeMux()
	gw.registerRunRoutes(mux, gw.authenticateWorkspace)
	mux.HandleFunc("GET /v1/runs", handleCaller(gw.authenticateWorkspace, gw.handleListRuns))
	return mux
}

func (gw *runGateway) workerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /input", handleErr(func(w http.ResponseWriter, r *http.Request) error {
		caller, err := gw.authenticateWorker(r)
		if err != nil {
			return err
		}
		if caller.job != nil {
			r = r.WithContext(caller.job.ctx)
		}
		return gw.serveRunFile(w, r, caller.runName, "input")
	}))
	mux.HandleFunc("PUT /output", handleErr(gw.handleWorkerOutput))
	mux.HandleFunc("PUT /logs", handleErr(gw.handleWorkerLogs))
	return mux
}

func (gw *runGateway) startGC(ctx context.Context) {
	gw.gcOnce(ctx)
	ticker := time.NewTicker(gcInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gw.gcOnce(ctx)
		}
	}
}

func (gw *runGateway) gcOnce(ctx context.Context) {
	names, err := gw.listRunDirs()
	if err != nil {
		log.Printf("run gc: read data dir: %v", err)
		return
	}
	gw.mu.Lock()
	gw.expireDeviceRuns()
	active := slices.Collect(maps.Values(gw.inFlight))
	active = slices.AppendSeq(active, maps.Keys(gw.deviceRuns))
	active = slices.AppendSeq(active, maps.Keys(gw.jobs))
	deviceRuns := slices.Collect(maps.Values(gw.deviceRuns))
	downloads := maps.Clone(gw.downloads)
	gw.mu.Unlock()

	for _, run := range deviceRuns {
		if err := gw.verifyDeviceRun(ctx, run); err != nil && !isDenied(err) {
			log.Printf("run gc: check workspace of device run=%q: %v", run.name, err)
		}
	}
	for run, cancel := range downloads {
		if run.Parent.Kind != "Sandbox" {
			continue
		}
		parent, err := gw.getWorkspaceParent(ctx, run.Parent.Name, run.Parent.UID)
		if err == nil {
			err = gw.checkRun(parent, run.runRecord)
		}
		if isDenied(err) {
			cancel()
		} else if err != nil {
			log.Printf("run gc: check workspace of downloading run=%q: %v", run.name, err)
		}
	}

	candidates := slices.DeleteFunc(names, func(name string) bool { return slices.Contains(active, name) })
	claims, err := gw.kube.listClaims(ctx, labelParentUID)
	if err != nil {
		log.Printf("run gc: list worker claims: %v", err)
		return
	}
	live := make(map[string]struct{}, len(claims))
	for _, claim := range claims {
		live[claim.Metadata.Name] = struct{}{}
		gw.cancelUnauthorizedWorkspaceRun(ctx, &claim)
	}
	for _, name := range candidates {
		if _, ok := live[name]; ok {
			continue
		}
		hadOutput, err := gw.hasOutput(name)
		var keep bool
		if err == nil {
			keep, err = gw.mustKeepRun(ctx, name)
		}
		if err != nil {
			log.Printf("run gc: check run=%q: %v", name, err)
			continue
		}
		if keep {
			continue
		}
		if err := gw.removeOrphan(name, hadOutput); err != nil {
			log.Printf("run gc: remove run=%q: %v", name, err)
		}
	}
}

// removeOrphan spares an output that is still being transferred or was stored after hadOutput was read.
func (gw *runGateway) removeOrphan(name string, hadOutput bool) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	_, uploading := gw.writing[path.Join(name, "output")]
	stored, err := gw.hasOutput(name)
	if err != nil || uploading || stored != hadOutput {
		return err
	}
	for run := range gw.downloads {
		if run.name == name {
			return nil
		}
	}
	if err := gw.root.RemoveAll(name); err != nil {
		return err
	}
	log.Printf("run gc: removed orphaned run=%q", name)
	return nil
}

// mustKeepRun reports whether a run without a claim holds a live workspace's output or may still get its claim.
func (gw *runGateway) mustKeepRun(ctx context.Context, name string) (bool, error) {
	record, err := gw.readRecord(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	// Device runs are kept through deviceRuns, so one missing there was already dropped.
	if err != nil || record.DeviceID != "" {
		return false, err
	}
	stored, err := gw.hasOutput(name)
	if err != nil {
		return false, err
	}
	if !stored {
		return gw.isSettling(name)
	}
	if record.Parent.Kind != "Sandbox" {
		return false, nil
	}
	_, err = gw.kube.getWorkspace(ctx, record.Parent.Name, record.Parent.UID)
	if errors.Is(err, errWorkspaceGone) {
		return false, nil
	}
	if isDenied(err) {
		return true, nil
	}
	return true, err
}

// isSettling reports whether a run without a claim may still get one: its creation follows the input and can outlast a lost reply.
func (gw *runGateway) isSettling(name string) (bool, error) {
	input, err := gw.root.Stat(path.Join(name, "input"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil && time.Since(input.ModTime()) < claimSettleTime, err
}

func (gw *runGateway) cancelUnauthorizedWorkspaceRun(ctx context.Context, claim *sandboxClaim) {
	ref, tool, ok := claim.workerParent()
	if !ok || ref.Kind != "Sandbox" || claim.Metadata.DeletionTimestamp != "" {
		return
	}
	err := gw.checkClusterRun(ctx, claim.Metadata.Name)
	if err == nil {
		return
	}
	if !isDenied(err) && !errors.Is(err, errRunNotFound) {
		log.Printf("run gc: check workspace of run=%q: %v", claim.Metadata.Name, err)
		return
	}
	if err := gw.cancelWorker(ctx, claim.Metadata.Name); err != nil {
		log.Printf("run gc: cancel run=%q: %v", claim.Metadata.Name, err)
		return
	}
	log.Printf("run gc: canceled unauthorized workspace run=%q tool=%q", claim.Metadata.Name, tool)
}

func (gw *runGateway) deleteClaim(ctx context.Context, name string) error {
	err := gw.kube.do(ctx, http.MethodDelete, sandboxClaimsPath+"/"+name, nil, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// cancelWorker also removes the input, so the run no longer counts as settling, but never an output stored meanwhile.
func (gw *runGateway) cancelWorker(ctx context.Context, name string) error {
	if err := gw.deleteClaim(ctx, name); err != nil {
		return err
	}
	if err := gw.root.Remove(path.Join(name, "input")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// checkClusterRun reports whether the worker of a workspace run may continue.
func (gw *runGateway) checkClusterRun(ctx context.Context, name string) error {
	record, err := gw.readRecord(name)
	if errors.Is(err, fs.ErrNotExist) {
		return errRunNotFound
	}
	if err != nil {
		return err
	}
	parent, err := gw.getWorkspaceParent(ctx, record.Parent.Name, record.Parent.UID)
	if err != nil {
		return err
	}
	return gw.checkActiveRun(parent, record)
}

// checkActiveRun also refuses work from before a suspension, which only its finished results outlive.
func (gw *runGateway) checkActiveRun(parent *runParent, record runRecord) error {
	if parent.annotations[annotationSuspensionID] != record.SuspensionID {
		return errSuspended
	}
	if err := gw.checkRun(parent, record); err != nil || record.Pool == "" {
		return err
	}
	return gw.checkRoute(parent, record)
}

// checkRun reports whether parent may see a run. Pooled runs outlive a changed assignment or a removed device, but not the grant.
func (gw *runGateway) checkRun(parent *runParent, record runRecord) error {
	if parent.annotations[annotationWorkspaceOwner] != record.Owner {
		return errOwnerChanged
	}
	if record.Pool != "" && claimAllowsTool(parent.annotations, record.Tool) {
		return nil
	}
	return gw.checkRoute(parent, record)
}

// checkRoute reports whether parent may still run a tool where record placed it.
func (gw *runGateway) checkRoute(parent *runParent, record runRecord) error {
	route, assigned := parent.deviceByTool[record.Tool]
	_, enabled := gw.tools[record.Tool]
	onCluster := !assigned || record.target() == targetCluster
	if !claimAllowsTool(parent.annotations, record.Tool) || (onCluster && !enabled) {
		return errToolNotGranted
	}
	if route != cmp.Or(record.Pool, record.DeviceID) {
		return errRouteChanged
	}
	if onCluster {
		return nil
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	dev, ok := gw.devices[record.DeviceID]
	if !ok || dev.Owner != parent.annotations[annotationWorkspaceOwner] || !slices.Contains(dev.Tools, record.Tool) {
		return errDeviceUnavailable
	}
	return nil
}

// checkTool reports whether parent may submit runs of tool, though its devices may be offline or busy.
func (gw *runGateway) checkTool(parent *runParent, tool string) error {
	route := parent.deviceByTool[tool]
	if !isPool(route) {
		return gw.checkRoute(parent, runRecord{Tool: tool, DeviceID: route})
	}
	if !claimAllowsTool(parent.annotations, tool) {
		return errToolNotGranted
	}
	if _, enabled := gw.tools[tool]; enabled && route == poolDevicesOrCluster && slices.Contains(deviceTools, tool) {
		return nil
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	for _, dev := range gw.devices {
		if dev.Pooled && dev.Owner == parent.annotations[annotationWorkspaceOwner] && slices.Contains(dev.Tools, tool) {
			return nil
		}
	}
	return errPoolEmpty
}

func (gw *runGateway) getWorkspaceParent(ctx context.Context, name, uid string) (*runParent, error) {
	workspace, err := gw.kube.getWorkspace(ctx, name, uid)
	if err != nil {
		return nil, err
	}
	parent := &runParent{
		ref:         ownerReference{APIVersion: sandboxAPIVersion, Kind: "Sandbox", Name: name, UID: uid},
		annotations: workspace.Metadata.Annotations,
	}
	if routes, ok := parent.annotations[annotationDeviceByTool]; ok {
		if err := json.Unmarshal([]byte(routes), &parent.deviceByTool); err != nil || parent.deviceByTool == nil {
			return nil, errInvalidDeviceRoutes
		}
	}
	return parent, nil
}

func (gw *runGateway) authenticateWorkspace(r *http.Request) (*runParent, error) {
	podName, podUID, err := gw.kube.authenticatePod(r.Context(), r, workspaceRunsAudience)
	if err != nil {
		return nil, err
	}
	ref, err := gw.kube.getController(r.Context(), podsPath, podName, podUID, "Sandbox", "agents.x-k8s.io/")
	if err != nil {
		return nil, err
	}
	return gw.getWorkspaceParent(r.Context(), ref.Name, ref.UID)
}

func (gw *runGateway) authenticateAgent(r *http.Request) (*runParent, error) {
	claim, err := gw.kube.authenticate(r.Context(), r)
	if err != nil {
		return nil, err
	}
	if !claim.isAgent() || !labelValueRe.MatchString(claim.Metadata.UID) {
		return nil, httpError{http.StatusForbidden, "only top-level agent sandboxes may access runs"}
	}
	return &runParent{
		ref: ownerReference{
			APIVersion: sandboxClaimAPIVersion, Kind: "SandboxClaim",
			Name: claim.Metadata.Name, UID: claim.Metadata.UID,
		},
		annotations:  claim.Metadata.Annotations,
		shutdownTime: claim.Spec.Lifecycle.ShutdownTime,
	}, nil
}

// getRecordedRun returns fs.ErrNotExist unless name is a run with a record that was not dropped.
func (gw *runGateway) getRecordedRun(name string) (*ownedRun, error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	gw.expireDeviceRuns()
	if run, ok := gw.deviceRuns[name]; ok {
		return &ownedRun{runRecord: run.runRecord, name: name, deviceRun: run, deviceStatus: run.status, resultCtx: run.resultCtx}, nil
	}
	record, err := gw.readRecord(name)
	if err != nil {
		return nil, err
	}
	if record.DeviceID != "" {
		return nil, fs.ErrNotExist
	}
	return &ownedRun{runRecord: record, name: name}, nil
}

func (gw *runGateway) getOwnedRun(r *http.Request, caller *runParent) (*ownedRun, error) {
	name := r.PathValue("name")
	if !runNameRe.MatchString(name) {
		return nil, httpError{http.StatusBadRequest, "invalid run name"}
	}

	run, err := gw.getRecordedRun(name)
	if errors.Is(err, fs.ErrNotExist) {
		claim, err := gw.kube.getClaim(r.Context(), name)
		if err != nil {
			if errors.Is(err, errNotFound) {
				return nil, errRunNotFound
			}
			return nil, err
		}
		ref, tool, _ := claim.workerParent()
		if ref.Kind == "Sandbox" {
			return nil, errRunNotFound
		}
		run = &ownedRun{runRecord: runRecord{Tool: tool, Parent: ref}, name: name, claim: claim}
	} else if err != nil {
		return nil, err
	}
	if run.Parent.Kind != caller.ref.Kind || run.Parent.UID != caller.ref.UID {
		if caller.isWorkspace() {
			return nil, httpError{http.StatusForbidden, "run is not owned by this workspace"}
		}
		return nil, httpError{http.StatusForbidden, "run is not owned by this sandbox claim"}
	}
	if caller.isWorkspace() && caller.annotations[annotationWorkspaceOwner] != run.Owner {
		return nil, errOwnerChanged
	}
	return run, nil
}

func (gw *runGateway) getReadableRun(r *http.Request, caller *runParent) (*ownedRun, error) {
	run, err := gw.getOwnedRun(r, caller)
	if err != nil {
		return nil, err
	}
	if caller.isWorkspace() {
		if err := gw.checkRun(caller, run.runRecord); err != nil {
			return nil, err
		}
	}
	return run, nil
}

type worker struct {
	runName string
	managed bool
	job     *job // nil for a run of a workspace or temporary sandbox
}

func (gw *runGateway) authenticateWorker(r *http.Request) (worker, error) {
	podName, podUID, err := gw.kube.authenticatePod(r.Context(), r, gatewayAudience)
	if err != nil {
		return worker{}, err
	}
	claim, err := gw.kube.resolveClaim(r.Context(), podName, podUID)
	if err != nil {
		return worker{}, err
	}
	if r.URL.RawQuery != "" {
		return worker{}, httpError{http.StatusBadRequest, "query parameters are not allowed"}
	}

	gw.mu.Lock()
	job := gw.jobs[claim.Metadata.Name]
	gw.mu.Unlock()
	if job != nil {
		return worker{runName: job.name, job: job}, gw.authorizeJobWorker(r, job, claim, podName, podUID)
	}

	parentRef, tool, ok := claim.workerParent()
	if _, enabled := gw.tools[tool]; !ok || !enabled {
		return worker{}, errWorkerDenied
	}
	shutdownAt, err := time.Parse(time.RFC3339, claim.Spec.Lifecycle.ShutdownTime)
	if err != nil || !shutdownAt.After(time.Now()) {
		return worker{}, httpError{http.StatusForbidden, "worker sandbox claim has expired"}
	}

	if parentRef.Kind == "Sandbox" {
		return worker{runName: claim.Metadata.Name, managed: true}, gw.checkClusterRun(r.Context(), claim.Metadata.Name)
	}

	parent, err := gw.kube.getClaim(r.Context(), parentRef.Name)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return worker{}, httpError{http.StatusForbidden, "parent sandbox claim is not live"}
		}
		return worker{}, err
	}
	if parent.Metadata.UID != parentRef.UID || parent.Metadata.DeletionTimestamp != "" ||
		!parent.isAgent() || !claimAllowsTool(parent.Metadata.Annotations, tool) {
		return worker{}, httpError{http.StatusForbidden, "parent sandbox claim is not live or authorized"}
	}
	if _, err := childShutdownTime(parent.Spec.Lifecycle.ShutdownTime); err != nil {
		return worker{}, err
	}
	return worker{runName: claim.Metadata.Name}, nil
}

func (gw *runGateway) handleListTools(w http.ResponseWriter, _ *http.Request, caller *runParent) error {
	tools := slices.AppendSeq(slices.Collect(maps.Keys(gw.tools)), maps.Keys(caller.deviceByTool))
	slices.Sort(tools)
	granted := slices.DeleteFunc(slices.Compact(tools), func(tool string) bool {
		return gw.checkTool(caller, tool) != nil
	})
	writeJSON(w, http.StatusOK, map[string][]string{"tools": granted})
	return nil
}

func (gw *runGateway) handleListRuns(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	names, err := gw.listRunDirs()
	if err != nil {
		return err
	}
	gw.mu.Lock()
	names = slices.AppendSeq(names, maps.Keys(gw.deviceRuns)) // failed device runs keep no files
	gw.mu.Unlock()
	slices.Sort(names)

	views := []runView{}
	for _, name := range slices.Compact(names) {
		run, err := gw.getRecordedRun(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if run.Parent.UID != caller.ref.UID || run.deviceStatus.Phase == phaseUploading || gw.checkRun(caller, run.runRecord) != nil {
			continue
		}
		status, err := gw.runStatus(r.Context(), caller, run)
		if errors.Is(err, errRunNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		views = append(views, runView{Name: name, Tool: run.Tool, Phase: status.Phase, Target: run.target()})
	}
	writeJSON(w, http.StatusOK, map[string][]runView{"runs": views})
	return nil
}

func (gw *runGateway) handleSubmitRun(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	tool := r.PathValue("tool")
	if !isValidToolName(tool) {
		return httpError{http.StatusBadRequest, "invalid tool name"}
	}
	route, assigned := caller.deviceByTool[tool]
	_, enabled := gw.tools[tool]
	if !enabled && !assigned {
		return httpError{http.StatusNotFound, "tool is not enabled"}
	}
	if !claimAllowsTool(caller.annotations, tool) {
		if caller.isWorkspace() {
			return errToolNotGranted
		}
		return httpError{http.StatusForbidden, "sandbox claim is not authorized for tool"}
	}
	if err := gw.checkTool(caller, tool); err != nil {
		return err
	}
	shutdownAt, err := childShutdownTime(caller.shutdownTime)
	if err != nil {
		return err
	}
	if r.ContentLength > maxFileBytes {
		return httpError{http.StatusRequestEntityTooLarge, "input exceeds maximum size"}
	}

	slot, pool := caller.ref.UID, "sandbox-"+tool
	if caller.isWorkspace() {
		slot += "/" + tool
	}
	errBusy := func(name string, other runRecord) error {
		holder, advice := "sandbox claim already has an active or retained run", "wait for %[1]s to finish or delete it with sandbox-run delete %[1]s"
		if caller.isWorkspace() {
			holder = "workspace already has an active or retained run for this tool"
		}
		if other.Pool == "" && other.DeviceID != route {
			advice = "%[1]s started under the tool's previous assignment, so sandbox-run runs hides it; delete it with sandbox-run delete %[1]s"
		}
		return httpError{http.StatusConflict, holder + ": " + fmt.Sprintf(advice, name)}
	}

	runName := "run-" + strings.ToLower(rand.Text()[:16])
	record := runRecord{
		Tool: tool, Parent: caller.ref,
		Owner: caller.annotations[annotationWorkspaceOwner], SuspensionID: caller.annotations[annotationSuspensionID],
	}
	if isPool(route) {
		record.Pool = route
	} else {
		record.DeviceID = route
	}
	gw.mu.Lock()
	_, submitting := gw.inFlight[slot]
	if !submitting {
		gw.inFlight[slot] = runName
	}
	gw.mu.Unlock()
	if submitting {
		return errSubmitting
	}
	cleanup := true
	defer func() {
		if cleanup {
			gw.removeDeviceRun(runName)
			_ = gw.root.RemoveAll(runName)
		}
		gw.mu.Lock()
		delete(gw.inFlight, slot)
		gw.mu.Unlock()
	}()

	// While the slot is held no newer run can be admitted, so any other suspension ID below is an older one.
	if caller.isWorkspace() {
		current, err := gw.getWorkspaceParent(r.Context(), caller.ref.Name, caller.ref.UID)
		if err != nil {
			return err
		}
		if current.annotations[annotationSuspensionID] != record.SuspensionID {
			return errSuspended
		}
	}
	gw.mu.Lock()
	gw.expireDeviceRuns()
	var conflict error
	for name, run := range gw.deviceRuns {
		if run.Parent.UID != caller.ref.UID || run.Tool != tool || run.status.Phase == phaseSucceeded {
			continue
		}
		if run.SuspensionID != record.SuspensionID {
			gw.dropDeviceRun(name)
			continue
		}
		conflict = errBusy(name, run.runRecord)
	}
	gw.mu.Unlock()
	if conflict != nil {
		return conflict
	}

	existing, err := gw.kube.listClaims(r.Context(), labelParentUID+"="+caller.ref.UID)
	if err != nil {
		return err
	}
	for _, claim := range existing {
		name, replaceable := claim.Metadata.Name, false
		if caller.isWorkspace() {
			if claim.Spec.WarmPoolRef.Name != pool {
				continue
			}
			if replaceable, err = gw.isWorkerReplaceable(&claim, record.SuspensionID); err != nil {
				return err
			}
		}
		if !replaceable && claim.Metadata.DeletionTimestamp != "" {
			return httpError{http.StatusConflict, name + " is still stopping; try again once its worker is gone"}
		}
		if !replaceable {
			other, _ := gw.readRecord(name)
			return errBusy(name, other)
		}
		if err := gw.cancelWorker(r.Context(), name); err != nil {
			return err
		}
	}
	settling, err := gw.findSettlingRun(record)
	if err != nil {
		return err
	}
	if settling != "" {
		other, _ := gw.readRecord(settling)
		return errBusy(settling, other)
	}

	uploadCtx := r.Context()
	var run *deviceRun
	if assigned {
		forDevice := true
		if record.Pool != "" {
			if forDevice, err = peekDeviceInput(w, r, tool); err != nil {
				return err
			}
		}
		err = errPoolInput
		if forDevice {
			run, err = gw.reserveDeviceRun(runName, record)
		}
		if err != nil && (record.Pool != poolDevicesOrCluster || !enabled) {
			return err
		}
	}
	if run != nil {
		record, uploadCtx = run.runRecord, run.ctx
	} else {
		record.Unconfirmed = true
	}
	if err := gw.createRunDir(runName, record); err != nil {
		return err
	}
	written, err := gw.writeFileAtomic(w, r.WithContext(uploadCtx), runName, "input", nil)
	if err != nil {
		if run != nil && run.ctx.Err() != nil {
			return errDeviceUnavailable
		}
		return err
	}

	if caller.isWorkspace() {
		current, err := gw.getWorkspaceParent(r.Context(), caller.ref.Name, caller.ref.UID)
		if err != nil {
			return err
		}
		if err := gw.checkActiveRun(current, record); err != nil {
			return err
		}
	}
	if run != nil {
		if err := gw.queueDeviceRun(run); err != nil {
			return err
		}
		cleanup = false
		log.Printf("device run submitted name=%q tool=%q device=%q owner=%q bytes=%d", runName, tool, run.DeviceID, caller.ref.Name, written) // #nosec G706 -- tool is validated DNS label and quoted
		writeJSON(w, http.StatusAccepted, map[string]string{"name": runName})
		return nil
	}

	claim := map[string]any{
		"apiVersion": sandboxClaimAPIVersion,
		"kind":       "SandboxClaim",
		"metadata": map[string]any{
			"name":      runName,
			"namespace": sandboxNamespace,
			"labels":    map[string]string{labelParentUID: caller.ref.UID},
			"ownerReferences": []map[string]any{{
				"apiVersion": caller.ref.APIVersion, "kind": caller.ref.Kind,
				"name": caller.ref.Name, "uid": caller.ref.UID,
				"controller": false, "blockOwnerDeletion": false,
			}},
		},
		"spec": newWorkerSpec(pool, shutdownAt),
	}
	// Settling starts here, not at the last byte of an upload that may have paused before it ended.
	now := time.Now()
	if err := gw.root.Chtimes(path.Join(runName, "input"), now, now); err != nil {
		return err
	}
	if err := gw.kube.do(r.Context(), http.MethodPost, sandboxClaimsPath, claim, nil); err != nil {
		log.Printf("run create failed name=%q tool=%q: %v", runName, tool, err) // #nosec G706 -- tool is validated DNS label and quoted
		var status statusError
		if !errors.As(err, &status) || status >= http.StatusInternalServerError {
			cleanup = false
			return httpError{http.StatusBadGateway, fmt.Sprintf("the run may have started; check sandbox-run status %s before retrying", runName)}
		}
		return err
	}

	cleanup = false
	if caller.isWorkspace() {
		record.Unconfirmed = false
		_ = gw.saveJSON(path.Join(runName, recordFile), record)
	} else {
		_ = gw.root.Remove(path.Join(runName, recordFile))
	}
	log.Printf("run submitted name=%q tool=%q owner=%q bytes=%d", runName, tool, caller.ref.Name, written) // #nosec G706 -- tool is validated DNS label and quoted
	writeJSON(w, http.StatusAccepted, map[string]string{"name": runName})
	return nil
}

func newWorkerSpec(pool string, shutdownAt time.Time) map[string]any {
	return map[string]any{
		"warmPoolRef": map[string]string{"name": pool},
		"lifecycle": map[string]any{
			"shutdownTime": shutdownAt.Format(time.RFC3339), "shutdownPolicy": "Delete",
			"ttlSecondsAfterFinished": runResultTTLSeconds,
		},
	}
}

func (gw *runGateway) handleGetRun(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	run, err := gw.getReadableRun(r, caller)
	if err != nil {
		return err
	}
	status, err := gw.runStatus(r.Context(), caller, run)
	if err != nil {
		return err
	}
	status.Target = run.target()
	writeJSON(w, http.StatusOK, status)
	return nil
}

func (gw *runGateway) handleGetOutput(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	run, err := gw.getReadableRun(r, caller)
	if err != nil {
		return err
	}
	status, err := gw.runStatus(r.Context(), caller, run)
	if err != nil {
		return err
	}
	if status.Phase != "Succeeded" || (status.ExitCode != nil && *status.ExitCode != 0) {
		return httpError{http.StatusConflict, "run output is only available after success"}
	}
	if run.deviceRun != nil {
		return gw.serveRunFile(w, r.WithContext(run.resultCtx), run.name, "output")
	}
	return gw.serveClusterOutput(w, r, run)
}

// serveClusterOutput lets gc and stopDownloads end the download, which would otherwise keep a deleted output on disk.
func (gw *runGateway) serveClusterOutput(w http.ResponseWriter, r *http.Request, run *ownedRun) error {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	gw.mu.Lock()
	gw.downloads[run] = cancel
	gw.mu.Unlock()
	defer func() {
		gw.mu.Lock()
		defer gw.mu.Unlock()
		delete(gw.downloads, run)
	}()
	return gw.serveRunFile(w, r.WithContext(ctx), run.name, "output")
}

// stopDownloads requires gw.mu to be held and the run's files to be gone, so that no later download can open them.
func (gw *runGateway) stopDownloads(name string) {
	for run, cancel := range gw.downloads {
		if run.name == name {
			cancel()
		}
	}
}

func (gw *runGateway) handleDeleteRun(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	run, err := gw.getOwnedRun(r, caller)
	if err != nil {
		return err
	}
	if run.deviceRun != nil {
		gw.removeDeviceRun(run.name)
	} else {
		gw.mu.Lock()
		submitting := gw.isSubmitting(run.name)
		gw.mu.Unlock()
		if submitting {
			return errSubmitting
		}
		err := gw.kube.do(r.Context(), http.MethodDelete, sandboxClaimsPath+"/"+run.name, nil, nil)
		if errors.Is(err, errNotFound) {
			var settling bool
			if settling, err = gw.isSettling(run.name); settling && run.Unconfirmed {
				return errUnconfirmed
			}
		}
		if err != nil {
			return err
		}
	}
	if err := gw.root.RemoveAll(run.name); err != nil {
		return err
	}
	gw.mu.Lock()
	gw.stopDownloads(run.name)
	gw.mu.Unlock()
	log.Printf("run deleted name=%q owner=%q", run.name, caller.ref.Name) // #nosec G706 -- name is validated DNS label and quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleWorkerOutput(w http.ResponseWriter, r *http.Request) error {
	// A worker that hangs up after its last byte must not cost a complete output. Each check stays bounded by kubeCallTimeout.
	r = r.WithContext(context.WithoutCancel(r.Context()))
	caller, err := gw.authenticateWorker(r)
	if err != nil {
		return err
	}
	if caller.job != nil {
		return gw.receiveJobOutput(w, r, caller.job)
	}
	runName := caller.runName
	written, err := gw.writeFileAtomic(w, r, runName, "output", func() (string, error) {
		if caller.managed {
			if err := gw.checkClusterRun(r.Context(), runName); err != nil {
				return "", err
			}
		}
		_, err := gw.root.Stat(path.Join(runName, "input")) // cancelWorker removes it
		return "output", err
	})
	if err != nil {
		switch {
		case errors.Is(err, os.ErrExist):
			return httpError{http.StatusConflict, "output already uploaded"}
		case errors.Is(err, os.ErrNotExist):
			return errRunNotFound
		default:
			return err
		}
	}
	_ = gw.root.Remove(path.Join(runName, "input"))
	log.Printf("run output stored name=%q bytes=%d", runName, written) // #nosec G706 -- runName is validated DNS label from SandboxClaim and quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) runStatus(ctx context.Context, caller *runParent, run *ownedRun) (runStatusResponse, error) {
	if run.deviceRun != nil {
		return run.deviceStatus, nil
	}
	completed := runStatusResponse{Phase: phaseSucceeded, ExitCode: new(int), Reason: "Completed"}
	verifying := runStatusResponse{Phase: phaseRunning, Reason: reasonVerifying}
	if run.Parent.Kind == "Sandbox" {
		if stored, err := gw.hasOutput(run.name); err != nil || stored {
			return completed, err
		}
	}
	claim := run.claim
	if claim == nil {
		var err error
		claim, err = gw.kube.getClaim(ctx, run.name)
		if errors.Is(err, errNotFound) {
			settling, err := gw.isSettling(run.name)
			if err != nil {
				return runStatusResponse{}, err
			}
			// Read last, because the worker may store its output, which also ends settling, during the lookup.
			stored, uploading, err := gw.getOutputState(run.name)
			switch {
			case err != nil:
				return runStatusResponse{}, err
			case stored && run.Parent.Kind == "Sandbox":
				return completed, nil
			case uploading && run.Parent.Kind == "Sandbox":
				return verifying, nil
			case stored || !settling || run.SuspensionID != caller.annotations[annotationSuspensionID]:
				return runStatusResponse{}, errRunNotFound
			}
			return runStatusResponse{Phase: phasePending}, nil
		}
		if err != nil {
			return runStatusResponse{}, err
		}
	}
	status, err := gw.claimStatus(ctx, claim)
	if err != nil || (status.Phase != phaseFailed && (status.ExitCode == nil || *status.ExitCode == 0)) {
		return status, err
	}
	// A worker that lost the reply to its upload fails while its output is being stored or after, maybe during the lookup.
	stored, uploading, err := gw.getOutputState(run.name)
	switch {
	case err != nil:
		return runStatusResponse{}, err
	case stored:
		return completed, nil
	case uploading:
		return verifying, nil
	}
	return status, nil
}

func (gw *runGateway) claimStatus(ctx context.Context, claim *sandboxClaim) (runStatusResponse, error) {
	claimReason := ""
	for _, cond := range claim.Status.Conditions {
		if cond.Status == "False" && cond.Reason != "" {
			claimReason = cond.Reason
			break
		}
	}
	if podName := claim.Status.Sandbox.Name; isValidKubeName(podName) {
		var pod struct {
			Metadata struct {
				UID               string `json:"uid"`
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Phase                 string            `json:"phase"`
				Reason                string            `json:"reason"`
				Conditions            []statusCondition `json:"conditions"`
				InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
				ContainerStatuses     []containerStatus `json:"containerStatuses"`
			} `json:"status"`
		}
		if err := gw.kube.do(ctx, http.MethodGet, podsPath+"/"+podName, nil, &pod); err == nil {
			status := runStatusResponse{Phase: pod.Status.Phase, Reason: pod.Status.Reason, podUID: pod.Metadata.UID}
			if len(pod.Status.ContainerStatuses) > 0 {
				if term := pod.Status.ContainerStatuses[0].State.Terminated; term != nil {
					status.ExitCode = &term.ExitCode
					// NOTE: the pod stays Running until its sidecar stops, but a worker's main container never restarts.
					if status.Phase == "Running" {
						status.Phase = "Succeeded"
						if term.ExitCode != 0 {
							status.Phase = "Failed"
						}
					}
					if status.Reason == "" {
						status.Reason = term.Reason
					}
				} else if wait := pod.Status.ContainerStatuses[0].State.Waiting; wait != nil && status.Reason == "" {
					status.Reason = wait.Reason
					for _, sidecar := range pod.Status.InitContainerStatuses {
						if sidecar.State.Waiting != nil {
							status.Reason = sidecar.State.Waiting.Reason
							break
						}
					}
				}
			}
			for _, init := range pod.Status.InitContainerStatuses {
				running, term := init.State.Running, init.State.Terminated
				if init.Name == commandTool && running != nil {
					status.commandStartedAt = running.StartedAt
				} else if init.Name == commandTool && term != nil {
					status.commandStartedAt = term.StartedAt
				}
				// A pod whose init container fails never starts its main container.
				if status.Phase == "Failed" && status.ExitCode == nil && term != nil && term.ExitCode != 0 {
					status.ExitCode, status.Reason = &term.ExitCode, cmp.Or(pod.Status.Reason, term.Reason)
				}
			}
			if status.Phase == "" || status.Phase == "Unknown" {
				status.Phase = "Pending"
			}
			if status.Reason == "" && status.Phase == "Pending" {
				for _, cond := range pod.Status.Conditions {
					if cond.Type == "PodScheduled" && cond.Status == "False" && cond.Reason != "" {
						status.Reason = cond.Reason
						break
					}
				}
				if status.Reason == "" {
					status.Reason = claimReason
				}
			}
			if status.Reason == "" && (pod.Metadata.DeletionTimestamp != "" || claim.Metadata.DeletionTimestamp != "") {
				status.Reason = "Terminating"
			}
			return status, nil
		} else if !errors.Is(err, errNotFound) {
			return runStatusResponse{}, err
		}
	}
	if claim.Metadata.DeletionTimestamp != "" {
		return runStatusResponse{Phase: "Failed", Reason: "Terminating"}, nil
	}
	return runStatusResponse{Phase: "Pending", Reason: claimReason}, nil
}

func childShutdownTime(parentShutdownRaw string) (time.Time, error) {
	now := time.Now().UTC()
	shutdownAt := now.Add(maxRunLifetime).Truncate(time.Second)
	if parentShutdownRaw != "" {
		parentShutdown, err := time.Parse(time.RFC3339, parentShutdownRaw)
		if err != nil {
			return time.Time{}, httpError{http.StatusForbidden, "parent sandbox claim has invalid shutdownTime"}
		}
		if parentShutdown = parentShutdown.UTC().Truncate(time.Second); parentShutdown.Before(shutdownAt) {
			shutdownAt = parentShutdown
		}
	}
	if !shutdownAt.After(now) {
		return time.Time{}, httpError{http.StatusForbidden, "parent sandbox claim has expired"}
	}
	return shutdownAt, nil
}

// peekDeviceInput reports whether a device accepts the input: Blender runs Python scripts too, but only on the cluster.
func peekDeviceInput(w http.ResponseWriter, r *http.Request, tool string) (bool, error) {
	if tool != "blender" && tool != gpuTool {
		return true, nil
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferTimeout))
	input := bufio.NewReader(r.Body)
	magic, err := input.Peek(7)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, httpError{http.StatusBadRequest, "incomplete request body"}
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{input, r.Body}
	return slices.ContainsFunc([]string{"BLENDER", "\x28\xb5\x2f\xfd", "\x1f\x8b"}, func(prefix string) bool {
		return bytes.HasPrefix(magic, []byte(prefix))
	}), nil
}

type uploadBody struct {
	io.ReadCloser
	received func() bool
}

func (body *uploadBody) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		body.received()
	}
	return n, err
}

// startTransfer interrupts a stalled transfer once the request context ends, but lets an upload still answer.
func (gw *runGateway) startTransfer(w http.ResponseWriter, r *http.Request) (release func(), err error) {
	select {
	case gw.sem <- struct{}{}:
	default:
		return nil, httpError{http.StatusServiceUnavailable, "too many concurrent transfers"}
	}
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(transferTimeout)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)

	interrupted := make(chan struct{})
	stop := sync.OnceValue(context.AfterFunc(r.Context(), func() {
		defer close(interrupted)
		if r.ContentLength != 0 {
			_ = controller.SetReadDeadline(time.Now())
		}
		if r.Method == http.MethodGet {
			_ = controller.SetWriteDeadline(time.Now())
		}
	}))
	r.Body = &uploadBody{r.Body, stop}
	return func() {
		if !stop() {
			<-interrupted
			// NOTE: a read deadline hit after the body ends cancels the context of every later request on the connection.
			w.Header().Set("Connection", "close")
		}
		<-gw.sem
	}, nil
}

// writeFileAtomic publishes a complete upload under the name publishAs allows, or accepts a repeat of the published bytes.
func (gw *runGateway) writeFileAtomic(w http.ResponseWriter, r *http.Request, runName, fileName string, publishAs func() (string, error)) (int64, error) {
	return gw.receiveFile(w, r, runName, fileName, func(tmpRel string) error {
		if publishAs != nil {
			var err error
			if fileName, err = publishAs(); err != nil {
				return err
			}
		}
		if err := gw.root.Link(tmpRel, path.Join(runName, fileName)); err != nil {
			return err
		}
		return gw.syncDir(runName)
	})
}

// receiveFile passes a complete upload to publish, or accepts a repeat of the published bytes.
func (gw *runGateway) receiveFile(w http.ResponseWriter, r *http.Request, runName, fileName string, publish func(tmpRel string) error) (int64, error) {
	if r.ContentLength > maxFileBytes {
		return 0, httpError{http.StatusRequestEntityTooLarge, "payload exceeds maximum size"}
	}
	fileRel := path.Join(runName, fileName)
	gw.mu.Lock()
	_, err := gw.root.Stat(fileRel)
	published := err == nil
	_, busy := gw.writing[fileRel]
	if errors.Is(err, fs.ErrNotExist) && !busy {
		owner, _ := gw.runOwner(runName)
		gw.writing[fileRel] = owner
		defer func() {
			gw.mu.Lock()
			defer gw.mu.Unlock()
			delete(gw.writing, fileRel)
		}()
	}
	gw.mu.Unlock()
	if !published && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if !published && busy {
		return 0, errUploadInProgress
	}

	release, err := gw.startTransfer(w, r)
	if err != nil {
		return 0, err
	}
	defer release()
	if published {
		return gw.receiveRepeat(w, r, runName, fileRel)
	}

	tmpRel := path.Join(runName, ".tmp-"+rand.Text()[:12])
	file, err := gw.root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { _ = gw.root.Remove(tmpRel) }()

	written, err := receiveBody(w, r, file)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	return written, publish(tmpRel)
}

func receiveBody(w http.ResponseWriter, r *http.Request, target io.Writer) (int64, error) {
	written, err := io.Copy(target, http.MaxBytesReader(w, r.Body, maxFileBytes))
	if err == nil && r.ContentLength >= 0 && written != r.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	var maxBytesErr *http.MaxBytesError
	var pathErr *os.PathError
	if err == nil || errors.As(err, &maxBytesErr) || errors.As(err, &pathErr) {
		return written, err
	}
	return 0, httpError{http.StatusBadRequest, "incomplete request body"}
}

// receiveRepeat returns fs.ErrExist unless the body matches the published file, as after a lost acknowledgment.
func (gw *runGateway) receiveRepeat(w http.ResponseWriter, r *http.Request, runName, fileRel string) (int64, error) {
	received := sha256.New()
	written, err := receiveBody(w, r, received)
	if err != nil {
		return 0, err
	}
	published, _, err := gw.hashFile(fileRel)
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(received.Sum(nil), published) {
		return 0, fs.ErrExist
	}
	return written, gw.syncDir(runName)
}

func (gw *runGateway) hashFile(name string) (digest []byte, size int64, err error) {
	file, err := gw.root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	hash := sha256.New()
	size, err = io.Copy(hash, file)
	return hash.Sum(nil), size, errors.Join(err, file.Close())
}

func (gw *runGateway) syncDir(name string) error {
	dir, err := gw.root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (gw *runGateway) saveJSON(name string, value any) error {
	data, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return err
	}
	return gw.saveFile(name, data)
}

func (gw *runGateway) saveFile(name string, data []byte) error {
	pending := name + ".tmp"
	file, err := gw.root.OpenFile(pending, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := gw.root.Rename(pending, name); err != nil {
		return err
	}
	return gw.syncDir(path.Dir(name))
}

func (gw *runGateway) listRunDirs() ([]string, error) {
	entries, err := fs.ReadDir(gw.root.FS(), ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && runNameRe.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func (gw *runGateway) readRecord(name string) (runRecord, error) {
	var record runRecord
	data, err := gw.root.ReadFile(path.Join(name, recordFile))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("parse record of %s: %w", name, err)
	}
	return record, nil
}

func (gw *runGateway) hasOutput(name string) (bool, error) { return gw.hasFile(name, "output") }

// getOutputState holds gw.mu so that an upload ending meanwhile is seen as either uploading or stored. A canceled run's upload is neither.
func (gw *runGateway) getOutputState(name string) (stored, uploading bool, err error) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	if stored, err = gw.hasOutput(name); err != nil || stored {
		return stored, false, err
	}
	if _, uploading = gw.writing[path.Join(name, "output")]; uploading {
		uploading, err = gw.hasFile(name, "input")
	}
	return false, uploading, err
}

func (gw *runGateway) hasFile(name, fileName string) (bool, error) {
	_, err := gw.root.Stat(path.Join(name, fileName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// isWorkerReplaceable reports whether a worker has stored its output, lost its run or started before the last suspension.
func (gw *runGateway) isWorkerReplaceable(claim *sandboxClaim, suspensionID string) (bool, error) {
	name := claim.Metadata.Name
	if stored, err := gw.hasOutput(name); err != nil || stored {
		return stored, err
	}
	record, err := gw.readRecord(name)
	if errors.Is(err, fs.ErrNotExist) {
		return claim.Metadata.DeletionTimestamp == "", nil
	}
	return err == nil && record.SuspensionID != suspensionID, err
}

// findSettlingRun returns a cluster run in the way of record's that may still get its claim: a workspace has one per tool, a temporary sandbox one in total.
func (gw *runGateway) findSettlingRun(record runRecord) (string, error) {
	names, err := gw.listRunDirs()
	if err != nil {
		return "", err
	}
	for _, name := range names {
		other, err := gw.readRecord(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if other.Parent.UID != record.Parent.UID || (other.Tool != record.Tool && record.Parent.Kind == "Sandbox") || other.SuspensionID != record.SuspensionID || other.DeviceID != "" {
			continue
		}
		stored, err := gw.hasOutput(name)
		if err != nil {
			return "", err
		}
		if stored {
			continue
		}
		if settling, err := gw.isSettling(name); err != nil || settling {
			return name, err
		}
	}
	return "", nil
}

// createRunDir admits a run only if its largest files fit beside what all runs, and its owner's, store or may still store.
func (gw *runGateway) createRunDir(name string, record runRecord) error {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	names, err := gw.listRunDirs()
	if err != nil {
		return err
	}
	uploadOwners := make(map[string]string, len(gw.writing))
	for file, owner := range gw.writing {
		names = append(names, path.Dir(file))
		uploadOwners[path.Dir(file)] = owner
	}
	slices.Sort(names)
	names = slices.Compact(names)
	stored, _ := gw.getReservedBytes(name)
	owned, ownedRuns := stored, 1
	for _, other := range names {
		size, held := gw.getReservedBytes(other)
		if !held {
			continue
		}
		stored += size
		owner, err := gw.runOwner(other)
		if errors.Is(err, fs.ErrNotExist) {
			owner = uploadOwners[other]
		} else if err != nil {
			return err
		}
		if owner == record.Owner {
			owned += size
			ownedRuns++
		}
	}
	if record.Owner != "" && (ownedRuns > maxStoredRunsPerOwner || owned > maxStoredBytesPerOwner) {
		return errOwnerStorageFull
	}
	if stored > maxStoredBytes {
		return errStorageFull
	}

	if err := gw.root.Mkdir(name, 0o700); err != nil {
		return err
	}
	if err := gw.saveJSON(path.Join(name, recordFile), record); err != nil {
		return err
	}
	return gw.syncDir(".")
}

// runOwner requires gw.mu to be held.
func (gw *runGateway) runOwner(name string) (string, error) {
	if job, ok := gw.jobs[name]; ok {
		return job.Owner, nil
	}
	if run, ok := gw.deviceRuns[name]; ok {
		return run.Owner, nil
	}
	record, err := gw.readRecord(name)
	return record.Owner, err
}

// getReservedBytes reports false for a run that was canceled or is being deleted, which holds no storage. It requires gw.mu to be held.
func (gw *runGateway) getReservedBytes(name string) (int64, bool) {
	job, isJob := gw.jobs[name]
	var logBytes int64
	if logs, err := gw.root.Stat(path.Join(name, logsFile)); err == nil {
		logBytes = logs.Size()
	} else if isJob && job.Tool == commandTool && (job.Phase == phaseUploading || job.isActive()) {
		logBytes = maxLogBytes
	}
	if output, err := gw.root.Stat(path.Join(name, "output")); err == nil {
		return output.Size() + logBytes, true
	}
	if input, err := gw.root.Stat(path.Join(name, "input")); err == nil {
		return input.Size() + maxFileBytes + logBytes, true
	}
	if gw.isSubmitting(name) || (isJob && job.Phase == phaseUploading) {
		return 2*maxFileBytes + logBytes, true
	}
	if _, uploading := gw.writing[path.Join(name, "output")]; uploading {
		return maxFileBytes + logBytes, true
	}
	return logBytes, isJob // an ended job keeps its record until its owner deletes it
}

// isSubmitting requires gw.mu to be held.
func (gw *runGateway) isSubmitting(name string) bool {
	for submitting := range maps.Values(gw.inFlight) {
		if submitting == name {
			return true
		}
	}
	return false
}

func (gw *runGateway) serveRunFile(w http.ResponseWriter, r *http.Request, runName, fileName string) error {
	release, err := gw.startTransfer(w, r)
	if err != nil {
		return err
	}
	defer release()

	file, err := gw.root.Open(path.Join(runName, fileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return httpError{http.StatusNotFound, fileName + " not found"}
		}
		return err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, fileName, info.ModTime(), file)
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "encoding error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n')) // #nosec G705 -- JSON-encoded response with application/json Content-Type and nosniff
}

func claimAllowsTool(annotations map[string]string, tool string) bool {
	if tool == commandTool {
		return false
	}
	for part := range strings.SplitSeq(annotations[annotationTools], ",") {
		if strings.TrimSpace(part) == tool {
			return true
		}
	}
	return false
}
