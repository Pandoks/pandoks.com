package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// videoServer keeps one job per key and limits active jobs, like the gateway. An encoded clip is its content in capitals.
type videoServer struct {
	jobs        []*videoJob
	limit       int
	loseReply   bool // to the next submission
	holdReplies atomic.Bool
	isPaused    atomic.Bool
	asked       chan struct{} // receives each submission while replies are held and each status request while paused
	onOutput    func()
}

type videoJob struct {
	key, clip string
	isDone    bool
}

func (srv *videoServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		srv.submit(w, r)
		return
	}
	var index int
	if _, err := fmt.Sscanf(r.URL.Path, "/api/jobs/run-%d", &index); err != nil || index >= len(srv.jobs) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	job := srv.jobs[index]
	switch output := strings.ToUpper(job.clip); {
	case strings.HasSuffix(r.URL.Path, "/logs"):
		_, _ = io.WriteString(w, "::error::unreadable\n")
	case strings.HasSuffix(r.URL.Path, "/output"):
		if srv.onOutput != nil {
			srv.onOutput()
		}
		_, _ = io.WriteString(w, output)
	case srv.isPaused.Load():
		_, _ = io.WriteString(w, `{"phase":"Running"}`)
		srv.asked <- struct{}{}
	case job.clip == "damaged":
		job.isDone = true
		_, _ = io.WriteString(w, `{"tool":"command","phase":"Failed","exitCode":183,"reason":"command failed"}`)
	default:
		job.isDone = true
		_, _ = fmt.Fprintf(w, `{"phase":"Succeeded","exitCode":0,"outputSHA256":"%x"}`, sha256.Sum256([]byte(output)))
	}
}

func (srv *videoServer) submit(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	index := slices.IndexFunc(srv.jobs, func(job *videoJob) bool { return job.key == key })
	if index < 0 {
		active := 0
		for _, job := range srv.jobs {
			if !job.isDone {
				active++
			}
		}
		if active >= srv.limit {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, clip, _ := bytes.Cut(body, []byte("files/clip"))
		index = len(srv.jobs)
		srv.jobs = append(srv.jobs, &videoJob{key: key, clip: string(bytes.Trim(clip[512-len("files/clip"):], "\x00"))})
	}
	if srv.holdReplies.Load() {
		srv.asked <- struct{}{}
		<-r.Context().Done()
		return
	}
	if srv.loseReply {
		srv.loseReply = false
		panic(http.ErrAbortHandler)
	}
	_, _ = fmt.Fprintf(w, `{"name":"run-%d"}`, index)
}

// readerFunc runs in the middle of a copy when it is one of the readers of an io.MultiReader.
type readerFunc func() error

func (read readerFunc) Read([]byte) (int, error) { return 0, read() }

func readFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		contents[filepath.Base(path)] = string(data)
	}
	return contents
}

func TestVideoEncodesEachClipOnce(t *testing.T) {
	dir := t.TempDir()
	args := []string{"video", "--out", "out"}
	want := ""
	for _, name := range []string{"one", "two", "three", "four", "five", "it's -6"} {
		write(t, dir, name+".mov", "clip "+name)
		args = append(args, name+".mov")
		want += filepath.Join("out", name+".mp4") + "\n"
	}
	srv := &videoServer{limit: 2, loseReply: true}
	global, requests := serve(t, srv.handle)
	args = append(global, args...)

	if got := compute(t, dir, args...); got.status != 0 || got.stdout != want {
		t.Fatalf("video = %+v, want the paths %q", got, want)
	}
	if len(srv.jobs) != 6 {
		t.Errorf("started %d jobs for 6 clips, want one each despite the lost reply", len(srv.jobs))
	}
	saved := readFiles(t, filepath.Join(dir, "out"))
	if len(saved) != 12 || saved["it's -6.mp4"] != "CLIP IT'S -6" {
		t.Errorf("saved %q, want each clip and its record", saved)
	}

	sent := len(requests())
	if got := compute(t, dir, args...); got.status != 0 || got.stdout != want {
		t.Errorf("repeated video = %+v, want the same paths", got)
	}
	if len(requests()) != sent || !maps.Equal(readFiles(t, filepath.Join(dir, "out")), saved) {
		t.Errorf("repeating a finished command sent %d requests or changed files", len(requests())-sent)
	}
}

func TestVideoStartsNewJobForNewSourceOrTimeout(t *testing.T) {
	dir := t.TempDir()
	srv := &videoServer{limit: 4}
	global, _ := serve(t, srv.handle)
	for i, tc := range []struct {
		content, timeout string
		wantJobs         int
	}{
		{"clip", "10m", 1},
		{"clip", "600s", 1},
		{"clip", "11m", 2},
		{"new clip", "10m", 3},
	} {
		write(t, dir, "one.mov", tc.content)
		got := compute(t, dir, append(global, "video", "--out", fmt.Sprintf("out%d", i), "--timeout", tc.timeout, "one.mov")...)
		if got.status != 0 || len(srv.jobs) != tc.wantJobs {
			t.Errorf("video of %q with timeout %s = %+v with %d jobs so far, want %d", tc.content, tc.timeout, got, len(srv.jobs), tc.wantJobs)
		}
	}
}

func TestVideoRestoresMissingClipFromRecordedJob(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	write(t, dir, "one.mov", "clip")
	srv := &videoServer{limit: 4}
	global, requests := serve(t, srv.handle)
	args := append(global, "video", "--out", "out", "--timeout")
	if got := compute(t, dir, append(args, "10m", "one.mov")...); got.status != 0 {
		t.Fatalf("video = %+v", got)
	}
	finished := readFiles(t, out)

	// Another timeout gives another key, which must not matter for a job that is already recorded.
	restore := func(record string) (got result, sent []request) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(out, "one.mp4")); err != nil {
			t.Fatal(err)
		}
		write(t, out, "one.mp4.json", record)
		before := len(requests())
		got = compute(t, dir, append(args, "11m", "one.mov")...)
		return got, requests()[before:]
	}

	got, sent := restore(finished["one.mp4.json"])
	isSubmission := func(r request) bool { return strings.HasPrefix(r.path, http.MethodPost) }
	if got.status != 0 || slices.ContainsFunc(sent, isSubmission) || !maps.Equal(readFiles(t, out), finished) {
		t.Errorf("video without its clip = %+v, want the recorded job's clip without a submission", got)
	}

	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("CLIP")))
	for _, tc := range []struct{ name, old, new, want string }{
		{"deleted job", "run-0", "run-9", "HTTP 404"},
		{"another output", digest, strings.Repeat("0", 64), "another output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := strings.Replace(finished["one.mp4.json"], tc.old, tc.new, 1)
			got, sent := restore(record)
			if got.status != exitUnavailable || !strings.Contains(got.stderr, tc.want) || !strings.Contains(got.stderr, "one.mp4.json\"") || !strings.Contains(got.stderr, "move") || strings.Contains(got.stderr, "the jobs it started") {
				t.Errorf("video = %+v, want %q and advice to move the record", got, tc.want)
			}
			if len(sent) != 1 || isSubmission(sent[0]) {
				t.Errorf("sent %d requests, want only the job's status", len(sent))
			}
			if left := readFiles(t, out); len(left) != 1 || left["one.mp4.json"] != record {
				t.Errorf("left %q, want only the unchanged record", left)
			}
		})
	}
}

func TestVideoKeepsOneDownloadAtATime(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "one.mov", "clip one")
	write(t, dir, "two.mov", "clip two")
	var downloads [][]string
	srv := &videoServer{limit: 4, onOutput: func() {
		paths, err := filepath.Glob(filepath.Join(dir, "out", ".compute-*", "*"))
		if err != nil {
			t.Error(err)
		}
		downloads = append(downloads, paths)
	}}
	global, _ := serve(t, srv.handle)
	got := compute(t, dir, append(global, "video", "--out", "out", "one.mov", "two.mov")...)
	if got.status != 0 || len(downloads) != 2 || len(downloads[0]) != 1 || len(downloads[1]) != 1 {
		t.Errorf("video = %+v with the downloads %q on disk, want only the current one each time", got, downloads)
	}
}

func TestVideoChecksArchiveSizeBeforeSending(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "small.mov", strings.Repeat("a", 512))
	global, requests := serve(t, (&videoServer{limit: 4}).handle)
	args := append(global, "video", "--out", "out")
	if got := compute(t, dir, append(args, "small.mov")...); got.status != 0 {
		t.Fatalf("video = %+v", got)
	}
	sent := requests()
	largest := int64(256<<20 - (len(sent[0].body) - 512))

	large := filepath.Join(dir, "large.mov")
	for _, tc := range []struct {
		size int64
		want error
	}{{largest, nil}, {largest + 1, errInputTooLarge}} {
		write(t, dir, "large.mov", "")
		if err := os.Truncate(large, tc.size); err != nil {
			t.Fatal(err)
		}
		if _, err := writeClipInput(io.Discard, large); !errors.Is(err, tc.want) {
			t.Errorf("a clip of %d bytes gives %v, want %v", tc.size, err, tc.want)
		}
	}

	write(t, dir, "first.mov", "clip")
	got := compute(t, dir, append(args, "first.mov", "large.mov")...)
	if got.status != exitUnavailable || !strings.Contains(got.stderr, `"large.mov": the input is larger than 256 MiB`) || len(requests()) != len(sent) {
		t.Errorf("video = %+v after %d requests, want the large clip refused before any submission", got, len(requests())-len(sent))
	}
}

func TestVideoExplainsWhenNothingStarted(t *testing.T) {
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	full, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInsufficientStorage) })

	for _, tc := range []struct {
		name   string
		global []string
		want   string
	}{
		{"server not running", []string{"--server", stopped.URL, "--local-login", testLogin}, "refused"},
		{"full storage", full, "HTTP 507"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, temp := t.TempDir(), t.TempDir()
			t.Setenv("TMPDIR", temp)
			write(t, dir, "one.mov", "clip")
			got := compute(t, dir, append(tc.global, "video", "--out", "out", "one.mov")...)
			if got.status != exitUnavailable || !strings.Contains(got.stderr, `"one.mov" was not submitted`) || !strings.Contains(got.stderr, tc.want) || strings.Contains(got.stderr, "the jobs it started") {
				t.Errorf("video = %+v, want %q and no claim that a job started", got, tc.want)
			}
			for _, left := range []string{temp, filepath.Join(dir, "out")} {
				if entries, err := os.ReadDir(left); err != nil || len(entries) > 0 {
					t.Errorf("left %v in %s (%v), want nothing", entries, left, err)
				}
			}
		})
	}
}

func TestVideoSubmissionRetries(t *testing.T) {
	type answer struct {
		status int
		body   string
		err    error
	}
	accepted := answer{status: http.StatusAccepted, body: `{"name":"run-0"}`}
	busy := answer{status: http.StatusTooManyRequests}
	storing := answer{status: http.StatusConflict}
	refusedDial := answer{err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
	lost := answer{err: io.ErrUnexpectedEOF}
	outageAttempts := int(maxOutage/pollInterval) + 2

	for _, tc := range []struct {
		name           string
		answers        []answer // the last one repeats
		attempts       int
		isAccepted     bool
		mayHaveStarted bool
	}{
		{"still storing", []answer{storing, accepted}, 2, true, true},
		{"storing forever", []answer{storing}, outageAttempts, false, true},
		{"busy with other jobs for longer than an outage", append(slices.Repeat([]answer{busy}, 100), accepted), 101, true, true},
		{"full storage", []answer{{status: http.StatusInsufficientStorage}}, 1, false, false},
		{"unavailable", []answer{{status: http.StatusServiceUnavailable}, accepted}, 2, true, true},
		{"refused connection", []answer{refusedDial}, 1, false, false},
		{"refused connection after a lost reply", []answer{lost, refusedDial, accepted}, 3, true, true},
		{"refused connections after a lost reply", []answer{lost, refusedDial}, outageAttempts, false, true},
		{"refusal after a lost reply", []answer{lost, {status: http.StatusForbidden}}, 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "one.mov", "clip")
			source := filepath.Join(dir, "one.mov")
			input, err := writeClipInput(io.Discard, source)
			if err != nil {
				t.Fatal(err)
			}

			synctest.Test(t, func(t *testing.T) {
				c, err := newClient("https://compute.example.com", "")
				if err != nil {
					t.Fatal(err)
				}
				var keys []string
				c.http.Transport = transport(func(r *http.Request) (int, string, error) {
					answer := tc.answers[min(len(keys), len(tc.answers)-1)]
					keys = append(keys, r.Header.Get("Idempotency-Key"))
					return answer.status, answer.body, answer.err
				})

				enc := &encoder{client: c, job: submission{tool: "command", target: "cluster", timeout: time.Minute}}
				mayHaveStarted, err := enc.start(t.Context(), clip{source: source, input: input})
				if (err == nil) != tc.isAccepted || len(enc.active) == 1 != tc.isAccepted || mayHaveStarted != tc.mayHaveStarted {
					t.Errorf("start = %t, %v, want accepted %t and %t", mayHaveStarted, err, tc.isAccepted, tc.mayHaveStarted)
				}
				if len(keys) != tc.attempts || len(slices.Compact(keys)) != 1 {
					t.Errorf("sent %d attempts with the keys %q, want %d with one key", len(keys), slices.Compact(keys), tc.attempts)
				}
			})
		})
	}
}

func TestVideoSavesInRequestedDirectory(t *testing.T) {
	for _, tc := range []struct{ name, earlier, out, dir string }{
		{"link's parent", "", "view/..", "backup"},
		{"link's parent after saving here", ".", "view/..", "backup"},
		{"ordinary parent", "", "../shared", "../shared"},
		{"missing directory's parent", "", "missing/..", "."},
		{"new directory beside a missing one", "", "missing/../new/videos", "new/videos"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "work")
			write(t, dir, "src/one.mov", "clip")
			write(t, dir, "backup/child/file", "mine")
			if err := os.Symlink("backup/child", filepath.Join(dir, "view")); err != nil {
				t.Fatal(err)
			}
			srv := &videoServer{limit: 4}
			global, requests := serve(t, srv.handle)
			if tc.earlier != "" {
				if got := compute(t, dir, append(global, "video", "--out", tc.earlier, "src/one.mov")...); got.status != 0 || got.stdout != "one.mp4\n" {
					t.Fatalf("earlier video = %+v", got)
				}
			}

			args := append(global, "video", "--out", tc.out, "src/one.mov")
			output := filepath.Join(dir, tc.dir, "one.mp4")
			for range 2 {
				if got := compute(t, dir, args...); got.status != 0 || got.stdout != tc.out+"/one.mp4\n" {
					t.Errorf("video = %+v, want the path in %s", got, tc.out)
				}
				saved, err := os.ReadFile(output)
				if err != nil || string(saved) != "CLIP" {
					t.Errorf("saved %q (%v) in %s, want the clip", saved, err, tc.dir)
				}
				record, err := os.ReadFile(output + ".json")
				if digest := fmt.Sprintf("%x", sha256.Sum256([]byte("CLIP"))); err != nil || !strings.Contains(string(record), digest) {
					t.Errorf("recorded %q (%v) in %s, want SHA-256 %s", record, err, tc.dir, digest)
				}
			}
			if left, err := filepath.Glob(filepath.Join(dir, tc.dir, ".compute-*")); err != nil || len(left) > 0 || len(srv.jobs) != 1 {
				t.Errorf("left %q (%v) and started %d jobs, want no downloads and one job", left, err, len(srv.jobs))
			}

			sent := len(requests())
			write(t, dir, filepath.Join(tc.dir, "one.mp4"), "mine")
			if err := os.RemoveAll(filepath.Join(dir, "missing")); err != nil {
				t.Fatal(err)
			}
			got := compute(t, dir, args...)
			saved, err := os.ReadFile(output)
			if got.status != exitUnavailable || err != nil || string(saved) != "mine" || len(requests()) != sent {
				t.Errorf("video over another file = %+v, left %q (%v) and sent %d requests, want it refused before sending", got, saved, err, len(requests())-sent)
			}
		})
	}
}

func TestVideoContinuesAfterInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name string
		hold func(*videoServer) *atomic.Bool
		want string
	}{
		{"while submitting", func(srv *videoServer) *atomic.Bool { return &srv.holdReplies }, `"one.mov" may have been submitted`},
		{"while encoding", func(srv *videoServer) *atomic.Bool { return &srv.isPaused }, "run-1 was not canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "one.mov", "clip one")
			write(t, dir, "two.mov", "clip two")
			srv := &videoServer{limit: 4, asked: make(chan struct{}, 100)}
			global, _ := serve(t, srv.handle)
			tc.hold(srv).Store(true)
			args := append(global, "video", "--out", "out", "one.mov", "two.mov")

			cmd := computeCommand(dir, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() })
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()
			select {
			case <-srv.asked:
			case err := <-exited:
				t.Fatalf("video stopped before the interrupt: %v\n%s", err, stderr.String())
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			if err := <-exited; err == nil || !strings.Contains(stderr.String(), tc.want) || !strings.Contains(stderr.String(), "repeat the same command") {
				t.Errorf("interrupted video = %v and %q, want a failure with %q and how to continue", err, stderr.String(), tc.want)
			}
			if left, err := os.ReadDir(filepath.Join(dir, "out")); err != nil || len(left) > 0 {
				t.Errorf("left %v behind (%v), want an empty output directory", left, err)
			}

			tc.hold(srv).Store(false)
			if got := compute(t, dir, args...); got.status != 0 || len(srv.jobs) != 2 {
				t.Errorf("repeated video = %+v with %d jobs, want success with one job per clip", got, len(srv.jobs))
			}
		})
	}
}

func TestVideoSavesOtherClipsWhenOneFails(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "bad.mov", "damaged")
	write(t, dir, "good.mov", "clip")
	srv := &videoServer{limit: 4}
	global, _ := serve(t, srv.handle)
	for range 2 {
		got := compute(t, dir, append(global, "video", "--out", "out", "bad.mov", "good.mov")...)
		if got.status != exitUnavailable || got.stdout != filepath.Join("out", "good.mp4")+"\n" {
			t.Errorf("video = %+v, want a failure that still saves the good clip", got)
		}
		if !strings.Contains(got.stderr, "\n: :error::unreadable\n") || !strings.Contains(got.stderr, "compute delete run-0") {
			t.Errorf("stderr = %q, want harmless logs and how to try again", got.stderr)
		}
	}
	if len(srv.jobs) != 2 {
		t.Errorf("started %d jobs, want no automatic rerun of the failed one", len(srv.jobs))
	}
}

func TestVideoLeavesNewFileAlone(t *testing.T) {
	encoded := t.TempDir()
	write(t, encoded, "one.mov", "clip")
	global, _ := serve(t, (&videoServer{limit: 4}).handle)
	if got := compute(t, encoded, append(global, "video", "--out", "out", "one.mov")...); got.status != 0 {
		t.Fatalf("video = %+v", got)
	}
	finished := readFiles(t, filepath.Join(encoded, "out"))

	for _, tc := range []struct {
		name   string
		files  map[string]string // created while the output is downloaded
		status int
	}{
		{"someone else's file", map[string]string{"one.mp4": "mine"}, exitUnavailable},
		{"someone else's record", map[string]string{"one.mp4.json": `{"format":"mp4"}`}, exitUnavailable},
		{"another job's files", map[string]string{"one.mp4": "OTHER", "one.mp4.json": strings.Replace(finished["one.mp4.json"], "run-0", "run-9", 1)}, exitUnavailable},
		{"this job's record", map[string]string{"one.mp4.json": finished["one.mp4.json"]}, 0},
		{"this job's files", finished, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "out")
			write(t, dir, "one.mov", "clip")
			srv := &videoServer{limit: 4, onOutput: sync.OnceFunc(func() {
				for name, content := range tc.files {
					write(t, out, name, content)
				}
			})}
			global, _ := serve(t, srv.handle)
			args := append(global, "video", "--out", "out", "one.mov")

			for range 2 {
				got := compute(t, dir, args...)
				saved := readFiles(t, out)
				for name, content := range tc.files {
					if got.status != tc.status || saved[name] != content {
						t.Errorf("video = %+v and left %q in %s, want status %d and %q", got, saved[name], name, tc.status, content)
					}
				}
			}

			if tc.status == 0 {
				return
			}
			for name := range tc.files {
				if err := os.Remove(filepath.Join(out, name)); err != nil {
					t.Fatal(err)
				}
			}
			if got := compute(t, dir, args...); got.status != 0 || len(srv.jobs) != 1 || !maps.Equal(readFiles(t, out), finished) {
				t.Errorf("video without those files = %+v with %d jobs, want the first job's clip", got, len(srv.jobs))
			}
		})
	}
}

func TestVideoWaitsForSameClipFromAnotherRun(t *testing.T) {
	encoded := t.TempDir()
	write(t, encoded, "one.mov", "clip")
	global, _ := serve(t, (&videoServer{limit: 4}).handle)
	if got := compute(t, encoded, append(global, "video", "--out", "out", "one.mov")...); got.status != 0 {
		t.Fatalf("video = %+v", got)
	}
	finished := readFiles(t, filepath.Join(encoded, "out"))

	for _, name := range []string{"one.mp4", "one.mp4.json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "out")
			write(t, dir, "one.mov", "clip")
			var copying sync.WaitGroup
			srv := &videoServer{limit: 4, onOutput: func() {
				write(t, out, name, "")
				copying.Go(func() {
					time.Sleep(500 * time.Millisecond)
					if err := os.WriteFile(filepath.Join(out, name), []byte(finished[name]), 0o600); err != nil {
						t.Error(err)
					}
				})
			}}
			global, _ := serve(t, srv.handle)
			got := compute(t, dir, append(global, "video", "--out", "out", "one.mov")...)
			copying.Wait()
			if got.status != 0 || !maps.Equal(readFiles(t, out), finished) {
				t.Errorf("video = %+v, want success with the other run's files", got)
			}
		})
	}
}

func TestPublishRefusesFilesChangedDuringCopy(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("CLIP")))
	otherJob := fmt.Sprintf(`{"job":"run-9","inputSHA256":"input","outputSHA256":%q}`, digest)

	for _, tc := range []struct {
		name, file string
		isReplaced bool
		content    string
		want       string // in the changed file afterwards
	}{
		{"edited clip", "one.mp4", false, "my", "myIP"},
		{"replaced clip", "one.mp4", true, "mine", "mine"},
		{"someone else's record", "one.mp4.json", true, `{"format":"mp4"}`, `{"format":"mp4"}`},
		{"another job's record", "one.mp4.json", true, otherJob, otherJob},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "one.mp4")
			clip := clip{source: "one.mov", output: output, record: output + ".json", input: "input", job: "run-0"}
			change := readerFunc(func() error {
				if got := readFiles(t, dir)["one.mp4"]; got != "CL" {
					t.Fatalf("copied %q before the change, want half the clip", got)
				}
				if tc.isReplaced {
					if err := os.Remove(filepath.Join(dir, tc.file)); err != nil {
						t.Fatal(err)
					}
				}
				write(t, dir, tc.file, tc.content)
				return io.EOF
			})

			content := io.MultiReader(strings.NewReader("CL"), change, strings.NewReader("IP"))
			if err := clip.publish(t.Context(), content, digest); err == nil {
				t.Error("publish succeeded, want a failure")
			}
			if got := readFiles(t, dir)[tc.file]; got != tc.want {
				t.Errorf("left %q in %s, want %q", got, tc.file, tc.want)
			}
		})
	}
}

func TestVideoStopsWaitingForGrowingFile(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	write(t, dir, "one.mov", "clip")
	srv := &videoServer{limit: 4, onOutput: func() { write(t, out, "one.mp4", "growing") }}
	global, _ := serve(t, srv.handle)
	cmd := computeCommand(dir, append(global, "video", "--out", "out", "one.mov")...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	hung := time.AfterFunc(time.Minute, func() { _ = cmd.Process.Kill() })
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	isInterrupted := false
	for size := int64(100); ; size++ {
		select {
		case <-exited:
			if !isInterrupted || !strings.Contains(stderr.String(), "repeat the same command") {
				t.Errorf("video stopped with %q, want it to wait until interrupted and then say how to continue", stderr.String())
			}
			return
		case <-time.After(time.Millisecond):
		}
		if _, err := os.Stat(filepath.Join(out, "one.mp4.json")); err != nil {
			continue
		}
		if err := os.Truncate(filepath.Join(out, "one.mp4"), size); err != nil {
			t.Fatal(err)
		}
		if !isInterrupted {
			isInterrupted = true
			hung.Reset(5 * time.Second)
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestSaveNewRemovesOnlyItsOwnFile(t *testing.T) {
	for _, isReplaced := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "one.mp4")
		failed := errors.New("read failed")
		want := map[string]string{}
		if isReplaced {
			want["one.mp4"] = "mine"
		}
		content := io.MultiReader(strings.NewReader("CL"), readerFunc(func() error {
			if isReplaced {
				if err := os.Rename(path, filepath.Join(t.TempDir(), "moved.mp4")); err != nil {
					t.Fatal(err)
				}
				write(t, dir, "one.mp4", "mine")
			}
			return failed
		}))
		if err := saveNew(path, content); !errors.Is(err, failed) {
			t.Errorf("saveNew = %v, want %v", err, failed)
		}
		if got := readFiles(t, dir); !maps.Equal(got, want) {
			t.Errorf("left %q with isReplaced %t, want %q", got, isReplaced, want)
		}
	}
}

func TestVideoRefusesBeforeSending(t *testing.T) {
	encoded := t.TempDir()
	write(t, encoded, "one.mov", "clip")
	srv := &videoServer{limit: 4}
	global, requests := serve(t, srv.handle)
	video := append(global, "video", "--out", "out")
	if got := compute(t, encoded, append(video, "one.mov")...); got.status != 0 {
		t.Fatalf("video = %+v", got)
	}
	finished := readFiles(t, filepath.Join(encoded, "out"))
	sent := len(requests())

	for _, tc := range []struct {
		name  string
		files map[string]string
		args  []string
		want  string
	}{
		{"someone else's file", map[string]string{"out/one.mp4": "mine"}, nil, "not the finished encoding"},
		{"someone else's record", map[string]string{"out/one.mp4.json": `{"format":"mp4"}`}, nil, "not a record"},
		{"oversized record", map[string]string{"out/one.mp4": finished["one.mp4"], "out/one.mp4.json": finished["one.mp4.json"] + strings.Repeat(" ", maxRecordBytes)}, nil, "not a record"},
		{"record with a path as its job", map[string]string{"out/one.mp4.json": strings.Replace(finished["one.mp4.json"], "run-0", "run-0/logs", 1)}, nil, "not a record"},
		{"another clip's record", map[string]string{"one.mov": "new clip", "out/one.mp4.json": finished["one.mp4.json"]}, nil, "records another clip"},
		{"changed output", map[string]string{"out/one.mp4": "edited", "out/one.mp4.json": finished["one.mp4.json"]}, nil, "not the finished encoding"},
		{"changed clip", map[string]string{"one.mov": "new clip", "out/one.mp4": finished["one.mp4"], "out/one.mp4.json": finished["one.mp4.json"]}, nil, "not the finished encoding"},
		{"clips with one output", map[string]string{"b/ONE.mkv": "clip"}, []string{"b/ONE.mkv"}, "would both be saved"},
		{"control character", map[string]string{"a\nb.mov": "clip"}, []string{"a\nb.mov"}, "rename the clip"},
		{"only an extension", map[string]string{".mov": "clip"}, []string{".mov"}, "rename the clip"},
		{"directory", map[string]string{"dir/clip.mov": "clip"}, []string{"dir"}, "not a regular file"},
		{"too many clips", nil, slices.Repeat([]string{"one.mov"}, 64), "1 to 64 clips"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "one.mov", "clip")
			for name, content := range tc.files {
				write(t, dir, name, content)
			}
			before := readFiles(t, filepath.Join(dir, "out"))
			got := compute(t, dir, slices.Concat(video, []string{"one.mov"}, tc.args)...)
			if got.status != exitUnavailable || got.stdout != "" || !strings.Contains(got.stderr, tc.want) {
				t.Errorf("video = %+v, want an error with %q", got, tc.want)
			}
			if !maps.Equal(readFiles(t, filepath.Join(dir, "out")), before) {
				t.Error("changed files in the output directory")
			}
		})
	}

	dir := t.TempDir()
	write(t, dir, "one.mov", "clip")
	write(t, dir, "out/one.mp4.json/file", "mine")
	if got := compute(t, dir, append(video, "one.mov")...); got.status != exitUnavailable || !strings.Contains(got.stderr, "not a regular file") {
		t.Errorf("video with a directory as its record = %+v, want it refused before opening, which would block on a named pipe", got)
	}
	if len(requests()) != sent {
		t.Errorf("sent %d requests, want none", len(requests())-sent)
	}
}
