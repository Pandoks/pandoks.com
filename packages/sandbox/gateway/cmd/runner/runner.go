package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"time"
)

const (
	maxFileBytes      = 256 << 20
	maxResponseBytes  = 64 << 10
	jobTimeout        = 45 * time.Minute
	callTimeout       = 15 * time.Second
	pollInterval      = 3 * time.Second
	heartbeatInterval = 5 * time.Second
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
	return ok && slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound}, status.code)
}

type runner struct {
	cfg    *config
	docker docker
	http   *http.Client
}

func newRunner(cfg *config, docker docker) *runner {
	return &runner{cfg: cfg, docker: docker, http: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (r *runner) send(ctx context.Context, method, path, contentType string, body io.Reader, want ...int) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.Server+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.Secret)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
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

func (r *runner) call(ctx context.Context, path, contentType string, body io.Reader, response any, want ...int) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := r.send(ctx, http.MethodPost, path, contentType, body, want...)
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
	request, err := json.Marshal(map[string]any{"name": name, "tools": r.cfg.tools()})
	if err != nil {
		return "", err
	}
	var registered struct {
		ID string `json:"id"`
	}
	if err := r.call(ctx, "/api/runner/register", "application/json", bytes.NewReader(request), &registered, http.StatusCreated); err != nil {
		return "", err
	}
	if !deviceIDRe.MatchString(registered.ID) {
		return "", fmt.Errorf("server returned an invalid device ID %q", registered.ID)
	}
	return registered.ID, nil
}

func (r *runner) poll(ctx context.Context) error {
	lastFailure := ""
	for ctx.Err() == nil {
		var next job
		err := r.call(ctx, "/api/runner/"+r.cfg.ID+"/next", "", nil, &next, http.StatusOK, http.StatusNoContent)
		switch {
		case ctx.Err() != nil:
			return nil
		case isRefused(err):
			return err
		case err != nil:
			if err.Error() != lastFailure {
				log.Printf("cannot reach the server, still trying: %v", err)
			}
			lastFailure = err.Error()
		case lastFailure != "":
			log.Print("reached the server again")
			lastFailure = ""
		}

		if err == nil && next != (job{}) {
			if !runNameRe.MatchString(next.Name) {
				return fmt.Errorf("server returned an invalid run name %q", next.Name)
			}
			started := time.Now()
			if err := r.runJob(ctx, next); err != nil {
				log.Printf("%s %q failed after %s: %v", next.Name, next.Tool, time.Since(started).Round(time.Second), err)
			} else {
				log.Printf("%s %s finished in %s", next.Name, next.Tool, time.Since(started).Round(time.Second))
			}
			continue
		}

		select {
		case <-ctx.Done():
		case <-time.After(pollInterval):
		}
	}
	return nil
}

func (r *runner) runJob(ctx context.Context, next job) error {
	path := "/api/runner/" + r.cfg.ID + "/runs/" + next.Name
	jobCtx, cancelTimeout := context.WithTimeoutCause(ctx, jobTimeout, fmt.Errorf("job exceeded %s", jobTimeout))
	defer cancelTimeout()
	jobCtx, cancel := context.WithCancelCause(jobCtx)
	defer cancel(nil)
	go r.heartbeat(jobCtx, path, cancel)

	err := r.process(jobCtx, path, next)
	if err == nil {
		return nil
	}
	err = errors.Join(context.Cause(jobCtx), err)
	cancel(nil)
	if failErr := r.call(context.WithoutCancel(ctx), path+"/fail", "", nil, nil, http.StatusNoContent); failErr != nil {
		err = errors.Join(err, fmt.Errorf("report failure: %w", failErr))
	}
	return err
}

func (r *runner) heartbeat(ctx context.Context, path string, cancel context.CancelCauseFunc) {
	for {
		if err := r.call(ctx, path+"/heartbeat", "", nil, nil, http.StatusNoContent); err != nil {
			cancel(fmt.Errorf("heartbeat: %w", err))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(heartbeatInterval):
		}
	}
}

func (r *runner) process(ctx context.Context, path string, next job) error {
	if !slices.Contains(r.cfg.tools(), next.Tool) {
		return errors.New("this device does not offer the tool")
	}
	input, err := r.send(ctx, http.MethodGet, path+"/input", "", nil, http.StatusOK)
	if err != nil {
		return fmt.Errorf("download input: %w", err)
	}
	defer func() { _ = input.Body.Close() }()

	output, err := r.docker.runContainer(ctx, r.cfg, next.Tool, input.Body)
	if err != nil {
		return err
	}

	uploaded, err := r.send(ctx, http.MethodPut, path+"/output", "application/octet-stream", bytes.NewReader(output), http.StatusNoContent)
	if err != nil {
		return fmt.Errorf("upload output: %w", err)
	}
	return uploaded.Body.Close()
}
