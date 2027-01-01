package sandbox_test

import (
	"crypto/rand"
	"crypto/sha256"
	"e2e"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"
)

const (
	computeUnavailable = 125

	projectArtifact = `{"sum":42,"committed":"committed-v1\n","extra":"extra-v1\n"}`
	projectTest     = `import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import https from 'node:https';
import net from 'node:net';
import test from 'node:test';
import { add } from './math.mjs';

const gateway = '` + gatewayClusterIP + `';

const connect = (host, port) => new Promise((resolve) => {
  const socket = net.createConnection({ host, port, timeout: 2000 });
  const finish = (result) => { socket.destroy(); resolve(result); };
  socket.on('connect', () => finish('connected'));
  socket.on('timeout', () => finish('timeout'));
  socket.on('error', (error) => finish(error.code));
});

test('runs isolated with only the sent files', async () => {
  assert.equal(process.cwd(), '/workspace/project');
  assert.equal(process.getuid(), 1000);
  assert.match(execFileSync('uname', ['-a'], { encoding: 'utf8' }), /gvisor/i);
  assert.equal(fs.existsSync('untracked.env'), false);
  assert.equal(fs.existsSync('/var/run/secrets/sandbox-gateway'), false);
  assert.equal(fs.existsSync('/var/run/secrets/kubernetes.io/serviceaccount/token'), false);

  // The worker API answers with a verified certificate, so the refused connections below are not just a pod without a network.
  const status = await new Promise((resolve, reject) => {
    https.get('https://' + gateway + ':8081/input', { ca: fs.readFileSync('internal-ca.crt'), timeout: 5000 }, (response) => {
      response.resume();
      resolve(response.statusCode);
    }).on('timeout', function () { this.destroy(new Error('worker API timeout')); }).on('error', reject);
  });
  assert.equal(status, 401);
  for (const [host, port] of [[gateway, 3128], [gateway, 8080], [gateway, 8082], [gateway, 8083], ['1.1.1.1', 443]]) {
    assert.notEqual(await connect(host, port), 'connected', host + ':' + port);
  }

  fs.writeFileSync(process.env.RUN_OUTPUT, JSON.stringify({
    sum: add(20, 22),
    committed: fs.readFileSync('committed.txt', 'utf8'),
    extra: fs.readFileSync('extra/input.txt', 'utf8'),
  }));
  console.log('PROJECT_CHECKS_OK');
});
`
	failingScript = `import assert from 'node:assert/strict';
import fs from 'node:fs';

assert.deepEqual(process.argv.slice(2), ['$HOME', '$(uname)', 'two words']);
fs.writeFileSync(process.env.RUN_OUTPUT, 'must not be published');
console.log('FAIL_STDOUT');
console.error('FAIL_STDERR');
process.exit(17);
`
)

type ownerJob struct {
	toolRun
	ExitCode     *int      `json:"exitCode"`
	StartedAt    time.Time `json:"startedAt"`
	OutputSHA256 string    `json:"outputSHA256"`
}

// forwardLocalAccess sends the Host that workspace-access expects, without needing the local port 18080.
func forwardLocalAccess(apiPort string) string {
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(proxied *httputil.ProxyRequest) {
		proxied.SetURL(&url.URL{Scheme: "http", Host: "127.0.0.1:" + apiPort})
		proxied.Out.Host = "localhost:18080"
	}})
	DeferCleanup(proxy.Close)
	return proxy.URL
}

var _ = Describe("Owner jobs", Label("sandbox", "jobs"), Serial, Ordered, func() {
	var (
		server, computeBinary, project      string
		computeDownload, projectKey         string
		projectJob, failedJob, bobJob, idle string
		createdJobs                         []struct{ owner, name string }
	)

	send := func(owner, method, path, body string, headers ...string) (int, string) {
		GinkgoHelper()
		request, err := http.NewRequest(method, server+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		request.Header.Set("Tailscale-User-Login", owner)
		for _, header := range headers {
			name, value, _ := strings.Cut(header, ": ")
			request.Header.Set(name, value)
		}
		response, err := (&http.Client{Timeout: time.Minute}).Do(request)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = response.Body.Close() }()
		content, err := io.ReadAll(response.Body)
		Expect(err).NotTo(HaveOccurred())
		return response.StatusCode, string(content)
	}

	mustSend := func(wantStatus int, owner, method, path, body string, headers ...string) string {
		GinkgoHelper()
		status, response := send(owner, method, path, body, headers...)
		Expect(status).To(Equal(wantStatus), "%s %s as %s: %s", method, path, owner, response)
		return response
	}

	listJobs := func(owner string) []ownerJob {
		GinkgoHelper()
		var list struct {
			Jobs []ownerJob `json:"jobs"`
		}
		Expect(json.Unmarshal([]byte(mustSend(http.StatusOK, owner, "GET", "/api/jobs", "")), &list)).To(Succeed())
		Expect(list.Jobs).NotTo(BeNil())
		return list.Jobs
	}

	// announcedJobs reads names only from stderr lines like "compute: waiting for NAME" or "compute: "CLIP" is NAME", never from logs.
	announcedJobs := func(stderr string) (names []string) {
		for line := range strings.Lines(stderr) {
			if words := strings.Fields(line); len(words) == 4 && words[0] == "compute:" && strings.HasPrefix(words[3], "run-") {
				names = append(names, words[3])
			}
		}
		return names
	}

	runCompute := func(wantStatus int, owner string, args ...string) (stdout, stderr string) {
		GinkgoHelper()
		command := exec.Command(computeBinary, append([]string{"--server", server, "--local-login", owner}, args...)...)
		command.Dir = project
		session, err := gexec.Start(command, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		defer session.Kill()
		defer func() {
			names := announcedJobs(string(session.Err.Contents()))
			if slices.Contains([]string{"run", "tool"}, args[0]) && !slices.Contains(args, "--wait") {
				names = strings.Fields(string(session.Out.Contents()))
			}
			for _, name := range names {
				createdJobs = append(createdJobs, struct{ owner, name string }{owner, name})
			}
		}()
		Eventually(session).WithTimeout(4*time.Minute).WithPolling(100*time.Millisecond).Should(gexec.Exit(wantStatus), "compute %v", args)
		return string(session.Out.Contents()), string(session.Err.Contents())
	}

	compute := func(owner string, args ...string) string {
		GinkgoHelper()
		stdout, _ := runCompute(0, owner, args...)
		return stdout
	}

	expectRefused := func(reason, owner string, args ...string) {
		GinkgoHelper()
		stdout, stderr := runCompute(computeUnavailable, owner, args...)
		Expect(stdout).To(BeEmpty())
		Expect(stderr).To(ContainSubstring(reason))
	}

	submit := func(owner string, args ...string) string {
		GinkgoHelper()
		stdout := compute(owner, args...)
		Expect(stdout).To(MatchRegexp(`^run-[a-z0-9]+\n$`))
		return strings.TrimSpace(stdout)
	}

	projectArgs := func(timeout string) []string {
		return []string{"run", "--git", "HEAD", "--file", "extra/input.txt", "--file", "internal-ca.crt", "--timeout", timeout, "--key", projectKey, "--", "node", "--test", "project.test.mjs"}
	}

	readJob := func(owner, name string) ownerJob {
		GinkgoHelper()
		var job ownerJob
		Expect(json.Unmarshal([]byte(compute(owner, "status", name)), &job)).To(Succeed())
		return job
	}

	readOutput := func(owner, name string) string {
		GinkgoHelper()
		path := filepath.Join(GinkgoT().TempDir(), "output")
		compute(owner, "output", name, path)
		output, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		return string(output)
	}

	expectGreenFrame := func(owner, clip string, options ...string) string {
		GinkgoHelper()
		name := submit(owner, slices.Concat([]string{"tool", "--timeout", "5m"}, options, []string{"video-frame", clip})...)
		compute(owner, "wait", name)
		red, green, blue, _ := expectPNG32(readOutput(owner, name)).At(16, 16).RGBA()
		Expect([]uint32{red >> 8, green >> 8, blue >> 8}).To(HaveExactElements(
			BeNumerically("<", 16), BeNumerically(">", 240), BeNumerically("<", 16)))
		return name
	}

	writeProject := func(files map[string]string) {
		GinkgoHelper()
		for name, content := range files {
			path := filepath.Join(project, name)
			Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
			Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
		}
	}

	BeforeAll(func() {
		applyWorkspaceAccess(workspaceAccessOverlay)
		server = forwardLocalAccess(forwardPort("workspace-access", 8080))
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				dumpSandboxDiagnostics()
				logs, err := e2e.Run("", "kubectl", "-n", sandboxSystemNamespace, "logs", "deploy/workspace-access", "--tail=40")
				GinkgoWriter.Printf("\nworkspace-access logs:\n%s%v\n", logs, err)
			}
			for _, job := range createdJobs {
				send(job.owner, "POST", "/api/jobs/"+job.name+"/cancel", "")
				send(job.owner, "DELETE", "/api/jobs/"+job.name, "")
			}
		})

		computeBinary = filepath.Join(GinkgoT().TempDir(), "compute")
		computeDownload = fmt.Sprintf("compute-%s-%s", runtime.GOOS, runtime.GOARCH)
		binary := mustSend(http.StatusOK, aliceLogin, "GET", "/api/downloads/"+computeDownload, "")
		Expect(os.WriteFile(computeBinary, []byte(binary), 0o700)).To(Succeed())

		project = GinkgoT().TempDir()
		writeProject(map[string]string{
			"math.mjs":         "export const add = (a, b) => a + b;\n",
			"project.test.mjs": projectTest,
			"fail.mjs":         failingScript,
			"committed.txt":    "committed-v1\n",
		})
		for _, args := range [][]string{
			{"init", "-q"},
			{"add", "."},
			{"-c", "user.name=e2e", "-c", "user.email=e2e@example.com", "commit", "-qm", "fixture"},
		} {
			_, err := runLocal("env", append([]string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "git", "-C", project}, args...)...)
			Expect(err).NotTo(HaveOccurred())
		}
		video, err := base64.StdEncoding.DecodeString(greenVideo)
		Expect(err).NotTo(HaveOccurred())
		writeProject(map[string]string{
			"committed.txt":   "uncommitted edit\n",
			"untracked.env":   "must not be sent\n",
			"extra/input.txt": "extra-v1\n",
			"internal-ca.crt": readInternalCA(),
			"input.mkv":       string(video),
		})
	})

	It("runs a committed Node project once per key and keeps its result", func() {
		projectKey = hex.EncodeToString([]byte(rand.Text()[:16]))
		projectJob = submit(aliceLogin, projectArgs("5m")...)
		Expect(submit(aliceLogin, projectArgs("5m")...)).To(Equal(projectJob))
		expectRefused("HTTP 409", aliceLogin, projectArgs("4m")...)

		Expect(compute(aliceLogin, "wait", projectJob)).To(ContainSubstring("PROJECT_CHECKS_OK"))
		job := readJob(aliceLogin, projectJob)
		Expect(job.toolRun).To(Equal(toolRun{Name: projectJob, Tool: "command", Phase: "Succeeded", Target: "cluster"}))
		Expect(job.ExitCode).To(HaveValue(Equal(0)))
		Expect(job.StartedAt).NotTo(BeZero())
		Expect(job.OutputSHA256).To(Equal(fmt.Sprintf("%x", sha256.Sum256([]byte(projectArtifact)))))
		Expect(readOutput(aliceLogin, projectJob)).To(Equal(projectArtifact))
	})

	It("returns the exit code and logs of a failed command, but no output", func() {
		logs, stderr := runCompute(17, aliceLogin, "run", "--wait", "--git", "HEAD", "--timeout", "5m", "--", "node", "fail.mjs", "$HOME", "$(uname)", "two words")
		Expect(logs).To(And(ContainSubstring("FAIL_STDOUT"), ContainSubstring("FAIL_STDERR")))
		Expect(announcedJobs(stderr)).To(HaveLen(1))
		failedJob = announcedJobs(stderr)[0]
		waitLogs, _ := runCompute(17, aliceLogin, "wait", failedJob)
		Expect(waitLogs).To(Equal(logs))

		job := readJob(aliceLogin, failedJob)
		Expect(job.Phase).To(Equal("Failed"))
		Expect(job.ExitCode).To(HaveValue(Equal(17)))
		mustSend(http.StatusConflict, aliceLogin, "GET", "/api/jobs/"+failedJob+"/output", "")
	})

	It("encodes a clip but refuses one whose video stream has no frames", func() {
		// The audio matters: FFmpeg calls such a file a success unless it checks every stream.
		streams, stderr := runCompute(0, aliceLogin, "run", "--wait", "--timeout", "5m", "--", "sh", "-ec", `
ffmpeg -loglevel error -f lavfi -i testsrc=size=64x32:rate=4:duration=1 -f lavfi -i anullsrc=r=44100:cl=mono:d=1 \
  -vf 'select=0' -c:v rawvideo -pix_fmt yuv420p -c:a pcm_s16le -f avi "$RUN_OUTPUT"
ffprobe -v error -count_packets -show_entries stream=codec_type,nb_read_packets -of csv=p=0 "$RUN_OUTPUT"`)
		Expect(streams).To(MatchRegexp(`^video,N/A\naudio,[1-9][0-9]*\n$`))
		jobs := announcedJobs(stderr)
		Expect(jobs).To(HaveLen(1))
		compute(aliceLogin, "output", jobs[0], "frameless.avi")

		encoded := filepath.Join("encoded", "input.mp4")
		stdout, stderr := runCompute(computeUnavailable, aliceLogin, "video", "--out", "encoded", "--timeout", "5m", "frameless.avi", "input.mkv")
		Expect(stdout).To(Equal(encoded + "\n"))
		Expect(stderr).To(And(ContainSubstring(`"frameless.avi": not encoded`), ContainSubstring("1 of 2 clips are not saved")))
		clipJobs := announcedJobs(stderr)
		Expect(clipJobs).To(HaveLen(2))
		Expect(readJob(aliceLogin, clipJobs[0]).ExitCode).To(HaveValue(BeNumerically(">", 0)))
		saved, err := filepath.Glob(filepath.Join(project, "encoded", "*"))
		Expect(err).NotTo(HaveOccurred())
		Expect(saved).To(ConsistOf(filepath.Join(project, encoded), filepath.Join(project, encoded+".json")))

		readSaved := func() (contents []string) {
			GinkgoHelper()
			for _, path := range saved {
				content, err := os.ReadFile(path)
				Expect(err).NotTo(HaveOccurred())
				contents = append(contents, string(content))
			}
			return contents
		}
		savedBefore, jobsBefore := readSaved(), listJobs(aliceLogin)
		stdout, stderr = runCompute(0, aliceLogin, "video", "--out", "encoded", "--timeout", "5m", "input.mkv")
		Expect(stdout).To(Equal(encoded + "\n"))
		Expect(announcedJobs(stderr)).To(BeEmpty())
		Expect(readSaved()).To(Equal(savedBefore))
		Expect(listJobs(aliceLogin)).To(Equal(jobsBefore))

		// Later specs list exactly the jobs they know.
		for _, name := range append(append(jobs, clipJobs...), expectGreenFrame(aliceLogin, encoded)) {
			compute(aliceLogin, "delete", name)
		}
	})

	It("keeps jobs, keys and devices private to their owner", func() {
		bobJob = expectGreenFrame(bobLogin, "input.mkv", "--key", projectKey)
		Expect(bobJob).NotTo(Equal(projectJob))

		Expect(listJobs(aliceLogin)).To(ConsistOf(HaveField("Name", projectJob), HaveField("Name", failedJob)))
		Expect(listJobs(bobLogin)).To(ConsistOf(HaveField("Name", bobJob)))

		// The job has logs and output, so only its owner check can answer 404.
		projectPath := "/api/jobs/" + projectJob
		Expect(mustSend(http.StatusOK, aliceLogin, "GET", projectPath+"/logs", "")).To(ContainSubstring("PROJECT_CHECKS_OK"))
		for _, request := range [][2]string{{"GET", ""}, {"GET", "/logs"}, {"GET", "/output"}, {"POST", "/cancel"}, {"DELETE", ""}} {
			mustSend(http.StatusNotFound, bobLogin, request[0], projectPath+request[1], "")
		}

		expectRefused(`HTTP 400 "personal devices cannot run this tool"`, aliceLogin, "tool", "--target", "devices", "command", "input.mkv")

		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		authorization := "Authorization: Bearer " + hex.EncodeToString(secret)
		registration := fmt.Sprintf(`{"name":%q,"tools":["video-frame"]}`, uniqueName("e2e-jobs"))
		var device deviceView
		Expect(json.Unmarshal([]byte(mustSend(http.StatusCreated, aliceLogin, "POST", "/api/runner/register", registration,
			authorization, "Content-Type: application/json")), &device)).To(Succeed())
		DeferCleanup(func() { mustSend(http.StatusNoContent, aliceLogin, "DELETE", "/api/devices/"+device.ID, "") })
		runner := "/api/runner/" + device.ID
		mustSend(http.StatusNoContent, aliceLogin, "POST", runner+"/next", "", authorization)

		pinned := []string{"tool", "--target", device.ID, "--timeout", "1m", "video-frame", "input.mkv"}
		expectRefused(`HTTP 404 "device not found"`, bobLogin, pinned...)
		deviceJob := submit(aliceLogin, pinned...)
		Expect(mustSend(http.StatusOK, aliceLogin, "POST", runner+"/next", "", authorization)).
			To(MatchJSON(fmt.Sprintf(`{"name":%q,"tool":"video-frame"}`, deviceJob)))
		input, err := os.ReadFile(filepath.Join(project, "input.mkv"))
		Expect(err).NotTo(HaveOccurred())
		Expect(mustSend(http.StatusOK, aliceLogin, "GET", runner+"/runs/"+deviceJob+"/input", "", authorization)).To(Equal(string(input)))
		mustSend(http.StatusNoContent, aliceLogin, "PUT", runner+"/runs/"+deviceJob+"/output", "device output", authorization)
		Expect(readJob(aliceLogin, deviceJob).toolRun).To(Equal(toolRun{Name: deviceJob, Tool: "video-frame", Phase: "Succeeded", Target: device.ID}))
		Expect(readOutput(aliceLogin, deviceJob)).To(Equal("device output"))
		compute(aliceLogin, "delete", deviceJob)
	})

	It("keeps a command away from credentials and its input out of the cluster, and stops it on cancel", func() {
		const argument, file, content = "E2E_SENTINEL_ARGUMENT", "e2e-sentinel-file.txt", "E2E_SENTINEL_CONTENT"
		writeProject(map[string]string{file: content})
		idle = submit(aliceLogin, "run", "--file", file, "--timeout", "5m", "--", "node", "-e", "setTimeout(() => {}, 240000)", argument)
		Eventually(func() string { return readJob(aliceLogin, idle).Phase }).WithTimeout(3 * time.Minute).Should(Equal("Running"))

		claimJSON := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", idle, "-o", "json")
		podName := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", idle, "-o", "jsonpath={.status.sandbox.name}")
		podJSON := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName, "-o", "json")
		gatewayLogs := e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "logs", "deploy/sandbox-gateway")
		accessLogs := e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "logs", "deploy/workspace-access")
		Expect(gatewayLogs).To(ContainSubstring(idle))
		Expect(accessLogs).To(ContainSubstring("download " + computeDownload + " by " + aliceLogin))
		for _, exposed := range []string{claimJSON, podJSON, gatewayLogs, accessLogs} {
			Expect(exposed).NotTo(Or(ContainSubstring(argument), ContainSubstring(file), ContainSubstring(content)))
		}

		type container struct {
			Name            string `json:"name"`
			SecurityContext struct {
				Privileged bool `json:"privileged"`
			} `json:"securityContext"`
			VolumeMounts []struct {
				Name string `json:"name"`
			} `json:"volumeMounts"`
		}
		var pod struct {
			Spec struct {
				AutomountServiceAccountToken *bool `json:"automountServiceAccountToken"`
				Volumes                      []struct {
					Name     string `json:"name"`
					EmptyDir any    `json:"emptyDir"`
					HostPath any    `json:"hostPath"`
				} `json:"volumes"`
				InitContainers []container `json:"initContainers"`
				Containers     []container `json:"containers"`
			} `json:"spec"`
		}
		Expect(json.Unmarshal([]byte(podJSON), &pod)).To(Succeed())
		Expect(pod.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		var scratchVolumes []string
		for _, volume := range pod.Spec.Volumes {
			Expect(volume.HostPath).To(BeNil(), volume.Name)
			if volume.EmptyDir != nil {
				scratchVolumes = append(scratchVolumes, volume.Name)
			}
		}
		for _, container := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
			Expect(container.SecurityContext.Privileged).To(BeFalse(), container.Name)
		}
		Expect(pod.Spec.InitContainers).To(ContainElement(And(
			HaveField("Name", "command"),
			HaveField("VolumeMounts", And(Not(BeEmpty()), HaveEach(HaveField("Name", BeElementOf(scratchVolumes))))),
		)))

		mustSend(http.StatusConflict, aliceLogin, "DELETE", "/api/jobs/"+idle, "")
		Expect(readJob(aliceLogin, idle).Phase).To(Equal("Running"))
		compute(aliceLogin, "cancel", idle)
		waitForWorkerRemoval(idle)
		expectRefused(`canceled "CanceledByOwner"`, aliceLogin, "wait", idle)
	})

	It("keeps every owner's jobs across a gateway restart until they delete them", func() {
		aliceJobs, bobJobs := listJobs(aliceLogin), listJobs(bobLogin)
		Expect(aliceJobs).To(ConsistOf(
			And(HaveField("Name", projectJob), HaveField("Phase", "Succeeded")),
			And(HaveField("Name", failedJob), HaveField("Phase", "Failed")),
			And(HaveField("Name", idle), HaveField("Phase", "Canceled")),
		))
		Expect(bobJobs).To(ConsistOf(And(HaveField("Name", bobJob), HaveField("Phase", "Succeeded"))))

		e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "rollout", "restart", "deploy/sandbox-gateway")
		e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "rollout", "status", "deploy/sandbox-gateway", "--timeout=180s")
		Eventually(func() int {
			status, _ := send(aliceLogin, "GET", "/api/jobs", "")
			return status
		}).Should(Equal(http.StatusOK))

		Expect(listJobs(aliceLogin)).To(Equal(aliceJobs))
		Expect(listJobs(bobLogin)).To(Equal(bobJobs))
		Expect(compute(aliceLogin, "list")).To(And(ContainSubstring(projectJob), Not(ContainSubstring(bobJob))))
		Expect(readOutput(aliceLogin, projectJob)).To(Equal(projectArtifact))
		Expect(compute(aliceLogin, "logs", projectJob)).To(ContainSubstring("PROJECT_CHECKS_OK"))
		Expect(compute(aliceLogin, "logs", failedJob)).To(ContainSubstring("FAIL_STDERR"))
		Expect(submit(aliceLogin, projectArgs("5m")...)).To(Equal(projectJob))
		mustSend(http.StatusNotFound, bobLogin, "DELETE", "/api/jobs/"+projectJob, "")

		for _, name := range []string{projectJob, failedJob, idle} {
			compute(aliceLogin, "delete", name)
			waitForWorkerRemoval(name)
			mustSend(http.StatusNotFound, aliceLogin, "GET", "/api/jobs/"+name, "")
		}
		Expect(listJobs(aliceLogin)).To(BeEmpty())
		Expect(listJobs(bobLogin)).To(Equal(bobJobs))
		compute(bobLogin, "delete", bobJob)
		waitForWorkerRemoval(bobJob)
		Expect(listJobs(bobLogin)).To(BeEmpty())
	})
})

var _ = Describe("Worker admission", Label("sandbox", "jobs"), Serial, func() {
	It("admits every worker template and rejects a mistake in one", func() {
		var templates struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					PodTemplate struct {
						Metadata struct {
							Labels map[string]string `json:"labels"`
						} `json:"metadata"`
						Spec any `json:"spec"`
					} `json:"podTemplate"`
				} `json:"spec"`
			} `json:"items"`
		}
		Expect(json.Unmarshal([]byte(e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxtemplates", "-o", "json")), &templates)).To(Succeed())

		pods := map[string]string{}
		for _, template := range templates.Items {
			labels := template.Spec.PodTemplate.Metadata.Labels
			if labels["app.kubernetes.io/name"] != "sandbox-worker" {
				continue
			}
			pod, err := json.Marshal(map[string]any{
				"apiVersion": "v1",
				"kind":       "Pod",
				"metadata":   map[string]any{"name": uniqueName("admission"), "namespace": sandboxNamespace, "labels": labels},
				"spec":       template.Spec.PodTemplate.Spec,
			})
			Expect(err).NotTo(HaveOccurred())
			_, err = e2e.Run(string(pod), "kubectl", "create", "--dry-run=server", "-f", "-")
			Expect(err).NotTo(HaveOccurred(), template.Metadata.Name)
			pods[template.Metadata.Name] = string(pod)
		}

		const token = `{"name":"gateway","mountPath":"/var/run/secrets/sandbox-gateway"}`
		for _, mistake := range []struct{ template, patch, message string }{
			{"sandbox-command", `{"op":"add","path":"/spec/initContainers/1/volumeMounts/-","value":` + token + `}`, "must mount only the volumes of their role"},
			{"sandbox-ardia", `{"op":"add","path":"/spec/initContainers/0/volumeMounts/-","value":` + token + `}`, "must mount only the volumes of their role"},
			{"sandbox-command", `{"op":"replace","path":"/spec/containers/0/command/1","value":"command"}`, "must run jobworker fetch, command and publish"},
			{"sandbox-command", `{"op":"remove","path":"/metadata/labels/app.kubernetes.io~1component"}`, "must run exactly the containers of their component"},
			{"sandbox-blender", `{"op":"remove","path":"/spec/volumes/1/emptyDir/sizeLimit"}`, "emptyDir with a sizeLimit"},
			{"sandbox-blender", `{"op":"replace","path":"/spec/volumes/1","value":{"name":"workspace","persistentVolumeClaim":{"claimName":"workspace"}}}`, "emptyDir with a sizeLimit"},
			{"sandbox-blender", `{"op":"remove","path":"/spec/volumes/0/projected/sources/0/serviceAccountToken/audience"}`, "must be the sandbox-gateway token"},
			{"sandbox-blender", `{"op":"replace","path":"/spec/volumes/0/projected/sources/1/secret/name","value":"other"}`, "must be the sandbox-gateway token"},
			{"sandbox-blender", `{"op":"remove","path":"/spec/volumes/0/projected/sources/1/secret/items"}`, "must be the sandbox-gateway token"},
			{"sandbox-blender", `{"op":"add","path":"/spec/volumes/0/projected/sources/1/secret/items/-","value":{"key":"tls.key","path":"tls.key"}}`, "must be the sandbox-gateway token"},
			{"sandbox-blender", `{"op":"add","path":"/spec/volumes/0/projected/sources/1/secret/optional","value":true}`, "must be the sandbox-gateway token"},
			{"sandbox-blender", `{"op":"add","path":"/spec/containers/0/env/-","value":{"name":"ANTHROPIC_API_KEY","value":"key"}}`, "must set only HOME and the gateway HTTPS_PROXY"},
			{"sandbox-blender", `{"op":"remove","path":"/spec/activeDeadlineSeconds"}`, "must set spec.activeDeadlineSeconds"},
			{"sandbox-blender", `{"op":"remove","path":"/spec/restartPolicy"}`, "must never restart"},
			{"sandbox-blender", `{"op":"remove","path":"/spec/priorityClassName"}`, "must set spec.priorityClassName to sandbox-tool"},
		} {
			Expect(pods).To(HaveKey(mistake.template))
			pod := e2e.MustRun(pods[mistake.template], "kubectl", "patch", "--local", "--type=json", "-p", "["+mistake.patch+"]", "-f", "-", "-o", "json")
			_, err := e2e.Run(pod, "kubectl", "create", "--dry-run=server", "-f", "-")
			Expect(err).To(MatchError(ContainSubstring(mistake.message)), "%s %s", mistake.template, mistake.patch)
		}
	})
})
