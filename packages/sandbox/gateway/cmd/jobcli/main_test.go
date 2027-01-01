package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	testRun   = "run-abc123"
	testLogin = "alice@example.com"
	testKey   = "0123456789abcdef0123456789abcdef"
)

// TestMain lets the test binary stand in for compute, so tests see its real exit codes and directory.
func TestMain(m *testing.M) {
	if os.Getenv("RUN_COMPUTE") != "" {
		main()
	}
	os.Exit(m.Run())
}

type result struct {
	status         int
	stdout, stderr string
}

func computeCommand(dir string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "RUN_COMPUTE=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	return cmd
}

func compute(t *testing.T, dir string, args ...string) result {
	t.Helper()
	cmd := computeCommand(dir, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
		t.Fatal(err)
	}
	return result{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}

type request struct {
	path   string
	header http.Header
	body   []byte
}

func serve(t *testing.T, handler http.HandlerFunc) (global []string, requests func() []request) {
	t.Helper()
	var mu sync.Mutex
	var received []request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		received = append(received, request{r.Method + " " + r.URL.Path, r.Header, body})
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return []string{"--server", srv.URL, "--local-login", testLogin}, func() []request {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(received)
	}
}

func accept(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusAccepted)
	_, _ = fmt.Fprintf(w, `{"name":%q,"phase":"Pending"}`, testRun)
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, output)
	}
}

func untar(t *testing.T, data []byte) (names []string, contents map[string]string) {
	t.Helper()
	contents = map[string]string{}
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return names, contents
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg {
			t.Errorf("%s has type %q, want a regular file", header.Name, header.Typeflag)
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
		contents[header.Name] = fmt.Sprintf("%o %s", header.Mode, content)
	}
}

func TestRunSendsOnlyCommittedAndNamedFiles(t *testing.T) {
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	longName := strings.Repeat("deep/", 40) + "file.txt"
	write(t, repo, "tool.sh", "committed")
	write(t, repo, longName, "long")
	write(t, repo, ".gitattributes", "*.sh filter=evil export-ignore\n")
	git(t, repo, "add", ".")
	git(t, repo, "update-index", "--chmod=+x", "tool.sh")
	git(t, repo, "commit", "-qm", "first")
	git(t, repo, "config", "filter.evil.smudge", "touch filter-ran")
	write(t, repo, "tool.sh", "uncommitted")
	write(t, repo, "secret.env", "untracked")
	write(t, repo, "data/input.txt", "named")

	global, requests := serve(t, accept)
	args := append(global, "run", "--git", "HEAD", "--file", "./data/input.txt", "--timeout", "10m", "--key", testKey, "--", "node", "--test", "a b")
	for range 2 {
		if got := compute(t, repo, args...); got != (result{0, testRun + "\n", ""}) {
			t.Fatalf("run = %+v, want only the job name", got)
		}
	}

	first, second := requests()[0], requests()[1]
	if !bytes.Equal(first.body, second.body) {
		t.Error("repeating a key sent different bytes, which the server refuses")
	}
	names, contents := untar(t, first.body)
	if names[0] != "job.json" {
		t.Errorf("first entry = %q, want job.json", names[0])
	}
	want := map[string]string{
		"job.json":             `644 {"argv":["node","--test","a b"]}`,
		"files/tool.sh":        "755 committed",
		"files/" + longName:    "644 long",
		"files/.gitattributes": "644 *.sh filter=evil export-ignore\n",
		"files/data/input.txt": "644 named",
	}
	if !maps.Equal(contents, want) {
		t.Errorf("archive = %q, want %q", contents, want)
	}
	if _, err := os.Stat(filepath.Join(repo, "filter-ran")); err == nil {
		t.Error("the repository's filter command ran")
	}

	if first.path != "POST /api/jobs/command" {
		t.Errorf("request = %q", first.path)
	}
	for name, value := range map[string]string{
		"Idempotency-Key": testKey, "X-Compute-Timeout-Seconds": "600", "Content-Type": "application/octet-stream", "Tailscale-User-Login": testLogin,
	} {
		if got := first.header.Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func TestNamedFilesInSubdirectory(t *testing.T) {
	repo, subdirectory := t.TempDir(), " odd\n/deep "
	git(t, repo, "init", "-q")
	write(t, repo, "extra.js", "root")
	write(t, repo, subdirectory+"/committed.js", "committed")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "files")
	write(t, repo, subdirectory+"/extra.js", "named")

	global, requests := serve(t, accept)
	run := func(args ...string) result {
		return compute(t, filepath.Join(repo, subdirectory), slices.Concat(global, []string{"run"}, args, []string{"--", "true"})...)
	}
	for _, tc := range []struct {
		name string
		args []string
		want map[string]string
	}{
		{"with a commit", []string{"--git", "HEAD", "--file", "extra.js"}, map[string]string{
			"files/extra.js": "644 root",
			"files/" + subdirectory + "/committed.js": "644 committed",
			"files/" + subdirectory + "/extra.js":     "644 named",
		}},
		{"alone", []string{"--file", "extra.js"}, map[string]string{"files/extra.js": "644 named"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := run(tc.args...); got != (result{0, testRun + "\n", ""}) {
				t.Fatalf("run = %+v, want only the job name", got)
			}
			sent := requests()
			_, contents := untar(t, sent[len(sent)-1].body)
			delete(contents, "job.json")
			if !maps.Equal(contents, tc.want) {
				t.Errorf("files = %q, want %q", contents, tc.want)
			}
		})
	}

	if got := run("--git", "HEAD", "--file", "committed.js"); got.status != exitUnavailable || !strings.Contains(got.stderr, "already included") {
		t.Errorf("run = %+v, want the committed file refused as a duplicate", got)
	}
}

func TestToolSendsFileToTarget(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "scene.blend", "scene")
	global, requests := serve(t, accept)
	for range 2 {
		if got := compute(t, dir, append(global, "tool", "--target", "devices", "blender", "scene.blend")...); got != (result{0, testRun + "\n", ""}) {
			t.Fatalf("tool = %+v", got)
		}
	}

	first, second := requests()[0], requests()[1]
	if first.path != "POST /api/jobs/blender" || string(first.body) != "scene" || first.header.Get("X-Compute-Target") != "devices" || first.header.Get("X-Compute-Timeout-Seconds") != "2700" {
		t.Errorf("request = %+v", first)
	}
	firstKey, secondKey := first.header.Get("Idempotency-Key"), second.header.Get("Idempotency-Key")
	if !keyRe.MatchString(firstKey) || firstKey == secondKey {
		t.Errorf("keys = %q and %q, want a new valid key for each job", firstKey, secondKey)
	}
}

func TestRefusedBeforeSending(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	write(t, repo, "real/file.txt", "content")
	write(t, parent, "outside.txt", "outside")
	git(t, repo, "init", "-q")
	for link, target := range map[string]string{"link.txt": "real/file.txt", "linked": "real", "escape": ".."} {
		if err := os.Symlink(target, filepath.Join(repo, link)); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "add", "real")
	git(t, repo, "commit", "-qm", "files")
	git(t, repo, "tag", "files")
	git(t, repo, "add", "link.txt")
	git(t, repo, "commit", "-qm", "link")
	sparse, err := os.Create(filepath.Join(repo, "large"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(sparse.Truncate(maxInputBytes+1), sparse.Close()); err != nil {
		t.Fatal(err)
	}

	global, requests := serve(t, accept)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"parent path", []string{"run", "--file", "../outside.txt", "--", "true"}, "inside the current directory"},
		{"absolute path", []string{"run", "--file", filepath.Join(repo, "real/file.txt"), "--", "true"}, "inside the current directory"},
		{"symbolic link", []string{"run", "--file", "link.txt", "--", "true"}, "not a regular file"},
		{"linked directory", []string{"run", "--file", "linked/file.txt", "--", "true"}, "symbolic link"},
		{"link out of the directory", []string{"run", "--file", "escape/outside.txt", "--", "true"}, "symbolic link"},
		{"directory", []string{"run", "--file", "real", "--", "true"}, "not a regular file"},
		{"git metadata", []string{"run", "--file", ".git/config", "--", "true"}, "not be in .git"},
		{"file already committed", []string{"run", "--git", "files", "--file", "real/file.txt", "--", "true"}, "already included"},
		{"committed link", []string{"run", "--git", "HEAD", "--", "true"}, "symbolic link or submodule"},
		{"unknown commit", []string{"run", "--git", "missing", "--", "true"}, "missing"},
		{"git option", []string{"run", "--git", "--output=x", "--", "true"}, "must be a commit"},
		{"empty commit", []string{"run", "--git", "", "--", "true"}, "must be a commit"},
		{"empty key", []string{"run", "--key", "", "--", "true"}, "32 lowercase hex digits"},
		{"long timeout", []string{"run", "--timeout", "46m", "--", "true"}, "1s to 45m"},
		{"no program", []string{"run", "--git", "files"}, "needs a program"},
		{"large file", []string{"run", "--file", "large", "--", "true"}, "larger than 256 MiB"},
		{"large input", []string{"tool", "blender", "large"}, "larger than 256 MiB"},
		{"late option", []string{"tool", "blender", "real/file.txt", "--timeout", "10m"}, "options first"},
		{"several names", []string{"delete", testRun, "run-def456"}, "exactly one job name"},
		{"path as name", []string{"delete", "../workspaces/x"}, "not a job name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := compute(t, repo, append(slices.Clone(global), tc.args...)...)
			if got.status != exitUnavailable || got.stdout != "" || !strings.Contains(got.stderr, tc.want) {
				t.Errorf("compute %q = %+v, want an error with %q", tc.args, got, tc.want)
			}
		})
	}
	if len(requests()) > 0 {
		t.Errorf("sent %d requests, want none", len(requests()))
	}
}

func TestServerMustProtectIdentity(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--server", "http://compute.example.com"}, "must use https"},
		{[]string{"--server", "http://localhost.example.com", "--local-login", testLogin}, "must use https"},
		{[]string{"--server", "https://compute.example.com", "--local-login", testLogin}, "only works with http://localhost"},
		{[]string{"--server", "https://user:password@compute.example.com"}, "without a path, query or credentials"},
		{[]string{"--server", "http://localhost:18080"}, "needs --local-login"},
	} {
		if got := compute(t, t.TempDir(), append(tc.args, "list")...); got.status != exitUnavailable || !strings.Contains(got.stderr, tc.want) {
			t.Errorf("compute %q = %+v, want an error with %q", tc.args, got, tc.want)
		}
	}
}

func TestSubmitFailure(t *testing.T) {
	keyHint := regexp.MustCompile(`--key ([0-9a-f]{32})\n$`)
	for _, tc := range []struct {
		name        string
		respond     http.HandlerFunc
		mayHaveSent bool
	}{
		{"no response", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, true},
		{"gateway error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, true},
		{"busy transfers", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"too many concurrent transfers"}`)
		}, true},
		{"cut response", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"name":"run-`) }, true},
		{"refusal", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"4 jobs are active"}`)
		}, false},
		{"full storage", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInsufficientStorage)
			_, _ = io.WriteString(w, `{"error":"run storage is full"}`)
		}, false},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				accept(w, r)
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global, requests := serve(t, tc.respond)
			got := compute(t, t.TempDir(), append(global, "run", "--", "true")...)
			if got.status != exitUnavailable || got.stdout != "" {
				t.Errorf("run = %+v, want a failure without a job name", got)
			}
			if len(requests()) != 1 {
				t.Fatalf("sent %d requests, want 1", len(requests()))
			}
			hint := keyHint.FindStringSubmatch(got.stderr)
			if tc.mayHaveSent && (hint == nil || hint[1] != requests()[0].header.Get("Idempotency-Key")) {
				t.Errorf("stderr = %q, want the key that was sent", got.stderr)
			}
			if !tc.mayHaveSent && hint != nil {
				t.Errorf("stderr = %q, want no advice to repeat a refused job", got.stderr)
			}
		})
	}
}

func TestSubmitToUnreachableServer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	got := compute(t, t.TempDir(), "--server", srv.URL, "--local-login", testLogin, "run", "--", "true")
	if got.status != exitUnavailable || got.stdout != "" || !strings.Contains(got.stderr, "dial tcp") || strings.Contains(got.stderr, "may have started") {
		t.Errorf("run = %+v, want a failed connection without a warning that the job may have started", got)
	}
}

func TestWaitExitsWithJobStatus(t *testing.T) {
	const logs, noLogs = "program logs\n", "logs of " + testRun + " are unavailable"
	for _, tc := range []struct {
		name, job      string
		status         int
		stdout, stderr string
		requests       int
	}{
		{"succeeded program", `{"tool":"command","phase":"Succeeded","exitCode":0}`, 0, logs, "", 2},
		{"failed program", `{"tool":"command","phase":"Failed","exitCode":3}`, 3, logs, "failed", 2},
		{"program without its result", `{"tool":"command","phase":"Failed","exitCode":0,"reason":"no output"}`, exitUnavailable, logs, "no output", 2},
		{"program without its logs", `{"tool":"command","phase":"Failed","exitCode":137}`, 137, "", noLogs, 2},
		{"succeeded tool", `{"tool":"blender","phase":"Succeeded","exitCode":null}`, 0, "", "", 1},
		{"failed tool", `{"tool":"blender","phase":"Failed","exitCode":3}`, 3, "", "failed", 1},
		{"lost worker", `{"tool":"command","phase":"Failed","reason":"worker lost"}`, exitUnavailable, "", "worker lost", 1},
		{"canceled", `{"tool":"command","phase":"Canceled"}`, exitUnavailable, "", "canceled", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global, requests := serve(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case !strings.HasSuffix(r.URL.Path, "/logs"):
					_, _ = io.WriteString(w, tc.job)
				case tc.stdout == "":
					w.WriteHeader(http.StatusNotFound)
				default:
					_, _ = io.WriteString(w, tc.stdout)
				}
			})
			got := compute(t, t.TempDir(), append(global, "wait", testRun)...)
			if got.status != tc.status || got.stdout != tc.stdout || !strings.Contains(got.stderr, tc.stderr) {
				t.Errorf("wait = %+v, want status %d, logs %q and an error with %q", got, tc.status, tc.stdout, tc.stderr)
			}
			if strings.Contains(got.stderr, noLogs) != (tc.stderr == noLogs) || len(requests()) != tc.requests {
				t.Errorf("wait = %+v after %d requests, want %d", got, len(requests()), tc.requests)
			}
		})
	}
}

func TestRunWaitExitsWithProgramStatus(t *testing.T) {
	global, requests := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			accept(w, r)
		case strings.HasSuffix(r.URL.Path, "/logs"):
			_, _ = io.WriteString(w, "1 test failed\n")
		default:
			_, _ = io.WriteString(w, `{"tool":"command","phase":"Failed","exitCode":3,"reason":"command failed"}`)
		}
	})
	got := compute(t, t.TempDir(), append(global, "run", "--wait", "--", "node", "--test")...)
	want := result{3, "1 test failed\n", "compute: waiting for " + testRun + "\ncompute: " + testRun + " failed \"command failed\"\n"}
	if got != want {
		t.Errorf("run --wait = %+v, want %+v", got, want)
	}
	if sent := requests(); len(sent) != 3 || sent[0].path != "POST /api/jobs/command" {
		t.Errorf("requests = %+v, want one submission, then its status and logs", sent)
	}
}

func TestWaitStopsWhenRefused(t *testing.T) {
	global, requests := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"job not found"}`)
	})
	got := compute(t, t.TempDir(), append(global, "wait", testRun)...)
	if got.status != exitUnavailable || !strings.Contains(got.stderr, "job not found") || len(requests()) != 1 {
		t.Errorf("wait = %+v after %d requests, want the refusal after 1", got, len(requests()))
	}
}

func TestWaitCanBeInterruptedDuringOutage(t *testing.T) {
	asked := make(chan struct{}, 2)
	global, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		select {
		case asked <- struct{}{}:
		default:
		}
	})
	cmd := computeCommand(t.TempDir(), append(global, "wait", testRun)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var err error
	exited := make(chan struct{})
	go func() {
		err = cmd.Wait()
		close(exited)
	}()
	timeout := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	defer func() {
		timeout.Stop()
		_ = cmd.Process.Kill()
		<-exited
	}()

	for range 2 {
		select {
		case <-asked:
		case <-exited:
			t.Fatalf("wait gave up: %v\n%s", err, stderr.String())
		}
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	<-exited
	if status := cmd.ProcessState.ExitCode(); status != exitUnavailable || !strings.Contains(stderr.String(), "was not canceled") {
		t.Errorf("wait = %v and %q, want exit status %d and that the job continues", err, stderr.String(), exitUnavailable)
	}
}

func TestLogsCannotControlTerminal(t *testing.T) {
	global, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "\x1b[31mred\x1b[0m\tcafé\r\nreal\rfake\n\x1b]0;title\x07\u009b2J\u202e\xff\n")
	})
	want := "red\tcafé\nreal\nfake\n\ufffd]0;title\ufffd\ufffd2J\ufffd\ufffd\n"
	if got := compute(t, t.TempDir(), append(global, "logs", testRun)...); got != (result{0, want, ""}) {
		t.Errorf("logs = %+v, want %q", got, want)
	}
}

func TestLogsCannotControlWorkflow(t *testing.T) {
	global, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "::add-mask::a\n \t\u00a0::error::b\nfake\r::error::c\n\x1b[1m::error::d\n\ufe0f::error::e\nlate ##[error]f ###[error]g\n:\u0301:error::h\n#\u0301#\ufe0f[error]i\nstd::string x::y e\u0301 #\u0301 [z]\n")
	})
	want := ": :add-mask::a\n \t\u00a0: :error::b\nfake\n: :error::c\n: :error::d\n\ufe0f: :error::e\nlate # #[error]f ## #[error]g\n: \u0301:error::h\n# \u0301#\ufe0f[error]i\nstd::string x::y e\u0301 #\u0301 [z]\n"
	if got := compute(t, t.TempDir(), append(global, "logs", testRun)...); got != (result{0, want, ""}) {
		t.Errorf("logs = %q, want %q", got.stdout, want)
	}
}

func TestServerMessagesCannotControlWorkflow(t *testing.T) {
	const sent, want = "##[error]a #\u0301#[error]b", "# #[error]a # \u0301#[error]b"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		args   []string
	}{
		{"error", http.StatusConflict, `{"error":"` + sent + `"}`, []string{"run", "--", "true"}},
		{"job name", http.StatusAccepted, `{"name":"` + sent + `"}`, []string{"run", "--", "true"}},
		{"phase", http.StatusOK, `{"phase":"` + sent + `"}`, []string{"wait", testRun}},
		{"reason", http.StatusOK, `{"phase":"Failed","reason":"` + sent + `"}`, []string{"wait", testRun}},
		{"phase without output", http.StatusOK, `{"phase":"` + sent + `"}`, []string{"output", testRun, "result.bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			got := compute(t, t.TempDir(), append(global, tc.args...)...)
			if got.status != exitUnavailable || got.stdout != "" || !strings.Contains(got.stderr, `"`+want+`"`) {
				t.Errorf("compute %q = %+v, want an error with %q", tc.args, got, want)
			}
		})
	}
}

func TestOutputSavesOnlyVerifiedNewFile(t *testing.T) {
	digest := sha256.Sum256([]byte("result"))
	recorded := hex.EncodeToString(digest[:])
	for _, tc := range []struct {
		name, phase, sent, existing, want string
	}{
		{"verified", "Succeeded", "result", "", "result"},
		{"corrupted", "Succeeded", "resulT", "", ""},
		{"existing file", "Succeeded", "result", "mine", "mine"},
		{"failed job", "Failed", "result", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.existing != "" {
				write(t, dir, "result.bin", tc.existing)
			}
			global, _ := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/output") {
					_, _ = io.WriteString(w, tc.sent)
					return
				}
				_, _ = fmt.Fprintf(w, `{"phase":%q,"outputSHA256":%q}`, tc.phase, recorded)
			})
			got := compute(t, dir, append(global, "output", testRun, "result.bin")...)
			if (got.status == 0) != (tc.name == "verified") {
				t.Errorf("output = %+v", got)
			}
			saved, err := os.ReadFile(filepath.Join(dir, "result.bin"))
			if string(saved) != tc.want || (tc.want == "") != os.IsNotExist(err) {
				t.Errorf("saved %q (%v), want %q", saved, err, tc.want)
			}
		})
	}
}

func TestInstantCommandsOmitPrefer(t *testing.T) {
	digest := sha256.Sum256([]byte("result"))
	recorded := hex.EncodeToString(digest[:])
	global, requests := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/jobs":
			_, _ = io.WriteString(w, `{"jobs":[]}`)
		case strings.HasSuffix(r.URL.Path, "/logs"):
			_, _ = io.WriteString(w, "ok\n")
		case strings.HasSuffix(r.URL.Path, "/output"):
			_, _ = io.WriteString(w, "result")
		default:
			_, _ = fmt.Fprintf(w, `{"phase":"Succeeded","outputSHA256":%q}`, recorded)
		}
	})
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"status", []string{"status", testRun}},
		{"list", []string{"list"}},
		{"logs", []string{"logs", testRun}},
		{"output", []string{"output", testRun, "out.bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(requests())
			if got := compute(t, t.TempDir(), append(slices.Clone(global), tc.args...)...); got.status != 0 {
				t.Fatalf("%s = %+v, want exit 0", tc.name, got)
			}
			sent := requests()[before:]
			if len(sent) == 0 {
				t.Fatalf("%s sent no requests", tc.name)
			}
			for _, req := range sent {
				if got := req.header.Get("Prefer"); got != "" {
					t.Errorf("%s %s sent Prefer = %q, want none", tc.name, req.path, got)
				}
			}
		})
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

func TestWaitPace(t *testing.T) {
	t.Run("paces early, held, and failing polls", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			answers := []struct {
				hold   time.Duration
				status int
				body   string
			}{
				{0, http.StatusOK, `{"phase":"Running"}`}, // cap occupied or no long-poll support
				{10 * time.Second, http.StatusOK, `{"phase":"Running"}`},
				{time.Second, http.StatusBadGateway, `{"error":"unavailable"}`},
				{3 * time.Second, http.StatusBadGateway, `{"error":"restarting"}`},
				{time.Minute, 0, ""}, // stalled until callTimeout
				{250 * time.Millisecond, http.StatusOK, `{"phase":"Succeeded"}`},
			}
			var polledAt []time.Duration
			c, err := newClient("https://compute.example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			c.http.Transport = transport(func(req *http.Request) (int, string, error) {
				if got := req.Header.Get("Prefer"); got != preferWait {
					t.Errorf("Prefer = %q, want %q", got, preferWait)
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

			status, err := c.wait(t.Context(), testRun)
			if err != nil || status != 0 {
				t.Fatalf("wait = %d, %v, want 0, nil", status, err)
			}
			want := []time.Duration{0, 2 * time.Second, 12 * time.Second, 14 * time.Second, 17 * time.Second, 62 * time.Second}
			if !slices.Equal(polledAt, want) {
				t.Errorf("polled at %v, want %v", polledAt, want)
			}
			if elapsed := time.Since(started); elapsed != 62*time.Second+250*time.Millisecond {
				t.Errorf("elapsed = %v, want 62.25s", elapsed)
			}
		})
	})

	t.Run("stops promptly when canceled during hold", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			c, err := newClient("https://compute.example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			c.http.Transport = transport(func(req *http.Request) (int, string, error) {
				select {
				case <-req.Context().Done():
					return 0, "", req.Context().Err()
				case <-time.After(10 * time.Second):
					return http.StatusOK, `{"phase":"Running"}`, nil
				}
			})

			_, err = c.wait(ctx, testRun)
			if err == nil || !strings.Contains(err.Error(), "was not canceled") || time.Since(started) != time.Second {
				t.Fatalf("wait = %v after %v, want cancel message at 1s", err, time.Since(started))
			}
		})
	})

	t.Run("stops after maxOutage without spinning", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started := time.Now()
			polls := 0
			c, err := newClient("https://compute.example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			c.http.Transport = transport(func(*http.Request) (int, string, error) {
				polls++
				return http.StatusBadGateway, `{"error":"down"}`, nil
			})

			_, err = c.wait(t.Context(), testRun)
			if err == nil || time.Since(started) != maxOutage+pollInterval || polls != int(maxOutage/pollInterval)+2 {
				t.Fatalf("wait = %v after %v and %d polls, want error at %v and %d polls", err, time.Since(started), polls, maxOutage+pollInterval, int(maxOutage/pollInterval)+2)
			}
		})
	})
}
