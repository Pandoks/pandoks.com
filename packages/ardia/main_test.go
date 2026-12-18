package main

import (
	"ardia/internal/mcphttp"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPAuthorization(t *testing.T) {
	var worker service
	server := mcp.NewServer(&mcp.Implementation{Name: "worker", Version: "1"}, nil)
	endpoint := httptest.NewServer(worker.handler(t.Context(), server, "secret", time.Minute))
	defer endpoint.Close()

	for _, test := range []struct {
		method string
		tokens []string
		origin string
		want   int
	}{
		{"POST", nil, "", 401},
		{"GET", []string{"Bearer wrong"}, "", 401},
		{"DELETE", []string{"Bearer secret", "Bearer wrong"}, "", 401},
		{"POST", []string{"Bearer secret"}, "https://example.com", 403},
	} {
		request, err := http.NewRequestWithContext(t.Context(), test.method, endpoint.URL+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header["Authorization"] = test.tokens
		if test.origin != "" {
			request.Header.Set("Origin", test.origin)
		}
		response, err := endpoint.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != test.want {
			t.Errorf("%s returned %d, want %d", test.method, response.StatusCode, test.want)
		}
	}
}

func serveMCP(t *testing.T, s *service, idle time.Duration) string {
	server := mcp.NewServer(&mcp.Implementation{Name: "ardia"}, nil)
	server.AddTool(&mcp.Tool{Name: "probe", InputSchema: map[string]string{"type": "object"}}, s.call)
	endpoint := httptest.NewServer(s.handler(t.Context(), server, "secret", idle))
	t.Cleanup(endpoint.Close)
	return endpoint.Listener.Addr().String()
}

func openMCP(t *testing.T, address string) *mcp.ClientSession {
	t.Helper()
	session, release, err := remotePool([]string{address}, "secret")(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		release()
	})
	return session
}

func workerWithCLI(t *testing.T) (*service, *mcp.Server) {
	cli := mcp.NewServer(&mcp.Implementation{Name: "cli"}, nil)
	cli.AddTool(&mcp.Tool{Name: "probe", InputSchema: map[string]string{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
	endpoint := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return cli }, nil))
	t.Cleanup(endpoint.Close)
	return &service{start: remotePool([]string{endpoint.Listener.Addr().String()}, "secret")}, cli
}

func TestBrowserReadiness(t *testing.T) {
	worker, cli := workerWithCLI(t)
	var first sync.Once
	cli.AddTool(&mcp.Tool{Name: "browser_repl", InputSchema: map[string]string{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result := &mcp.CallToolResult{}
			first.Do(func() { result.SetError(errors.New("runner exited")) })
			return result, nil
		})
	client, release, err := worker.start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := waitForBrowser(ctx, client, ""); err == nil || err.Error() != "script runner unavailable: runner exited" {
		t.Fatalf("expected startup to stop on an MCP tool error: %v", err)
	}

	unavailable, abort := context.WithCancel(ctx)
	defer abort()
	var attempts atomic.Int32
	version := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			abort()
			return
		}
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer version.Close()

	if err := waitForBrowser(unavailable, client, version.URL); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation while waiting for DevTools: %v", err)
	}
	if err := waitForBrowser(ctx, client, version.URL+"/json/version"); err != nil || attempts.Load() != 2 {
		t.Fatalf("expected readiness after 503 then 200, got %d requests: %v", attempts.Load(), err)
	}

	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := waitForBrowser(ctx, client, ""); !errors.Is(err, mcp.ErrConnectionClosed) {
		t.Fatalf("expected startup to stop on a closed transport: %v", err)
	}
}

func TestReapChildrenAtDeadline(t *testing.T) {
	exited, stop := signal.NotifyContext(t.Context(), syscall.SIGCHLD)
	defer stop()
	child := exec.Command("true")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := child.Wait(); !errors.Is(err, syscall.ECHILD) {
			t.Errorf("child was not collected: %v", err)
		}
	}()
	select {
	case <-exited.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("child did not exit")
	}
	if !reapChildren(time.Now()) {
		t.Fatal("reported an exited child as still running at the deadline")
	}
}

func TestLostBrowserReleasesWorker(t *testing.T) {
	worker, cli := workerWithCLI(t)
	var busy service
	busy.busy.Store(true)
	addresses := []string{serveMCP(t, &busy, time.Minute), serveMCP(t, worker, time.Minute)}
	gateway := serveMCP(t, &service{start: remotePool(addresses, "secret")}, time.Minute)

	probe := &mcp.CallToolParams{Name: "probe"}
	stale, waiting := openMCP(t, gateway), openMCP(t, gateway)
	if result, err := stale.CallTool(t.Context(), probe); err != nil || result.IsError {
		t.Fatalf("could not acquire the live worker: result %v, error %v", result, err)
	}
	if result, err := waiting.CallTool(t.Context(), probe); err != nil || !result.IsError ||
		!strings.Contains(result.Content[0].(*mcp.TextContent).Text, errBusy.Error()) {
		t.Fatalf("expected the pool to be full: result %v, error %v", result, err)
	}
	for session := range cli.Sessions() {
		if err := session.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := stale.CallTool(t.Context(), probe); !errors.Is(err, errLost) {
			t.Errorf("expected session loss, got %v", err)
		}
	}
	if result, err := waiting.CallTool(t.Context(), probe); err != nil || result.IsError {
		t.Fatalf("worker not returned to pool: result %v, error %v", result, err)
	}
}

func TestDeleteDuringBrowserStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	worker := &service{start: func(startup context.Context) (*mcp.ClientSession, func(), error) {
		close(started)
		select {
		case <-startup.Done():
		case <-ctx.Done():
		}
		return nil, nil, errors.Join(startup.Err(), ctx.Err())
	}}
	address := serveMCP(t, worker, time.Minute)
	session := openMCP(t, address)
	transport := mcphttp.NewClient("secret", true).Transport
	expired, expire := context.WithCancel(ctx)
	expire()
	deleteSession := func(version string, want int) {
		t.Helper()
		request, err := http.NewRequestWithContext(expired, http.MethodDelete, "http://"+address+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Mcp-Session-Id", session.ID())
		request.Header.Set("Mcp-Protocol-Version", version)
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("DELETE with protocol %q returned %d, want %d", version, response.StatusCode, want)
		}
	}
	request, err := http.NewRequestWithContext(expired, http.MethodPost, "http://"+address+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dispatched a canceled call: %v", err)
	}
	deleteSession("invalid", 400)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = session.CallTool(ctx, &mcp.CallToolParams{Name: "probe"})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("invalid DELETE ended the session")
	}
	deleteSession("2025-11-25", 204)
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("DELETE did not cancel startup")
	}
}

func TestDeleteWaitsForRelease(t *testing.T) {
	worker, _ := workerWithCLI(t)
	start := worker.start
	releasing := make(chan struct{})
	gate, proceed := context.WithCancel(t.Context())
	defer proceed()
	worker.start = func(ctx context.Context) (*mcp.ClientSession, func(), error) {
		client, release, err := start(ctx)
		return client, func() {
			close(releasing)
			<-gate.Done()
			release()
		}, err
	}
	session := openMCP(t, serveMCP(t, worker, time.Minute))
	probe := &mcp.CallToolParams{Name: "probe"}
	if result, err := session.CallTool(t.Context(), probe); err != nil || result.IsError {
		t.Fatalf("could not start browser: %v, %v", result, err)
	}
	worker.busy.Store(true)
	if result, err := session.CallTool(t.Context(), probe); err != nil || result.IsError {
		t.Fatalf("active session refused while busy: %v, %v", result, err)
	}

	closed := make(chan error, 1)
	go func() { closed <- session.Close() }()
	select {
	case <-releasing:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start releasing the browser")
	}
	select {
	case err := <-closed:
		t.Fatalf("DELETE completed before the browser was released: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	proceed()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

func TestIdleExpiryReleasesBrowser(t *testing.T) {
	worker, cli := workerWithCLI(t)
	address := serveMCP(t, worker, 250*time.Millisecond)
	session := openMCP(t, address)
	if result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "probe"}); err != nil || result.IsError {
		t.Fatalf("could not start browser: result %v, error %v", result, err)
	}
	released := make(chan struct{})
	go func() {
		for browser := range cli.Sessions() {
			_ = browser.Wait()
		}
		close(released)
	}()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("idle browser was not released")
	}
	// An SDK session can retain an EOF while the server is still removing its ID.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Mcp-Session-Id", session.ID())
	request.Header.Set("Authorization", "Bearer secret")
	request.Header.Set("Accept", "text/event-stream")
	for {
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode == http.StatusNotFound {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSingleProxy(t *testing.T) {
	for _, test := range []struct {
		address       string
		authenticated bool
		want          bool
	}{
		{"", false, true},
		{"", true, false},
		{"http://proxy.local:8080", true, true},
		{"https://[::1]:443", true, true},
		{"socks5://127.0.0.1:1080", false, true},
		{"socks5://127.0.0.1:1080", true, false},
		{"http://user:password@proxy:80", false, false},
		{"http://proxy:80,direct://", false, false},
		{"http://[fe80::1%zone,direct]:80", false, false},
		{"http://proxy:65536", false, false},
	} {
		if got := validProxy(test.address, test.authenticated); got != test.want {
			t.Errorf("%q with authenticated=%t: got %t, want %t", test.address, test.authenticated, got, test.want)
		}
	}
}
