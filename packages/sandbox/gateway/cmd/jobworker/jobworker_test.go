package main

import (
	"archive/tar"
	"bytes"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

const testToken = "secret-worker-token"

// TestMain lets the test binary stand in for jobworker, so tests see its real exit codes.
func TestMain(m *testing.M) {
	if os.Getenv("RUN_JOBWORKER") != "" {
		main()
	}
	os.Exit(m.Run())
}

type upload struct{ path, exitCode, body string }

// fakeGateway serves one archive and records uploads. Each path answers with its queued statuses first.
type fakeGateway struct {
	mu       sync.Mutex
	archive  []byte
	statuses map[string][]int
	uploads  []upload
}

func (gw *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	gw.mu.Lock()
	defer gw.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "missing sandbox token", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodPut {
		if r.ContentLength != int64(len(body)) {
			http.Error(w, "length required", http.StatusLengthRequired)
			return
		}
		gw.uploads = append(gw.uploads, upload{r.URL.Path, r.Header.Get("X-Compute-Exit-Code"), string(body)})
	}
	if queued := gw.statuses[r.URL.Path]; len(queued) > 0 {
		gw.statuses[r.URL.Path] = queued[1:]
		http.Error(w, "queued", queued[0])
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /input":
		_, _ = w.Write(gw.archive)
	case "PUT /logs", "PUT /output":
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func newPod(t *testing.T, gw http.Handler) pod {
	t.Helper()
	server := httptest.NewTLSServer(gw)
	t.Cleanup(server.Close)
	job := pod{server.URL, t.TempDir()}
	for _, dir := range []string{filepath.Dir(tokenFile), "input", "result", "workspace"} {
		if err := os.MkdirAll(job.path(dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for name, data := range map[string][]byte{tokenFile: []byte(testToken + "\n"), caFile: ca} {
		if err := os.WriteFile(job.path(name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return job
}

func TestRefusesGatewayWithAnotherName(t *testing.T) {
	job := newPod(t, &fakeGateway{})
	job.gatewayURL = strings.Replace(job.gatewayURL, "127.0.0.1", "localhost", 1)
	var wrongName x509.HostnameError
	if err := job.callOnce(http.MethodGet, "/input", nil, nil, nil); !errors.As(err, &wrongName) {
		t.Errorf("a certificate without the dialed name = %v", err)
	}
}

func TestRefusesRedirects(t *testing.T) {
	gateway := http.NewServeMux()
	gateway.Handle("PUT /logs", http.RedirectHandler("/elsewhere", http.StatusFound))
	gateway.HandleFunc("/elsewhere", func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("followed the redirect with %s", r.Method)
	})
	var refused refusedError
	if err := newPod(t, gateway).callOnce(http.MethodPut, "/logs", nil, nil, nil); !errors.As(err, &refused) {
		t.Errorf("a redirected upload = %v, want a refusal", err)
	}
}

func runPod(t *testing.T, gw *fakeGateway) (pod, int, error) {
	t.Helper()
	job := newPod(t, gw)
	if err := job.fetch(); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if err := job.runCommand(); err != nil {
		t.Fatalf("command: %v", err)
	}
	status, err := job.publish()
	return job, status, err
}

func file(name, content string) tar.Header {
	return tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Linkname: content}
}

// newArchive takes a regular file's content from its Linkname.
func newArchive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var data bytes.Buffer
	archive := tar.NewWriter(&data)
	for _, header := range headers {
		content := ""
		if header.Typeflag == tar.TypeReg {
			content, header.Linkname = header.Linkname, ""
			header.Size = int64(len(content))
		}
		if err := archive.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(archive, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func shellJob(script string) tar.Header {
	job, err := json.Marshal(map[string][]string{"argv": {"sh", "-c", script}})
	if err != nil {
		panic(err)
	}
	return file("job.json", string(job))
}

func TestPublishesWhatTheCommandDid(t *testing.T) {
	for name, test := range map[string]struct {
		script   string
		status   int
		logs     string
		contains string
		output   []string // none unless the job succeeded
	}{
		"output":        {script: `echo out; echo err >&2; ./tool.sh > "$RUN_OUTPUT"`, logs: "out\nerr\n", output: []string{"built\n"}},
		"no output":     {script: "true", output: []string{""}},
		"failure":       {script: `echo partial > "$RUN_OUTPUT"; echo broken; exit 3`, status: 3, logs: "broken\n"},
		"signal":        {script: "kill -KILL $$", status: 137},
		"linked output": {script: `ln -s "$PWD/../../` + tokenFile + `" "$RUN_OUTPUT"`, status: statusUnusable, contains: "unusable output"},
		// Opening a pipe without permissions would fail with another error.
		"piped output": {script: `mkfifo -m 0 "$RUN_OUTPUT"`, status: statusUnusable, contains: "not a regular file"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tool := file("files/tool.sh", "#!/bin/sh\necho built\n")
			tool.Mode = 0o755
			gw := &fakeGateway{archive: newArchive(t, shellJob(test.script), tool)}
			_, status, err := runPod(t, gw)
			if err != nil || status != test.status {
				t.Fatalf("status = %d, %v; want %d", status, err, test.status)
			}

			logs := gw.uploads[0]
			if test.contains != "" {
				if !strings.Contains(logs.body, test.contains) {
					t.Errorf("logs = %q, want %q", logs.body, test.contains)
				}
				test.logs = logs.body
			}
			want := []upload{{"/logs", strconv.Itoa(test.status), test.logs}}
			for _, output := range test.output {
				want = append(want, upload{"/output", "", output})
			}
			if !slices.Equal(gw.uploads, want) {
				t.Errorf("uploads = %q, want %q", gw.uploads, want)
			}
		})
	}
}

func TestDoesNotWaitForALingeringProcess(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(data))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Errorf("kill the lingering process: %v", err)
		}
	})

	gw := &fakeGateway{archive: newArchive(t, shellJob(`sleep 60 & printf %d $! > "`+pidFile+`"; echo done`))}
	if _, status, err := runPod(t, gw); err != nil || status != 0 {
		t.Fatalf("status = %d, %v", status, err)
	}
	if want := []upload{{"/logs", "0", "done\n"}, {"/output", "", ""}}; !slices.Equal(gw.uploads, want) {
		t.Errorf("uploads = %q, want %q", gw.uploads, want)
	}
}

func TestKeepsTheEndOfLongLogs(t *testing.T) {
	gw := &fakeGateway{archive: newArchive(t, shellJob("head -c 200000 /dev/zero | tr '\\0' x; echo; echo last line; exit 1"))}
	if _, status, err := runPod(t, gw); err != nil || status != 1 {
		t.Fatalf("status = %d, %v", status, err)
	}
	if logs := gw.uploads[0].body; len(logs) != maxLogBytes || !strings.HasSuffix(logs, "x\nlast line\n") {
		t.Errorf("logs have %d bytes and end with %q", len(logs), logs[max(0, len(logs)-20):])
	}
}

func TestRejectsUnsafeArchives(t *testing.T) {
	job := shellJob("touch ran")
	// The writer refuses sparse records, so rename them in the finished archive.
	sparse := file("files/sparse", "0\n"+strings.Repeat("\x00", 510))
	sparse.PAXRecords = map[string]string{
		"GNU.xparse.major": "1", "GNU.xparse.minor": "0",
		"GNU.xparse.name": "files/huge", "GNU.xparse.realsize": strconv.Itoa(maxFileBytes + 1),
	}
	for name, archive := range map[string][]byte{
		"empty":           newArchive(t),
		"job not first":   newArchive(t, file("files/job.json", job.Linkname)),
		"no program":      newArchive(t, file("job.json", `{"argv":[]}`)),
		"unknown setting": newArchive(t, file("job.json", `{"argv":["true"],"env":{}}`)),
		"symbolic link":   newArchive(t, job, tar.Header{Typeflag: tar.TypeSymlink, Name: "files/link", Linkname: "/etc"}),
		"hard link":       newArchive(t, job, file("files/a", ""), tar.Header{Typeflag: tar.TypeLink, Name: "files/link", Linkname: "files/a"}),
		"pipe":            newArchive(t, job, tar.Header{Typeflag: tar.TypeFifo, Name: "files/pipe"}),
		"device":          newArchive(t, job, tar.Header{Typeflag: tar.TypeChar, Name: "files/null", Devmajor: 1, Devminor: 3}),
		"traversal":       newArchive(t, job, file("files/../../escaped", "")),
		"absolute path":   newArchive(t, job, file("/files/a", "")),
		"other directory": newArchive(t, job, file("output", "forged")),
		"repeated file":   newArchive(t, job, file("files/a", "1"), file("files/a", "2")),
		"huge sparse":     bytes.ReplaceAll(newArchive(t, job, sparse), []byte("GNU.xparse"), []byte("GNU.sparse")),
		"truncated":       newArchive(t, job, file("files/a", strings.Repeat("x", 4096)))[:2048],
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gw := &fakeGateway{archive: archive}
			job, status, err := runPod(t, gw)
			if err != nil || status != statusUnusable {
				t.Fatalf("status = %d, %v", status, err)
			}
			if len(gw.uploads) != 1 || !strings.Contains(gw.uploads[0].body, "invalid job archive") {
				t.Errorf("uploads = %q", gw.uploads)
			}
			for _, unwanted := range []string{"workspace/project/ran", "workspace/output", "workspace/escaped", "escaped"} {
				if _, err := os.Lstat(job.path(unwanted)); err == nil {
					t.Errorf("%s exists", unwanted)
				}
			}
		})
	}
}

func TestRepeatsTheSameUploadUntilTheGatewayAnswers(t *testing.T) {
	t.Parallel()
	unavailable := []int{http.StatusServiceUnavailable}
	gw := &fakeGateway{
		archive:  newArchive(t, shellJob(`echo log; echo result > "$RUN_OUTPUT"`)),
		statuses: map[string][]int{"/input": unavailable, "/logs": unavailable, "/output": unavailable},
	}
	if _, status, err := runPod(t, gw); err != nil || status != 0 {
		t.Fatalf("status = %d, %v", status, err)
	}
	logs, output := upload{"/logs", "0", "log\n"}, upload{"/output", "", "result\n"}
	if want := []upload{logs, logs, output, output}; !slices.Equal(gw.uploads, want) {
		t.Errorf("uploads = %q, want %q", gw.uploads, want)
	}
}

func TestStopsWhenTheGatewayRefuses(t *testing.T) {
	t.Parallel()
	refused := map[string][]int{"/logs": {http.StatusConflict}}
	gw := &fakeGateway{archive: newArchive(t, shellJob("true")), statuses: refused}
	if _, _, err := runPod(t, gw); err == nil || len(gw.uploads) != 1 {
		t.Errorf("err = %v, uploads = %q; want an error after one refused upload", err, gw.uploads)
	}

	gw = &fakeGateway{statuses: map[string][]int{"/input": {http.StatusNotFound}}}
	if err := newPod(t, gw).fetch(); err == nil {
		t.Error("fetch accepted a refused input")
	}
}

func TestExitsWithItsOwnStatusWhenItFails(t *testing.T) {
	t.Parallel()
	cmd := exec.Command(os.Args[0], "publish") // fails because this host has no report
	cmd.Env = append(os.Environ(), "RUN_JOBWORKER=1")
	output, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != statusUnusable {
		t.Errorf("publish = %v, want exit status %d\n%s", err, statusUnusable, output)
	}
}
