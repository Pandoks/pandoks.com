package main

import (
	"context"
	"crypto/rand"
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
	maxFileBytes           = 256 << 20
	maxRunLifetime         = time.Hour
	runResultTTLSeconds    = 300
	transferTimeout        = 10 * time.Minute
	gcInterval             = time.Minute
	maxConcurrentTransfers = 8
)

type runStatusResponse struct {
	Phase    string `json:"phase"`
	ExitCode *int   `json:"exitCode"`
	Reason   string `json:"reason"`
}

var errToolNotGranted = httpError{http.StatusForbidden, "workspace is not authorized for tool"}

type runParent struct {
	ref          ownerReference
	annotations  map[string]string
	shutdownTime string
}

func (parent *runParent) isWorkspace() bool { return parent.ref.Kind == "Pod" }

type runGateway struct {
	kube     *kubeClient
	root     *os.Root
	tools    map[string]struct{}
	sem      chan struct{}
	mu       sync.Mutex
	inFlight map[string]string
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
	return &runGateway{
		kube:     kube,
		root:     root,
		tools:    tools,
		sem:      make(chan struct{}, maxConcurrentTransfers),
		inFlight: make(map[string]string),
	}, nil
}

func handleErr(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeHTTPError(w, err)
		}
	}
}

func (gw *runGateway) registerRunRoutes(mux *http.ServeMux, authenticate func(*http.Request) (*runParent, error)) {
	for pattern, handler := range map[string]func(http.ResponseWriter, *http.Request, *runParent) error{
		"GET /v1/tools":              gw.handleListTools,
		"POST /v1/runs/{tool}":       gw.handleSubmitRun,
		"GET /v1/runs/{name}":        gw.handleGetRun,
		"GET /v1/runs/{name}/output": gw.handleGetOutput,
		"DELETE /v1/runs/{name}":     gw.handleDeleteRun,
	} {
		mux.HandleFunc(pattern, handleErr(func(w http.ResponseWriter, r *http.Request) error {
			caller, err := authenticate(r)
			if err != nil {
				return err
			}
			if r.URL.RawQuery != "" {
				return httpError{http.StatusBadRequest, "query parameters are not allowed"}
			}
			return handler(w, r, caller)
		}))
	}
}

func (gw *runGateway) workspaceHandler() http.Handler {
	mux := http.NewServeMux()
	gw.registerRunRoutes(mux, gw.authenticateWorkspace)
	return mux
}

func (gw *runGateway) workerHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /input", handleErr(func(w http.ResponseWriter, r *http.Request) error {
		runName, err := gw.authenticateWorker(r)
		if err != nil {
			return err
		}
		return gw.serveRunFile(w, r, runName, "input")
	}))
	mux.HandleFunc("PUT /output", handleErr(gw.handleWorkerOutput))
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
	entries, err := fs.ReadDir(gw.root.FS(), ".")
	if err != nil {
		log.Printf("run gc: read data dir: %v", err)
		return
	}
	gw.mu.Lock()
	active := slices.Collect(maps.Values(gw.inFlight))
	gw.mu.Unlock()

	var candidates []string
	for _, entry := range entries {
		if entry.IsDir() && runNameRe.MatchString(entry.Name()) && !slices.Contains(active, entry.Name()) {
			candidates = append(candidates, entry.Name())
		}
	}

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
		if _, ok := live[name]; !ok {
			if err := gw.root.RemoveAll(name); err == nil {
				log.Printf("run gc: removed orphaned run=%q", name)
			}
		}
	}
}

func (gw *runGateway) cancelUnauthorizedWorkspaceRun(ctx context.Context, claim *sandboxClaim) {
	ref, tool, ok := claim.workerParent()
	if !ok || ref.Kind != "Pod" || claim.Metadata.DeletionTimestamp != "" {
		return
	}
	parent, err := gw.getWorkspaceParent(ctx, ref.Name, ref.UID)
	if err == nil && gw.allowsTool(parent, tool) {
		return
	}
	if err != nil && !errors.Is(err, errUnboundSandbox) {
		log.Printf("run gc: check workspace of run=%q: %v", claim.Metadata.Name, err)
		return
	}
	if err := gw.kube.do(ctx, http.MethodDelete, sandboxClaimsPath+"/"+claim.Metadata.Name, nil, nil); err != nil && !errors.Is(err, errNotFound) {
		log.Printf("run gc: cancel run=%q: %v", claim.Metadata.Name, err)
		return
	}
	log.Printf("run gc: canceled unauthorized workspace run=%q tool=%q", claim.Metadata.Name, tool)
}

func (gw *runGateway) allowsTool(parent *runParent, tool string) bool {
	_, enabled := gw.tools[tool]
	return enabled && claimAllowsTool(parent.annotations, tool)
}

func (gw *runGateway) getWorkspaceParent(ctx context.Context, podName, podUID string) (*runParent, error) {
	workspace, err := gw.kube.resolveWorkspace(ctx, podName, podUID)
	if err != nil {
		return nil, err
	}
	return &runParent{
		ref:         ownerReference{APIVersion: "v1", Kind: "Pod", Name: podName, UID: podUID},
		annotations: workspace.Metadata.Annotations,
	}, nil
}

func (gw *runGateway) authenticateWorkspace(r *http.Request) (*runParent, error) {
	podName, podUID, err := gw.kube.authenticatePod(r.Context(), r, workspaceRunsAudience)
	if err != nil {
		return nil, err
	}
	return gw.getWorkspaceParent(r.Context(), podName, podUID)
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

func (gw *runGateway) getOwnedRun(r *http.Request, caller *runParent) (*sandboxClaim, string, error) {
	name := r.PathValue("name")
	if !runNameRe.MatchString(name) {
		return nil, "", httpError{http.StatusBadRequest, "invalid run name"}
	}
	claim, err := gw.kube.getClaim(r.Context(), name)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, "", httpError{http.StatusNotFound, "run not found"}
		}
		return nil, "", err
	}
	ref, tool, ok := claim.workerParent()
	if !ok || ref.Kind != caller.ref.Kind || ref.UID != caller.ref.UID {
		if caller.isWorkspace() {
			return nil, "", httpError{http.StatusForbidden, "run is not owned by this workspace"}
		}
		return nil, "", httpError{http.StatusForbidden, "run is not owned by this sandbox claim"}
	}
	return claim, tool, nil
}

func (gw *runGateway) getReadableRun(r *http.Request, caller *runParent) (*sandboxClaim, error) {
	claim, tool, err := gw.getOwnedRun(r, caller)
	if err != nil {
		return nil, err
	}
	if caller.isWorkspace() && !gw.allowsTool(caller, tool) {
		return nil, errToolNotGranted
	}
	return claim, nil
}

func (gw *runGateway) authenticateWorker(r *http.Request) (string, error) {
	claim, err := gw.kube.authenticate(r.Context(), r)
	if err != nil {
		return "", err
	}
	if r.URL.RawQuery != "" {
		return "", httpError{http.StatusBadRequest, "query parameters are not allowed"}
	}
	parentRef, tool, ok := claim.workerParent()
	if _, enabled := gw.tools[tool]; !ok || !enabled {
		return "", httpError{http.StatusForbidden, "caller is not an authorized worker claim"}
	}

	if parentRef.Kind == "Pod" {
		workspace, err := gw.getWorkspaceParent(r.Context(), parentRef.Name, parentRef.UID)
		if err != nil {
			return "", err
		}
		if !gw.allowsTool(workspace, tool) {
			return "", errToolNotGranted
		}
		return claim.Metadata.Name, nil
	}

	parent, err := gw.kube.getClaim(r.Context(), parentRef.Name)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return "", httpError{http.StatusForbidden, "parent sandbox claim is not live"}
		}
		return "", err
	}
	if parent.Metadata.UID != parentRef.UID || parent.Metadata.DeletionTimestamp != "" ||
		!parent.isAgent() || !claimAllowsTool(parent.Metadata.Annotations, tool) {
		return "", httpError{http.StatusForbidden, "parent sandbox claim is not live or authorized"}
	}
	if _, err := childShutdownTime(parent.Spec.Lifecycle.ShutdownTime); err != nil {
		return "", err
	}
	return claim.Metadata.Name, nil
}

func (gw *runGateway) handleListTools(w http.ResponseWriter, _ *http.Request, caller *runParent) error {
	granted := slices.DeleteFunc(slices.Sorted(maps.Keys(gw.tools)), func(tool string) bool {
		return !gw.allowsTool(caller, tool)
	})
	writeJSON(w, http.StatusOK, map[string][]string{"tools": granted})
	return nil
}

func (gw *runGateway) handleSubmitRun(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	tool := r.PathValue("tool")
	if !isValidToolName(tool) {
		return httpError{http.StatusBadRequest, "invalid tool name"}
	}
	if _, enabled := gw.tools[tool]; !enabled {
		return httpError{http.StatusNotFound, "tool is not enabled"}
	}
	if !claimAllowsTool(caller.annotations, tool) {
		if caller.isWorkspace() {
			return errToolNotGranted
		}
		return httpError{http.StatusForbidden, "sandbox claim is not authorized for tool"}
	}
	shutdownAt, err := childShutdownTime(caller.shutdownTime)
	if err != nil {
		return err
	}
	if r.ContentLength > maxFileBytes {
		return httpError{http.StatusRequestEntityTooLarge, "input exceeds maximum size"}
	}

	slot, pool := caller.ref.UID, "sandbox-"+tool
	errBusy := httpError{http.StatusConflict, "sandbox claim already has an active or retained run"}
	if caller.isWorkspace() {
		slot += "/" + tool
		errBusy.msg = "workspace already has an active or retained run for this tool"
	}

	runName := "run-" + strings.ToLower(rand.Text()[:16])
	gw.mu.Lock()
	_, busy := gw.inFlight[slot]
	if !busy {
		gw.inFlight[slot] = runName
	}
	gw.mu.Unlock()
	if busy {
		return errBusy
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = gw.root.RemoveAll(runName)
		}
		gw.mu.Lock()
		delete(gw.inFlight, slot)
		gw.mu.Unlock()
	}()

	existing, err := gw.kube.listClaims(r.Context(), labelParentUID+"="+caller.ref.UID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(existing, func(claim sandboxClaim) bool {
		return !caller.isWorkspace() || claim.Spec.WarmPoolRef.Name == pool
	}) {
		return errBusy
	}

	if err := gw.root.Mkdir(runName, 0o700); err != nil {
		return err
	}
	written, err := gw.writeFileAtomic(w, r, runName, "input")
	if err != nil {
		return err
	}

	if caller.isWorkspace() {
		current, err := gw.getWorkspaceParent(r.Context(), caller.ref.Name, caller.ref.UID)
		if err != nil {
			return err
		}
		if !gw.allowsTool(current, tool) {
			return errToolNotGranted
		}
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
		"spec": map[string]any{
			"warmPoolRef": map[string]string{"name": pool},
			"lifecycle": map[string]any{
				"shutdownTime": shutdownAt.Format(time.RFC3339), "shutdownPolicy": "Delete",
				"ttlSecondsAfterFinished": runResultTTLSeconds,
			},
		},
	}
	if err := gw.kube.do(r.Context(), http.MethodPost, sandboxClaimsPath, claim, nil); err != nil {
		log.Printf("run create failed name=%q tool=%q: %v", runName, tool, err) // #nosec G706 -- tool is validated DNS label and quoted
		return err
	}

	cleanup = false
	log.Printf("run submitted name=%q tool=%q owner=%q bytes=%d", runName, tool, caller.ref.Name, written) // #nosec G706 -- tool is validated DNS label and quoted
	writeJSON(w, http.StatusAccepted, map[string]string{"name": runName})
	return nil
}

func (gw *runGateway) handleGetRun(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	claim, err := gw.getReadableRun(r, caller)
	if err != nil {
		return err
	}
	status, err := gw.runStatus(r.Context(), claim)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, status)
	return nil
}

func (gw *runGateway) handleGetOutput(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	claim, err := gw.getReadableRun(r, caller)
	if err != nil {
		return err
	}
	status, err := gw.runStatus(r.Context(), claim)
	if err != nil {
		return err
	}
	if status.Phase != "Succeeded" || (status.ExitCode != nil && *status.ExitCode != 0) {
		return httpError{http.StatusConflict, "run output is only available after success"}
	}
	return gw.serveRunFile(w, r, claim.Metadata.Name, "output")
}

func (gw *runGateway) handleDeleteRun(w http.ResponseWriter, r *http.Request, caller *runParent) error {
	claim, _, err := gw.getOwnedRun(r, caller)
	if err != nil {
		return err
	}
	if err := gw.kube.do(r.Context(), http.MethodDelete, sandboxClaimsPath+"/"+claim.Metadata.Name, nil, nil); err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	_ = gw.root.RemoveAll(claim.Metadata.Name)
	log.Printf("run deleted name=%q owner=%q", claim.Metadata.Name, caller.ref.Name) // #nosec G706 -- name is validated DNS label and quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) handleWorkerOutput(w http.ResponseWriter, r *http.Request) error {
	runName, err := gw.authenticateWorker(r)
	if err != nil {
		return err
	}
	if _, err := gw.root.Stat(path.Join(runName, "output")); err == nil {
		return httpError{http.StatusConflict, "output already uploaded"}
	}

	written, err := gw.writeFileAtomic(w, r, runName, "output")
	if err != nil {
		switch {
		case errors.Is(err, os.ErrExist):
			return httpError{http.StatusConflict, "output already uploaded"}
		case errors.Is(err, os.ErrNotExist):
			return httpError{http.StatusNotFound, "run not found"}
		default:
			return err
		}
	}
	_ = gw.root.Remove(path.Join(runName, "input"))
	log.Printf("run output stored name=%q bytes=%d", runName, written) // #nosec G706 -- runName is validated DNS label from SandboxClaim and quoted
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (gw *runGateway) runStatus(ctx context.Context, claim *sandboxClaim) (runStatusResponse, error) {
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
				DeletionTimestamp string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Status struct {
				Phase             string            `json:"phase"`
				Reason            string            `json:"reason"`
				Conditions        []statusCondition `json:"conditions"`
				ContainerStatuses []struct {
					State struct {
						Waiting *struct {
							Reason string `json:"reason"`
						} `json:"waiting"`
						Terminated *struct {
							ExitCode int    `json:"exitCode"`
							Reason   string `json:"reason"`
						} `json:"terminated"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		}
		if err := gw.kube.do(ctx, http.MethodGet, podsPath+"/"+podName, nil, &pod); err == nil {
			status := runStatusResponse{Phase: pod.Status.Phase, Reason: pod.Status.Reason}
			if len(pod.Status.ContainerStatuses) > 0 {
				if term := pod.Status.ContainerStatuses[0].State.Terminated; term != nil {
					status.ExitCode = &term.ExitCode
					if status.Reason == "" {
						status.Reason = term.Reason
					}
				} else if wait := pod.Status.ContainerStatuses[0].State.Waiting; wait != nil && status.Reason == "" {
					status.Reason = wait.Reason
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

func (gw *runGateway) startTransfer(w http.ResponseWriter) error {
	select {
	case gw.sem <- struct{}{}:
	default:
		return httpError{http.StatusServiceUnavailable, "too many concurrent transfers"}
	}
	controller := http.NewResponseController(w)
	deadline := time.Now().Add(transferTimeout)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
	return nil
}

func (gw *runGateway) writeFileAtomic(w http.ResponseWriter, r *http.Request, runName, fileName string) (int64, error) {
	if r.ContentLength > maxFileBytes {
		return 0, httpError{http.StatusRequestEntityTooLarge, "payload exceeds maximum size"}
	}
	if err := gw.startTransfer(w); err != nil {
		return 0, err
	}
	defer func() { <-gw.sem }()

	tmpRel := path.Join(runName, ".tmp-"+rand.Text()[:12])
	file, err := gw.root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { _ = gw.root.Remove(tmpRel) }()

	written, err := io.Copy(file, http.MaxBytesReader(w, r.Body, maxFileBytes))
	if err == nil && r.ContentLength >= 0 && written != r.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		var pathErr *os.PathError
		if errors.As(err, &maxBytesErr) || errors.As(err, &pathErr) {
			return 0, err
		}
		return 0, httpError{http.StatusBadRequest, "incomplete request body"}
	}
	return written, gw.root.Link(tmpRel, path.Join(runName, fileName))
}

func (gw *runGateway) serveRunFile(w http.ResponseWriter, r *http.Request, runName, fileName string) error {
	if err := gw.startTransfer(w); err != nil {
		return err
	}
	defer func() { <-gw.sem }()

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
	for part := range strings.SplitSeq(annotations[annotationTools], ",") {
		if strings.TrimSpace(part) == tool {
			return true
		}
	}
	return false
}
