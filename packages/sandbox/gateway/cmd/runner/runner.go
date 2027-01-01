package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxFileBytes      = 256 << 20
	maxResponseBytes  = 64 << 10
	jobTimeout        = 45 * time.Minute
	callTimeout       = 15 * time.Second
	pollInterval      = 3 * time.Second
	heartbeatInterval = 5 * time.Second
	deviceLease       = 30 * time.Second // the gateway fails a job after this long without a heartbeat
)

var runNameRe = regexp.MustCompile(`^run-[a-z0-9]([a-z0-9-]{0,57}[a-z0-9])?$`)

type job struct {
	Name string `json:"name"`
	Tool string `json:"tool"`
}

type statusError struct {
	code int
	msg  string
}

func (err statusError) Error() string { return fmt.Sprintf("HTTP %d %q", err.code, err.msg) }

func isRefused(err error) bool {
	status, ok := errors.AsType[statusError](err)
	return ok && slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict}, status.code)
}

type runner struct {
	cfg       *config
	docker    docker
	outputDir string
	http      *http.Client
}

func newRunner(cfg *config, docker docker, outputDir string) *runner {
	return &runner{cfg: cfg, docker: docker, outputDir: outputDir, http: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (r *runner) send(ctx context.Context, method, path string, header http.Header, body io.Reader, want ...int) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.Server+path, body)
	if err != nil {
		return nil, err
	}
	if file, ok := body.(*io.SectionReader); ok {
		req.ContentLength = file.Size()
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(io.NewSectionReader(file, 0, file.Size())), nil
		}
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Authorization", "Bearer "+r.cfg.Secret)
	if r.cfg.LocalLogin != "" {
		req.Header.Set("Tailscale-User-Login", r.cfg.LocalLogin)
	}

	resp, err := r.http.Do(req) // #nosec G704 -- the device owner chose the server, and redirects are not followed
	if err != nil {
		return nil, err
	}
	if slices.Contains(want, resp.StatusCode) {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var failure struct {
		Error string `json:"error"`
	}
	_ = json.UnmarshalRead(io.LimitReader(resp.Body, maxResponseBytes), &failure)
	return nil, statusError{resp.StatusCode, failure.Error}
}

func (r *runner) call(ctx context.Context, path string, header http.Header, body io.Reader, response any, want ...int) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := r.send(ctx, http.MethodPost, path, header, body, want...)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.UnmarshalRead(io.LimitReader(resp.Body, maxResponseBytes), response)
}

func (r *runner) register(ctx context.Context, name string) (string, error) {
	request, err := json.Marshal(map[string]any{"name": name, "tools": r.cfg.tools(), "slots": r.cfg.Slots})
	if err != nil {
		return "", err
	}
	var registered struct {
		ID string `json:"id"`
	}
	if err := r.call(ctx, "/api/runner/register", http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(request), &registered, http.StatusCreated); err != nil {
		return "", err
	}
	if !deviceIDRe.MatchString(registered.ID) {
		return "", fmt.Errorf("server returned an invalid device ID %q", registered.ID)
	}
	return registered.ID, nil
}

func (r *runner) checkOutputDir() error {
	file, err := os.CreateTemp(r.outputDir, "output-*")
	if err == nil {
		err = errors.Join(file.Close(), os.Remove(file.Name()))
	}
	if err != nil {
		return fmt.Errorf("job outputs are stored beside the pairing, so this user must be able to create and delete files in %s: %w", r.outputDir, err)
	}
	return nil
}

// poll runs jobs until ctx ends, which cancels them, or accepting ends, which lets them finish.
func (r *runner) poll(ctx, accepting context.Context) error {
	jobsCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var jobs sync.WaitGroup
	defer jobs.Wait()

	slots := make(chan struct{}, r.cfg.Slots)
	lastFailure := ""
poll:
	for accepting.Err() == nil {
		select {
		case <-accepting.Done():
			continue
		case slots <- struct{}{}:
		}

		err := r.docker.checkSlots(accepting, r.cfg, r.cfg.Slots-1)
		if accepting.Err() != nil {
			break
		}
		var next *job // nil without work, empty when a held poll only reports that there is some
		polledAt := time.Now()
		if err == nil {
			// NOTE: only ctx may cut this short; losing the reply to a claim would lose the job.
			err = r.call(ctx, "/api/runner/"+r.cfg.ID+"/next", http.Header{"Prefer": {"wait=10"}}, nil, &next, http.StatusOK, http.StatusNoContent)
		}
		switch {
		case ctx.Err() != nil:
			break poll
		case isRefused(err):
			cancel()
			return err
		case err != nil:
			if err.Error() != lastFailure {
				log.Printf("cannot take jobs, still trying: %v", err)
			}
			lastFailure = err.Error()
		case lastFailure != "":
			log.Print("ready for jobs again")
			lastFailure = ""
		}

		if err == nil && next != nil && *next != (job{}) {
			if !runNameRe.MatchString(next.Name) {
				cancel()
				return fmt.Errorf("server returned an invalid run name %q", next.Name)
			}
			jobs.Go(func() {
				defer func() { <-slots }()
				if err := r.runJob(jobsCtx, *next, polledAt); err != nil {
					log.Printf("%s %q failed after %s: %v", next.Name, next.Tool, time.Since(polledAt).Round(time.Second), err)
				} else {
					log.Printf("%s %s finished in %s", next.Name, next.Tool, time.Since(polledAt).Round(time.Second))
				}
			})
			continue
		}
		<-slots
		if err == nil && next != nil {
			continue
		}

		select {
		case <-accepting.Done():
		case <-time.After(time.Until(polledAt.Add(pollInterval))):
		}
	}
	if ctx.Err() == nil {
		log.Print("taking no more jobs and stopping once the current ones finish; press Ctrl-C to cancel them")
	}
	if err := r.call(context.WithoutCancel(ctx), "/api/runner/"+r.cfg.ID+"/drain", nil, nil, nil, http.StatusNoContent); err != nil {
		log.Printf("the server may still assign jobs to this device: %v", err)
	}
	return nil
}

func (r *runner) runJob(ctx context.Context, next job, claimedAt time.Time) error {
	path := "/api/runner/" + r.cfg.ID + "/runs/" + next.Name
	jobCtx, cancelTimeout := context.WithTimeoutCause(ctx, jobTimeout, fmt.Errorf("job exceeded %s", jobTimeout))
	defer cancelTimeout()
	jobCtx, cancel := context.WithCancelCause(jobCtx)
	defer cancel(nil)
	var uploading atomic.Bool
	go r.heartbeat(jobCtx, path, claimedAt, &uploading, cancel)

	err := r.process(jobCtx, path, next, &uploading)
	if err == nil {
		return nil
	}
	err = errors.Join(context.Cause(jobCtx), err)
	cancel(nil)
	if failErr := r.call(context.WithoutCancel(ctx), path+"/fail", nil, nil, nil, http.StatusNoContent); failErr != nil {
		err = errors.Join(err, fmt.Errorf("report failure: %w", failErr))
	}
	return err
}

// heartbeat stops the job on a refusal, or once the gateway may have given up on it because no heartbeat got through.
func (r *runner) heartbeat(ctx context.Context, path string, renewedAt time.Time, uploading *atomic.Bool, cancel context.CancelCauseFunc) {
	for {
		sentAt, leaseUntil := time.Now(), renewedAt.Add(deviceLease)
		callCtx, stop := context.WithDeadline(ctx, leaseUntil)
		err := r.call(callCtx, path+"/heartbeat", nil, nil, nil, http.StatusNoContent)
		stop()
		switch {
		case err == nil:
			renewedAt = sentAt
		case isRefused(err) || !time.Now().Before(leaseUntil):
			// The gateway ends a run before it acknowledges the output, so a conflict, or a 404 for an owner job, may mean the upload succeeded.
			if status, ok := errors.AsType[statusError](err); ok && (status.code == http.StatusConflict || status.code == http.StatusNotFound) && uploading.Load() {
				select {
				case <-ctx.Done():
				case <-time.After(min(callTimeout, time.Until(leaseUntil))):
				}
			}
			cancel(fmt.Errorf("heartbeat: %w", err))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(heartbeatInterval, time.Until(renewedAt.Add(deviceLease)))):
		}
	}
}

func (r *runner) process(ctx context.Context, path string, next job, uploading *atomic.Bool) error {
	if !slices.Contains(r.cfg.tools(), next.Tool) {
		return errors.New("this device does not offer the tool")
	}
	output, err := os.CreateTemp(r.outputDir, "output-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = output.Close()
		if err := os.Remove(output.Name()); err != nil {
			log.Printf("delete this leftover output yourself: %v", err)
		}
	}()

	// Waiting for a slot comes before the download, which would stall.
	container, err := r.docker.createContainer(ctx, r.cfg, next.Tool)
	if err != nil {
		return err
	}
	input, err := r.send(ctx, http.MethodGet, path+"/input", nil, nil, http.StatusOK)
	if err != nil {
		return errors.Join(fmt.Errorf("download input: %w", err), r.docker.removeContainer(ctx, container))
	}
	defer func() { _ = input.Body.Close() }()

	size, err := r.docker.runContainer(ctx, container, next.Tool, input.Body, output)
	if err != nil {
		return err
	}

	uploading.Store(true)
	uploaded, err := r.send(ctx, http.MethodPut, path+"/output", http.Header{"Content-Type": {"application/octet-stream"}}, io.NewSectionReader(output, 0, size), http.StatusNoContent)
	if err != nil {
		return fmt.Errorf("upload output: %w", err)
	}
	return uploaded.Body.Close()
}
