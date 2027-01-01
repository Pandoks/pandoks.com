package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	callTimeout      = 45 * time.Second
	transferTimeout  = 11 * time.Minute // outlasts the server's own limit, whose error says more
	pollInterval     = 2 * time.Second
	preferWait       = "wait=10"
	maxOutage        = 2 * time.Minute
	maxOutputBytes   = 256 << 20
	maxLogBytes      = 64 << 10
	maxResponseBytes = 1 << 20
)

var (
	loginRe          = regexp.MustCompile(`^[^\s,*@]+@[^\s,*@]+$`)
	sha256Re         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	terminalEscapeRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)

	// NOTE: these allow combining marks, which the runner's culture-sensitive matching can ignore.
	workflowCommandRe    = regexp.MustCompile(`(?m)^([\s\p{Z}\p{M}]*:)(\p{M}*:)`)
	oldWorkflowCommandRe = regexp.MustCompile(`(#)(\p{M}*#\p{M}*\[)`)
)

type jobStatus struct {
	Name         string `json:"name"`
	Tool         string `json:"tool"`
	Phase        string `json:"phase"`
	Reason       string `json:"reason"`
	ExitCode     *int   `json:"exitCode"`
	OutputSHA256 string `json:"outputSHA256"`
}

type submission struct {
	tool, target, key string
	timeout           time.Duration
}

type statusError struct {
	code int
	msg  string
}

func (err statusError) Error() string {
	return fmt.Sprintf("the server answered HTTP %d %s", err.code, quote(err.msg))
}

// lostReplyError means the server may have accepted the job.
type lostReplyError struct{ error }

func (err lostReplyError) Unwrap() error { return err.error }

func isRefused(err error) bool {
	status, ok := errors.AsType[statusError](err)
	return ok && status.code < http.StatusInternalServerError
}

type client struct {
	server, localLogin string
	http               *http.Client
}

func newClient(server, localLogin string) (*client, error) {
	server = strings.TrimSuffix(server, "/")
	parsed, err := url.Parse(server)
	if err != nil || parsed.Hostname() == "" || server != parsed.Scheme+"://"+parsed.Host {
		return nil, errors.New("--server must be https://HOST or http://localhost:PORT, without a path, query or credentials")
	}
	isLocal := parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || net.ParseIP(parsed.Hostname()).IsLoopback())
	switch {
	case parsed.Scheme != "https" && !isLocal:
		return nil, errors.New("--server must use https unless it is on localhost")
	case isLocal && !loginRe.MatchString(localLogin):
		return nil, errors.New("a localhost --server needs --local-login with one Tailscale login, such as alice@example.com")
	case !isLocal && localLogin != "":
		return nil, errors.New("--local-login only works with http://localhost; elsewhere Tailscale identifies you")
	}
	return &client{server: server, localLogin: localLogin, http: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c *client) send(req *http.Request) (*http.Response, error) {
	if c.localLogin != "" {
		req.Header.Set("Tailscale-User-Login", c.localLogin)
	}
	resp, err := c.http.Do(req) // #nosec G704 -- the caller chose the server, and redirects are not followed
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var failure struct {
		Error string `json:"error"`
	}
	_ = json.UnmarshalRead(io.LimitReader(resp.Body, maxResponseBytes), &failure)
	return nil, statusError{resp.StatusCode, failure.Error}
}

func (c *client) call(ctx context.Context, method, path string, header http.Header, maxBytes int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.server+path, nil)
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	resp, err := c.send(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err == nil && int64(len(body)) > maxBytes {
		err = fmt.Errorf("the server sent more than %d bytes", maxBytes)
	}
	return body, err
}

func (c *client) submit(ctx context.Context, job submission, input *os.File) (string, error) {
	info, err := input.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() > maxInputBytes {
		return "", errInputTooLarge
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	// NOTE: a section reader leaves GetBody unset, so net/http never sends the job twice on its own.
	body := io.NewSectionReader(input, 0, info.Size())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/api/jobs/"+job.tool, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Idempotency-Key", job.key)
	req.Header.Set("X-Compute-Target", job.target)
	req.Header.Set("X-Compute-Timeout-Seconds", strconv.Itoa(int(job.timeout.Seconds())))

	var accepted jobStatus
	resp, err := c.send(req)
	if err == nil {
		err = json.UnmarshalRead(io.LimitReader(resp.Body, maxResponseBytes), &accepted)
		_ = resp.Body.Close()
	}
	if err == nil && !runNameRe.MatchString(accepted.Name) {
		err = fmt.Errorf("the server returned an invalid job name %s", quote(accepted.Name))
	}
	status, _ := errors.AsType[statusError](err)
	isFull := status.code == http.StatusInsufficientStorage // answered only before a job is accepted, unlike 503
	network, isNetwork := errors.AsType[*net.OpError](err)
	isUnsent := isNetwork && network.Op == "dial"
	if err != nil && !isRefused(err) && !isFull && !isUnsent {
		err = lostReplyError{err}
	}
	return accepted.Name, err
}

func (c *client) submitOnce(ctx context.Context, job submission, input *os.File) (string, error) {
	name, err := c.submit(ctx, job, input)
	if _, lost := errors.AsType[lostReplyError](err); lost {
		err = fmt.Errorf("%w\nThe job may have started. Check \"compute list\" before submitting again.\nTo repeat it safely, submit exactly the same job with --key %s", err, job.key)
	}
	return name, err
}

func (c *client) printJSON(ctx context.Context, method, path string) error {
	body, err := c.call(ctx, method, path, nil, maxResponseBytes)
	if err != nil {
		return err
	}
	value := jsontext.Value(body)
	if err := value.Indent(jsontext.WithIndent("  ")); err != nil {
		return fmt.Errorf("the server sent invalid JSON: %w", err)
	}
	_, err = fmt.Printf("%s\n", value)
	return err
}

func (c *client) status(ctx context.Context, name string, header http.Header) (jobStatus, error) {
	var job jobStatus
	body, err := c.call(ctx, http.MethodGet, "/api/jobs/"+name, header, maxResponseBytes)
	if err != nil {
		return job, err
	}
	return job, json.Unmarshal(body, &job)
}

func (c *client) wait(ctx context.Context, name string) (int, error) {
	job, err := c.waitUntilFinished(ctx, name)
	if err != nil {
		return 0, err
	}
	return c.finish(ctx, os.Stdout, name, job), nil
}

func (c *client) waitUntilFinished(ctx context.Context, name string) (jobStatus, error) {
	lastAnswer := time.Now()
	for {
		polledAt := time.Now()
		job, err := c.status(ctx, name, http.Header{"Prefer": {preferWait}})
		switch {
		case ctx.Err() != nil:
			return job, fmt.Errorf("stopped waiting; %s was not canceled", name)
		case err == nil:
			lastAnswer = time.Now()
		case isRefused(err) || time.Since(lastAnswer) > maxOutage:
			return job, err
		}

		if err == nil {
			switch job.Phase {
			case "Pending", "Running":
			case "Succeeded", "Failed", "Canceled":
				return job, nil
			default:
				return job, fmt.Errorf("the server returned an unknown phase %s", quote(job.Phase))
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(polledAt.Add(pollInterval))):
		}
	}
}

func (c *client) finish(ctx context.Context, logs io.Writer, name string, job jobStatus) int {
	// Failed tools also report an exit code, but only programs store logs.
	if job.Tool == "command" && job.ExitCode != nil {
		if err := c.printLogs(ctx, logs, name); err != nil {
			fmt.Fprintf(os.Stderr, "compute: the logs of %s are unavailable: %v\n", name, err)
		}
	}
	if job.Phase == "Succeeded" {
		return 0
	}
	fmt.Fprintf(os.Stderr, "compute: %s %s %s\n", name, strings.ToLower(job.Phase), quote(job.Reason))
	if job.Phase == "Failed" && job.ExitCode != nil && *job.ExitCode > 0 {
		return *job.ExitCode
	}
	return exitUnavailable
}

func (c *client) printLogs(ctx context.Context, target io.Writer, name string) error {
	logs, err := c.call(ctx, http.MethodGet, "/api/jobs/"+name+"/logs", nil, maxLogBytes)
	if err != nil {
		return err
	}
	_, err = io.WriteString(target, printable(string(logs)))
	return err
}

// printable stops text from controlling the terminal, or GitHub Actions through ::command:: and ##[command] lines.
func printable(text string) string {
	text = terminalEscapeRe.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\r':
			return '\n'
		case r == '\n' || r == '\t' || unicode.IsGraphic(r):
			return r
		default:
			return unicode.ReplacementChar
		}
	}, text)
	text = workflowCommandRe.ReplaceAllString(text, "$1 $2")
	return oldWorkflowCommandRe.ReplaceAllString(text, "$1 $2")
}

// quote also escapes ##[command], which GitHub Actions accepts anywhere in a line.
func quote(text string) string { return printable(strconv.Quote(text)) }

func (c *client) saveOutput(ctx context.Context, name, path string) (digest string, err error) {
	job, err := c.status(ctx, name, nil)
	if err != nil {
		return "", err
	}
	if job.Phase != "Succeeded" {
		return "", fmt.Errorf("%s has no output because it is %s, not Succeeded", name, quote(job.Phase))
	}
	if !sha256Re.MatchString(job.OutputSHA256) {
		return "", fmt.Errorf("the server returned no valid SHA-256 for %s", name)
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- the caller chooses where to save
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(path))
		}
	}()
	received := sha256.New()
	err = c.copyOutput(ctx, name, io.MultiWriter(file, received))
	if err := errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	if hex.EncodeToString(received.Sum(nil)) != job.OutputSHA256 {
		return "", fmt.Errorf("the output of %s does not match its SHA-256, so it was not saved", name)
	}
	return job.OutputSHA256, nil
}

func (c *client) copyOutput(ctx context.Context, name string, target io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.server+"/api/jobs/"+name+"/output", nil)
	if err != nil {
		return err
	}
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, err = io.Copy(target, io.LimitReader(resp.Body, maxOutputBytes+1))
	return err
}

func (c *client) delete(ctx context.Context, name string) error {
	_, err := c.call(ctx, http.MethodDelete, "/api/jobs/"+name, nil, maxResponseBytes)
	return err
}
