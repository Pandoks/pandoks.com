package sandbox_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"debug/elf"
	"e2e"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"image/png"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	aliceLogin = "alice@example.com"
	bobLogin   = "bob@example.com"
	relayHost  = "pandoks-workspace-relay"

	workspaceAccessOverlay = "../../../k3s/overlays/workspace-access/local"

	// One green 32x32 H.264 frame in Matroska.
	greenVideo = "GkXfo6NChoEBQveBAULygQRC84EIQoKIbWF0cm9za2FCh4EEQoWBAhhTgGcBAAAAAAACERFNm3TAv4QclcT6TbuLU6uEFUmpZlOsgaFNu4tTq4QWVK5rU6yBzE27jFOrhBJUw2dTrIIBaE27jFOrhBxTu2tTrIIB9ewBAAAAAAAAUwAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAFUmpZqa/hEdLJvQq17GDD0JATYCETGF2ZldBhExhdmZEiYhARAAAAAAAABZUrmtAlr+E+8dJyK4BAAAAAAAAh9eBAXPFiAAAAAAAAAABnIEAIrWcg3VuZIiBAIaPVl9NUEVHNC9JU08vQVZDg4EBI+ODhAJiWgDgkLCBILqBIJqBAlWwhFW5gQFV7oEA7AEAAAAAAAACAABjoqwBZAAK/+EAF2dkAAqs2UlsBEAAAAMAQAAADIPEiWWAAQAGaOvjyyLA/fj4ABJUw2fXv4SZRyVvc3POY8CLY8WIAAAAAAAAAAFnyJlFo4dFTkNPREVSRIeMTGF2YyBsaWJ4MjY0Z8ihRaOIRFVSQVRJT05Eh5MwMDowMDowMC4wNDAwMDAwMDAAH0O2day/hMMp/tXngQCjoYEAAIAAAAAZZYiEACv//tjn8ywq8KuxsNNat8qlmrEL8RxTu2uXv4Si0r/Bu4+zgQC3iveBAfGCAcTwgQk="

	// A gzipped AVI with a video stream and no frames.
	emptyVideo = "H4sIAAAAAAACAwvydHP7DwSOYZ4KPp7BITyMDAwZKUU5iWWZGRYMDAwOc4DENAYI4GSAA0YwKcCgACQVGDAByKwDQLq4pCgHiMFmlWWmFHuaGBkgqwOZI4ngOoDMBLkHJqAAhED9aRpAtgbULgWwPh4GsFlsmHaXFRQVuCDxJVH0MSKxEeL4/CEFpD393Pw9g91C+EBiiWVpZsZ6hmZ6hgYGDF6hft4/mBlGwSgYBSMQgEoIUImVm1+WCQCVhWEaTgUAAA=="
)

var (
	workspaceAccessImage string

	forwardedPortRe = regexp.MustCompile(`^Forwarding from 127\.0\.0\.1:(\d+) `)
	recoveryRe      = regexp.MustCompile(`sandbox-run output (run-[a-z0-9]+) OUTPUT`)
	usersConfigRe   = regexp.MustCompile(`workspace-users-[a-z0-9]+`)
)

func init() {
	flag.StringVar(&workspaceAccessImage, "workspace-access-image", "ghcr.io/pandoks/workspace-access:latest", "Workspace access image to test")
}

type workspaceView struct {
	ID              string            `json:"id"`
	ResourceVersion string            `json:"resourceVersion"`
	State           string            `json:"state"`
	Message         string            `json:"message"`
	Tools           []string          `json:"tools"`
	DeviceByTool    map[string]string `json:"deviceByTool"`
	SaveBrowser     bool              `json:"saveBrowser"`
	SSH             struct {
		Host       string `json:"host"`
		Config     string `json:"config"`
		KnownHosts string `json:"knownHosts"`
	} `json:"ssh"`
}

type toolRun struct {
	Name   string `json:"name"`
	Tool   string `json:"tool"`
	Phase  string `json:"phase"`
	Target string `json:"target"`
}

type personalDevice struct{ owner, id, secret string }

type deviceView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Tools       []string `json:"tools"`
	Online      bool     `json:"online"`
	Pooled      bool     `json:"pooled"`
	CostPerHour int      `json:"costPerHour"`
	Slots       int      `json:"slots"`
	Busy        int      `json:"busy"`
}

func runLocal(name string, arguments ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, name, arguments...)
	command.WaitDelay = time.Second
	var stderr strings.Builder
	command.Stderr = &stderr
	stdout, err := command.Output()
	if err != nil {
		return string(stdout), fmt.Errorf("%s: %v\n%s", name, err, stderr.String())
	}
	return string(stdout), nil
}

func forwardPort(deployment string, port int) string {
	GinkgoHelper()
	command := exec.Command("kubectl", "--context", e2e.KubeContext, "-n", sandboxSystemNamespace,
		"port-forward", "--address=127.0.0.1", "deploy/"+deployment, fmt.Sprintf(":%d", port))
	command.Stderr = GinkgoWriter
	stdout, err := command.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(command.Start()).To(Succeed())
	DeferCleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	Expect(err).NotTo(HaveOccurred())
	match := forwardedPortRe.FindStringSubmatch(line)
	Expect(match).NotTo(BeNil(), line)
	return match[1]
}

func canConnect(namespace, podName, host string, port int) bool {
	GinkgoHelper()
	output := e2e.MustRun("", "kubectl", "-n", namespace, "exec", podName, "--", "bash", "-c",
		`if timeout 3 bash -c ': </dev/tcp/$0/$1' "$0" "$1" 2>/dev/null; then echo connected; else echo blocked; fi`,
		host, strconv.Itoa(port))
	Expect(strings.TrimSpace(output)).To(BeElementOf("connected", "blocked"))
	return strings.TrimSpace(output) == "connected"
}

func applyWorkspaceAccess(overlay string) string {
	GinkgoHelper()
	rendered := e2e.MustRun("", "kubectl", "kustomize", overlay)
	rendered = strings.ReplaceAll(rendered, "${ImageRegistry}/workspace-access:${ImageTag}", workspaceAccessImage)
	e2e.MustRun(rendered, "kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
	for _, deployment := range []string{"workspace-access", "workspace-relay"} {
		e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "rollout", "status", "deploy/"+deployment, "--timeout=180s")
	}
	return rendered
}

func podIP(namespace, selector string) string {
	GinkgoHelper()
	ip := e2e.MustRun("", "kubectl", "-n", namespace, "get", "pods", "-l", selector, "-o", "jsonpath={.items[0].status.podIP}")
	Expect(ip).NotTo(BeEmpty())
	return ip
}

var _ = Describe("Workspace access", Label("sandbox", "workspace"), Serial, Ordered, func() {
	var (
		apiPort, relayPort     string
		alice, bob, private    workspaceView
		aliceConfig, bobConfig string

		aliceKey, aliceRotatedKey, bobKey string
	)

	callAPI := func(method, path string, body any, headers ...string) (string, string) {
		GinkgoHelper()
		arguments := []string{"-sS", "--max-time", "30", "-X", method, "-H", "Host: localhost:18080", "-w", "\n%{http_code}"}
		for _, header := range headers {
			arguments = append(arguments, "-H", header)
		}
		if body != nil {
			data, err := json.Marshal(body)
			Expect(err).NotTo(HaveOccurred())
			arguments = append(arguments, "-H", "Content-Type: application/json", "--data", string(data))
		}
		output, err := runLocal("curl", append(arguments, "http://127.0.0.1:"+apiPort+path)...)
		Expect(err).NotTo(HaveOccurred())
		split := strings.LastIndex(output, "\n")
		return output[split+1:], output[:split]
	}

	callAs := func(user, method, path string, body any, wantStatus string) string {
		GinkgoHelper()
		status, response := callAPI(method, path, body, "Tailscale-User-Login: "+user)
		Expect(status).To(Equal(wantStatus), "%s %s as %s: %s", method, path, user, response)
		return response
	}

	parseWorkspace := func(response string) workspaceView {
		GinkgoHelper()
		var view workspaceView
		Expect(json.Unmarshal([]byte(response), &view)).To(Succeed())
		return view
	}

	waitForState := func(user, id, state string) workspaceView {
		GinkgoHelper()
		var view workspaceView
		Eventually(func(g Gomega) {
			view = parseWorkspace(callAs(user, "GET", "/api/workspaces/"+id, nil, "200"))
			g.Expect(view.State).To(Equal(state), view.Message)
		}).WithTimeout(5 * time.Minute).Should(Succeed())
		return view
	}

	newKey := func(name string) string {
		GinkgoHelper()
		path := filepath.Join(GinkgoT().TempDir(), name)
		_, err := runLocal("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", path)
		Expect(err).NotTo(HaveOccurred())
		return path
	}

	readPublicKey := func(keyPath string) string {
		GinkgoHelper()
		public, err := os.ReadFile(keyPath + ".pub")
		Expect(err).NotTo(HaveOccurred())
		return string(public)
	}

	create := func(user, name, profile, keyPath string, options map[string]any) workspaceView {
		GinkgoHelper()
		body := map[string]any{
			"name": uniqueName(name), "profile": profile, "storage": "1Gi", "publicKeys": []string{readPublicKey(keyPath)},
		}
		maps.Copy(body, options)
		return parseWorkspace(callAs(user, "POST", "/api/workspaces", body, "201"))
	}

	writeSSHConfig := func(view workspaceView, keyPath string) string {
		GinkgoHelper()
		Expect(os.WriteFile(keyPath+".known_hosts", []byte(view.SSH.KnownHosts), 0o600)).To(Succeed())
		Expect(os.WriteFile(keyPath+".config", []byte(view.SSH.Config+fmt.Sprintf(`
Host *
  IdentityFile %s
  IdentitiesOnly yes
  IdentityAgent none
  UserKnownHostsFile %s
  GlobalKnownHostsFile /dev/null
  BatchMode yes
  ConnectTimeout 10
`, keyPath, keyPath+".known_hosts")), 0o600)).To(Succeed())
		return keyPath + ".config"
	}

	// The returned config names localhost:2222, so only the port differs from what a user runs.
	runSSH := func(config string, arguments ...string) (string, error) {
		content, err := os.ReadFile(config)
		if err != nil {
			return "", err
		}
		forwarded := fmt.Sprintf("Host %s\n  Port %s\n  HostKeyAlias [localhost]:2222\n\n%s", relayHost, relayPort, content)
		if err := os.WriteFile(config+".forwarded", []byte(forwarded), 0o600); err != nil {
			return "", err
		}
		return runLocal("ssh", append([]string{"-F", config + ".forwarded"}, arguments...)...)
	}

	mustSSH := func(config string, arguments ...string) string {
		GinkgoHelper()
		output, err := runSSH(config, arguments...)
		Expect(err).NotTo(HaveOccurred())
		return strings.TrimSpace(output)
	}

	dialVNC := func(config string, view workspaceView, socket string) (net.Conn, func()) {
		GinkgoHelper()
		localSocket := filepath.Join(GinkgoT().TempDir(), "vnc.sock")
		tunnel := exec.Command("ssh", "-F", config+".forwarded", "-N", "-o", "ExitOnForwardFailure=yes",
			"-L", localSocket+":"+socket, view.SSH.Host)
		tunnel.Stderr = GinkgoWriter
		Expect(tunnel.Start()).To(Succeed())
		detach := func() {
			_ = tunnel.Process.Kill()
			_ = tunnel.Wait()
		}
		DeferCleanup(detach)

		var viewer net.Conn
		Eventually(func() (err error) {
			viewer, err = net.Dial("unix", localSocket)
			return err
		}).Should(Succeed())
		DeferCleanup(viewer.Close)
		Expect(viewer.SetDeadline(time.Now().Add(time.Minute))).To(Succeed())
		return viewer, detach
	}

	readPodUID := func(id string) string {
		GinkgoHelper()
		return e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", id, "-o", "jsonpath={.metadata.uid}")
	}

	listClusterRuns := func() string {
		GinkgoHelper()
		sandboxUID := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandbox", alice.ID, "-o", "jsonpath={.metadata.uid}")
		Expect(sandboxUID).NotTo(BeEmpty())
		return e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaims",
			"-l", "sandbox.pandoks.com/parent-uid="+sandboxUID, "-o", "jsonpath={.items[*].metadata.name}")
	}

	listToolRuns := func(config string, view workspaceView) []toolRun {
		GinkgoHelper()
		var list struct {
			Runs []toolRun `json:"runs"`
		}
		Expect(json.Unmarshal([]byte(mustSSH(config, view.SSH.Host, "sandbox-run runs")), &list)).To(Succeed())
		return list.Runs
	}

	findKeptRun := func(err error) string {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		match := recoveryRe.FindStringSubmatch(err.Error())
		Expect(match).NotTo(BeNil(), err.Error())
		return match[1]
	}

	expectGreenFrame := func(output string) {
		GinkgoHelper()
		frame, err := runSSH(aliceConfig, alice.SSH.Host, "cat /workspace/"+output)
		Expect(err).NotTo(HaveOccurred())
		red, green, blue, _ := expectPNG32(frame).At(16, 16).RGBA()
		Expect([]uint32{red >> 8, green >> 8, blue >> 8}).To(HaveExactElements(
			BeNumerically("<", 16), BeNumerically(">", 240), BeNumerically("<", 16)))
	}

	setTools := func(tools ...string) {
		GinkgoHelper()
		tools = append([]string{}, tools...)
		view := parseWorkspace(callAs(aliceLogin, "PUT", "/api/workspaces/"+alice.ID+"/tools", map[string]any{"tools": tools}, "200"))
		Expect(view.Tools).To(Equal(tools))
		listed, err := json.Marshal(map[string][]string{"tools": tools})
		Expect(err).NotTo(HaveOccurred())
		Expect(mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run --list")).To(MatchJSON(listed))
	}

	startSleepingBlender := func() string {
		GinkgoHelper()
		run := mustSSH(aliceConfig, alice.SSH.Host, "echo 'import time; time.sleep(600)' | sandbox-run --detach blender")
		Expect(run).To(HavePrefix("run-"))
		return run
	}

	waitForToolRun := func(run, phase string) {
		GinkgoHelper()
		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "sandbox-run status "+run+" | jq -r .phase")
		}).WithTimeout(3 * time.Minute).Should(Equal(phase + "\n"))
	}

	callRunner := func(device personalDevice, method, path, body string) (int, string) {
		GinkgoHelper()
		request, err := http.NewRequest(method, "http://127.0.0.1:"+apiPort+"/api/runner"+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		request.Host = "localhost:18080"
		request.Header.Set("Tailscale-User-Login", device.owner)
		request.Header.Set("Authorization", "Bearer "+device.secret)
		if path == "/register" {
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = response.Body.Close() }()
		content, err := io.ReadAll(response.Body)
		Expect(err).NotTo(HaveOccurred())
		return response.StatusCode, string(content)
	}

	mustCallRunner := func(device personalDevice, method, path, body string, wantStatus int) string {
		GinkgoHelper()
		status, response := callRunner(device, method, path, body)
		Expect(status).To(Equal(wantStatus), "%s %s as %s: %s", method, path, device.owner, response)
		return response
	}

	register := func(owner string, registration map[string]any) personalDevice {
		GinkgoHelper()
		body, err := json.Marshal(registration)
		Expect(err).NotTo(HaveOccurred())
		secret := make([]byte, 32)
		_, err = rand.Read(secret)
		Expect(err).NotTo(HaveOccurred())
		device := personalDevice{owner: owner, secret: hex.EncodeToString(secret)}
		response := mustCallRunner(device, "POST", "/register", string(body), http.StatusCreated)
		var registered deviceView
		Expect(json.Unmarshal([]byte(response), &registered)).To(Succeed())
		Expect(registered.ID).To(MatchRegexp(`^dev-[a-z0-9]{16}$`))
		device.id = registered.ID
		DeferCleanup(func() {
			status, _ := callAPI("DELETE", "/api/devices/"+device.id, nil, "Tailscale-User-Login: "+owner)
			Expect(status).To(BeElementOf("204", "404"))
		})
		return device
	}

	listDevices := func(owner string) []deviceView {
		GinkgoHelper()
		var list struct {
			Devices []deviceView `json:"devices"`
		}
		Expect(json.Unmarshal([]byte(callAs(owner, "GET", "/api/devices", nil, "200")), &list)).To(Succeed())
		return list.Devices
	}

	expectIdle := func(device personalDevice) {
		GinkgoHelper()
		mustCallRunner(device, "POST", "/"+device.id+"/next", "", http.StatusNoContent)
	}

	BeforeAll(func() {
		aliceKey, aliceRotatedKey, bobKey = newKey("alice"), newKey("alice-rotated"), newKey("bob")
		applyWorkspaceAccess(workspaceAccessOverlay)

		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				dumpSandboxDiagnostics()
				for _, deployment := range []string{"workspace-access", "workspace-relay"} {
					logs, err := e2e.Run("", "kubectl", "-n", sandboxSystemNamespace, "logs", "deploy/"+deployment, "--tail=40")
					GinkgoWriter.Printf("\n%s logs:\n%s%v\n", deployment, logs, err)
				}
			}
			for _, view := range []workspaceView{alice, bob, private} {
				if view.ID != "" {
					e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "delete", "sandbox", view.ID, "--ignore-not-found", "--cascade=foreground", "--timeout=90s")
				}
			}
		})
	})

	// A refused SSH channel can end kubectl port-forward, so every spec gets its own.
	BeforeEach(func() {
		apiPort = forwardPort("workspace-access", 8080)
		relayPort = forwardPort("workspace-relay", 2222)
	})

	It("creates workspaces that their owners reach over SSH", func() {
		alice = create(aliceLogin, "e2e-alice", "coding", aliceKey, nil)
		bob = create(bobLogin, "e2e-bob", "web", bobKey, map[string]any{"saveBrowser": true})
		alice, bob = waitForState(aliceLogin, alice.ID, "running"), waitForState(bobLogin, bob.ID, "running")
		aliceConfig, bobConfig = writeSSHConfig(alice, aliceKey), writeSSHConfig(bob, bobKey)

		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, `uname -a | grep -qi gvisor && echo "$(id -u) $HOME"`)
		}).Should(Equal("1000 /home/sandbox\n"))
		Expect(mustSSH(aliceConfig, "-tt", alice.SSH.Host, "tty")).To(HavePrefix("/dev/pts/"))
		Expect(mustSSH(aliceConfig, "-W", "127.0.0.1:2222", alice.SSH.Host)).To(HavePrefix("SSH-2.0-"))
		Eventually(func() (string, error) {
			return runSSH(bobConfig, bob.SSH.Host, "echo reached")
		}).Should(Equal("reached\n"))
	})

	It("exposes the default cluster tools to an agent without assigning any private device", func() {
		for _, view := range []workspaceView{alice, bob} {
			Expect(view.Tools).To(ConsistOf("ardia", "blender", "video-frame"))
			Expect(view.DeviceByTool).To(BeEmpty())
		}
		Expect(mustSSH(aliceConfig, alice.SSH.Host, "codex mcp get compute --json")).To(ContainSubstring("/usr/local/bin/compute-mcp"))
		Expect(mustSSH(aliceConfig, alice.SSH.Host, "claude mcp get compute")).To(MatchRegexp(`(?m)^\s*Status: ✔ Connected$`))
		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "opencode mcp list 2>&1")
		}).WithTimeout(30 * time.Second).Should(MatchRegexp(`compute\s+connected`))
		mustSSH(aliceConfig, alice.SSH.Host, "opencode service stop")

		mustSSH(aliceConfig, alice.SSH.Host, "echo "+greenVideo+" | base64 -d >/workspace/input.mkv")
		run := mustSSH(aliceConfig, alice.SSH.Host, `node --input-type=module <<'EOF'
import {spawn} from 'node:child_process';
import {createInterface} from 'node:readline';
const server = spawn('compute-mcp', [], {stdio: ['pipe', 'pipe', 'inherit']});
const replies = createInterface({input: server.stdout})[Symbol.asyncIterator]();
function send(message) {
  server.stdin.write(JSON.stringify({jsonrpc: '2.0', ...message}) + '\n');
}
async function request(id, method, params) {
  send({id, method, params});
  for (;;) {
    const reply = JSON.parse((await replies.next()).value);
    if (reply.id !== id) continue;
    if (reply.error || reply.result.isError) throw Error(JSON.stringify(reply));
    return reply.result;
  }
}
await request(1, 'initialize', {protocolVersion: '2025-11-25', capabilities: {}, clientInfo: {name: 'agent', version: '1'}});
send({method: 'notifications/initialized'});
const {tools} = await request(2, 'tools/list', {});
if (!tools.some(t => t.name === 'video-frame')) throw Error('missing frame extraction');
const job = await request(3, 'tools/call', {name: 'video-frame', arguments: {input: '/workspace/input.mkv'}});
console.log(job.structuredContent.name);
server.stdin.end();
EOF`)
		Expect(run).To(HavePrefix("run-"))
		waitForToolRun(run, "Succeeded")
		mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf("sandbox-run output %[1]s /workspace/agent.png && sandbox-run delete %[1]s", run))
		expectGreenFrame("agent.png")
		setTools()
		callAs(bobLogin, "PUT", "/api/workspaces/"+bob.ID+"/tools", map[string]any{"tools": []string{}}, "200")
	})

	It("hides a workspace from everyone but its owner", func() {
		status, _ := callAPI("GET", "/api/options", nil)
		Expect(status).To(Equal("401"))
		callAs("mallory@example.com", "GET", "/api/options", nil, "403")
		Expect(callAs(aliceLogin, "GET", "/api/options", nil, "200")).To(ContainSubstring(`"tools":["ardia","blender","video-frame"]`))

		Expect(callAs(aliceLogin, "GET", "/api/workspaces", nil, "200")).To(ContainSubstring(alice.ID))
		Expect(callAs(bobLogin, "GET", "/api/workspaces", nil, "200")).NotTo(ContainSubstring(alice.ID))
		alicePath := "/api/workspaces/" + alice.ID
		callAs(bobLogin, "GET", alicePath, nil, "404")
		callAs(bobLogin, "POST", alicePath+"/suspend", nil, "404")
		callAs(bobLogin, "PUT", alicePath+"/keys", map[string]any{"publicKeys": []string{readPublicKey(bobKey)}}, "404")
		callAs(bobLogin, "PUT", alicePath+"/tools", map[string]any{"tools": []string{"video-frame"}}, "404")
		callAs(bobLogin, "DELETE", alicePath, nil, "404")
		Expect(waitForState(aliceLogin, alice.ID, "running").ID).To(Equal(alice.ID))

		_, err := runSSH(bobConfig, "-W", alice.ID+".sandbox.svc.cluster.local:2222", relayHost)
		Expect(err).To(MatchError(ContainSubstring("administratively prohibited")))
		_, err = runSSH(writeSSHConfig(alice, newKey("stranger")), alice.SSH.Host, "true")
		Expect(err).To(MatchError(ContainSubstring("Permission denied (publickey)")))
	})

	It("isolates managed workspaces, the API and the workspace proxy", func() {
		accessIP := podIP(sandboxSystemNamespace, "app.kubernetes.io/name=workspace-access")
		relayIP := podIP(sandboxSystemNamespace, "app.kubernetes.io/name=workspace-relay")
		managed := func(id string) string {
			return e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", id, "-o", "jsonpath={.status.podIP}")
		}
		aliceIP, bobIP := managed(alice.ID), managed(bob.ID)

		for _, namespace := range []string{"default", sandboxSystemNamespace} {
			peer := uniqueName("e2e-access-peer")
			e2e.MustRun(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: peer
      image: %s
      command: [sleep, infinity]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
`, peer, namespace, workspaceAccessImage), "kubectl", "create", "-f", "-")
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", namespace, "delete", "pod", peer, "--ignore-not-found", "--grace-period=1")
			})
			e2e.MustRun("", "kubectl", "-n", namespace, "wait", "--for=condition=Ready", "pod/"+peer, "--timeout=2m")
			Expect(canConnect(namespace, peer, "kubernetes.default.svc", 443)).To(BeTrue())
			for _, port := range []int{8080, 8081, 8443} {
				Expect(canConnect(namespace, peer, accessIP, port)).To(BeFalse(), "access port %d from %s", port, namespace)
			}
			Expect(canConnect(namespace, peer, relayIP, 2222)).To(BeFalse(), "relay from %s", namespace)
			Expect(canConnect(namespace, peer, aliceIP, 2222)).To(BeFalse(), "workspace from %s", namespace)
		}

		Expect(canConnect(sandboxSystemNamespace, "deploy/workspace-access", accessIP, 8443)).To(BeTrue())
		Expect(canConnect(sandboxSystemNamespace, "deploy/workspace-access", accessIP, 8080)).To(BeFalse(), "plaintext API beyond loopback")

		for _, port := range []int{3129, 8082} {
			Expect(canConnect(sandboxNamespace, alice.ID, gatewayClusterIP, port)).To(BeTrue(), "workspace gateway port %d", port)
		}
		for _, port := range []int{3128, 8080, 8081, 8083} {
			Expect(canConnect(sandboxNamespace, alice.ID, gatewayClusterIP, port)).To(BeFalse(), "gateway port %d", port)
		}
		Expect(canConnect(sandboxNamespace, alice.ID, bobIP, 2222)).To(BeFalse())
		for _, port := range []int{8080, 8443} {
			Expect(canConnect(sandboxNamespace, alice.ID, accessIP, port)).To(BeFalse(), "access port %d", port)
		}
		Expect(canConnect(sandboxNamespace, alice.ID, "1.1.1.1", 443)).To(BeFalse())

		const connectStatus = `curl -s -o /dev/null --max-time 20 -w '%{http_connect}' https://`
		Expect(mustSSH(aliceConfig, alice.SSH.Host, connectStatus+"api.anthropic.com/")).To(Equal("200"))
		Expect(mustSSH(aliceConfig, alice.SSH.Host, connectStatus+"example.com/ || true")).To(Equal("403"))

		Expect(mustSSH(bobConfig, bob.SSH.Host, `timeout 90 node -e '
const { chromium } = require("playwright-core");

(async () => {
  const browser = await chromium.connectOverCDP("http://127.0.0.1:9222");
  const page = await browser.contexts()[0].newPage();
  const response = await page.goto("https://registry.npmjs.org/playwright-core/latest");
  console.log(response.status());
  await page.close();
  await browser.close();
})();'`)).To(Equal("200"))
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "exec", bob.ID, "-c", "ardia", "--", "test", "!", "-e", "/etc/workspace")
		mustSSH(aliceConfig, alice.SSH.Host, "test -s /etc/workspace/ca.crt && test ! -e /etc/workspace/tls.key")

		unmanaged := waitForWorkspace(createWorkspace("coding"))
		for _, port := range []int{3129, 8082, 8083} {
			Expect(canConnect(sandboxNamespace, unmanaged, gatewayClusterIP, port)).To(BeFalse(), "workspace gateway port %d", port)
		}
		Expect(canConnect(sandboxNamespace, unmanaged, aliceIP, 2222)).To(BeFalse())
		for _, port := range []int{8080, 8443} {
			Expect(canConnect(sandboxNamespace, unmanaged, accessIP, port)).To(BeFalse(), "access port %d", port)
		}

		// This job adopts the warm pod because the workspaces above fill the quota.
		jobClaim := uniqueName("e2e-access-job")
		createClaim(jobClaim, 5*time.Minute)
		job := waitForClaimReady(jobClaim)
		Expect(canConnect(sandboxNamespace, job, gatewayClusterIP, 3128)).To(BeTrue())
		Expect(canConnect(sandboxNamespace, job, gatewayClusterIP, 3129)).To(BeFalse())
		status, err := sandboxExec(job, "sh", "-c", connectStatus+"api.anthropic.com/ || true")
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal("403"))
	})

	It("grants and revokes tools without disturbing the workspace", func() {
		notAuthorized := MatchError(ContainSubstring("is not authorized for tool"))
		extractFrame := func(config string, view workspaceView, output string) error {
			_, err := runSSH(config, view.SSH.Host, "sandbox-run video-frame /workspace/clip.mkv /workspace/"+output)
			return err
		}

		podUID := readPodUID(alice.ID)
		for _, workspace := range []struct {
			config string
			view   workspaceView
		}{{aliceConfig, alice}, {bobConfig, bob}} {
			mustSSH(workspace.config, workspace.view.SSH.Host, "echo "+greenVideo+" | base64 -d >/workspace/clip.mkv")
		}

		session := exec.Command("ssh", "-F", aliceConfig+".forwarded", alice.SSH.Host, "cat")
		sessionInput, err := session.StdinPipe()
		Expect(err).NotTo(HaveOccurred())
		sessionOutput, err := session.StdoutPipe()
		Expect(err).NotTo(HaveOccurred())
		Expect(session.Start()).To(Succeed())
		DeferCleanup(func() {
			_ = session.Process.Kill()
			_ = session.Wait()
		})
		sessionReader := bufio.NewReader(sessionOutput)
		expectSessionAlive := func() {
			GinkgoHelper()
			_, err := fmt.Fprintln(sessionInput, "alive")
			Expect(err).NotTo(HaveOccurred())
			Expect(sessionReader.ReadString('\n')).To(Equal("alive\n"))
		}
		expectSessionAlive()

		Expect(waitForState(aliceLogin, alice.ID, "running").Tools).To(BeEmpty())
		Expect(extractFrame(aliceConfig, alice, "denied.png")).To(notAuthorized)

		setTools("blender", "video-frame")
		Expect(extractFrame(bobConfig, bob, "denied.png")).To(notAuthorized)
		blenderRun := startSleepingBlender()
		waitForToolRun(blenderRun, "Running")
		Expect(listClusterRuns()).To(Equal(blenderRun))
		_, err = runSSH(aliceConfig, alice.SSH.Host, "echo pass | sandbox-run --detach blender")
		Expect(err).To(MatchError(ContainSubstring("already has an active or retained run")))
		_, err = runSSH(bobConfig, bob.SSH.Host, "sandbox-run status "+blenderRun)
		Expect(err).To(MatchError(ContainSubstring("run is not owned by")))

		_, err = runSSH(aliceConfig, alice.SSH.Host, "sandbox-run video-frame </workspace/clip.mkv >/dev/full")
		videoRun := findKeptRun(err)
		waitForToolRun(videoRun, "Succeeded")

		setTools("video-frame")
		_, err = runSSH(aliceConfig, alice.SSH.Host, "echo pass | sandbox-run --detach blender")
		Expect(err).To(notAuthorized)
		// The gateway cancels revoked runs once a minute, then the pod gets its 30s grace period.
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "wait", "--for=delete", "sandboxclaim/"+blenderRun, "--timeout=2m")
		waitForWorkerRemoval(blenderRun)

		mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf("sandbox-run output %[1]s /workspace/retained.png && sandbox-run delete %[1]s", videoRun))
		expectGreenFrame("retained.png")
		waitForWorkerRemoval(videoRun)
		Expect(extractFrame(aliceConfig, alice, "direct.png")).To(Succeed())
		expectGreenFrame("direct.png")

		mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run video-frame </workspace/clip.mkv >/tmp/frame.png && rm /tmp/frame.png")
		kept := listToolRuns(aliceConfig, alice)
		Expect(kept).To(HaveLen(1))
		mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf("sandbox-run output %[1]s /workspace/saved.png && sandbox-run delete %[1]s", kept[0].Name))
		expectGreenFrame("saved.png")

		mustSSH(aliceConfig, alice.SSH.Host, "echo "+emptyVideo+" | base64 -d | gunzip >/workspace/empty.avi")
		_, err = runSSH(aliceConfig, alice.SSH.Host, "sandbox-run video-frame /workspace/empty.avi /workspace/empty.png")
		Expect(err).To(MatchError(ContainSubstring("phase=Failed")))
		failedRun := findKeptRun(err)
		Expect(listToolRuns(aliceConfig, alice)).To(ContainElement(toolRun{Name: failedRun, Tool: "video-frame", Phase: "Failed"}))
		Expect(extractFrame(aliceConfig, alice, "blocked.png")).To(MatchError(ContainSubstring("sandbox-run delete " + failedRun)))

		mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run delete "+failedRun)
		Expect(listToolRuns(aliceConfig, alice)).NotTo(ContainElement(HaveField("Tool", "video-frame")))
		waitForWorkerRemoval(failedRun)
		Expect(extractFrame(aliceConfig, alice, "retried.png")).To(Succeed())
		expectGreenFrame("retried.png")

		setTools()
		Expect(extractFrame(aliceConfig, alice, "revoked.png")).To(notAuthorized)

		expectSessionAlive()
		Expect(readPodUID(alice.ID)).To(Equal(podUID))
	})

	It("serves the device runner only to an invited user", func() {
		const path = "/api/downloads/workspace-runner-linux-amd64"
		status, _ := callAPI("GET", path, nil)
		Expect(status).To(Equal("401"))

		status, runner := callAPI("GET", path, nil, "Tailscale-User-Login: "+aliceLogin)
		Expect(status).To(Equal("200"))
		binary, err := elf.NewFile(strings.NewReader(runner))
		Expect(err).NotTo(HaveOccurred())
		Expect(binary.Machine).To(Equal(elf.EM_X86_64))
	})

	It("keeps a personal device and its jobs private to their owner until it is revoked", func() {
		beDenied := And(BeNumerically(">=", 400), BeNumerically("<", 500))
		// curl exits 22 when the gateway refuses a request, while a broken SSH connection exits 255.
		beRefused := MatchError(ContainSubstring("exit status 22"))

		Expect(listClusterRuns()).To(BeEmpty())

		deviceName := uniqueName("e2e-device")
		aliceDevice := register(aliceLogin, map[string]any{"name": deviceName, "tools": []string{"video-frame"}})
		bobDevice := register(bobLogin, map[string]any{"name": uniqueName("e2e-device"), "tools": []string{"video-frame"}})
		expectIdle(aliceDevice)
		aliceView := deviceView{ID: aliceDevice.id, Name: deviceName, Tools: []string{"video-frame"}, Online: true, Slots: 1}
		Expect(listDevices(aliceLogin)).To(ContainElement(aliceView))
		Expect(listDevices(bobLogin)).NotTo(ContainElement(HaveField("ID", aliceDevice.id)))

		deviceByTool := map[string]string{"video-frame": aliceDevice.id}
		binding := map[string]any{"tools": []string{"video-frame"}, "deviceByTool": deviceByTool}
		status, _ := callAPI("PUT", "/api/workspaces/"+bob.ID+"/tools", binding, "Tailscale-User-Login: "+bobLogin)
		Expect(status).To(HavePrefix("4"))
		bobView := waitForState(bobLogin, bob.ID, "running")
		Expect(bobView.Tools).To(BeEmpty())
		Expect(bobView.DeviceByTool).To(BeEmpty())

		stale := waitForState(aliceLogin, alice.ID, "running").ResourceVersion
		Expect(stale).NotTo(BeEmpty())
		callAs(aliceLogin, "PUT", "/api/workspaces/"+alice.ID+"/tools", binding, "200")
		callAs(aliceLogin, "PUT", "/api/workspaces/"+alice.ID+"/tools", map[string]any{"tools": []string{"video-frame"}, "resourceVersion": stale}, "409")
		current := waitForState(aliceLogin, alice.ID, "running")
		Expect(current.DeviceByTool).To(Equal(deviceByTool))
		binding["resourceVersion"] = current.ResourceVersion
		callAs(aliceLogin, "PUT", "/api/workspaces/"+alice.ID+"/tools", binding, "200")

		impostors := []personalDevice{
			{bobLogin, aliceDevice.id, aliceDevice.secret},
			{bobLogin, aliceDevice.id, bobDevice.secret},
			{aliceLogin, aliceDevice.id, bobDevice.secret},
		}
		submitAndClaim := func() string {
			GinkgoHelper()
			expectIdle(aliceDevice)
			run := mustSSH(aliceConfig, alice.SSH.Host, "printf 'alice input' | sandbox-run --detach video-frame")
			Expect(listClusterRuns()).To(BeEmpty())
			expectIdle(bobDevice)
			for _, impostor := range impostors {
				status, _ := callRunner(impostor, "POST", "/"+impostor.id+"/next", "")
				Expect(status).To(beDenied, "claim as %s", impostor.owner)
			}
			job := mustCallRunner(aliceDevice, "POST", "/"+aliceDevice.id+"/next", "", http.StatusOK)
			Expect(job).To(MatchJSON(fmt.Sprintf(`{"name":%q,"tool":"video-frame"}`, run)))
			return run
		}
		expectJobDenied := func(device personalDevice, run string) {
			GinkgoHelper()
			for _, call := range []struct{ method, action, body string }{
				{"POST", "heartbeat", ""}, {"GET", "input", ""}, {"PUT", "output", "forged output"}, {"POST", "fail", ""},
			} {
				status, _ := callRunner(device, call.method, "/"+device.id+"/runs/"+run+"/"+call.action, call.body)
				Expect(status).To(beDenied, "%s as %s", call.action, device.owner)
			}
		}

		run := submitAndClaim()
		for _, impostor := range append(impostors, bobDevice) {
			expectJobDenied(impostor, run)
		}
		runPath := "/" + aliceDevice.id + "/runs/" + run
		mustCallRunner(aliceDevice, "POST", runPath+"/heartbeat", "", http.StatusNoContent)
		Expect(mustCallRunner(aliceDevice, "GET", runPath+"/input", "", http.StatusOK)).To(Equal("alice input"))
		mustCallRunner(aliceDevice, "PUT", runPath+"/output", "alice output", http.StatusNoContent)
		waitForToolRun(run, "Succeeded")
		for _, command := range []string{"status", "output", "delete"} {
			_, err := runSSH(bobConfig, bob.SSH.Host, "sandbox-run "+command+" "+run)
			Expect(err).To(beRefused, command)
		}
		Expect(mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf(
			"sandbox-run output %[1]s /workspace/device.out && cat /workspace/device.out && sandbox-run delete %[1]s", run))).To(Equal("alice output"))

		callAs(bobLogin, "DELETE", "/api/devices/"+aliceDevice.id, nil, "404")
		run = submitAndClaim()
		callAs(aliceLogin, "DELETE", "/api/devices/"+aliceDevice.id, nil, "204")
		Expect(listDevices(aliceLogin)).NotTo(ContainElement(HaveField("ID", aliceDevice.id)))
		nextStatus, _ := callRunner(aliceDevice, "POST", "/"+aliceDevice.id+"/next", "")
		Expect(nextStatus).To(beDenied)
		expectJobDenied(aliceDevice, run)

		// Revocation may already have removed the run; a retained one would refuse the next submission by itself.
		_, _ = runSSH(aliceConfig, alice.SSH.Host, "sandbox-run delete "+run)
		Expect(waitForState(aliceLogin, alice.ID, "running").DeviceByTool).To(Equal(deviceByTool))
		_, err := runSSH(aliceConfig, alice.SSH.Host, "sandbox-run --detach video-frame /workspace/clip.mkv")
		Expect(err).To(And(beRefused, Not(MatchError(ContainSubstring("active or retained run")))))
		Expect(listClusterRuns()).To(BeEmpty())

		setTools("video-frame")
		clusterRun := mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run --detach video-frame /workspace/clip.mkv")
		Expect(listClusterRuns()).To(Equal(clusterRun))
		mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run delete "+clusterRun)
		waitForWorkerRemoval(clusterRun)
		setTools()
	})

	It("pools only the owner's opted-in devices and reaches the cluster only when the owner allows it", func() {
		tools := []string{"blender", "video-frame"}
		cheapName := uniqueName("e2e-cheap")
		cheap := register(aliceLogin, map[string]any{"name": cheapName, "tools": tools, "slots": 2})
		costly := register(aliceLogin, map[string]any{"name": uniqueName("e2e-costly"), "tools": tools})
		bobDevice := register(bobLogin, map[string]any{"name": uniqueName("e2e-bob"), "tools": tools})

		setPool := func(device personalDevice, pooled bool, costPerHour int) {
			GinkgoHelper()
			callAs(device.owner, "PUT", "/api/devices/"+device.id, map[string]any{"pooled": pooled, "costPerHour": costPerHour}, "204")
		}
		routeVideo := func(route string) {
			GinkgoHelper()
			callAs(aliceLogin, "PUT", "/api/workspaces/"+alice.ID+"/tools", map[string]any{
				"tools": tools, "deviceByTool": map[string]string{"blender": "devices", "video-frame": route},
			}, "200")
		}
		// Polling keeps every device online and proves that no earlier job was queued on the wrong one.
		submit := func(tool, input string) (string, error) {
			GinkgoHelper()
			for _, device := range []personalDevice{cheap, costly, bobDevice} {
				expectIdle(device)
			}
			run, err := runSSH(aliceConfig, alice.SSH.Host, "sandbox-run --detach "+tool+" "+input)
			return strings.TrimSpace(run), err
		}
		submitTo := func(device personalDevice, tool, input string) string {
			GinkgoHelper()
			run, err := submit(tool, input)
			Expect(err).NotTo(HaveOccurred())
			Expect(mustCallRunner(device, "POST", "/"+device.id+"/next", "", http.StatusOK)).To(
				MatchJSON(fmt.Sprintf(`{"name":%q,"tool":%q}`, run, tool)))
			return run
		}
		runPath := func(device personalDevice, run string) string { return "/" + device.id + "/runs/" + run }

		callAs(bobLogin, "PUT", "/api/devices/"+cheap.id, map[string]any{"pooled": true, "costPerHour": 1}, "404")
		cheapView := deviceView{ID: cheap.id, Name: cheapName, Tools: tools, Slots: 2}
		Expect(listDevices(aliceLogin)).To(ContainElement(cheapView))
		setPool(cheap, true, 10)
		setPool(costly, true, 20)
		setPool(bobDevice, true, 0)

		mustSSH(aliceConfig, alice.SSH.Host, "printf BLENDER >/workspace/scene.blend")
		routeVideo("devices")
		videoRun := submitTo(cheap, "video-frame", "/workspace/clip.mkv")
		setPool(cheap, false, 10)
		// The opted-out device is cheaper and still has a free slot.
		blenderRun := submitTo(costly, "blender", "/workspace/scene.blend")
		cheapView.Online, cheapView.CostPerHour, cheapView.Busy = true, 10, 1
		Expect(listDevices(aliceLogin)).To(ContainElement(cheapView))
		Expect(listToolRuns(aliceConfig, alice)).To(ConsistOf(
			toolRun{Name: videoRun, Tool: "video-frame", Phase: "Running", Target: cheap.id},
			toolRun{Name: blenderRun, Tool: "blender", Phase: "Running", Target: costly.id}))

		mustCallRunner(cheap, "POST", runPath(cheap, videoRun)+"/heartbeat", "", http.StatusNoContent)
		mustCallRunner(cheap, "PUT", runPath(cheap, videoRun)+"/output", "drained output", http.StatusNoContent)
		Expect(mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf(
			"sandbox-run output %[1]s /workspace/drained.out && cat /workspace/drained.out && sandbox-run delete %[1]s", videoRun))).To(Equal("drained output"))

		mustCallRunner(costly, "POST", runPath(costly, blenderRun)+"/heartbeat", "", http.StatusNoContent)
		_, err := submit("video-frame", "/workspace/clip.mkv")
		Expect(err).To(And(MatchError(ContainSubstring("exit status 22")), Not(MatchError(ContainSubstring("active or retained run")))))
		Expect(listClusterRuns()).To(BeEmpty())

		routeVideo("devices-or-cluster")
		clusterRun, err := submit("video-frame", "/workspace/clip.mkv")
		Expect(err).NotTo(HaveOccurred())
		Expect(listClusterRuns()).To(Equal(clusterRun))
		mustCallRunner(costly, "PUT", runPath(costly, blenderRun)+"/output", "render", http.StatusNoContent)
		mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run delete "+blenderRun)
		waitForToolRun(clusterRun, "Succeeded")
		Expect(mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run status "+clusterRun+" | jq -r .target")).To(Equal("cluster"))
		mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf("sandbox-run output %[1]s /workspace/fallback.png && sandbox-run delete %[1]s", clusterRun))
		expectGreenFrame("fallback.png")
		waitForWorkerRemoval(clusterRun)

		preferredRun := submitTo(costly, "video-frame", "/workspace/clip.mkv")
		mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run delete "+preferredRun)

		routeVideo(cheap.id)
		submitTo(cheap, "video-frame", "/workspace/clip.mkv")
		Expect(listClusterRuns()).To(BeEmpty())
		setTools()
	})

	It("shares one on-demand desktop between the agent and an SSH viewer", func() {
		const vncSocket = "/tmp/display/vnc.sock"
		expectOnlySSHListening := func() {
			GinkgoHelper()
			Expect(mustSSH(aliceConfig, alice.SSH.Host,
				`awk '$4 == "0A" { sub(/.*:/, "", $2); if (!seen[$2]++) print $2 }' /proc/net/tcp /proc/net/tcp6`)).To(Equal(fmt.Sprintf("%04X", 2222)))
		}
		readPointer := func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "DISPLAY=:1 xdotool getmouselocation")
		}
		checkNoDisplay := func() error {
			_, err := runSSH(aliceConfig, alice.SSH.Host, "! DISPLAY=:1 xdotool getmouselocation")
			return err
		}

		attachViewer := func() (net.Conn, func()) {
			GinkgoHelper()
			viewer, detach := dialVNC(aliceConfig, alice, vncSocket)
			for _, step := range []struct{ receive, send string }{
				{"RFB 003.008\n", "RFB 003.008\n"},
				{"\x01\x01", "\x01"},         // Only security type None is offered.
				{"\x00\x00\x00\x00", "\x01"}, // Accepted; ask for a shared session.
				{"\x05\x00\x03\x20", ""},     // 1280x800.
			} {
				received := make([]byte, len(step.receive))
				_, err := io.ReadFull(viewer, received)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(received)).To(Equal(step.receive))
				_, err = io.WriteString(viewer, step.send)
				Expect(err).NotTo(HaveOccurred())
			}
			return viewer, detach
		}
		movePointer := func(viewer net.Conn, x, y uint16) {
			GinkgoHelper()
			_, err := viewer.Write([]byte{5, 0, byte(x >> 8), byte(x), byte(y >> 8), byte(y)})
			Expect(err).NotTo(HaveOccurred())
			Eventually(readPointer).Should(HavePrefix(fmt.Sprintf("x:%d y:%d ", x, y)))
		}

		expectOnlySSHListening()
		Expect(checkNoDisplay()).To(Succeed())
		mustSSH(aliceConfig, alice.SSH.Host, "test ! -e "+vncSocket)

		stalePID := mustSSH(aliceConfig, alice.SSH.Host,
			"install -d -m 700 /tmp/display && { tail -f /dev/null "+vncSocket+" >/dev/null 2>&1 & echo $! | tee /tmp/display/xvnc.pid; }")
		mustSSH(aliceConfig, alice.SSH.Host, "workspace-display stop && workspace-display start && kill "+stalePID)
		Expect(mustSSH(aliceConfig, alice.SSH.Host, "stat -c '%a %F' "+vncSocket)).To(Equal("600 socket"))
		expectOnlySSHListening()
		viewer, detach := attachViewer()
		movePointer(viewer, 200, 100)
		detach()

		mustSSH(aliceConfig, alice.SSH.Host, "DISPLAY=:1 xdotool mousemove 300 400 && workspace-display start")
		mustSSH(aliceConfig, alice.SSH.Host,
			`ln -s "$(command -v Xtigervnc)" /tmp/display/Xtigervnc && PATH="/tmp/display:$PATH" workspace-display start`)
		screenshot, err := runSSH(aliceConfig, alice.SSH.Host, "DISPLAY=:1 scrot /tmp/desktop.png && cat /tmp/desktop.png")
		Expect(err).NotTo(HaveOccurred())
		screen, err := png.DecodeConfig(strings.NewReader(screenshot))
		Expect(err).NotTo(HaveOccurred())
		Expect([]int{screen.Width, screen.Height}).To(Equal([]int{1280, 800}))

		viewer, _ = attachViewer()
		Expect(readPointer()).To(HavePrefix("x:300 y:400 "))
		movePointer(viewer, 640, 500)

		mustSSH(aliceConfig, alice.SSH.Host, "workspace-display stop")
		Eventually(checkNoDisplay).Should(Succeed())
		_, err = io.Copy(io.Discard, viewer)
		Expect(err).NotTo(HaveOccurred())
	})

	It("saves only an opted-in browser and keeps every other one private", func() {
		const (
			signedOut = `{"cookie":"","cart":null}`
			signedIn  = `{"cookie":"session=synthetic","cart":"synthetic"}`
		)
		// Prints what the shop sees on arrival, then after signing in.
		visitShop := func(config string, view workspaceView, steps string) []string {
			GinkgoHelper()
			return strings.Split(mustSSH(config, view.SSH.Host, "timeout 90 node - "+steps+` <<'EOF'
const http = require('node:http');
const { chromium } = require('playwright-core');

const shop = 'http://127.0.0.1:3000';
const server = http.createServer((request, response) => {
  if (request.url === '/login') response.setHeader('set-cookie', 'session=synthetic; Path=/; Max-Age=86400; HttpOnly');
  response.setHeader('content-type', 'text/html').end(request.headers.cookie);
});
server.listen(3000, '127.0.0.1', async () => {
  const browser = await chromium.connectOverCDP('http://127.0.0.1:9222');
  const page = await browser.contexts()[0].newPage();
  const report = async () => {
    await page.goto(shop);
    console.log(JSON.stringify({ cookie: await page.innerText('body'), cart: await page.evaluate(() => localStorage.getItem('cart')) }));
  };
  await report();
  if (process.argv.includes('login')) {
    await page.goto(shop + '/login');
    await page.evaluate(() => localStorage.setItem('cart', 'synthetic'));
    await report();
  }
  if (process.argv.includes('download')) {
    await page.setContent('<a href="data:text/plain,private-receipt" download="receipt.txt">Receipt</a>');
    const session = await browser.newBrowserCDPSession();
    for (const downloadPath of [null, '/tmp/custom']) {
      if (downloadPath) await session.send('Browser.setDownloadBehavior', { behavior: 'allowAndName', downloadPath, eventsEnabled: true });
      const [download] = await Promise.all([page.waitForEvent('download'), page.click('a')]);
      const failure = await download.failure();
      if (failure) throw new Error(failure);
    }
  }
  await page.close();
  if (process.argv.includes('quit')) {
    const session = await browser.newBrowserCDPSession();
    await session.send('Browser.close').catch(() => {});
  }
  process.exit();
});
EOF`), "\n")
		}
		waitForSSH := func(config string, view workspaceView) {
			GinkgoHelper()
			Eventually(func() (string, error) {
				return runSSH(config, view.SSH.Host, "echo reached")
			}).Should(Equal("reached\n"))
		}
		expectViewerOnlyOverSSH := func(config string, view workspaceView) {
			GinkgoHelper()
			Expect(mustSSH(config, view.SSH.Host,
				`awk '$4 == "0A" && $2 !~ /^(0100007F|0+1000000):/ { sub(/.*:/, "", $2); if (!seen[$2]++) print $2 }' /proc/net/tcp /proc/net/tcp6`)).To(Equal(fmt.Sprintf("%04X", 2222)))
			viewer, detach := dialVNC(config, view, "127.0.0.1:5902")
			defer detach()
			banner := make([]byte, len("RFB 003.008\n"))
			_, err := io.ReadFull(viewer, banner)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(banner)).To(Equal("RFB 003.008\n"))
		}

		Expect(waitForState(bobLogin, bob.ID, "running").SaveBrowser).To(BeTrue())
		mustSSH(bobConfig, bob.SSH.Host, "test ! -e /var/lib/ardia")
		Expect(visitShop(bobConfig, bob, "login")).To(Equal([]string{signedOut, signedIn}))

		// The quota has no room for a second web workspace until this one is suspended.
		callAs(bobLogin, "POST", "/api/workspaces/"+bob.ID+"/suspend", nil, "200")
		waitForState(bobLogin, bob.ID, "suspended")

		privateKey := newKey("private")
		private = create(aliceLogin, "e2e-private", "web", privateKey, nil)
		private = waitForState(aliceLogin, private.ID, "running")
		Expect(private.SaveBrowser).To(BeFalse())
		Expect(e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pvc", "ardia-profile-"+private.ID, "--ignore-not-found", "-o", "name")).To(BeEmpty())
		privateConfig := writeSSHConfig(private, privateKey)
		waitForSSH(privateConfig, private)
		Expect(visitShop(privateConfig, private, "login download")).To(Equal([]string{signedOut, signedIn}))
		receipts := func() string {
			GinkgoHelper()
			return e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "exec", private.ID, "-c", "ardia", "--",
				"find", "/tmp", "-mindepth", "1",
				"!", "-path", "/tmp/playwright-artifacts-*", "!", "-path", "/tmp/custom", "!", "-path", "/tmp/custom/*", "-prune",
				"-o", "-type", "f", "-exec", "grep", "-lx", "private-receipt", "{}", ";")
		}
		Expect(strings.Fields(receipts())).To(ConsistOf(HavePrefix("/tmp/playwright-artifacts-"), HavePrefix("/tmp/custom/")))
		Expect(visitShop(privateConfig, private, "quit")).To(Equal([]string{signedIn}))
		Eventually(func() (string, error) {
			return e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "pod", private.ID, "-o",
				`jsonpath={range .status.containerStatuses[?(@.name=="ardia")]}{.restartCount} {.ready}{end}`)
		}).WithTimeout(2 * time.Minute).Should(Equal("1 true"))
		Expect(receipts()).To(BeEmpty())
		Expect(visitShop(privateConfig, private, "")).To(Equal([]string{signedOut}))
		expectViewerOnlyOverSSH(privateConfig, private)

		callAs(aliceLogin, "DELETE", "/api/workspaces/"+private.ID, nil, "204")
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "wait", "--for=delete", "--timeout=2m",
			"pod/"+private.ID, "pvc/home-"+private.ID, "pvc/workspace-"+private.ID)

		callAs(bobLogin, "POST", "/api/workspaces/"+bob.ID+"/resume", nil, "200")
		waitForState(bobLogin, bob.ID, "running")
		waitForSSH(bobConfig, bob)
		Expect(visitShop(bobConfig, bob, "")).To(Equal([]string{signedIn}))
		expectViewerOnlyOverSSH(bobConfig, bob)
	})

	It("runs Claude Code in a project and offers it to T3", func() {
		mustSSH(aliceConfig, alice.SSH.Host, `set -eu
git init -q /workspace/claude
cd /workspace/claude
claude mcp add --scope project probe -- true
jq -e .mcpServers.probe .mcp.json
t3 serve --host 127.0.0.1 --port 3773 "${PWD}" >/tmp/t3.log 2>&1 &
t3_pid=$!
timeout 90 sh -c 'until jq -e .installed ~/.t3/caches/claudeAgent.json; do sleep 1; done' >/dev/null 2>&1
kill "${t3_pid}"`)
	})

	It("replaces a key in the running pod without changing its host key", func() {
		podUID, retiredConfig := readPodUID(alice.ID), aliceConfig
		aliceConfig = writeSSHConfig(alice, aliceRotatedKey)
		publicKey := readPublicKey(aliceRotatedKey)

		callAs(aliceLogin, "PUT", "/api/workspaces/"+alice.ID+"/keys", map[string]any{"publicKeys": []string{publicKey}}, "200")
		_, err := runSSH(retiredConfig, alice.SSH.Host, "true")
		Expect(err).To(MatchError(ContainSubstring("Permission denied (publickey)")))

		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "cat /etc/workspace/authorized_keys")
		}).WithTimeout(3 * time.Minute).Should(Equal(strings.Join(strings.Fields(publicKey)[:2], " ") + "\n"))
		Expect(readPodUID(alice.ID)).To(Equal(podUID))
		Expect(waitForState(aliceLogin, alice.ID, "running").SSH).To(Equal(alice.SSH))
	})

	It("recovers an interrupted run from a replacement pod only for its owner", func() {
		setTools("blender")
		mustSSH(aliceConfig, alice.SSH.Host,
			`echo 'import os, time; time.sleep(40); open(os.environ["RUN_OUTPUT"], "w").write("recovered")' >/workspace/slow.py`)
		_, err := runSSH(aliceConfig, alice.SSH.Host, "timeout -s HUP 10 sandbox-run blender /workspace/slow.py /workspace/slow.txt")
		Expect(err).To(MatchError(ContainSubstring("exit status 124")))
		kept := listToolRuns(aliceConfig, alice)
		Expect(kept).To(HaveLen(1))
		Expect(kept[0].Tool).To(Equal("blender"))
		run := kept[0].Name
		waitForToolRun(run, "Running")
		podUID := readPodUID(alice.ID)
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "delete", "pod", alice.ID)
		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "echo reached")
		}).WithTimeout(3 * time.Minute).Should(Equal("reached\n"))
		Expect(readPodUID(alice.ID)).NotTo(Equal(podUID))

		waitForToolRun(run, "Succeeded")

		// Exercise recovery after the controller has reaped the worker.
		e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", run, "--ignore-not-found")
		waitForWorkerRemoval(run)

		Expect(listToolRuns(aliceConfig, alice)).To(ConsistOf(toolRun{Name: run, Tool: "blender", Phase: "Succeeded"}))
		Expect(listToolRuns(bobConfig, bob)).To(BeEmpty())
		for _, command := range []string{"output", "delete"} {
			_, err := runSSH(bobConfig, bob.SSH.Host, "sandbox-run "+command+" "+run)
			Expect(err).To(MatchError(ContainSubstring("exit status 22")), command)
		}

		Expect(mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf(
			"sandbox-run output %[1]s /workspace/slow.txt && cat /workspace/slow.txt && sandbox-run delete %[1]s", run))).To(Equal("recovered"))
		Expect(listToolRuns(aliceConfig, alice)).To(BeEmpty())
	})

	It("keeps files, finished results and the pinned host key across suspension, which ends active runs", func() {
		setTools("blender", "video-frame")
		videoRun := mustSSH(aliceConfig, alice.SSH.Host, "sandbox-run --detach video-frame /workspace/clip.mkv")
		waitForToolRun(videoRun, "Succeeded")
		blenderRun := startSleepingBlender()
		waitForToolRun(blenderRun, "Running")
		mustSSH(aliceConfig, alice.SSH.Host, "echo project >/workspace/kept && echo login >/home/sandbox/kept")

		callAs(aliceLogin, "POST", "/api/workspaces/"+alice.ID+"/suspend", nil, "200")
		waitForState(aliceLogin, alice.ID, "suspended")
		Expect(e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", alice.ID, "--ignore-not-found", "-o", "name")).To(BeEmpty())

		callAs(aliceLogin, "POST", "/api/workspaces/"+alice.ID+"/resume", nil, "200")
		Expect(waitForState(aliceLogin, alice.ID, "running").SSH).To(Equal(alice.SSH))
		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "cat /workspace/kept /home/sandbox/kept")
		}).Should(Equal("project\nlogin\n"))
		waitForWorkerRemoval(blenderRun)

		Expect(listToolRuns(aliceConfig, alice)).To(ContainElement(toolRun{Name: videoRun, Tool: "video-frame", Phase: "Succeeded"}))
		mustSSH(aliceConfig, alice.SSH.Host, fmt.Sprintf("sandbox-run output %[1]s /workspace/resumed.png && sandbox-run delete %[1]s", videoRun))
		expectGreenFrame("resumed.png")
	})

	It("disconnects a user removed from users.txt and keeps the others", func() {
		overlayPath, err := filepath.Abs(workspaceAccessOverlay)
		Expect(err).NotTo(HaveOccurred())
		directory, err := filepath.EvalSymlinks(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		relativeOverlay, err := filepath.Rel(directory, overlayPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(directory, "kustomization.yaml"), []byte(fmt.Sprintf(`resources:
  - %s
configMapGenerator:
  - name: workspace-users
    namespace: %s
    behavior: replace
    literals:
      - users.txt=%s
`, relativeOverlay, sandboxSystemNamespace, aliceLogin)), 0o600)).To(Succeed())

		mustSSH(bobConfig, bob.SSH.Host, "true")
		session := exec.Command("ssh", "-F", bobConfig+".forwarded", bob.SSH.Host, "touch /tmp/session && sleep 600")
		Expect(session.Start()).To(Succeed())
		DeferCleanup(func() { _ = session.Process.Kill() })
		sessionEnded := make(chan error, 1)
		go func() { sessionEnded <- session.Wait() }()
		Eventually(func() error {
			_, err := sandboxExec(bob.ID, "test", "-e", "/tmp/session")
			return err
		}).Should(Succeed())
		Expect(sessionEnded).NotTo(Receive())

		rendered := applyWorkspaceAccess(directory)
		DeferCleanup(func() {
			applyWorkspaceAccess(workspaceAccessOverlay)
			e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "delete", "configmap", usersConfigRe.FindString(rendered))
		})
		Eventually(sessionEnded).Should(Receive(MatchError(ContainSubstring("exit status 255"))))

		apiPort, relayPort = forwardPort("workspace-access", 8080), forwardPort("workspace-relay", 2222)
		Eventually(func() (string, error) {
			return runSSH(aliceConfig, alice.SSH.Host, "echo reached")
		}).Should(Equal("reached\n"))
		_, err = runSSH(bobConfig, bob.SSH.Host, "true")
		Expect(err).To(MatchError(ContainSubstring("Permission denied (publickey)")))
		callAs(bobLogin, "GET", "/api/workspaces", nil, "403")
	})

	It("deletes everything a workspace owned", func() {
		expectDeleted := func(user, id string, claimNames ...string) {
			GinkgoHelper()
			var claims []string
			for _, name := range claimNames {
				claims = append(claims, "pvc/"+name+"-"+id)
			}
			owned := append([]string{"-n", sandboxNamespace, "get", "-o", "name", "sandbox/" + id, "pod/" + id, "secret/" + id, "service/" + id}, claims...)
			e2e.MustRun("", "kubectl", owned...)
			volumes := strings.Fields(e2e.MustRun("", "kubectl", append([]string{"-n", sandboxNamespace, "get", "-o", "jsonpath={.items[*].spec.volumeName}"}, claims...)...))
			Expect(volumes).To(HaveLen(len(claims)))

			callAs(user, "DELETE", "/api/workspaces/"+id, nil, "204")
			Eventually(func(g Gomega) {
				for _, arguments := range [][]string{owned, append([]string{"get", "-o", "name", "pv"}, volumes...)} {
					remaining, err := e2e.Run("", "kubectl", append(arguments, "--ignore-not-found")...)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(remaining).To(BeEmpty())
				}
			}).WithTimeout(2 * time.Minute).Should(Succeed())
		}

		expectDeleted(aliceLogin, alice.ID, "home", "workspace")
		callAs(aliceLogin, "GET", "/api/workspaces/"+alice.ID, nil, "404")
		_, err := runSSH(aliceConfig, alice.SSH.Host, "true")
		Expect(err).To(MatchError(ContainSubstring("Permission denied (publickey)")))
		Expect(mustSSH(bobConfig, bob.SSH.Host, "echo reached")).To(Equal("reached"))
		expectDeleted(bobLogin, bob.ID, "home", "workspace", "ardia-profile")
	})

	It("runs Claude Code on the Blender image", func() {
		key := newKey("blender")
		private = create(aliceLogin, "e2e-blender", "blender", key, nil)
		private = waitForState(aliceLogin, private.ID, "running")
		config := writeSSHConfig(private, key)
		Eventually(func() (string, error) {
			return runSSH(config, private.SSH.Host, "echo reached")
		}).Should(Equal("reached\n"))
		mustSSH(config, private.SSH.Host, "claude --version")
	})
})

var _ = Describe("Internal TLS", Label("sandbox", "workspace", "jobs"), Serial, func() {
	It("refuses plaintext and callers without an identity on every API", func() {
		applyWorkspaceAccess(workspaceAccessOverlay)
		roots := x509.NewCertPool()
		Expect(roots.AppendCertsFromPEM([]byte(readInternalCA()))).To(BeTrue())

		// A listener that drops a connection can end kubectl port-forward, so every request gets its own.
		get := func(scheme, deployment string, port int, serverName, path string) int {
			GinkgoHelper()
			request, err := http.NewRequest(http.MethodGet, scheme+"://127.0.0.1:"+forwardPort(deployment, port)+path, nil)
			Expect(err).NotTo(HaveOccurred())
			request.Host = "localhost:18080"
			client := &http.Client{
				Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: serverName}, DisableKeepAlives: true},
				Timeout:   30 * time.Second,
			}
			response, err := client.Do(request)
			Expect(err).NotTo(HaveOccurred(), "%s to %s port %d", scheme, deployment, port)
			defer func() { _ = response.Body.Close() }()
			return response.StatusCode
		}

		const accessName = "workspace-access.sandbox-system.svc.cluster.local"
		for _, api := range []struct {
			deployment string
			port       int
			serverName string
			path       string
			refusal    int
		}{
			{"sandbox-gateway", 8080, gatewayClusterIP, "/v1/tools", http.StatusUnauthorized},
			{"sandbox-gateway", 8081, gatewayClusterIP, "/input", http.StatusUnauthorized},
			{"sandbox-gateway", 8082, gatewayClusterIP, "/v1/tools", http.StatusUnauthorized},
			{"workspace-access", 8443, accessName, "/api/options", http.StatusUnauthorized},
			{"workspace-access", 8081, accessName, "/authorized-keys", http.StatusConflict},
		} {
			Expect(get("https", api.deployment, api.port, api.serverName, api.path)).To(Equal(api.refusal), "%s port %d", api.deployment, api.port)
			Expect(get("http", api.deployment, api.port, api.serverName, api.path)).To(Equal(http.StatusBadRequest), "%s port %d", api.deployment, api.port)
		}

		Expect(get("http", "sandbox-gateway", 8083, gatewayClusterIP, "/api/devices")).To(Equal(http.StatusBadRequest))
		connection, err := tls.Dial("tcp", "127.0.0.1:"+forwardPort("sandbox-gateway", 8083), &tls.Config{RootCAs: roots, ServerName: gatewayClusterIP})
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = connection.Close() }()
		Expect(connection.SetReadDeadline(time.Now().Add(30 * time.Second))).To(Succeed())
		// TLS 1.3 reports a missing client certificate only on the first read.
		_, err = connection.Read(make([]byte, 1))
		Expect(err).To(MatchError(ContainSubstring("certificate required")))
	})
})
