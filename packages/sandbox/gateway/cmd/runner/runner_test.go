package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

const (
	slowProbe  = 5 * time.Second
	testRun    = "run-abc123"
	testDevice = "dev-0123456789abcdef"
	testBlend  = "BLENDER-v503"
)

var (
	testImage     = "sha256:" + strings.Repeat("a", 64)
	testContainer = strings.Repeat("1", 64) // in slot 1
)

// TestMain lets the test binary stand in for the docker CLI found on PATH.
func TestMain(m *testing.M) {
	if logPath := os.Getenv("FAKE_DOCKER_LOG"); logPath != "" {
		os.Exit(fakeDocker(logPath, os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeDocker(logPath string, args []string) int {
	file, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 125
	}
	_, _ = file.WriteString(strings.Join(strings.Fields(strings.Join(args, " ")), " ") + "\n")
	_ = file.Close()
	if args[0] == "--host" {
		args = args[2:]
	}
	// A file per slot stands for its container, whose ID repeats the slot number.
	slotFile := func(slot byte) string { return filepath.Join(filepath.Dir(logPath), "slot-"+string(slot)) }
	last := args[len(args)-1]
	switch args[0] {
	case "ps":
		if os.Getenv("FAKE_DOCKER") == "slow-ps" {
			time.Sleep(slowProbe)
		}
		slots, _ := filepath.Glob(slotFile('*'))
		filter := args[slices.Index(args, "--filter")+1]
		for _, slot := range slots {
			data, err := os.ReadFile(slot)
			if err != nil {
				continue
			}
			name, label, _ := strings.Cut(string(data), "\n")
			switch {
			case strings.HasPrefix(filter, "name=") && strings.HasPrefix(name, strings.TrimPrefix(filter, "name=")):
				fmt.Println(name)
			case filter == "label="+label:
				fmt.Println(strings.Repeat(slot[len(slot)-1:], 64))
			}
		}
		return 0
	case "context":
		if os.Getenv("FAKE_DOCKER") == "context-fail" {
			_, _ = os.Stderr.WriteString("invalid bind address format: foo://user:hunter2@example.com\n")
			return 1
		}
		_, _ = os.Stdout.WriteString(os.Getenv("FAKE_DOCKER_ENDPOINT") + "\n")
		return 0
	case "create":
		if os.Getenv("FAKE_DOCKER") == "create-fail" {
			return 1
		}
		name := args[slices.Index(args, "--name")+1]
		slot := name[len(name)-1]
		if strings.HasSuffix(name, "-gpu") {
			slot = 'a'
		}
		file, err := os.OpenFile(slotFile(slot), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Conflict. The container name %q is already in use by container\n", name)
			return 1
		}
		_, _ = file.WriteString(name + "\n" + args[slices.Index(args, "--label")+1])
		_ = file.Close()
		if os.Getenv("FAKE_DOCKER") == "lost-create" {
			return 1
		}
		_, _ = os.Stdout.WriteString(strings.Repeat(string(slot), 64) + "\n")
		return 0
	case "rm":
		if mode := os.Getenv("FAKE_DOCKER"); mode == "removing" || mode == "stuck" {
			_, _ = os.Stderr.WriteString("removal of container is already in progress\n")
			return 1
		}
		_ = os.Remove(slotFile(last[0]))
		return 0
	}

	switch os.Getenv("FAKE_DOCKER") {
	case "fail", "stuck":
		return 1
	case "hang":
		time.Sleep(time.Minute)
	case "flood":
		chunk := make([]byte, 1<<20)
		for range 2 * maxFileBytes / len(chunk) {
			if _, err := os.Stdout.Write(chunk); err != nil {
				return 1
			}
		}
	default:
		input, _ := io.ReadAll(os.Stdin)
		_, _ = os.Stdout.Write(append([]byte("rendered "), input...))
	}
	_ = os.Remove(slotFile(last[0]))
	return 0
}

func installFakeDocker(t *testing.T, mode string) (host string, readCalls func() []string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	name, endpoint, host := "docker.exe", "npipe:////./pipe/engine", "npipe:////./pipe/engine"
	if runtime.GOOS != "windows" {
		socket, link := filepath.Join(dir, "engine.sock"), filepath.Join(dir, "docker.sock")
		if err := errors.Join(os.WriteFile(socket, nil, 0o600), os.Symlink(socket, link)); err != nil {
			t.Fatal(err)
		}
		name, endpoint, host = "docker", "unix://"+link, "unix://"+socket
	}
	if err := os.Symlink(binary, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_DOCKER_LOG", logPath)
	t.Setenv("FAKE_DOCKER", mode)
	t.Setenv("FAKE_DOCKER_ENDPOINT", endpoint)
	return host, func() []string {
		data, _ := os.ReadFile(logPath)
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

func newTestRunner(t *testing.T, server *httptest.Server) *runner {
	t.Helper()
	r := newRunner(&config{ID: testDevice, Secret: strings.Repeat("b", 64), VideoImage: testImage, BlenderImage: testImage, CodingImage: testImage, Slots: 1}, docker{}, t.TempDir())
	if server != nil {
		r.cfg.Server, r.http.Transport = server.URL, server.Client().Transport
	}
	return r
}

func TestRunJob(t *testing.T) {
	for _, test := range []struct {
		name, tool, input, docker string
		heartbeatStatus           int
		truncateInput             bool
		wantOutput, wantError     string
		wantCalls                 string
	}{
		{name: "uploads the container output", tool: "blender", input: testBlend, docker: "removing", wantOutput: "rendered " + testBlend, wantCalls: "create start"},
		{name: "checks scripts", tool: "js-check", input: "import os", wantOutput: "rendered import os", wantCalls: "create start"},
		{name: "container failure", tool: "video-frame", input: "clip", docker: "fail", wantError: "exit status 1", wantCalls: "create start rm"},
		{name: "failed cleanup", tool: "video-frame", input: "clip", docker: "stuck", wantError: "removal of container is already in progress", wantCalls: "create start rm"},
		{name: "lost lease stops the container", tool: "video-frame", input: "clip", docker: "hang", heartbeatStatus: http.StatusConflict, wantError: "heartbeat: HTTP 409", wantCalls: "create start rm"},
		{name: "failed create removes nothing", tool: "video-frame", input: "clip", docker: "create-fail", wantError: "docker create", wantCalls: "create ps"},
		{name: "oversized output", tool: "video-frame", input: "clip", docker: "flood", wantError: "too large", wantCalls: "create start rm"},
		{name: "truncated input", tool: "video-frame", input: "clip", truncateInput: true, wantError: "unexpected EOF", wantCalls: "create start rm"},
		{name: "blender refuses scripts", tool: "blender", input: "import os", wantError: "not a .blend", wantCalls: "create rm"},
		{name: "tool this device does not offer", tool: "blender-gpu", input: testBlend, wantError: "does not offer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			host, readCalls := installFakeDocker(t, test.docker)
			docker, err := findDocker(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("FAKE_DOCKER_ENDPOINT", "ssh://switched.example.com")
			var mu sync.Mutex
			var output string
			var failed bool
			mux := http.NewServeMux()
			base := "/api/runner/" + testDevice + "/runs/" + testRun
			mux.HandleFunc("POST "+base+"/heartbeat", func(w http.ResponseWriter, r *http.Request) {
				if test.heartbeatStatus != 0 {
					for r.Context().Err() == nil && !strings.Contains(strings.Join(readCalls(), "\n"), " start ") {
						time.Sleep(10 * time.Millisecond)
					}
					w.WriteHeader(test.heartbeatStatus)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("GET "+base+"/input", func(w http.ResponseWriter, _ *http.Request) {
				if test.truncateInput {
					w.Header().Set("Content-Length", "1000")
				}
				_, _ = io.WriteString(w, test.input)
			})
			mux.HandleFunc("PUT "+base+"/output", func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				defer mu.Unlock()
				output = string(data)
				if r.ContentLength != int64(len(data)) {
					t.Errorf("Content-Length = %d for %d bytes", r.ContentLength, len(data))
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("POST "+base+"/fail", func(w http.ResponseWriter, _ *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				failed = true
				w.WriteHeader(http.StatusNoContent)
			})
			server := httptest.NewTLSServer(mux)
			defer server.Close()

			r := newTestRunner(t, server)
			r.docker = docker
			err = r.runJob(t.Context(), job{Name: testRun, Tool: test.tool}, time.Now())
			if test.wantError == "" && err != nil || test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
				t.Fatalf("runJob error = %v, want %q", err, test.wantError)
			}
			mu.Lock()
			defer mu.Unlock()
			if output != test.wantOutput || failed != (test.wantError != "") {
				t.Fatalf("uploaded %q (want %q), reported failure = %t", output, test.wantOutput, failed)
			}
			if leftovers, err := os.ReadDir(r.outputDir); err != nil || len(leftovers) != 0 {
				t.Errorf("leftover outputs = %v, %v", leftovers, err)
			}

			var calls []string
			for _, call := range readCalls()[1:] {
				pinned, isPinned := strings.CutPrefix(call, "--host "+host+" ")
				if !isPinned {
					t.Errorf("call did not use the pinned endpoint %s: %q", host, call)
				}
				name, rest, _ := strings.Cut(pinned, " ")
				if name == "create" {
					checkIsolation(t, test.tool, rest)
				} else if name != "ps" && !strings.HasSuffix(rest, testContainer) {
					t.Errorf("%s used something other than the created container: %q", name, call)
				}
				calls = append(calls, name)
			}
			if got := strings.Join(calls, " "); got != test.wantCalls {
				t.Errorf("docker calls = %q, want %q", got, test.wantCalls)
			}
		})
	}
}

func TestLostCreateReplyReleasesOnlyItsOwnSlot(t *testing.T) {
	installFakeDocker(t, "")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg := newTestRunner(t, nil).cfg
	cfg.Slots = 2
	if _, err := docker.createContainer(t.Context(), cfg, "video-frame"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DOCKER", "lost-create")
	if _, err := docker.createContainer(t.Context(), cfg, "video-frame"); err == nil {
		t.Fatal("accepted a missing create reply")
	}
	if err := docker.checkSlots(t.Context(), cfg, cfg.Slots-1); err != nil {
		t.Fatal(err)
	}
	cfg.Slots = 1
	if err := docker.checkSlots(t.Context(), cfg, cfg.Slots-1); err == nil {
		t.Fatal("removed the other job's container")
	}
}

func TestGPUCanUseTheSlotFreedFirst(t *testing.T) {
	installFakeDocker(t, "")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg := newTestRunner(t, nil).cfg
	cfg.Slots, cfg.GPU = 2, true
	first, err := docker.createContainer(t.Context(), cfg, "video-frame")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := docker.createContainer(t.Context(), cfg, "video-frame"); err != nil {
		t.Fatal(err)
	}
	if err := docker.removeContainer(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		gpu, err := docker.createContainer(ctx, cfg, "blender-gpu")
		if err != nil {
			t.Fatal(err)
		}
		third := make(chan error, 1)
		go func() {
			_, err := docker.createContainer(ctx, cfg, "video-frame")
			third <- err
		}()
		synctest.Wait()
		select {
		case err := <-third:
			t.Fatalf("third job returned before a slot opened: %v", err)
		default:
		}
		if err := docker.removeContainer(ctx, gpu); err != nil {
			t.Fatal(err)
		}
		if err := <-third; err != nil {
			t.Fatalf("third job after a slot opened: %v", err)
		}
	})
}

func TestGPUJobWaitsForCleanup(t *testing.T) {
	_, readCalls := installFakeDocker(t, "hang")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	countCalls := func(name string) int { return strings.Count(strings.Join(readCalls(), "\n"), " "+name+" ") }
	waitForStart := func(ctx context.Context, count int) {
		for ctx.Err() == nil && countCalls("start") < count {
			time.Sleep(10 * time.Millisecond)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	waiting := make(chan struct{}, 10)
	mux := http.NewServeMux()
	base := "/api/runner/" + testDevice + "/runs/"
	mux.HandleFunc("POST "+base+"run-deleted/heartbeat", func(w http.ResponseWriter, _ *http.Request) {
		for range 2 {
			select {
			case <-ctx.Done():
			case <-waiting:
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("POST "+base+"run-next/heartbeat", func(w http.ResponseWriter, _ *http.Request) {
		waiting <- struct{}{}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+base+"{name}/input", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, testBlend) })
	mux.HandleFunc("POST "+base+"{name}/fail", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	first, second := newTestRunner(t, server), newTestRunner(t, server) // as in two processes with one pairing
	for _, r := range []*runner{first, second} {
		r.docker, r.cfg.GPU, r.cfg.Slots = docker, true, 2
	}

	var jobs sync.WaitGroup
	jobs.Go(func() { _ = first.runJob(ctx, job{Name: "run-deleted", Tool: "blender-gpu"}, time.Now()) })
	waitForStart(ctx, 1)
	jobs.Go(func() { _ = second.runJob(ctx, job{Name: "run-next", Tool: "blender-gpu"}, time.Now()) })
	waitForStart(ctx, 2)
	cancel()
	jobs.Wait()

	var calls []string
	for _, call := range readCalls()[1:] {
		if name := strings.Fields(call)[2]; name != "create" && name != "ps" {
			calls = append(calls, name)
		}
	}
	if got, want := strings.Join(calls, " "), "start rm start rm"; got != want {
		t.Errorf("docker calls = %q, want %q", got, want)
	}
}

func TestAbandonedContainerHoldsSlot(t *testing.T) {
	_, readCalls := installFakeDocker(t, "")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRunner(t, nil)
	r.docker, r.cfg.GPU = docker, true
	if _, err := docker.createContainer(t.Context(), r.cfg, "blender-gpu"); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if err := docker.checkGPU(ctx, r.cfg); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("GPU check beside a GPU container = %v", err)
		}

		polls := 0
		r.http.Transport = transport(func(req *http.Request) (int, string, error) {
			if path.Base(req.URL.Path) == "drain" {
				return http.StatusNoContent, "", nil
			}
			polls++
			return http.StatusForbidden, "", nil
		})
		ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := r.poll(ctx, ctx); err != nil || polls != 0 {
			t.Errorf("poll = %v after %d polls without a free slot", err, polls)
		}
		r.cfg.Slots = 2
		if err := r.poll(t.Context(), t.Context()); !isRefused(err) || polls != 1 {
			t.Errorf("poll = %v after %d polls with a free slot", err, polls)
		}
	})
	for _, call := range readCalls() {
		if strings.Contains(call, " rm ") || strings.Contains(call, " start ") {
			t.Errorf("touched a container it did not create: %q", call)
		}
	}
}

func TestCheckContainersStopsWhenCanceled(t *testing.T) {
	_, readCalls := installFakeDocker(t, "")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = docker.checkContainers(ctx, &config{VideoImage: testImage, BlenderImage: testImage})
	if calls := readCalls()[1:]; !errors.Is(err, context.Canceled) || len(calls) != 0 {
		t.Fatalf("checkContainers = %v after calls %q, want a cancellation and no calls", err, calls)
	}
}

func checkIsolation(t *testing.T, tool, createArgs string) {
	t.Helper()
	options, command, _ := strings.Cut(createArgs, " "+testImage+" ")
	for _, want := range []string{
		"--rm", "--pull never", "--network none", "--read-only", "--user 1000:1000", "--cap-drop ALL",
		"--security-opt no-new-privileges", "--cpus 2", "--memory 4g", "--memory-swap 4g", "--pids-limit 512",
		"--entrypoint /usr/bin/env",
	} {
		if !strings.Contains(options+" ", want+" ") {
			t.Errorf("%s container is missing %q: %q", tool, want, options)
		}
	}

	wantCommand := []string{"-i HOME=", "timeout --signal=KILL 2700"}
	switch tool {
	case "js-check":
		wantCommand = append(wantCommand, "/usr/local/bin/node --input-type=module --check < /workspace/input")
	case "video-frame":
		wantCommand = append(wantCommand, "-protocol_whitelist file", "-format_whitelist mov,matroska,avi,mpegts")
	default:
		wantCommand = append(wantCommand, "--factory-startup --disable-autoexec")
	}
	for _, want := range wantCommand {
		if !strings.Contains(command+" ", want) {
			t.Errorf("%s command is missing %q: %q", tool, want, command)
		}
	}
}

func TestFindDockerRefusesOtherEndpoints(t *testing.T) {
	for _, test := range []struct{ name, docker, endpoint string }{
		{name: "TCP", endpoint: "tcp://user:hunter2@example.com:2375"},
		{name: "local TCP", endpoint: "tcp://localhost:2375"},
		{name: "SSH", endpoint: "ssh://user:hunter2@example.com"},
		{name: "pipe on another computer", endpoint: "npipe:////hunter2/pipe/docker_engine"},
		{name: "relative socket", endpoint: "unix://docker.sock"},
		{name: "no endpoint"},
		{name: "failed inspect", docker: "context-fail"},
	} {
		t.Run(test.name, func(t *testing.T) {
			installFakeDocker(t, test.docker)
			t.Setenv("FAKE_DOCKER_ENDPOINT", test.endpoint)
			docker, err := findDocker(t.Context())
			if err == nil || !strings.Contains(err.Error(), "DOCKER_HOST") {
				t.Fatalf("findDocker = %v, %v, want an endpoint error", docker, err)
			}
			if strings.Contains(err.Error(), "hunter2") {
				t.Errorf("error repeats the endpoint: %v", err)
			}
		})
	}
}

func TestGPUOnlyForGPUTool(t *testing.T) {
	cfg := &config{VideoImage: testImage, BlenderImage: testImage, CodingImage: testImage, GPU: true}
	tools := cfg.tools()
	if !slices.Contains(tools, "blender-gpu") {
		t.Fatalf("tools = %q, want blender-gpu", tools)
	}
	for _, tool := range tools {
		args, want := cfg.createArgs(tool), tool == "blender-gpu"
		if hasGPU, usesGPU := slices.Contains(args, "--gpus"), slices.Contains(args, "CUDA"); hasGPU != want || usesGPU != want {
			t.Errorf("%s: --gpus = %t, CUDA = %t, want both %t", tool, hasGPU, usesGPU, want)
		}
	}
}

func TestGPUNeedsTestRender(t *testing.T) {
	for _, test := range []struct{ docker, wantError, wantCalls string }{
		{docker: "", wantCalls: "create rm create start"},
		{docker: "fail", wantError: "blender-gpu cannot render with CUDA here", wantCalls: "create rm create start rm"},
	} {
		_, readCalls := installFakeDocker(t, test.docker)
		docker, err := findDocker(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		err = docker.checkContainers(t.Context(), &config{BlenderImage: testImage, GPU: true, Slots: 1})
		if test.wantError == "" && err != nil || test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
			t.Errorf("checkContainers = %v, want %q", err, test.wantError)
		}
		var calls []string
		for _, call := range readCalls()[1:] {
			calls = append(calls, strings.Fields(call)[2])
		}
		if got := strings.Join(calls, " "); got != test.wantCalls {
			t.Errorf("docker calls = %q, want %q", got, test.wantCalls)
		}
	}
}

type fullDisk struct{}

func (fullDisk) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestFullDiskStopsContainer(t *testing.T) {
	_, readCalls := installFakeDocker(t, "flood")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = docker.runContainer(t.Context(), testContainer, "video-frame", http.NoBody, fullDisk{})
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Errorf("runContainer error = %v, want the write failure", err)
	}
	if calls := readCalls(); !strings.HasSuffix(calls[len(calls)-1], "rm --force --volumes "+testContainer) {
		t.Errorf("the container was not removed: %q", calls)
	}
}

func TestRegisterSendsCapacity(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil || !bytes.Contains(body, []byte(`"slots":2`)) {
			t.Errorf("registration = %s, %v, want two slots", body, err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":%q}`, testDevice)
	}))
	defer server.Close()
	r := newTestRunner(t, server)
	r.cfg.Slots = 2
	if _, err := r.register(t.Context(), "render-box"); err != nil {
		t.Fatal(err)
	}
}

func TestRedirectKeepsSecret(t *testing.T) {
	redirected := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer other.Close()
	server := httptest.NewTLSServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer server.Close()

	_, err := newTestRunner(t, server).register(t.Context(), "render-box")
	if err == nil || redirected {
		t.Fatalf("register error = %v, followed redirect = %t", err, redirected)
	}
}

// transport answers requests inside a synctest bubble, where real connections would stop the fake clock.
type transport func(*http.Request) (status int, body string, err error)

func (answer transport) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body, err := answer(r)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestPollPace(t *testing.T) {
	installFakeDocker(t, "")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		answers := []struct {
			hold   time.Duration
			status int
			body   string
		}{
			{0, http.StatusNoContent, ""},                // no long-polling
			{10 * time.Second, http.StatusNoContent, ""}, // idle for the whole hold
			{time.Second, http.StatusOK, "{}"},           // woken
			{time.Second, http.StatusServiceUnavailable, ""},
			{time.Minute, 0, ""}, // stalled
			{0, http.StatusForbidden, ""},
		}
		var polledAt []time.Duration
		r := newTestRunner(t, nil)
		r.docker = docker
		r.http.Transport = transport(func(req *http.Request) (int, string, error) {
			if got := req.Header.Get("Prefer"); got != "wait=10" {
				t.Errorf("Prefer = %q", got)
			}
			answer := answers[len(polledAt)]
			polledAt = append(polledAt, time.Since(started))
			select {
			case <-req.Context().Done():
				return 0, "", req.Context().Err()
			case <-time.After(answer.hold):
				return answer.status, answer.body, nil
			}
		})

		if err := r.poll(t.Context(), t.Context()); !isRefused(err) {
			t.Fatalf("poll error = %v, want a refusal", err)
		}
		want := []time.Duration{0, 3 * time.Second, 13 * time.Second, 14 * time.Second, 17 * time.Second, 32 * time.Second}
		if !slices.Equal(polledAt, want) {
			t.Errorf("polled at %v, want %v", polledAt, want)
		}
	})
}

func TestPollRunsJobsInSlots(t *testing.T) {
	for _, test := range []struct {
		name       string
		stop       func(cancel, drain func(), refuse *bool)
		wantCancel bool
		wantRefuse bool
	}{
		{name: "drain finishes jobs", stop: func(_, drain func(), _ *bool) { drain() }},
		{name: "interrupt cancels jobs", stop: func(cancel, _ func(), _ *bool) { cancel() }, wantCancel: true},
		{name: "revocation cancels jobs", stop: func(_, _ func(), refuse *bool) { *refuse = true }, wantCancel: true, wantRefuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			installFakeDocker(t, "")
			docker, err := findDocker(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				accepting, drain := context.WithCancel(ctx)
				defer drain()

				var mu sync.Mutex
				var refuse bool
				var claimed, failed, canceled, drains int
				finish := make(chan struct{})
				r := newTestRunner(t, nil)
				r.docker, r.cfg.Slots = docker, 3
				r.http.Transport = transport(func(req *http.Request) (int, string, error) {
					mu.Lock()
					defer mu.Unlock()
					switch {
					case strings.HasSuffix(req.URL.Path, "/next"):
						if refuse {
							return http.StatusForbidden, "", nil
						}
						if claimed-failed >= r.cfg.Slots {
							t.Error("polled without a free slot")
						}
						if claimed == 5 {
							return http.StatusNoContent, "", nil
						}
						claimed++
						return http.StatusOK, fmt.Sprintf(`{"name":"run-%d","tool":"video-frame"}`, claimed), nil
					case strings.HasSuffix(req.URL.Path, "/input"):
						mu.Unlock()
						defer mu.Lock()
						select {
						case <-req.Context().Done():
							mu.Lock()
							canceled++
							mu.Unlock()
							return 0, "", req.Context().Err()
						case <-finish:
							return http.StatusInternalServerError, "", nil
						}
					case strings.HasSuffix(req.URL.Path, "/fail"):
						if err := req.Context().Err(); err != nil {
							t.Errorf("failure report was already cancelled: %v", err)
						}
						failed++
					case strings.HasSuffix(req.URL.Path, "/drain"):
						if err := req.Context().Err(); err != nil {
							t.Errorf("offline notice was already cancelled: %v", err)
						}
						drains++
					}
					return http.StatusNoContent, "", nil
				})
				check := func(wantClaimed, wantFailed int) {
					t.Helper()
					synctest.Wait()
					mu.Lock()
					defer mu.Unlock()
					if claimed != wantClaimed || failed != wantFailed {
						t.Fatalf("claimed %d and ended %d jobs, want %d and %d", claimed, failed, wantClaimed, wantFailed)
					}
				}

				stopped := make(chan error, 1)
				go func() { stopped <- r.poll(ctx, accepting) }()
				time.Sleep(5 * time.Second)
				check(3, 0)
				finish <- struct{}{}
				check(4, 1)
				finish <- struct{}{}
				finish <- struct{}{}
				time.Sleep(5 * time.Second)
				check(5, 3)

				mu.Lock()
				test.stop(cancel, drain, &refuse)
				mu.Unlock()
				time.Sleep(5 * time.Second)
				if !test.wantCancel {
					check(5, 3)
					close(finish)
				}
				check(5, 5)
				if err := <-stopped; isRefused(err) != test.wantRefuse || (err != nil) != test.wantRefuse {
					t.Errorf("poll error = %v, want a refusal: %t", err, test.wantRefuse)
				}
				if (test.wantRefuse && drains != 0) || (!test.wantRefuse && drains != 1) {
					t.Errorf("announced %d drains, want one unless refused", drains)
				}
				if (canceled == 2) != test.wantCancel {
					t.Errorf("canceled %d of the 2 running jobs, want all: %t", canceled, test.wantCancel)
				}
			})
		})
	}
}

func TestSlowSlotProbe(t *testing.T) {
	_, readCalls := installFakeDocker(t, "slow-ps")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	t.Run("drain stops it without another poll", func(t *testing.T) {
		accepting, drain := context.WithCancel(t.Context())
		defer drain()
		var posts []string
		r := newTestRunner(t, nil)
		r.docker = docker
		r.http.Transport = transport(func(req *http.Request) (int, string, error) {
			posts = append(posts, path.Base(req.URL.Path))
			return http.StatusNoContent, "", nil
		})
		var drainedAt time.Time
		go func() {
			for !strings.Contains(strings.Join(readCalls(), "\n"), " ps ") {
				time.Sleep(10 * time.Millisecond)
			}
			drainedAt = time.Now()
			drain()
		}()

		err := r.poll(t.Context(), accepting)
		if elapsed := time.Since(drainedAt); err != nil || !slices.Equal(posts, []string{"drain"}) || elapsed >= slowProbe {
			t.Errorf("poll = %v %s after the drain, having sent %q, want only a drain at once", err, elapsed, posts)
		}
	})

	t.Run("does not count towards the lease", func(t *testing.T) {
		accepting, drain := context.WithCancel(t.Context())
		defer drain()
		r := newTestRunner(t, nil)
		r.docker = docker
		r.http.Transport = transport(func(req *http.Request) (int, string, error) {
			if path.Base(req.URL.Path) != "next" {
				return http.StatusNoContent, "", nil
			}
			drain()
			return http.StatusOK, `{"name":"run-1","tool":"not-offered"}`, nil
		})

		logged.Reset()
		err := r.poll(t.Context(), accepting)
		// The logged duration starts with the lease.
		match := regexp.MustCompile(`failed after (\S+):`).FindStringSubmatch(logged.String())
		if err != nil || match == nil {
			t.Fatalf("poll = %v, logged %q", err, logged.String())
		}
		if elapsed, err := time.ParseDuration(match[1]); err != nil || elapsed >= slowProbe {
			t.Errorf("lease began %s before the job ended, %v, so it includes the slot probe", elapsed, err)
		}
	})
}

func TestDrainRunsJobClaimedMeanwhile(t *testing.T) {
	for _, after := range []time.Duration{time.Second, 3 * time.Second} {
		t.Run(after.String(), func(t *testing.T) { testDrainDuringClaimOrJob(t, after) })
	}
}

func testDrainDuringClaimOrJob(t *testing.T, after time.Duration) {
	installFakeDocker(t, "")
	docker, err := findDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		accepting, drain := context.WithTimeout(t.Context(), after)
		defer drain()
		polls, ended := 0, false
		drained := make(chan struct{})
		r := newTestRunner(t, nil)
		r.docker = docker
		r.http.Transport = transport(func(req *http.Request) (int, string, error) {
			switch {
			case strings.HasSuffix(req.URL.Path, "/next"):
				polls++
				select {
				case <-req.Context().Done():
					return 0, "", req.Context().Err()
				case <-time.After(2 * time.Second):
					return http.StatusOK, `{"name":"run-1","tool":"video-frame"}`, nil
				}
			case strings.HasSuffix(req.URL.Path, "/drain"):
				close(drained)
			case strings.HasSuffix(req.URL.Path, "/input"):
				select {
				case <-req.Context().Done():
					t.Error("waited for the job before announcing the drain")
				case <-drained:
				}
				return http.StatusInternalServerError, "", nil
			case strings.HasSuffix(req.URL.Path, "/fail"):
				ended = true
			}
			return http.StatusNoContent, "", nil
		})

		if err := r.poll(t.Context(), accepting); err != nil || polls != 1 || !ended {
			t.Fatalf("poll = %v after %d polls, job ended = %t, want its one claimed job to end", err, polls, ended)
		}
	})
}

func TestHeartbeatKeepsLease(t *testing.T) {
	const stalled = 0
	for _, test := range []struct {
		name      string
		answer    func(elapsed time.Duration) int
		wantUntil time.Duration
	}{
		{"brief outage", func(elapsed time.Duration) int {
			if elapsed > 10*time.Second && elapsed < 30*time.Second {
				return http.StatusBadGateway
			}
			return http.StatusNoContent
		}, jobTimeout},
		{"brief stall", func(elapsed time.Duration) int {
			if elapsed == 10*time.Second {
				return stalled
			}
			return http.StatusNoContent
		}, jobTimeout},
		{"no answer since the claim", func(time.Duration) int { return stalled }, deviceLease},
		{"lasting outage", func(elapsed time.Duration) int {
			if elapsed > 10*time.Second {
				return http.StatusBadGateway
			}
			return http.StatusNoContent
		}, 10*time.Second + deviceLease},
		{"refusal", func(elapsed time.Duration) int {
			if elapsed > 10*time.Second {
				return http.StatusConflict
			}
			return http.StatusNoContent
		}, 15 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				claimedAt := time.Now()
				r := newTestRunner(t, nil)
				r.http.Transport = transport(func(req *http.Request) (int, string, error) {
					status := test.answer(time.Since(claimedAt))
					if status == stalled {
						<-req.Context().Done()
						return 0, "", req.Context().Err()
					}
					return status, "", nil
				})
				ctx, stop := context.WithTimeout(t.Context(), jobTimeout)
				defer stop()
				ctx, cancel := context.WithCancelCause(ctx)
				defer cancel(nil)

				go r.heartbeat(ctx, "", claimedAt, new(atomic.Bool), cancel)
				<-ctx.Done()
				if got := time.Since(claimedAt); got != test.wantUntil {
					t.Errorf("job ran for %s, want %s: %v", got, test.wantUntil, context.Cause(ctx))
				}
			})
		})
	}
}

func TestRefusedHeartbeatDuringUpload(t *testing.T) {
	for _, test := range []struct {
		name         string
		status       int
		outputStatus int
		answeredAt   time.Duration
		wantError    string
		wantEnd      time.Duration
	}{
		{"workspace run stored before the acknowledgement", http.StatusConflict, http.StatusNoContent, 2 * heartbeatInterval, "", 2 * heartbeatInterval},
		{"owner job stored before the acknowledgement", http.StatusNotFound, http.StatusNoContent, 2 * heartbeatInterval, "", 2 * heartbeatInterval},
		{"conflict without an acknowledgement", http.StatusConflict, http.StatusNoContent, jobTimeout, "heartbeat: HTTP 409", heartbeatInterval + callTimeout},
		{"missing job without an acknowledgement", http.StatusNotFound, http.StatusNoContent, jobTimeout, "heartbeat: HTTP 404", heartbeatInterval + callTimeout},
		{"owner canceled the job", http.StatusNotFound, http.StatusConflict, 2 * heartbeatInterval, "upload output: HTTP 409", 2 * heartbeatInterval},
		{"revoked device", http.StatusForbidden, http.StatusNoContent, jobTimeout, "heartbeat: HTTP 403", heartbeatInterval},
	} {
		t.Run(test.name, func(t *testing.T) {
			installFakeDocker(t, "")
			docker, err := findDocker(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				claimedAt := time.Now()
				failed := false
				r := newTestRunner(t, nil)
				r.docker = docker
				r.http.Transport = transport(func(req *http.Request) (int, string, error) {
					switch path.Base(req.URL.Path) {
					case "heartbeat":
						if time.Since(claimedAt) >= heartbeatInterval {
							return test.status, "", nil
						}
					case "input":
						return http.StatusOK, "clip", nil
					case "output":
						select {
						case <-req.Context().Done():
							return 0, "", req.Context().Err()
						case <-time.After(test.answeredAt):
							return test.outputStatus, "", nil
						}
					case "fail":
						failed = true
					}
					return http.StatusNoContent, "", nil
				})

				err := r.runJob(t.Context(), job{Name: testRun, Tool: "video-frame"}, claimedAt)
				if test.wantError == "" && err != nil || test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
					t.Errorf("runJob error = %v, want %q", err, test.wantError)
				}
				if failed != (test.wantError != "") {
					t.Errorf("reported failure = %t", failed)
				}
				if got := time.Since(claimedAt); got != test.wantEnd {
					t.Errorf("job ended after %s, want %s", got, test.wantEnd)
				}
			})
		})
	}
}

func TestValidate(t *testing.T) {
	for _, test := range []struct {
		name string
		cfg  config
		ok   bool
	}{
		{"https", config{Server: "https://workspaces.example.ts.net/", VideoImage: testImage}, true},
		{"local lab", config{Server: localServer, LocalLogin: "alice@example.com", VideoImage: testImage, Runtime: "runsc"}, true},
		{"local lab without login", config{Server: localServer, VideoImage: testImage}, false},
		{"spoofed login", config{Server: "https://example.com", LocalLogin: "alice@example.com", VideoImage: testImage}, false},
		{"plain http", config{Server: "http://example.com", VideoImage: testImage}, false},
		{"other local port", config{Server: "http://localhost:8080", LocalLogin: "alice@example.com", VideoImage: testImage}, false},
		{"local lookalike", config{Server: "http://localhost:18080@example.com", LocalLogin: "alice@example.com", VideoImage: testImage}, false},
		{"URL credentials", config{Server: "https://user:pass@example.com", VideoImage: testImage}, false},
		{"URL path", config{Server: "https://example.com/api", VideoImage: testImage}, false},
		{"URL query", config{Server: "https://example.com?x=1", VideoImage: testImage}, false},
		{"no host", config{Server: "https://:443", VideoImage: testImage}, false},
		{"no image", config{Server: "https://example.com"}, false},
		{"image tag", config{Server: "https://example.com", VideoImage: "workspace-video:latest"}, false},
		{"image flag", config{Server: "https://example.com", BlenderImage: "--privileged"}, false},
		{"GPU without blender", config{Server: "https://example.com", VideoImage: testImage, GPU: true}, false},
		{"GPU with blender", config{Server: "https://example.com", BlenderImage: testImage, GPU: true}, runtime.GOOS != "darwin"},
		{"other runtime", config{Server: "https://example.com", VideoImage: testImage, Runtime: "runc"}, false},
		{"only a coding image", config{Server: "https://example.com", CodingImage: testImage}, true},
		{"coding image tag", config{Server: "https://example.com", CodingImage: "workspace-coding:latest"}, false},
		{"most slots", config{Server: "https://example.com", VideoImage: testImage, Slots: 4}, true},
		{"too many slots", config{Server: "https://example.com", VideoImage: testImage, Slots: 5}, false},
		{"negative slots", config{Server: "https://example.com", VideoImage: testImage, Slots: -1}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.cfg.Slots = cmp.Or(test.cfg.Slots, 1)
			if err := test.cfg.validate(); (err == nil) != test.ok {
				t.Fatalf("validate = %v, want ok = %t", err, test.ok)
			}
		})
	}
}

func TestRunNeedsWritableOutputDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ignores directory modes")
	}
	installFakeDocker(t, "")
	path := filepath.Join(t.TempDir(), "pairing", "config.json")
	file, err := createConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config{Server: "https://runner.invalid", ID: testDevice, Secret: newSecret(), VideoImage: testImage, Slots: 1}
	if err := errors.Join(cfg.save(file, path), os.Chmod(filepath.Dir(path), 0o500)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(filepath.Dir(path), 0o700) }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := runCommand(ctx, []string{"--config", path}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("run = %v, want a permission error", err)
	}
}

func TestSavedPairing(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "LocalAppData"} {
		t.Setenv(name, home)
	}
	path := defaultConfigPath()
	interrupted, err := createConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	file, err := createConfig(path)
	if err != nil {
		t.Fatalf("an interrupted pairing blocks the next one: %v", err)
	}
	want := config{Server: "https://example.com", ID: testDevice, Secret: newSecret(), VideoImage: testImage, Slots: 2}
	if err := want.save(file, path); err != nil {
		t.Fatal(err)
	}
	if got, err := loadConfig(path); err != nil || *got != want {
		t.Fatalf("loadConfig = %v, %v", got, err)
	}

	saved, _ := os.ReadFile(path)
	if _, err := createConfig(path); err == nil {
		t.Fatal("a second pairing replaced the first")
	}
	if err := (&config{}).save(interrupted, path); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("a concurrent pairing saved over the first: %v", err)
	}
	if kept, _ := os.ReadFile(path); !bytes.Equal(saved, kept) {
		t.Fatal("a second pairing changed the first")
	}

	withoutSlots := bytes.Replace(saved, []byte(`,"slots":2`), nil, 1)
	if err := os.WriteFile(path, withoutSlots, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("accepted a pairing without a slot count")
	}

	if runtime.GOOS == "windows" {
		shared := filepath.Join(home, "shared.json")
		if err := os.WriteFile(shared, saved, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadConfig(shared); err == nil {
			t.Fatal("loaded a secret outside the per-user directory")
		}
		if _, err := createConfig(filepath.Join(home, "new.json")); err == nil {
			t.Fatal("saved a secret outside the per-user directory")
		}
		return
	}
	if err := errors.Join(os.WriteFile(path, saved, 0o600), os.Chmod(path, 0o644)); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "other users can access it") {
		t.Fatalf("loadConfig = %v for a secret that other users can read, want a mode error", err)
	}
}
