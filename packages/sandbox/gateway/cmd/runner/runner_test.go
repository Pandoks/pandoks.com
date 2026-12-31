package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testRun    = "run-abc123"
	testDevice = "dev-0123456789abcdef"
	testBlend  = "BLENDER-v503"
)

var (
	testImage     = "sha256:" + strings.Repeat("a", 64)
	testContainer = strings.Repeat("c", 64)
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
	switch args[0] {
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
		_, _ = os.Stdout.WriteString(testContainer + "\n")
		return 0
	case "rm":
		if mode := os.Getenv("FAKE_DOCKER"); mode == "removing" || mode == "stuck" {
			_, _ = os.Stderr.WriteString("removal of container is already in progress\n")
			return 1
		}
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

func newTestRunner(server *httptest.Server) *runner {
	r := newRunner(&config{Server: server.URL, ID: testDevice, Secret: strings.Repeat("b", 64), VideoImage: testImage, BlenderImage: testImage}, docker{})
	r.http.Transport = server.Client().Transport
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
		{name: "container failure", tool: "video-frame", input: "clip", docker: "fail", wantError: "exit status 1", wantCalls: "create start rm"},
		{name: "failed cleanup", tool: "video-frame", input: "clip", docker: "stuck", wantError: "removal of container is already in progress", wantCalls: "create start rm"},
		{name: "lost lease stops the container", tool: "video-frame", input: "clip", docker: "hang", heartbeatStatus: http.StatusConflict, wantError: "heartbeat: HTTP 409", wantCalls: "create start rm"},
		{name: "failed create removes nothing", tool: "video-frame", input: "clip", docker: "create-fail", wantError: "docker create", wantCalls: "create"},
		{name: "oversized output", tool: "video-frame", input: "clip", docker: "flood", wantError: "too large", wantCalls: "create start rm"},
		{name: "truncated input", tool: "video-frame", input: "clip", truncateInput: true, wantError: "unexpected EOF", wantCalls: "create start rm"},
		{name: "blender refuses scripts", tool: "blender", input: "import os", wantError: "not a .blend"},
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

			r := newTestRunner(server)
			r.docker = docker
			err = r.runJob(t.Context(), job{Name: testRun, Tool: test.tool})
			if test.wantError == "" && err != nil || test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
				t.Fatalf("runJob error = %v, want %q", err, test.wantError)
			}
			mu.Lock()
			defer mu.Unlock()
			if output != test.wantOutput || failed != (test.wantError != "") {
				t.Fatalf("uploaded %q (want %q), reported failure = %t", output, test.wantOutput, failed)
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
				} else if !strings.HasSuffix(rest, testContainer) {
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
	if tool == "video-frame" {
		wantCommand = append(wantCommand, "-protocol_whitelist file", "-format_whitelist mov,matroska,avi,mpegts")
	} else {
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
	cfg := &config{VideoImage: testImage, BlenderImage: testImage, GPU: true}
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

func TestRedirectKeepsSecret(t *testing.T) {
	redirected := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer other.Close()
	server := httptest.NewTLSServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer server.Close()

	_, err := newTestRunner(server).register(t.Context(), "render-box")
	if err == nil || redirected {
		t.Fatalf("register error = %v, followed redirect = %t", err, redirected)
	}
}

func TestPollStopsWhenRevoked(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	if err := newTestRunner(server).poll(t.Context()); !isRefused(err) {
		t.Fatalf("poll error = %v, want a refusal", err)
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
		{"other runtime", config{Server: "https://example.com", VideoImage: testImage, Runtime: "runc"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := test.cfg.validate(); (err == nil) != test.ok {
				t.Fatalf("validate = %v, want ok = %t", err, test.ok)
			}
		})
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
	want := config{Server: "https://example.com", ID: testDevice, Secret: newSecret(), VideoImage: testImage}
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
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(path); err == nil {
		t.Fatal("loaded a secret that other users can read")
	}
}
