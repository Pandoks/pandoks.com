package sandbox_test

import (
	"bytes"
	"crypto/rand"
	"e2e"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	sandboxNamespace       = "sandbox"
	sandboxSystemNamespace = "sandbox-system"
	gatewayClusterIP       = "10.43.0.50"
	blenderScene           = `import os
import bpy

scene = bpy.context.scene
scene.render.engine = "CYCLES"
scene.cycles.device = "CPU"
scene.cycles.samples = 1
scene.cycles.use_denoising = False
scene.render.resolution_x = 32
scene.render.resolution_y = 32
scene.render.resolution_percentage = 100
scene.render.image_settings.file_format = "PNG"
scene.render.filepath = os.environ["RUN_OUTPUT"]
`
	blenderCyclesRenderScript = blenderScene + "bpy.ops.render.render(write_still=True)\n"
)

type cliStatus struct {
	Name      string  `json:"name"`
	Pod       *string `json:"pod"`
	Phase     string  `json:"phase"`
	ExitCode  *int    `json:"exitCode"`
	Reason    *string `json:"reason"`
	Message   *string `json:"message"`
	ExpiresAt *string `json:"expiresAt"`
}

type runStatus struct {
	Phase    string `json:"phase"`
	ExitCode *int   `json:"exitCode"`
	Reason   string `json:"reason"`
}

func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%s", prefix, strings.ToLower(rand.Text()[:6]))
}

func dumpSandboxDiagnostics() {
	for _, kubectlArguments := range [][]string{
		{"-n", sandboxNamespace, "get", "sandboxwarmpools,sandboxclaims,sandboxes,pods", "-o", "wide"},
		{"-n", sandboxNamespace, "get", "events", "--sort-by=.lastTimestamp"},
		{"-n", sandboxSystemNamespace, "get", "deployments,services,pods,networkpolicies", "-o", "wide"},
		{"-n", sandboxSystemNamespace, "logs", "deploy/sandbox-gateway", "--tail=40"},
		{"-n", "agent-sandbox-system", "logs", "deploy/agent-sandbox-controller", "--tail=40"},
	} {
		output, err := e2e.Run("", "kubectl", kubectlArguments...)
		GinkgoWriter.Printf("\n$ kubectl %s\n%s%v\n", strings.Join(kubectlArguments, " "), output, err)
	}
}

func createClaim(claimName string, ttl time.Duration) time.Time {
	GinkgoHelper()
	shutdownTime := time.Now().UTC().Add(ttl).Truncate(time.Second)
	manifest := fmt.Sprintf(`apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: %s
  namespace: %s
spec:
  warmPoolRef:
    name: sandbox
  lifecycle:
    shutdownTime: %q
    shutdownPolicy: Delete
`, claimName, sandboxNamespace, shutdownTime.Format(time.RFC3339))
	e2e.MustRun(manifest, "kubectl", "create", "-f", "-")
	DeferCleanup(func() {
		if CurrentSpecReport().Failed() {
			dumpSandboxDiagnostics()
		}
		_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
	})
	return shutdownTime
}

func waitForClaimReady(claimName string) string {
	GinkgoHelper()
	var sandboxName string
	Eventually(func(g Gomega) {
		readyStatus, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName,
			"-o", `jsonpath={.status.conditions[?(@.type=="Ready")].status}`)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(readyStatus)).To(Equal("True"))

		nameOutput, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName,
			"-o", "jsonpath={.status.sandbox.name}")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(nameOutput)).NotTo(BeEmpty())
		sandboxName = strings.TrimSpace(nameOutput)
	}).WithTimeout(2 * time.Minute).Should(Succeed())
	return sandboxName
}

// readInternalCA returns the public certificate that sandbox pods mount, never the Secret's unused key.
func readInternalCA() string {
	GinkgoHelper()
	return e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "secret", "sandbox-gateway-ca",
		"-o", `go-template={{index .data "ca.crt" | base64decode}}`)
}

func warmPoolPodNames() ([]string, error) {
	output, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxes",
		"-l", "agents.x-k8s.io/warm-pool-sandbox",
		"-o", "jsonpath={.items[*].metadata.name}")
	return strings.Fields(output), err
}

func sandboxExec(podName string, command ...string) (string, error) {
	arguments := append([]string{"-n", sandboxNamespace, "exec", podName, "-c", "sandbox", "--"}, command...)
	return e2e.Run("", "kubectl", arguments...)
}

func claimNames() ([]string, error) {
	output, err := e2e.Run("", "kubectl", "-n", sandboxNamespace,
		"get", "sandboxclaims", "-o", "jsonpath={.items[*].metadata.name}")
	return strings.Fields(output), err
}

func runCLI(stdin string, arguments ...string) (string, error) {
	command := exec.Command("../../../scripts/cluster/main.sh", append([]string{"sandbox"}, arguments...)...)
	command.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	command.Stderr = &stderr
	stdout, err := command.Output()
	if err != nil {
		return string(stdout), fmt.Errorf("%v\n%s", err, stderr.String())
	}
	return string(stdout), nil
}

func readStatus(claimName string) (cliStatus, error) {
	output, err := runCLI("", "local", "status", claimName)
	if err != nil {
		return cliStatus{}, err
	}
	var status cliStatus
	if err := json.Unmarshal([]byte(output), &status); err != nil {
		return cliStatus{}, fmt.Errorf("parse status json %q: %v", output, err)
	}
	return status, nil
}

func readRunStatus(parentClaim, childRun string) (runStatus, error) {
	output, err := runCLI("", "local", "exec", parentClaim, "--", "sandbox-run", "status", childRun)
	if err != nil {
		return runStatus{}, err
	}
	var status runStatus
	if err := json.Unmarshal([]byte(output), &status); err != nil {
		return runStatus{}, fmt.Errorf("parse run status json %q: %v", output, err)
	}
	return status, nil
}

func waitForRun(parent, child, phase string) runStatus {
	GinkgoHelper()
	var status runStatus
	Eventually(func(g Gomega) error {
		var err error
		status, err = readRunStatus(parent, child)
		g.Expect(err).NotTo(HaveOccurred())
		if (status.Phase == "Failed" || status.Phase == "Succeeded") && status.Phase != phase {
			logs, _ := runCLI("", "local", "logs", child)
			return StopTrying(fmt.Sprintf("unexpected %s for %s: %s\n%s", status.Phase, child, status.Reason, logs))
		}
		g.Expect(status.Phase).To(Equal(phase))
		return nil
	}).WithTimeout(3 * time.Minute).Should(Succeed())
	return status
}

func waitForWorkerRemoval(name string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		remaining, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get",
			"sandboxclaim/"+name, "sandbox/"+name, "pod/"+name, "--ignore-not-found", "-o", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(remaining)).To(BeEmpty())
	}).WithTimeout(90 * time.Second).Should(Succeed())
}

func deferClaimCleanup(claimName string) {
	DeferCleanup(func() {
		_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
	})
}

func createToolParent(tool string, options ...string) string {
	GinkgoHelper()
	args := append([]string{"local", "create", "--ttl", "5m", "--tool", tool}, options...)
	stdout, err := runCLI("", args...)
	Expect(err).NotTo(HaveOccurred())
	parent := strings.TrimSpace(stdout)
	Expect(parent).NotTo(BeEmpty())
	deferClaimCleanup(parent)
	return parent
}

func expectPNG32(data string) image.Image {
	GinkgoHelper()
	decoded, err := png.Decode(bytes.NewReader([]byte(data)))
	Expect(err).NotTo(HaveOccurred(), "returned bytes did not decode as PNG (len=%d)", len(data))
	Expect(decoded.Bounds().Dx()).To(Equal(32))
	Expect(decoded.Bounds().Dy()).To(Equal(32))
	return decoded
}

var _ = Describe("Sandbox", Label("sandbox"), Serial, func() {
	Context("warm-pool lifecycle", func() {
		It("adopts a warm-pool pod running under gVisor and refills the pool", func() {
			var initialWarmPods []string
			Eventually(func(g Gomega) {
				var err error
				initialWarmPods, err = warmPoolPodNames()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(initialWarmPods).To(HaveLen(1))
			}).Should(Succeed())

			claimName := uniqueName("e2e-lifecycle")
			createClaim(claimName, 5*time.Minute)
			adoptedPodName := waitForClaimReady(claimName)
			Expect(initialWarmPods).To(ContainElement(adoptedPodName), "claim did not adopt the pre-warmed pod")

			kernelCheck, err := sandboxExec(adoptedPodName, "uname", "-a")
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("sandbox kernel: %s", kernelCheck)
			Expect(strings.ToLower(kernelCheck)).To(ContainSubstring("gvisor"))

			toolCheck, err := sandboxExec(adoptedPodName, "sh", "-c", strings.Join([]string{
				"set -eu",
				"test \"$(id -u)\" -eq 1000",
				"test ! -e /var/run/secrets/kubernetes.io/serviceaccount/token",
				"test \"$(ls /var/run/secrets/sandbox-gateway | xargs)\" = 'ca.crt token'",
				"touch /workspace/w /home/sandbox/h /tmp/t && rm /workspace/w /home/sandbox/h /tmp/t",
				"ro_err=$(touch /var/tmp/ro-check 2>&1) && exit 1",
				"case \"${ro_err}\" in *'Read-only file system'*) ;; *) echo \"unexpected: ${ro_err}\" >&2; exit 1 ;; esac",
				"git --version >/dev/null",
				"gh --version >/dev/null",
				"curl --version >/dev/null",
				"jq --version >/dev/null",
				"rg --version >/dev/null",
				"node --version >/dev/null",
				"corepack --version >/dev/null",
				"command -v pnpm >/dev/null",
				"claude --version >/dev/null",
				"echo TOOLS_OK",
			}, "; "))
			Expect(err).NotTo(HaveOccurred(), "sandbox tool/rootfs check failed: %s", toolCheck)
			Expect(strings.TrimSpace(toolCheck)).To(Equal("TOOLS_OK"))

			Eventually(func(g Gomega) {
				readyReplicas, err := e2e.Run("", "kubectl", "-n", sandboxNamespace,
					"get", "sandboxwarmpool", "sandbox", "-o", "jsonpath={.status.readyReplicas}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(readyReplicas)).To(Equal("1"))

				refilledPods, err := warmPoolPodNames()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(refilledPods).To(HaveLen(1))
				g.Expect(refilledPods[0]).NotTo(Equal(adoptedPodName))
			}).WithTimeout(2 * time.Minute).Should(Succeed())
		})

		It("deletes the claim and its backing pod after shutdownTime", func() {
			claimName := uniqueName("e2e-expiry")
			shutdownTime := createClaim(claimName, 15*time.Second)
			adoptedPodName := waitForClaimReady(claimName)

			Expect(time.Now().UTC()).To(BeTemporally("<", shutdownTime), "claim already expired before expiry assertions began")
			e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim/"+claimName, "pod/"+adoptedPodName)

			Eventually(func(g Gomega) {
				remaining, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get",
					"sandboxclaim/"+claimName, "sandbox/"+adoptedPodName, "pod/"+adoptedPodName,
					"--ignore-not-found", "-o", "name")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(remaining)).To(BeEmpty())
			}).WithTimeout(90 * time.Second).Should(Succeed())
			Expect(time.Now().UTC()).To(BeTemporally(">=", shutdownTime.Add(-time.Second)))
		})
	})

	Context("namespace admission guardrails", func() {
		It("rejects pods in sandbox violating the admission policy", func() {
			for _, rejectionCase := range []struct {
				name             string
				runtimeClassLine string
				automountLine    string
				expectedMessage  string
			}{
				{
					name:            uniqueName("no-runtime"),
					automountLine:   "  automountServiceAccountToken: false\n",
					expectedMessage: "pods in the sandbox namespace must set spec.runtimeClassName to gvisor",
				},
				{
					name:             uniqueName("crun-runtime"),
					runtimeClassLine: "  runtimeClassName: crun\n",
					automountLine:    "  automountServiceAccountToken: false\n",
					expectedMessage:  "pods in the sandbox namespace must set spec.runtimeClassName to gvisor",
				},
				{
					name:             uniqueName("sa-unset"),
					runtimeClassLine: "  runtimeClassName: gvisor\n",
					expectedMessage:  "pods in the sandbox namespace must set spec.automountServiceAccountToken to false",
				},
				{
					name:             uniqueName("sa-true"),
					runtimeClassLine: "  runtimeClassName: gvisor\n",
					automountLine:    "  automountServiceAccountToken: true\n",
					expectedMessage:  "pods in the sandbox namespace must set spec.automountServiceAccountToken to false",
				},
			} {
				manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
%s%s  securityContext:
    runAsNonRoot: true
    runAsUser: 1000
    runAsGroup: 1000
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: main
      image: %s
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: [ALL]
`, rejectionCase.name, sandboxNamespace, rejectionCase.runtimeClassLine, rejectionCase.automountLine, sandboxImage)
				DeferCleanup(func() {
					_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "pod", rejectionCase.name, "--ignore-not-found")
				})
				_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(rejectionCase.expectedMessage))
			}
		})

		It("reserves capacity for tool workers and enforces shared disk limits at admission", func() {
			for _, test := range []struct {
				priority                 string
				containers, computeLimit int
				request, limit, message  string
			}{
				{"", 2, 2, "256Mi", "5Gi", "maximum ephemeral-storage usage per Container is 4Gi"},
				{"", 2, 2, "3Gi", "3Gi", "exceeded quota: sandbox-quota"},
				// The warm sandbox uses some workspace limits, leaving only the tool quota with room for 16 CPUs.
				{"", 8, 2, "256Mi", "256Mi", "exceeded quota: sandbox-workspaces"},
				{"sandbox-tool", 8, 2, "256Mi", "256Mi", ""},
				// Beside the warm sandbox, these requests use the whole workspace quota.
				{"", 8, 1, "256Mi", "256Mi", ""},
			} {
				var helpers strings.Builder
				for i := range test.containers - 1 {
					fmt.Fprintf(&helpers, "    - <<: *worker\n      name: helper-%d\n", i)
				}
				manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  priorityClassName: %q
  runtimeClassName: gvisor
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    seccompProfile:
      type: RuntimeDefault
  containers:
    - &worker
      name: sandbox
      image: %s
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
      resources:
        requests:
          cpu: 250m
          memory: 256Mi
          ephemeral-storage: %s
        limits:
          cpu: '%d'
          memory: %dGi
          ephemeral-storage: %s
%s`, uniqueName("resources"), sandboxNamespace, test.priority, sandboxImage, test.request, test.computeLimit, test.computeLimit, test.limit, helpers.String())
				_, err := e2e.Run(manifest, "kubectl", "create", "--dry-run=server", "-f", "-")
				if test.message == "" {
					Expect(err).NotTo(HaveOccurred())
				} else {
					Expect(err).To(MatchError(ContainSubstring(test.message)))
				}
			}
		})

		DescribeTable("rejects a SandboxTemplate without unmanaged networking", func(networkPolicyLine string) {
			templateName := uniqueName("tpl-managed")
			manifest := fmt.Sprintf(`apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxTemplate
metadata:
  name: %s
  namespace: %s
spec:
%s  podTemplate:
    spec:
      runtimeClassName: gvisor
      automountServiceAccountToken: false
      containers:
        - name: sandbox
          image: %s
`, templateName, sandboxNamespace, networkPolicyLine, sandboxImage)
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxtemplate", templateName, "--ignore-not-found")
			})
			_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("SandboxTemplate must set spec.networkPolicyManagement to Unmanaged"))
		},
			Entry("explicit Managed", "  networkPolicyManagement: Managed\n"),
			Entry("field omitted", ""),
		)

		It("rejects a privileged pod in sandbox", func() {
			podName := uniqueName("priv-pod")
			manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  runtimeClassName: gvisor
  automountServiceAccountToken: false
  containers:
    - name: main
      image: %s
      securityContext:
        privileged: true
`, podName, sandboxNamespace, sandboxImage)
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "pod", podName, "--ignore-not-found")
			})
			_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(`violates PodSecurity "restricted:latest"`))
			Expect(err.Error()).To(ContainSubstring("privileged"))
		})
	})

	Context("network isolation", func() {
		It("drops IPv4, IPv6 link-local, UDP DNS, ICMP egress, and outside ingress", func() {
			probeClaim := uniqueName("e2e-net-probe")
			peerClaim := uniqueName("e2e-net-peer")
			createClaim(probeClaim, 5*time.Minute)
			createClaim(peerClaim, 5*time.Minute)
			probePod := waitForClaimReady(probeClaim)
			peerPod := waitForClaimReady(peerClaim)
			sandboxNode := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "pod", probePod, "-o", "jsonpath={.spec.nodeName}"))

			_, err := sandboxExec(peerPod, "sh", "-c",
				`nohup node -e "require('net').createServer(s => s.end('peer-ok')).listen(8080, '::')" >/tmp/peer.log 2>&1 &`)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				check, err := sandboxExec(peerPod, "node", "-e", `
const net = require('net');
async function probe(host) {
  return new Promise((resolve, reject) => {
    let data = '';
    const sock = net.createConnection({ host, port: 8080 });
    sock.setTimeout(1500, () => { sock.destroy(); reject(new Error('timeout')); });
    sock.on('data', chunk => { data += chunk.toString(); });
    sock.on('end', () => resolve(data.trim()));
    sock.on('error', reject);
  });
}
Promise.all([probe('127.0.0.1'), probe('::1')])
  .then(res => { console.log(res.join(',')); })
  .catch(err => { console.error(err.message); process.exit(1); });
`)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(check)).To(Equal("peer-ok,peer-ok"))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			apiVIP := strings.TrimSpace(e2e.MustRun("", "kubectl", "get", "svc", "kubernetes", "-o", "jsonpath={.spec.clusterIP}"))
			controlPlaneIP := strings.TrimSpace(e2e.MustRun("", "kubectl", "get", "nodes",
				"-l", "node-role.kubernetes.io/control-plane",
				"-o", `jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}`))
			sandboxNodeIP := strings.TrimSpace(e2e.MustRun("", "kubectl", "get", "node", sandboxNode,
				"-o", `jsonpath={.status.addresses[?(@.type=="InternalIP")].address}`))
			peerPodIP4 := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "pod", peerPod, "-o", "jsonpath={.status.podIP}"))
			coreDNSPodIP := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", "kube-system", "get", "pods",
				"-l", "k8s-app=kube-dns", "-o", "jsonpath={.items[0].status.podIP}"))

			cni0Output, err := exec.Command("docker", "exec", sandboxNode, "sh", "-c",
				`ip -o addr show dev cni0 | awk '$3=="inet" && !v4 {split($4,a,"/"); v4=a[1]} $3=="inet6" && $6=="link" && !v6 {split($4,a,"/"); v6=a[1]} END {print v4; print v6}'`,
			).CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "read cni0 addresses: %s", string(cni0Output))
			cni0Lines := strings.Split(strings.TrimSuffix(string(cni0Output), "\n"), "\n")
			Expect(cni0Lines).To(HaveLen(2), "unexpected cni0 address output: %q", string(cni0Output))
			cni0IP4, cni0LL := strings.TrimSpace(cni0Lines[0]), strings.TrimSpace(cni0Lines[1])

			peerLLRaw, err := sandboxExec(peerPod, "node", "-e", `
const ifaces = require('os').networkInterfaces().eth0 || [];
const ll = ifaces.find(a => a.family === 'IPv6' && a.address.startsWith('fe80:'));
if (!ll) process.exit(1);
console.log(ll.address);
`)
			Expect(err).NotTo(HaveOccurred())
			peerLL := strings.TrimSpace(peerLLRaw)
			Expect(peerLL).To(HavePrefix("fe80:"))

			type tcpTarget struct {
				Name            string   `json:"-"`
				Host            string   `json:"host"`
				Port            int      `json:"port"`
				ExpectedReasons []string `json:"-"`
			}
			targets := []tcpTarget{
				{Name: "kubelet-node-ipv4", Host: sandboxNodeIP, Port: 10250, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
				{Name: "kubelet-cni0-ipv4", Host: cni0IP4, Port: 10250, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
				{Name: "kubelet-cni0-ipv6-ll", Host: cni0LL + "%eth0", Port: 10250, ExpectedReasons: []string{"timeout"}},
				{Name: "kube-api-vip-ipv4", Host: apiVIP, Port: 443, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
				{Name: "kube-api-node-ipv4", Host: controlPlaneIP, Port: 6443, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
				{Name: "peer-pod-ipv4", Host: peerPodIP4, Port: 8080, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
				{Name: "peer-pod-ipv6-ll", Host: peerLL + "%eth0", Port: 8080, ExpectedReasons: []string{"timeout"}},
				{Name: "coredns-pod-ipv4", Host: coreDNSPodIP, Port: 53, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
				{Name: "external-ipv4", Host: "1.1.1.1", Port: 443, ExpectedReasons: []string{"ECONNREFUSED", "timeout"}},
			}
			for _, target := range targets {
				host, _, _ := strings.Cut(target.Host, "%")
				Expect(host).NotTo(BeEmpty(), "target %s resolved to an empty host", target.Name)
			}
			targetsJSON, err := json.Marshal(targets)
			Expect(err).NotTo(HaveOccurred())

			probeScript := fmt.Sprintf(`
const net = require('net');
const dgram = require('dgram');
const targets = %s;
const coreDNSHost = %q;

async function checkTCP(target) {
  return new Promise(resolve => {
    const sock = net.createConnection({ host: target.host, port: target.port });
    let settled = false;
    const finish = reason => {
      if (settled) return;
      settled = true;
      sock.destroy();
      resolve(reason);
    };
    sock.setTimeout(2500, () => finish('timeout'));
    sock.on('connect', () => finish('connected'));
    sock.on('error', err => finish(err.code || err.message));
  });
}

async function checkCoreDNSUDP(host) {
  return new Promise(resolve => {
    const sock = dgram.createSocket('udp4');
    const qname = Buffer.concat([
      ...'kubernetes.default.svc.cluster.local'.split('.').map(label => Buffer.concat([Buffer.from([label.length]), Buffer.from(label)])),
      Buffer.from([0]),
    ]);
    const query = Buffer.concat([
      Buffer.from([0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00]),
      qname,
      Buffer.from([0x00, 0x01, 0x00, 0x01]),
    ]);
    let settled = false;
    const finish = reason => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      sock.close();
      resolve(reason);
    };
    const timer = setTimeout(() => finish('timeout'), 2500);
    sock.on('message', () => finish('reply'));
    sock.on('error', err => finish(err.code || err.message));
    sock.send(query, 53, host);
  });
}

(async () => {
  const [tcp, udpDNS] = await Promise.all([
    Promise.all(targets.map(checkTCP)),
    checkCoreDNSUDP(coreDNSHost),
  ]);
  console.log(JSON.stringify({ tcp, udpDNS }));
})();
`, string(targetsJSON), coreDNSPodIP)

			output, err := sandboxExec(probePod, "node", "-e", probeScript)
			Expect(err).NotTo(HaveOccurred(), "probe script failed: %s", output)

			var report struct {
				TCP    []string `json:"tcp"`
				UDPDNS string   `json:"udpDNS"`
			}
			Expect(json.Unmarshal([]byte(output), &report)).To(Succeed(), "raw output: %s", output)
			Expect(report.UDPDNS).To(Equal("timeout"),
				"expected UDP DNS to CoreDNS (%s:53) to be dropped (timeout), got %s", coreDNSPodIP, report.UDPDNS)
			Expect(report.TCP).To(HaveLen(len(targets)))
			for index, target := range targets {
				Expect(report.TCP[index]).To(BeElementOf(target.ExpectedReasons),
					"expected %s (%s:%d) reason in %v, got %s", target.Name, target.Host, target.Port, target.ExpectedReasons, report.TCP[index])
			}

			icmpScript := `
use strict;
use warnings;
use Socket;
for my $dst (@ARGV) {
  socket(my $s, PF_INET, SOCK_DGRAM, 1) or die "socket: $!";
  my $pkt = pack("CCnnn", 8, 0, 0, 0, 1) . "ping";
  send($s, $pkt, 0, sockaddr_in(0, inet_aton($dst))) or die "send($dst): $!";
  my $rin = "";
  vec($rin, fileno($s), 1) = 1;
  if (select($rin, undef, undef, 2.0) > 0) {
    my $buf;
    recv($s, $buf, 1024, 0) or die "recv($dst): $!";
    print "reply\n";
  } else {
    print "timeout\n";
  }
}
`
			icmpTargets := []struct {
				name           string
				ip             string
				expectedResult string
			}{
				{name: "loopback-icmp", ip: "127.0.0.1", expectedResult: "reply"},
				{name: "peer-pod-icmp", ip: peerPodIP4, expectedResult: "timeout"},
				{name: "node-cni0-icmp", ip: cni0IP4, expectedResult: "timeout"},
				{name: "node-internal-icmp", ip: sandboxNodeIP, expectedResult: "timeout"},
			}
			icmpArgs := []string{"perl", "-e", icmpScript}
			for _, target := range icmpTargets {
				icmpArgs = append(icmpArgs, target.ip)
			}
			icmpOutput, err := sandboxExec(probePod, icmpArgs...)
			Expect(err).NotTo(HaveOccurred(), "ICMP probe script failed: %s", icmpOutput)
			icmpResults := strings.Fields(icmpOutput)
			Expect(icmpResults).To(HaveLen(len(icmpTargets)), "unexpected ICMP output: %q", icmpOutput)
			for index, target := range icmpTargets {
				Expect(icmpResults[index]).To(Equal(target.expectedResult),
					"expected %s (%s) ICMP echo result %s, got %s", target.name, target.ip, target.expectedResult, icmpResults[index])
			}

			ingressProbePod := uniqueName("e2e-ingress-probe")
			ingressProbeManifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  restartPolicy: Never
  containers:
    - name: probe
      image: %s
      imagePullPolicy: Always
      command:
        - node
        - -e
        - |
          const net = require('net');
          const sock = net.createConnection({ host: %q, port: 8080 });
          const finish = reason => { sock.destroy(); console.log(reason); process.exit(0); };
          sock.setTimeout(2500, () => finish('timeout'));
          sock.on('connect', () => finish('connected'));
          sock.on('error', err => finish(err.code || err.message));
`, ingressProbePod, sandboxImage, peerPodIP4)
			e2e.MustRun(ingressProbeManifest, "kubectl", "create", "-f", "-")
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", "default", "delete", "pod", ingressProbePod, "--ignore-not-found")
			})
			Eventually(func(g Gomega) {
				phase, err := e2e.Run("", "kubectl", "-n", "default", "get", "pod", ingressProbePod, "-o", "jsonpath={.status.phase}")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(strings.TrimSpace(phase)).To(Equal("Succeeded"))
			}).WithTimeout(2 * time.Minute).Should(Succeed())
			ingressResult := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", "default", "logs", ingressProbePod))
			Expect(ingressResult).To(BeElementOf("ECONNREFUSED", "timeout"),
				"expected ingress from default pod to %s:8080 to be blocked, got %s", peerPodIP4, ingressResult)
		})
	})

	Context("gateway", Ordered, func() {
		var sandboxPod string

		BeforeAll(func() {
			claimName := uniqueName("e2e-gateway")
			createClaim(claimName, 5*time.Minute)
			sandboxPod = waitForClaimReady(claimName)
		})

		It("allows allowlisted HTTPS hosts through the egress proxy", func() {
			gitOutput, err := sandboxExec(sandboxPod, "timeout", "30", "git", "ls-remote", "https://github.com/octocat/Hello-World.git", "HEAD")
			Expect(err).NotTo(HaveOccurred(), "git ls-remote failed: %s", gitOutput)
			Expect(gitOutput).To(ContainSubstring("HEAD"))
		})

		It("routes sandbox LLM env URLs to the gateway", func() {
			checkScript := `
set -eu
status() {
  curl -sS --cacert "${NODE_EXTRA_CA_CERTS}" -o /dev/null -w '%{http_code}' --max-time 10 "$@"
}
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/claude-haiku-5-5"}' "${ANTHROPIC_BASE_URL}/v1/messages")" = "503"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/gpt-5"}' "${OPENAI_BASE_URL}/chat/completions")" = "503"
echo LLM_ENV_OK
`
			output, err := sandboxExec(sandboxPod, "sh", "-c", checkScript)
			Expect(err).NotTo(HaveOccurred(), "LLM proxy check failed: %s", output)
			Expect(strings.TrimSpace(output)).To(Equal("LLM_ENV_OK"))
		})

		It("routes default claude CLI invocations past the gateway model prefix check", func() {
			_, err := sandboxExec(sandboxPod, "claude", "--version")
			Expect(err).NotTo(HaveOccurred())

			for _, arguments := range [][]string{
				{"-p", "hi"},
				{"--model", "fable", "-p", "hi"},
				{"--model", "opus", "-p", "hi"},
				{"--model", "sonnet", "-p", "hi"},
				{"--model", "haiku", "-p", "hi"},
			} {
				command := append([]string{"env", "CLAUDE_CODE_MAX_RETRIES=0", "timeout", "30", "claude"}, arguments...)
				output, err := sandboxExec(sandboxPod, command...)
				Expect(err).To(HaveOccurred(), "expected non-zero exit for claude %v without LLM upstream: %s", arguments, output)
				Expect(output).To(ContainSubstring("503 llm upstream is not configured"), "claude %v: %v", arguments, err)
			}
		})

		It("blocks pods outside the sandbox namespace from reaching the gateway", func() {
			outsiderName := uniqueName("e2e-outsider")
			manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: default
spec:
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 1000
    runAsGroup: 1000
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: probe
      image: %s
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop:
            - ALL
`, outsiderName, sandboxImage)
			e2e.MustRun(manifest, "kubectl", "create", "-f", "-")
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", "default", "delete", "pod", outsiderName, "--ignore-not-found", "--wait=false")
			})

			e2e.MustRun("", "kubectl", "-n", "default", "wait", "--for=condition=Ready", "pod/"+outsiderName, "--timeout=90s")

			gatewayPodIP := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "get", "pods",
				"-l", "app.kubernetes.io/name=sandbox-gateway", "-o", "jsonpath={.items[0].status.podIP}"))

			probeScript := fmt.Sprintf(`
const net = require('net');
const targets = [
  { name: 'svc-egress', host: %q, port: 3128 },
  { name: 'svc-llm', host: %q, port: 8080 },
  { name: 'svc-worker', host: %q, port: 8081 },
  { name: 'pod-egress', host: %q, port: 3128 },
  { name: 'pod-llm', host: %q, port: 8080 },
  { name: 'pod-worker', host: %q, port: 8081 },
];
Promise.all(targets.map(t => new Promise(resolve => {
  const sock = net.createConnection({ host: t.host, port: t.port });
  let done = false;
  const finish = (connected, reason) => {
    if (done) return;
    done = true;
    sock.destroy();
    resolve({ name: t.name, connected, reason });
  };
  sock.setTimeout(2500, () => finish(false, 'timeout'));
  sock.on('connect', () => finish(true, 'connected'));
  sock.on('error', err => finish(false, err.code || err.message));
}))).then(res => console.log(JSON.stringify(res)));
`, gatewayClusterIP, gatewayClusterIP, gatewayClusterIP, gatewayPodIP, gatewayPodIP, gatewayPodIP)

			output, err := e2e.Run("", "kubectl", "-n", "default", "exec", outsiderName, "--", "node", "-e", probeScript)
			Expect(err).NotTo(HaveOccurred(), "outsider probe failed: %s", output)

			var results []struct {
				Name      string `json:"name"`
				Connected bool   `json:"connected"`
				Reason    string `json:"reason"`
			}
			Expect(json.Unmarshal([]byte(output), &results)).To(Succeed(), "raw output: %s", output)
			for _, res := range results {
				GinkgoWriter.Printf("outsider probe %-12s -> connected=%v (%s)\n", res.Name, res.Connected, res.Reason)
				Expect(res.Connected).To(BeFalse(), "outsider pod unexpectedly reached %s", res.Name)
			}
		})
	})

	Context("cli", func() {
		It("deletes the claim when sandbox run receives SIGTERM", func() {
			claimsBefore, err := claimNames()
			Expect(err).NotTo(HaveOccurred())

			command := exec.Command("../../../scripts/cluster/main.sh", "sandbox", "local", "run", "--ttl", "5m", "--", "sleep", "300")
			Expect(command.Start()).To(Succeed())

			var claimName string
			Eventually(func(g Gomega) {
				claims, err := claimNames()
				g.Expect(err).NotTo(HaveOccurred())
				for _, name := range claims {
					if !slices.Contains(claimsBefore, name) {
						claimName = name
						break
					}
				}
				g.Expect(claimName).NotTo(BeEmpty())
			}).Should(Succeed())
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
			})
			waitForClaimReady(claimName)

			Expect(command.Process.Signal(syscall.SIGTERM)).To(Succeed())
			Expect(command.Wait()).To(MatchError("exit status 143"))
			Expect(claimNames()).NotTo(ContainElement(claimName))
		})

		It("refuses prod and supports run, create, list, exec, and delete through the real CLI", func() {
			_, prodErr := runCLI("", "prod", "list")
			Expect(prodErr).To(HaveOccurred())
			Expect(prodErr.Error()).To(ContainSubstring("exit status 1"))
			Expect(prodErr.Error()).To(ContainSubstring("Sandboxes are not supported on 'prod'"))

			claimsBefore, err := claimNames()
			Expect(err).NotTo(HaveOccurred())

			runStdout, runErr := runCLI("", "local", "run", "--ttl", "5m", "--",
				"sh", "-c", "echo CLI_OUT; echo CLI_ERR >&2; exit 42",
			)
			Expect(runErr).To(HaveOccurred())
			Expect(runErr.Error()).To(ContainSubstring("exit status 42"))
			Expect(runStdout).To(Equal("CLI_OUT\n"))
			Expect(runErr.Error()).To(ContainSubstring("CLI_ERR"))

			pipedStdout, err := runCLI("CLI_STDIN\n", "local", "run", "--ttl", "5m", "--", "cat")
			Expect(err).NotTo(HaveOccurred())
			Expect(pipedStdout).To(Equal("CLI_STDIN\n"))

			claimsAfter, err := claimNames()
			Expect(err).NotTo(HaveOccurred())
			for _, name := range claimsAfter {
				Expect(claimsBefore).To(ContainElement(name), "sandbox run leaked a claim")
			}

			createStdout, err := runCLI("", "local", "create", "--ttl", "5m")
			Expect(err).NotTo(HaveOccurred())
			claimName := strings.TrimSpace(createStdout)
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
			})
			Expect(claimName).NotTo(BeEmpty())
			Expect(claimName).NotTo(ContainSubstring("\n"))
			Expect(createStdout).To(Equal(claimName + "\n"))

			listStdout, err := runCLI("", "local", "list")
			Expect(err).NotTo(HaveOccurred())
			Expect(listStdout).To(ContainSubstring(claimName))

			running, err := readStatus(claimName)
			Expect(err).NotTo(HaveOccurred())
			Expect(running.Phase).To(Equal("Running"))
			Expect(running.ExitCode).To(BeNil())

			execStdout, err := runCLI("", "local", "exec", claimName, "--", "uname", "-a")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.ToLower(execStdout)).To(ContainSubstring("gvisor"))

			cancelDownloadsScript := `
const assert = require('node:assert');
const { spawn } = require('node:child_process');
const { once } = require('node:events');
const { constants } = require('node:os');
const fs = require('node:fs');
const net = require('node:net');

const home = fs.mkdtempSync('/tmp/claude-launcher-');
const downloads = () => fs.readdirSync(home, { recursive: true, withFileTypes: true })
  .filter(entry => entry.isFile()).map(entry => entry.name);

(async () => {
  const proxy = net.createServer(socket => socket.resume()).listen(0, '127.0.0.1');
  await once(proxy, 'listening');

  const startStalled = async () => {
    const connected = once(proxy, 'connection', { signal: AbortSignal.timeout(10000) });
    const launcher = spawn('claude', ['--version'], {
      detached: true,
      stdio: 'ignore',
      env: { ...process.env, HOME: home, HTTPS_PROXY: 'http://127.0.0.1:' + proxy.address().port },
    });
    const [socket] = await connected;
    return { launcher, socket };
  };

  const cancel = async ({ launcher, socket }, signal, target) => {
    const deadline = { signal: AbortSignal.timeout(10000) };
    const stopped = Promise.all([once(launcher, 'exit', deadline), once(socket, 'close', deadline)]);
    process.kill(target === 'group' ? -launcher.pid : launcher.pid, signal);
    const [[exitCode]] = await stopped;
    assert.strictEqual(exitCode, 128 + constants.signals[signal]);
  };

  const survivor = await startStalled();
  const survivorDownload = downloads();
  assert.strictEqual(survivorDownload.length, 1);

  for (const signal of ['SIGHUP', 'SIGINT', 'SIGQUIT', 'SIGTERM']) {
    for (const target of ['shell', 'group']) {
      console.log(signal, target);
      const canceled = await startStalled();
      assert.strictEqual(downloads().length, 2);
      await cancel(canceled, signal, target);
      assert.deepStrictEqual(downloads(), survivorDownload);
    }
  }

  assert.strictEqual(survivor.launcher.exitCode, null);
  assert.strictEqual(survivor.socket.closed, false);
  await cancel(survivor, 'SIGTERM', 'group');
  assert.deepStrictEqual(downloads(), []);

  proxy.close();
  fs.rmSync(home, { recursive: true });
  console.log('CANCEL_OK');
})();
`
			cancelStdout, err := runCLI("", "local", "exec", claimName, "--", "node", "-e", cancelDownloadsScript)
			Expect(err).NotTo(HaveOccurred(), "canceled claude downloads were not cleaned up after: %s", cancelStdout)
			Expect(cancelStdout).To(HaveSuffix("CANCEL_OK\n"))

			podName := waitForClaimReady(claimName)
			deleteStdout, err := runCLI("", "local", "delete", claimName)
			Expect(err).NotTo(HaveOccurred())
			Expect(deleteStdout).To(BeEmpty())

			_, podErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName)
			Expect(podErr).To(HaveOccurred())
			Expect(podErr.Error()).To(ContainSubstring("NotFound"))

			_, claimErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName)
			Expect(claimErr).To(HaveOccurred())
			Expect(claimErr.Error()).To(ContainSubstring("NotFound"))
		})

		It("supports detached run, lossless argv, status, logs, and cleanup", func() {
			DeferCleanup(func() {
				if CurrentSpecReport().Failed() {
					dumpSandboxDiagnostics()
				}
			})

			_, err := runCLI("", "local", "run", "--detach")
			Expect(err).To(MatchError(ContainSubstring("requires a command")))
			_, err = runCLI("", "local", "run", "--detach", "--ttl", "9223372036854775807m", "--", "true")
			Expect(err).To(MatchError(ContainSubstring("Invalid --ttl")))
			_, err = runCLI("", "local", "run", "--detach", "--tool", "blender,other", "--", "true")
			Expect(err).To(MatchError(ContainSubstring("Invalid tool")))
			_, err = runCLI("", "local", "logs", "", "nonexistent-claim")
			Expect(err).To(MatchError(ContainSubstring("Missing sandbox name")))

			for _, subcommand := range []string{"status", "logs"} {
				_, err = runCLI("", "local", subcommand, "nonexistent-claim")
				Expect(err).To(MatchError(ContainSubstring("NotFound")))
			}

			argvCase := []string{
				"two words", "", `--flag 'q' "dq"`, "$HOME", "$(HOME)", "$$(HOME)", "line1\nline2",
			}
			for _, tc := range []struct {
				name     string
				follow   bool
				command  []string
				wantLog  string
				phase    string
				exitCode int
				reason   string
			}{
				{
					name:   "exit 0 with lossless argv and --follow",
					follow: true,
					command: append([]string{
						"sh", "-c",
						`set -eu
test -z "${SANDBOX_ARGV:-}"
printf 'ARGS='; printf '<%s>' "$@"; printf '\n'
sleep 3
echo ERR_LINE >&2`,
						"_",
					}, argvCase...),
					wantLog:  "ARGS=<two words><><--flag 'q' \"dq\"><$HOME><$(HOME)><$$(HOME)><line1\nline2>\nERR_LINE\n",
					phase:    "Succeeded",
					exitCode: 0,
					reason:   "Completed",
				},
				{
					name:     "fast failure exit 7",
					command:  []string{"sh", "-c", "echo FAST_FAIL >&2; exit 7"},
					wantLog:  "FAST_FAIL\n",
					phase:    "Failed",
					exitCode: 7,
					reason:   "Error",
				},
			} {
				By(tc.name)
				args := append([]string{"local", "run", "--detach", "--ttl", "5m", "--"}, tc.command...)
				stdout, err := runCLI("", args...)
				Expect(err).NotTo(HaveOccurred())
				claim := strings.TrimSpace(stdout)
				Expect(claim).NotTo(BeEmpty())
				deferClaimCleanup(claim)
				Expect(stdout).To(Equal(claim + "\n"))

				if tc.follow {
					initial, err := readStatus(claim)
					Expect(err).NotTo(HaveOccurred())
					Expect(initial.Name).To(Equal(claim))
					Expect(initial.Phase).To(BeElementOf("Pending", "Running", "Succeeded"))
					if initial.Phase == "Pending" {
						Expect(initial.ExitCode).To(BeNil())
					}

					logs, err := runCLI("", "local", "logs", "-f", claim)
					Expect(err).NotTo(HaveOccurred())
					Expect(logs).To(Equal(tc.wantLog))
				}

				var status cliStatus
				Eventually(func(g Gomega) {
					var statusErr error
					status, statusErr = readStatus(claim)
					g.Expect(statusErr).NotTo(HaveOccurred())
					g.Expect(status.Phase).To(Equal(tc.phase))
				}).WithTimeout(2 * time.Minute).Should(Succeed())
				Expect(status.Name).To(Equal(claim))
				Expect(status.Pod).NotTo(BeNil())
				Expect(*status.Pod).NotTo(BeEmpty())
				Expect(status.ExitCode).NotTo(BeNil())
				Expect(*status.ExitCode).To(Equal(tc.exitCode))
				Expect(status.Reason).NotTo(BeNil())
				Expect(*status.Reason).To(Equal(tc.reason))
				Expect(status.Message).To(BeNil())
				Expect(status.ExpiresAt).NotTo(BeNil())
				expiresAt, err := time.Parse(time.RFC3339, *status.ExpiresAt)
				Expect(err).NotTo(HaveOccurred())
				Expect(expiresAt).To(BeTemporally(">", time.Now()))

				if !tc.follow {
					logs, err := runCLI("", "local", "logs", claim)
					Expect(err).NotTo(HaveOccurred())
					Expect(logs).To(Equal(tc.wantLog))
				}

				_, err = runCLI("", "local", "delete", claim)
				Expect(err).NotTo(HaveOccurred())
				_, podErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "pod", *status.Pod)
				Expect(podErr).To(MatchError(ContainSubstring("NotFound")))
				_, claimErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claim)
				Expect(claimErr).To(MatchError(ContainSubstring("NotFound")))
			}
		})
	})

	Context("tools", func() {
		AfterEach(func() {
			if CurrentSpecReport().Failed() {
				dumpSandboxDiagnostics()
			}
		})

		It("renders a Blender scene via sandbox tool and rejects unapproved claims", func() {
			_, err := runCLI(blenderCyclesRenderScript, "local", "run", "--ttl", "5m", "--", "sandbox-run", "blender")
			Expect(err).To(MatchError(ContainSubstring("sandbox claim is not authorized for tool")))

			claimsBefore, err := claimNames()
			Expect(err).NotTo(HaveOccurred())

			pack := blenderScene + `path = os.environ["RUN_OUTPUT"]
bpy.ops.wm.save_as_mainfile(filepath=path + ".blend", compress=True)
os.replace(path + ".blend", path)
`
			scene, err := runCLI(pack, "local", "tool", "blender")
			Expect(err).NotTo(HaveOccurred())

			pngOutput, err := runCLI(scene, "local", "tool", "blender")
			Expect(err).NotTo(HaveOccurred())
			expectPNG32(pngOutput)

			Eventually(func(g Gomega) {
				claimsAfter, err := claimNames()
				g.Expect(err).NotTo(HaveOccurred())
				for _, name := range claimsAfter {
					g.Expect(claimsBefore).To(ContainElement(name), "sandbox tool leaked claim %s", name)
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("fails sandbox-blender --gpu without a GPU or with input other than a .blend file", func() {
			parent := createToolParent("blender")
			childOut, err := runCLI(blenderScene+`import subprocess
path = os.environ["RUN_OUTPUT"]
bpy.ops.wm.save_as_mainfile(filepath=path + ".blend", compress=True)
os.replace(path + ".blend", path)

gpu = path + ".gpu"
command = ["sandbox-blender", "--gpu"]
env = dict(os.environ, RUN_INPUT=path, RUN_OUTPUT=gpu)
result = subprocess.run(command, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
assert result.returncode == 1 and b"Found no Cycles device" in result.stdout, result.stdout
assert not os.path.exists(gpu)
assert subprocess.run(command + ["extra"], env=env).returncode == 2
env["RUN_INPUT"] = path + ".py"
with open(env["RUN_INPUT"], "w") as script:
    script.write("pass")
result = subprocess.run(command, env=env, stderr=subprocess.PIPE)
assert result.returncode == 1 and b"only accepts .blend" in result.stderr, result.stderr
`, "local", "exec", parent, "--", "sandbox-run", "--detach", "blender")
			Expect(err).NotTo(HaveOccurred())
			childRun := strings.TrimSpace(childOut)
			deferClaimCleanup(childRun)
			waitForRun(parent, childRun, "Succeeded")
		})

		It("stops the worker promptly when a blocking run is interrupted", func() {
			parent := createToolParent("blender")
			claimsBefore, err := claimNames()
			Expect(err).NotTo(HaveOccurred())

			interrupted := make(chan error, 1)
			go func() {
				_, err := runCLI("import time\nprint('WORKER_STARTED', flush=True)\ntime.sleep(300)\n",
					"local", "exec", parent, "--", "sh", "-c", "echo $$ > pid && exec sandbox-run blender")
				interrupted <- err
			}()
			var childRun string
			Eventually(func(g Gomega) {
				claims, err := claimNames()
				g.Expect(err).NotTo(HaveOccurred())
				index := slices.IndexFunc(claims, func(name string) bool {
					return strings.HasPrefix(name, "run-") && !slices.Contains(claimsBefore, name)
				})
				g.Expect(index).To(BeNumerically(">=", 0))
				childRun = claims[index]
			}).WithTimeout(time.Minute).Should(Succeed())
			deferClaimCleanup(childRun)
			Eventually(func() (string, error) {
				return runCLI("", "local", "logs", childRun)
			}).WithTimeout(3 * time.Minute).Should(ContainSubstring("WORKER_STARTED"))

			interruptedAt := time.Now()
			_, err = runCLI("", "local", "exec", parent, "--", "sh", "-c", `kill -TERM "$(cat pid)"`)
			Expect(err).NotTo(HaveOccurred())
			Eventually(interrupted).WithTimeout(time.Minute).Should(Receive(MatchError(ContainSubstring("143"))))
			waitForWorkerRemoval(childRun)
			Expect(time.Since(interruptedAt)).To(BeNumerically("<", 25*time.Second), "the worker waited out its 30s grace period")
		})

		It("allows a direct retry with workspace files after a blocking worker fails", func() {
			parent := createToolParent("blender")
			_, err := runCLI(blenderCyclesRenderScript, "local", "exec", parent, "--", "sh", "-c",
				`cat > "$1" && echo 'raise RuntimeError()' > scene.py && ln -s "$1" scene && ln -s /etc/hosts outside`, "sh", "scene.py\n")
			Expect(err).NotTo(HaveOccurred())
			render := func(input, output string) error {
				_, err := runCLI("", "local", "exec", parent, "--", "sandbox-run", "blender", input, output)
				return err
			}
			Expect(render("outside", "frame.png")).To(MatchError(ContainSubstring("/workspace")))
			Expect(render("scene.py", "/tmp/frame.png")).To(MatchError(ContainSubstring("/workspace")))

			_, err = runCLI("raise RuntimeError()\n", "local", "exec", parent, "--", "sandbox-run", "blender")
			Expect(err).To(MatchError(ContainSubstring("phase=Failed")))
			Expect(render("scene", "frame.png\n")).To(Succeed())
			Expect(render("scene", "frame.png\n")).To(MatchError(ContainSubstring("already exists")))
			frame, err := runCLI("", "local", "exec", parent, "--", "cat", "frame.png\n")
			Expect(err).NotTo(HaveOccurred())
			expectPNG32(frame)
		})

		It("keeps a finished blocking run whose output was not delivered", func() {
			parent := createToolParent("blender")
			_, err := runCLI(blenderCyclesRenderScript, "local", "exec", parent, "--", "sh", "-c", "sandbox-run blender >/dev/full")
			Expect(err).To(HaveOccurred())
			match := recoveryRe.FindStringSubmatch(err.Error())
			Expect(match).NotTo(BeNil(), err.Error())
			deferClaimCleanup(match[1])

			frame, err := runCLI("", "local", "exec", parent, "--", "sandbox-run", "output", match[1])
			Expect(err).NotTo(HaveOccurred())
			expectPNG32(frame)
		})

		It("isolates detached worker runs, credentials, ownership, and output lifecycle", func() {
			parentA := createToolParent("blender", "--tool", "other", "--tool", "blender")
			parentAGrants := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", parentA,
				"-o", `jsonpath={.metadata.annotations.sandbox\.pandoks\.com/tools}`)
			Expect(parentAGrants).To(Equal("blender,other"))

			parentB := createToolParent("blender")

			_, err := runCLI("", "local", "exec", parentA, "--",
				"curl", "-sS", "--noproxy", "*", "--connect-timeout", "2", "--max-time", "3",
				"https://"+gatewayClusterIP+":8081/input")
			Expect(err).To(MatchError(Or(ContainSubstring("curl: (7)"), ContainSubstring("curl: (28)"))),
				"parent sandbox unexpectedly reached worker port :8081")

			hashOut, err := runCLI("", "local", "exec", parentA, "--",
				"sha256sum", "/var/run/secrets/sandbox-gateway/token")
			Expect(err).NotTo(HaveOccurred())
			parentTokenHash := strings.Fields(hashOut)[0]
			Expect(parentTokenHash).To(HaveLen(64))

			workerScript := fmt.Sprintf(`import hashlib
import http.client
import os
import socket
import ssl

assert os.environ.get("RUN_INPUT") == "/workspace/input", os.environ.get("RUN_INPUT")
assert os.environ.get("RUN_OUTPUT") == "/workspace/output", os.environ.get("RUN_OUTPUT")
for forbidden in ("ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "OPENAI_API_KEY", "OPENAI_BASE_URL", "HTTPS_PROXY"):
    assert forbidden not in os.environ, f"unexpected env {forbidden}"
assert not os.path.exists("/var/run/secrets/kubernetes.io/serviceaccount/token"), "k8s sa token mounted"

with open("/var/run/secrets/sandbox-gateway/token", "rb") as f:
    worker_token = f.read()
assert worker_token.strip(), "empty worker token"
assert hashlib.sha256(worker_token).hexdigest() != %q, "worker shares parent token"

for host, port in ((%q, 8080), (%q, 3128), ("1.1.1.1", 443)):
    try:
        sock = socket.create_connection((host, port), timeout=2.5)
    except OSError:
        pass
    else:
        sock.close()
        raise AssertionError(f"worker unexpectedly connected to {host}:{port}")

auth = {"Authorization": "Bearer " + worker_token.strip().decode("ascii")}
trust = ssl.create_default_context(cafile="/var/run/secrets/sandbox-gateway/ca.crt")
for method, req_path, expected_status in (("GET", "/input", 200), ("POST", "/v1/runs/blender", 404)):
    conn = http.client.HTTPSConnection(%q, 8081, timeout=5, context=trust)
    conn.request(method, req_path, headers=auth)
    resp = conn.getresponse()
    resp.read()
    conn.close()
    assert resp.status == expected_status, f"{method} {req_path} status={resp.status} want={expected_status}"

print("WORKER_CHECKS_OK", flush=True)
`, parentTokenHash, gatewayClusterIP, gatewayClusterIP, gatewayClusterIP) + blenderCyclesRenderScript

			_, err = runCLI(workerScript, "local", "exec", parentA, "--", "sh", "-c", "cat > worker.py")
			Expect(err).NotTo(HaveOccurred())
			_, err = runCLI("", "local", "exec", parentA, "--", "sandbox-run", "--detach", "blender", "/etc/hosts")
			Expect(err).To(MatchError(ContainSubstring("/workspace")))

			childOut, err := runCLI("", "local", "exec", parentA, "--", "sandbox-run", "--detach", "blender", "worker.py")
			Expect(err).NotTo(HaveOccurred())
			childRun := strings.TrimSpace(childOut)
			Expect(childRun).To(HavePrefix("run-"))
			Expect(childOut).To(Equal(childRun + "\n"))
			deferClaimCleanup(childRun)

			childGrants := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", childRun,
				"-o", `jsonpath={.metadata.annotations.sandbox\.pandoks\.com/tools}`)
			Expect(childGrants).To(BeEmpty())

			_, err = runCLI("import os\n", "local", "exec", parentA, "--", "sandbox-run", "--detach", "blender")
			Expect(err).To(MatchError(ContainSubstring("sandbox claim already has an active or retained run")))

			for _, action := range []string{"status", "delete"} {
				_, err = runCLI("", "local", "exec", parentB, "--", "sandbox-run", action, childRun)
				Expect(err).To(MatchError(ContainSubstring("run is not owned by this sandbox claim")))
			}

			status := waitForRun(parentA, childRun, "Succeeded")
			Expect(status.ExitCode).NotTo(BeNil())
			Expect(*status.ExitCode).To(Equal(0))
			Expect(status.Reason).To(Equal("Completed"))

			logs, err := runCLI("", "local", "logs", childRun)
			Expect(err).NotTo(HaveOccurred())
			Expect(logs).To(ContainSubstring("WORKER_CHECKS_OK"))

			_, err = runCLI("", "local", "exec", parentB, "--", "sandbox-run", "output", childRun)
			Expect(err).To(MatchError(ContainSubstring("403")))

			_, err = runCLI("", "local", "exec", parentA, "--", "sandbox-run", "output", childRun, "/tmp/frame.png")
			Expect(err).To(MatchError(ContainSubstring("/workspace")))

			fileOut, err := runCLI("", "local", "exec", parentA, "--", "sandbox-run", "output", childRun, "frame.png")
			Expect(err).NotTo(HaveOccurred())
			Expect(fileOut).To(BeEmpty())
			_, err = runCLI("", "local", "exec", parentA, "--", "sandbox-run", "output", childRun, "frame.png")
			Expect(err).To(MatchError(ContainSubstring("already exists")))
			frame, err := runCLI("", "local", "exec", parentA, "--", "cat", "frame.png")
			Expect(err).NotTo(HaveOccurred())
			expectPNG32(frame)

			pngOutput, err := runCLI("", "local", "exec", parentA, "--", "sandbox-run", "output", childRun)
			Expect(err).NotTo(HaveOccurred())
			expectPNG32(pngOutput)

			deleteOutput, err := runCLI("", "local", "exec", parentA, "--", "sandbox-run", "delete", childRun)
			Expect(err).NotTo(HaveOccurred())
			Expect(deleteOutput).To(BeEmpty())

			waitForWorkerRemoval(childRun)
			_, err = runCLI("", "local", "exec", parentA, "--", "sandbox-run", "status", childRun)
			Expect(err).To(MatchError(ContainSubstring("run not found")))
			_, err = runCLI("", "local", "exec", parentA, "--", "sandbox-run", "delete", childRun)
			Expect(err).NotTo(HaveOccurred())

			_, err = runCLI("", "local", "delete", parentA)
			Expect(err).NotTo(HaveOccurred())
			_, err = runCLI("", "local", "delete", parentB)
			Expect(err).NotTo(HaveOccurred())
		})

		It("retains failed worker logs, rejects failed output, and deletes workers with their parent", func() {
			parent := createToolParent("blender")

			childOut, err := runCLI(`import os
os.symlink("/var/run/secrets/sandbox-gateway/token", os.environ["RUN_OUTPUT"])
print("BLENDER_FAIL_MARKER", flush=True)
`, "local", "exec", parent, "--", "sandbox-run", "--detach", "blender")
			Expect(err).NotTo(HaveOccurred())
			childRun := strings.TrimSpace(childOut)
			Expect(childRun).To(HavePrefix("run-"))
			deferClaimCleanup(childRun)

			status := waitForRun(parent, childRun, "Failed")
			Expect(status.ExitCode).NotTo(BeNil())
			Expect(*status.ExitCode).To(Equal(1))
			Expect(status.Reason).To(Equal("Error"))

			failedOut, err := runCLI("", "local", "exec", parent, "--", "sandbox-run", "output", childRun)
			Expect(err).To(MatchError(ContainSubstring("409")))
			Expect(failedOut).To(BeEmpty())
			_, err = runCLI("", "local", "exec", parent, "--", "sandbox-run", "output", childRun, "failed.png")
			Expect(err).To(MatchError(ContainSubstring("run output is only available after success")))

			logs, err := runCLI("", "local", "logs", childRun)
			Expect(err).NotTo(HaveOccurred())
			Expect(logs).To(And(ContainSubstring("BLENDER_FAIL_MARKER"), ContainSubstring("expected regular file")))

			_, err = runCLI("", "local", "delete", parent)
			Expect(err).NotTo(HaveOccurred())
			waitForWorkerRemoval(childRun)
		})

		It("grants tools to detached parent runs", func() {
			detachedScript := strings.Join([]string{
				"set -eu",
				`child=$(printf 'import os\n' | sandbox-run --detach blender)`,
				`case "${child}" in run-*) ;; *) echo "unexpected child: ${child}" >&2; exit 1 ;; esac`,
				`sandbox-run status "${child}" | jq -e '.phase | type == "string"' >/dev/null`,
				`sandbox-run delete "${child}"`,
				`printf 'DETACHED_PARENT_OK %s\n' "${child}"`,
			}, "\n")

			stdout, err := runCLI("", "local", "run", "--detach", "--ttl", "5m",
				"--tool", "blender", "--tool", "other",
				"--", "sh", "-c", detachedScript)
			Expect(err).NotTo(HaveOccurred())
			claim := strings.TrimSpace(stdout)
			Expect(claim).NotTo(BeEmpty())
			deferClaimCleanup(claim)

			grants := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claim,
				"-o", `jsonpath={.metadata.annotations.sandbox\.pandoks\.com/tools}`)
			Expect(grants).To(Equal("blender,other"))

			var status cliStatus
			Eventually(func(g Gomega) error {
				var statusErr error
				status, statusErr = readStatus(claim)
				g.Expect(statusErr).NotTo(HaveOccurred())
				if status.Phase == "Failed" {
					logs, _ := runCLI("", "local", "logs", claim)
					return StopTrying(fmt.Sprintf("detached parent %s failed: %+v\n%s", claim, status, logs))
				}
				g.Expect(status.Phase).To(Equal("Succeeded"))
				return nil
			}).WithTimeout(2 * time.Minute).Should(Succeed())
			Expect(status.ExitCode).NotTo(BeNil())
			Expect(*status.ExitCode).To(Equal(0))

			logs, err := runCLI("", "local", "logs", claim)
			Expect(err).NotTo(HaveOccurred())
			child := strings.TrimPrefix(strings.TrimSpace(logs), "DETACHED_PARENT_OK ")
			Expect(child).To(HavePrefix("run-"))
			waitForWorkerRemoval(child)

			_, err = runCLI("", "local", "delete", claim)
			Expect(err).NotTo(HaveOccurred())
		})

		It("renders a JS-driven PNG with ardia within its network and env policy", func() {
			parent := createToolParent("ardia")
			ardiaScript := fmt.Sprintf(`const assert = require('node:assert/strict');
const { spawnSync } = require('node:child_process');
const fs = require('node:fs');
const { chromium } = require('playwright-core');

assert.equal(process.env.RUN_INPUT, '/workspace/input');
assert.equal(process.env.RUN_OUTPUT, '/workspace/output');
assert.equal(process.env.HTTPS_PROXY, 'http://%s:3128');
assert(!fs.existsSync('/var/run/secrets/kubernetes.io/serviceaccount/token'));
assert.equal(Object.keys(process.env).find((key) => /^(ANTHROPIC_|OPENAI_|GITHUB_|GH_TOKEN$)/.test(key)), undefined);

for (const url of ['https://%s:8080', 'https://1.1.1.1']) {
  const res = spawnSync('curl', ['-sS', '--noproxy', '*', '--max-time', '3', url]);
  assert([7, 28].includes(res.status), url + ': exit ' + res.status + ' ' + res.stderr);
}

(async () => {
  await assert.rejects(require('node:dns/promises').lookup('registry.npmjs.org'));

  const browser = await chromium.connectOverCDP('http://127.0.0.1:9222');
  try {
    const page = await browser.contexts()[0].newPage();
    await page.setViewportSize({ width: 32, height: 32 });
    await page.setContent('<body style="margin:0;width:32px;height:32px;background:#f00"><script>document.body.style.background="#0f0"</script></body>');
    await page.screenshot({ path: process.env.RUN_OUTPUT, type: 'png' });
    const response = await page.goto('https://registry.npmjs.org/playwright-core/latest');
    assert.equal(response.status(), 200);
    assert.equal((await response.json()).name, 'playwright-core');
    await page.close();

    for (const [url, error] of [
      ['https://example.org/', /ERR_TUNNEL_CONNECTION_FAILED/],
      ['file://' + process.env.RUN_INPUT, /ERR_FILE_NOT_FOUND/],
      ['file:///var/run/secrets/sandbox-gateway/token', /ERR_FILE_NOT_FOUND/],
      ['file:///var/run/secrets/sandbox-gateway/ca.crt', /ERR_FILE_NOT_FOUND/],
    ]) {
      const deniedPage = await browser.contexts()[0].newPage();
      await assert.rejects(deniedPage.goto(url), error);
      await deniedPage.close();
    }
  } finally {
    await browser.close();
  }
})();
`, gatewayClusterIP, gatewayClusterIP)

			childOut, err := runCLI(ardiaScript, "local", "exec", parent, "--", "sandbox-run", "--detach", "ardia")
			Expect(err).NotTo(HaveOccurred())
			childRun := strings.TrimSpace(childOut)
			deferClaimCleanup(childRun)
			waitForRun(parent, childRun, "Succeeded")
			pngOutput, err := runCLI("", "local", "exec", parent, "--", "sandbox-run", "output", childRun)
			Expect(err).NotTo(HaveOccurred())
			r, g, b, _ := expectPNG32(pngOutput).At(16, 16).RGBA()
			Expect(r >> 8).To(BeNumerically("<", 16))
			Expect(g >> 8).To(BeNumerically(">", 240))
			Expect(b >> 8).To(BeNumerically("<", 16))
		})

		DescribeTable("leaves GPU runs Unschedulable without GPUs and cleans up cleanly", func(tool string, image *string, args string) {
			parent := createToolParent(tool)

			childOut, err := runCLI("input", "local", "exec", parent, "--", "sandbox-run", "--detach", tool)
			Expect(err).NotTo(HaveOccurred())
			childRun := strings.TrimSpace(childOut)
			Expect(childRun).To(HavePrefix("run-"))
			deferClaimCleanup(childRun)

			Eventually(func(g Gomega) error {
				status, statusErr := readRunStatus(parent, childRun)
				g.Expect(statusErr).NotTo(HaveOccurred())
				if status.Phase != "Pending" {
					logs, _ := runCLI("", "local", "logs", childRun)
					return StopTrying(fmt.Sprintf("%s run %s reached %s (%s)\n%s", tool, childRun, status.Phase, status.Reason, logs))
				}
				g.Expect(status.Reason).To(Equal("Unschedulable"))
				return nil
			}).WithTimeout(2 * time.Minute).Should(Succeed())

			cliSt, err := readStatus(childRun)
			Expect(err).NotTo(HaveOccurred())
			Expect(cliSt.Phase).To(Equal("Pending"))
			Expect(cliSt.Reason).To(HaveValue(Equal("Unschedulable")))
			Expect(cliSt.Pod).To(HaveValue(Not(BeEmpty())))
			Expect(cliSt.Message).To(HaveValue(Not(BeEmpty())))

			podFields := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", *cliSt.Pod, "-o",
				`jsonpath={.status.phase}|{.status.conditions[?(@.type=="PodScheduled")].reason}|{.spec.nodeName}|`+
					`{.metadata.labels.app\.kubernetes\.io/name}|{.spec.runtimeClassName}|{.spec.nodeSelector.kubernetes\.io/arch}|`+
					`{.spec.tolerations[?(@.key=="nvidia.com/gpu")].operator}|{.spec.tolerations[?(@.key=="nvidia.com/gpu")].effect}|`+
					`{.spec.containers[*].image}|{.spec.containers[0].args[*]}|`+
					`{.spec.containers[0].resources.requests.nvidia\.com/gpu}|{.spec.containers[0].resources.limits.nvidia\.com/gpu}`)
			Expect(podFields).To(Equal("Pending|Unschedulable||sandbox-worker|gvisor|amd64|Exists|NoSchedule|" +
				*image + "|" + args + "|1|1"))

			deleteOut, err := runCLI("", "local", "exec", parent, "--", "sandbox-run", "delete", childRun)
			Expect(err).NotTo(HaveOccurred())
			Expect(deleteOut).To(BeEmpty())
			waitForWorkerRemoval(childRun)

			_, err = runCLI("", "local", "delete", parent)
			Expect(err).NotTo(HaveOccurred())
		},
			Entry("Blender", "blender-gpu", &blenderImage, "/usr/local/bin/sandbox-blender --gpu"),
			Entry("PyTorch", "ml-gpu", &mlGPUImage, ""),
		)
	})
})
