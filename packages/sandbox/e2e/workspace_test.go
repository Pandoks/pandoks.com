package sandbox_test

import (
	"bytes"
	"e2e"
	"fmt"
	"image/png"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func createWorkspace(profile string) string {
	GinkgoHelper()
	claimName := uniqueName("e2e-workspace-" + profile)
	manifest := fmt.Sprintf(`apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: %s
  namespace: %s
spec:
  warmPoolRef:
    name: workspace-%s
`, claimName, sandboxNamespace, profile)
	e2e.MustRun(manifest, "kubectl", "create", "-f", "-")
	DeferCleanup(func() {
		if CurrentSpecReport().Failed() {
			dumpSandboxDiagnostics()
		}
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--cascade=foreground", "--timeout=90s")
	})
	return claimName
}

func waitForWorkspace(claimName string) string {
	GinkgoHelper()
	e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "wait", "--for=condition=Ready", "sandboxclaim/"+claimName, "--timeout=5m")
	return waitForClaimReady(claimName)
}

func workspaceShell(podName, script string) string {
	GinkgoHelper()
	output, err := sandboxExec(podName, "sh", "-lc", "set -eu\n"+script)
	Expect(err).NotTo(HaveOccurred(), "workspace command failed: %s", output)
	return strings.TrimSpace(output)
}

func expectClaudeNeedsNetwork(podName string) {
	GinkgoHelper()
	_, err := sandboxExec(podName, "claude", "--version")
	Expect(err).To(MatchError(ContainSubstring("Could not resolve host: storage.googleapis.com")))
	Expect(workspaceShell(podName, `find "${HOME}/.cache/claude" -type f`)).To(BeEmpty())
}

func setWorkspaceMode(sandboxName, mode string) {
	GinkgoHelper()
	e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "patch", "sandbox", sandboxName, "--type=merge",
		"-p", fmt.Sprintf(`{"spec":{"operatingMode":%q}}`, mode))
}

func expectGreenPNG(podName, path string) {
	GinkgoHelper()
	data, err := sandboxExec(podName, "cat", path)
	Expect(err).NotTo(HaveOccurred())
	decoded, err := png.Decode(bytes.NewReader([]byte(data)))
	Expect(err).NotTo(HaveOccurred())
	Expect(decoded.Bounds().Dx()).To(Equal(64))
	Expect(decoded.Bounds().Dy()).To(Equal(64))
	red, green, blue, _ := decoded.At(32, 32).RGBA()
	Expect(green >> 8).To(BeNumerically(">", 100))
	Expect(red >> 8).To(BeNumerically("<", 60))
	Expect(blue >> 8).To(BeNumerically("<", 60))
}

var _ = Describe("Workspace", Label("sandbox", "workspace"), Serial, func() {
	Context("coding", Ordered, func() {
		var claimName, podName string

		BeforeAll(func() {
			claimName = createWorkspace("coding")
			podName = waitForWorkspace(claimName)
		})

		It("runs as UID 1000 under gVisor with a read-only root and no credentials", func() {
			Expect(workspaceShell(podName, `
test "$(id -u):$(id -g)" = 1000:1000
uname -a | grep -qi gvisor
test "$(pwd)" = /workspace
test "${HOME}" = /home/sandbox
touch /tmp/probe
if error=$(touch /var/tmp/probe 2>&1); then exit 1; fi
case "${error}" in *'Read-only file system'*) ;; *) exit 1 ;; esac
test ! -e /var/run/secrets
if ls /etc/ssh/ssh_host_* >/dev/null 2>&1; then exit 1; fi
if env | grep -qE '^(ANTHROPIC_|OPENAI_|GH_TOKEN|GITHUB_TOKEN|HTTPS_PROXY)'; then exit 1; fi
echo OK`)).To(Equal("OK"))
		})

		It("cannot reach the gateway, an unrestricted pod, or the internet, and refuses its ingress", func() {
			const listener = `require('net').createServer(s => s.on('error', () => {}).end('ok')).listen(9000, '0.0.0.0')`
			peerPod := uniqueName("e2e-workspace-peer")
			e2e.MustRun(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  containers:
    - name: peer
      image: %s
      command: [node, -e, "%s"]
      readinessProbe:
        tcpSocket:
          port: 9000
        periodSeconds: 1
`, peerPod, workspaceCodingImage, listener), "kubectl", "create", "-f", "-")
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", "default", "delete", "pod", peerPod, "--ignore-not-found", "--grace-period=1")
			})
			e2e.MustRun("", "kubectl", "-n", "default", "wait", "--for=condition=Ready", "pod/"+peerPod, "--timeout=2m")
			peerIP := e2e.MustRun("", "kubectl", "-n", "default", "get", "pod", peerPod, "-o", "jsonpath={.status.podIP}")
			workspaceIP := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName, "-o", "jsonpath={.status.podIP}")

			blocked := BeElementOf("ECONNREFUSED", "timeout")
			connect := func(g Gomega, namespace, name, host string, port int) string {
				output, err := e2e.Run("", "kubectl", "-n", namespace, "exec", name, "--", "node", "-e", fmt.Sprintf(`
const socket = require('net').createConnection({ host: %q, port: %d });
const finish = result => { console.log(result); process.exit(0); };
socket.setTimeout(2500, () => finish('timeout'));
socket.on('connect', () => finish('connected'));
socket.on('error', error => finish(error.code));
`, host, port))
				g.Expect(err).NotTo(HaveOccurred())
				return strings.TrimSpace(output)
			}

			workspaceShell(podName, `nohup node -e "`+listener+`" >/tmp/listen.log 2>&1 &`)
			expectControls := func(g Gomega) {
				g.Expect(connect(g, sandboxNamespace, podName, workspaceIP, 9000)).To(Equal("connected"))
				g.Expect(connect(g, "default", peerPod, peerIP, 9000)).To(Equal("connected"))
				g.Expect(connect(g, "default", peerPod, "1.1.1.1", 443)).To(Equal("connected"))
			}
			Eventually(expectControls).Should(Succeed())

			Expect(connect(Default, "default", peerPod, workspaceIP, 9000)).To(blocked)
			Expect(connect(Default, sandboxNamespace, podName, peerIP, 9000)).To(blocked)
			Expect(connect(Default, sandboxNamespace, podName, "1.1.1.1", 443)).To(blocked)
			for _, port := range []int{3128, 8080, 8081} {
				Expect(connect(Default, sandboxNamespace, podName, gatewayClusterIP, port)).To(blocked, "gateway port %d", port)
			}
			expectControls(Default)
		})

		It("needs network access to install Claude Code", func() {
			expectClaudeNeedsNetwork(podName)
		})

		It("runs T3 and concurrent agent CLIs in separate worktrees and keeps them across suspension", func() {
			workspaceShell(podName, `
mkdir app
cd app
git init -q
git config user.name e2e
git config user.email e2e@example.com
git commit -q --allow-empty -m init
for agent in codex opencode; do git worktree add -q "../${agent}"; done`)

			const startT3 = `nohup t3 serve --host 127.0.0.1 --port 3773 /workspace/app >/tmp/t3.log 2>&1 &`
			t3Environment := func(g Gomega) string {
				output, err := sandboxExec(podName, "sh", "-lc",
					`curl -fsS --max-time 5 http://127.0.0.1:3773/.well-known/t3/environment | jq -er .environmentId`)
				g.Expect(err).NotTo(HaveOccurred())
				id := strings.TrimSpace(output)
				g.Expect(id).NotTo(BeEmpty())
				return id
			}

			workspaceShell(podName, startT3)
			var environmentID string
			Eventually(func(g Gomega) {
				environmentID = t3Environment(g)
				installed, err := sandboxExec(podName, "jq", "-r", ".installed", "/home/sandbox/.t3/caches/codex.json")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(installed)).To(Equal("true"))
			}).WithTimeout(2 * time.Minute).Should(Succeed())

			workspaceShell(podName, `
mkfifo /tmp/codex.in
(cd codex && exec timeout 60 codex app-server) </tmp/codex.in >/tmp/codex.log 2>/tmp/codex.err &
exec 3>/tmp/codex.in
printf '%s\n' '{"id":1,"method":"initialize","params":{"clientInfo":{"name":"e2e","version":"1"}}}' >&3
(cd opencode && exec timeout 60 opencode serve --hostname 127.0.0.1 --port 4096) >/tmp/opencode.log 2>&1 &
opencode_pid=$!
timeout 45 sh -c 'until grep -q "\"id\":1,\"result\"" /tmp/codex.log && grep -q "listening on" /tmp/opencode.log; do sleep 1; done'
exec 3>&-
kill "${opencode_pid}"
for agent in codex opencode; do
  (cd "${agent}" && echo "${agent}" >agent.txt && git add -A && git commit -q -m "${agent}") &
done
wait`)
			Expect(t3Environment(Default)).To(Equal(environmentID))

			setWorkspaceMode(podName, "Suspended")
			e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "wait", "--for=delete", "pod/"+podName, "--timeout=90s")
			setWorkspaceMode(podName, "Running")
			Expect(waitForWorkspace(claimName)).To(Equal(podName))

			Expect(workspaceShell(podName, `
for agent in codex opencode; do git -C app show "${agent}:agent.txt"; done
test ! -e /tmp/t3.log`)).To(Equal("codex\nopencode"))
			workspaceShell(podName, startT3)
			Eventually(func(g Gomega) {
				g.Expect(t3Environment(g)).To(Equal(environmentID))
			}).WithTimeout(time.Minute).Should(Succeed())
		})

		It("replaces a failed pod and deletes the volumes only on release", func() {
			workspaceShell(podName, `echo kept | tee release.txt >"${HOME}/release.txt"`)
			podUID := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName, "-o", "jsonpath={.metadata.uid}")
			e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "patch", "pod", podName, "--subresource=status", "--type=merge",
				"-p", `{"status":{"phase":"Failed","reason":"Evicted"}}`)
			Eventually(func(g Gomega) {
				replacementUID, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName, "-o", "jsonpath={.metadata.uid}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(replacementUID).NotTo(Equal(podUID))
				content, err := sandboxExec(podName, "cat", "release.txt", "/home/sandbox/release.txt")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(content).To(Equal("kept\nkept\n"))
			}).WithTimeout(2 * time.Minute).Should(Succeed())

			resources := []string{"sandbox/" + podName, "pod/" + podName, "pvc/home-" + podName, "pvc/workspace-" + podName}
			volumes := strings.Fields(e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pvc", "home-"+podName, "workspace-"+podName,
				"-o", "jsonpath={.items[*].spec.volumeName}"))
			Expect(volumes).To(HaveLen(2))
			_, err := runCLI("", "local", "delete", claimName)
			Expect(err).NotTo(HaveOccurred())
			Eventually(func(g Gomega) {
				remaining, err := e2e.Run("", "kubectl", append([]string{"-n", sandboxNamespace, "get", "--ignore-not-found", "-o", "name"}, resources...)...)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(remaining)).To(BeEmpty())
				remaining, err = e2e.Run("", "kubectl", append([]string{"get", "pv", "--ignore-not-found", "-o", "name"}, volumes...)...)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(remaining)).To(BeEmpty())
			}).WithTimeout(2 * time.Minute).Should(Succeed())
		})
	})

	It("renders and decodes a video frame", func() {
		podName := waitForWorkspace(createWorkspace("video"))
		workspaceShell(podName, `
ffmpeg -loglevel error -f lavfi -i color=c=0x00ff00:s=64x64:r=10:d=1 -c:v libx264 -pix_fmt yuv420p clip.mp4
test "$(ffprobe -v error -count_frames -show_entries stream=codec_name,nb_read_frames -of csv=p=0 clip.mp4)" = h264,10
ffmpeg -loglevel error -i clip.mp4 -frames:v 1 frame.png`)
		expectGreenPNG(podName, "/workspace/frame.png")
	})

	It("renders a Blender scene", func() {
		podName := waitForWorkspace(createWorkspace("blender"))
		expectClaudeNeedsNetwork(podName)
		workspaceShell(podName, `
for tool in node git gh codex opencode t3; do "${tool}" --version >/dev/null; done
if ls /etc/ssh/ssh_host_* >/dev/null 2>&1; then exit 1; fi
cat > scene.py <<'PYTHON'
import bpy

material = bpy.data.materials.new("green")
material.use_nodes = True
nodes = material.node_tree.nodes
nodes.clear()
emission = nodes.new("ShaderNodeEmission")
emission.inputs["Color"].default_value = (0, 1, 0, 1)
output = nodes.new("ShaderNodeOutputMaterial")
material.node_tree.links.new(emission.outputs["Emission"], output.inputs["Surface"])
cube = bpy.data.objects["Cube"]
cube.data.materials.clear()
cube.data.materials.append(material)

scene = bpy.context.scene
scene.render.engine = "CYCLES"
scene.view_settings.view_transform = "Standard"
scene.cycles.device = "CPU"
scene.cycles.samples = 1
scene.cycles.use_denoising = False
scene.render.resolution_x = 64
scene.render.resolution_y = 64
scene.render.resolution_percentage = 100
scene.render.image_settings.file_format = "PNG"
scene.render.filepath = "/workspace/frame.png"
bpy.ops.render.render(write_still=True)
PYTHON
blender --background --factory-startup --threads 2 --python-exit-code 1 --python scene.py`)
		expectGreenPNG(podName, "/workspace/frame.png")
	})

	It("lets only the agent drive a sandboxed Ardia on its localhost pages", func() {
		podName := waitForWorkspace(createWorkspace("web"))
		sandboxStatus := workspaceShell(podName, `
cat > screenshot.js <<'JAVASCRIPT'
const http = require('node:http');
const { chromium } = require('playwright-core');

const page = '<body><script>document.body.style.background = "#0f0"</script></body>';
const server = http.createServer((_, response) => response.setHeader('content-type', 'text/html').end(page));
server.listen(3000, '127.0.0.1', async () => {
  const browser = await chromium.connectOverCDP('http://127.0.0.1:9222');
  const tab = await browser.contexts()[0].newPage();
  await tab.setViewportSize({ width: 64, height: 64 });
  await tab.goto('http://127.0.0.1:3000');
  await tab.screenshot({ path: 'frame.png' });
  await tab.goto('chrome://sandbox');
  console.log(await tab.innerText('body'));
  process.exit();
});
JAVASCRIPT
timeout 90 node screenshot.js`)
		expectGreenPNG(podName, "/workspace/frame.png")
		Expect(sandboxStatus).To(MatchRegexp(`PID namespaces\s+Yes`))
		Expect(sandboxStatus).To(MatchRegexp(`Network namespaces\s+Yes`))

		podIP := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName, "-o", "jsonpath={.status.podIP}")
		workspaceShell(podName, `
curl -fsS --max-time 5 -o /dev/null http://127.0.0.1:9222/json/version
if curl -sS --max-time 5 -o /dev/null http://`+podIP+`:9222/json/version; then exit 1; fi`)
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "exec", podName, "-c", "ardia", "--",
			"sh", "-c", "test ! -e /workspace && test ! -e /home/sandbox && test ! -e /var/run/secrets")
	})
})
