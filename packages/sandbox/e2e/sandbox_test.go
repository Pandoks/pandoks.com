package sandbox_test

import (
	"bytes"
	"crypto/rand"
	"e2e"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	sandboxNamespace       = "sandbox"
	sandboxSystemNamespace = "sandbox-system"
	gatewayClusterIP       = "10.43.0.50"
)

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

func createClaim(claimName string, ttl time.Duration, autoCleanup bool) time.Time {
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
	if autoCleanup {
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				dumpSandboxDiagnostics()
			}
			_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
		})
	}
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

func warmPoolPodNames() []string {
	output := e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxes",
		"-l", "agents.x-k8s.io/warm-pool-sandbox",
		"-o", "jsonpath={.items[*].metadata.name}")
	return strings.Fields(output)
}

func sandboxExec(podName string, command ...string) (string, error) {
	arguments := append([]string{"-n", sandboxNamespace, "exec", podName, "-c", "sandbox", "--"}, command...)
	return e2e.Run("", "kubectl", arguments...)
}

var _ = Describe("Sandbox", Label("sandbox"), Serial, func() {
	Context("warm-pool lifecycle", Ordered, func() {
		var claimName, adoptedPodName string
		var shutdownTime time.Time

		AfterAll(func() {
			if CurrentSpecReport().Failed() {
				dumpSandboxDiagnostics()
			}
			if claimName != "" {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
			}
		})

		It("adopts a warm-pool pod running under gVisor on the sandbox node and refills the pool", func() {
			var initialWarmPods []string
			Eventually(func(g Gomega) {
				initialWarmPods = warmPoolPodNames()
				g.Expect(initialWarmPods).To(HaveLen(1))
			}).Should(Succeed())

			claimName = uniqueName("e2e-lifecycle")
			shutdownTime = createClaim(claimName, 20*time.Second, false)
			adoptedPodName = waitForClaimReady(claimName)
			Expect(initialWarmPods).To(ContainElement(adoptedPodName), "claim did not adopt the pre-warmed pod")

			runtimeClass := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "pod", adoptedPodName, "-o", "jsonpath={.spec.runtimeClassName}"))
			Expect(runtimeClass).To(Equal("gvisor"))

			nodeName := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "pod", adoptedPodName, "-o", "jsonpath={.spec.nodeName}"))
			nodeRole := strings.TrimSpace(e2e.MustRun("", "kubectl",
				"get", "node", nodeName, "-o", "jsonpath={.metadata.labels.role}"))
			Expect(nodeRole).To(Equal("sandbox"))

			kernelCheck, err := sandboxExec(adoptedPodName, "uname", "-a")
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("sandbox kernel: %s", kernelCheck)
			Expect(strings.ToLower(kernelCheck)).To(ContainSubstring("gvisor"))

			toolCheck, err := sandboxExec(adoptedPodName, "sh", "-c", strings.Join([]string{
				"set -eu",
				"test \"$(id -u)\" -eq 1000",
				"touch /workspace/w /home/sandbox/h /tmp/t && rm /workspace/w /home/sandbox/h /tmp/t",
				"if touch /ro-check 2>/dev/null; then exit 1; fi",
				"git --version >/dev/null",
				"gh --version >/dev/null",
				"curl --version >/dev/null",
				"jq --version >/dev/null",
				"rg --version >/dev/null",
				"node --version >/dev/null",
				"pnpm --version >/dev/null",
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

				refilledPods := warmPoolPodNames()
				g.Expect(refilledPods).To(HaveLen(1))
				g.Expect(refilledPods[0]).NotTo(Equal(adoptedPodName))
			}).WithTimeout(2 * time.Minute).Should(Succeed())
		})

		It("deletes the claim and its backing pod after shutdownTime", func() {
			Expect(time.Now().UTC()).To(BeTemporally("<", shutdownTime), "claim already expired before expiry spec began")
			e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName)
			e2e.MustRun("", "kubectl", "-n", sandboxNamespace, "get", "pod", adoptedPodName)

			Eventually(func(g Gomega) {
				_, claimErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName)
				g.Expect(claimErr).To(HaveOccurred())
				g.Expect(claimErr.Error()).To(ContainSubstring("NotFound"))

				_, sandboxErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandbox", adoptedPodName)
				g.Expect(sandboxErr).To(HaveOccurred())
				g.Expect(sandboxErr.Error()).To(ContainSubstring("NotFound"))

				_, podErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "pod", adoptedPodName)
				g.Expect(podErr).To(HaveOccurred())
				g.Expect(podErr.Error()).To(ContainSubstring("NotFound"))
			}).WithTimeout(90 * time.Second).Should(Succeed())
			Expect(time.Now().UTC()).To(BeTemporally(">=", shutdownTime.Add(-time.Second)))
		})
	})

	Context("namespace admission guardrails", func() {
		It("rejects pods in sandbox without runtimeClassName gvisor", func() {
			for _, tc := range []struct {
				name             string
				runtimeClassLine string
			}{
				{name: uniqueName("no-runtime"), runtimeClassLine: ""},
				{name: uniqueName("crun-runtime"), runtimeClassLine: "  runtimeClassName: crun\n"},
			} {
				manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
%s  automountServiceAccountToken: false
  securityContext:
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
`, tc.name, sandboxNamespace, tc.runtimeClassLine, sandboxImage)
				DeferCleanup(func() {
					_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "pod", tc.name, "--ignore-not-found")
				})
				_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("pods in the sandbox namespace must set spec.runtimeClassName to gvisor"))
			}
		})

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

	Context("network isolation", Ordered, func() {
		var probePod, peerPod, sandboxNode string

		BeforeAll(func() {
			probeClaim := uniqueName("e2e-net-probe")
			peerClaim := uniqueName("e2e-net-peer")
			createClaim(probeClaim, 5*time.Minute, true)
			createClaim(peerClaim, 5*time.Minute, true)
			probePod = waitForClaimReady(probeClaim)
			peerPod = waitForClaimReady(peerClaim)
			sandboxNode = strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "pod", probePod, "-o", "jsonpath={.spec.nodeName}"))
		})

		It("blocks IPv4 and IPv6 link-local egress to kubelet, kube API, peer pods, node, and internet", func() {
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
			gatewayPodIP := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace, "get", "pods",
				"-l", "app.kubernetes.io/name=sandbox-gateway", "-o", "jsonpath={.items[0].status.podIP}"))

			cni0IP4Raw, err := runLocal("docker", "exec", sandboxNode, "sh", "-c",
				`ip -4 -o addr show dev cni0 | awk '{split($4,a,"/"); print a[1]}'`)
			Expect(err).NotTo(HaveOccurred())
			cni0IP4 := strings.TrimSpace(cni0IP4Raw)
			Expect(cni0IP4).NotTo(BeEmpty())

			cni0LLRaw, err := runLocal("docker", "exec", sandboxNode, "sh", "-c",
				`ip -6 -o addr show dev cni0 scope link | awk '{split($4,a,"/"); print a[1]}'`)
			Expect(err).NotTo(HaveOccurred())
			cni0LL := strings.TrimSpace(cni0LLRaw)
			Expect(cni0LL).NotTo(BeEmpty())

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
				Name string `json:"name"`
				Host string `json:"host"`
				Port int    `json:"port"`
			}
			targets := []tcpTarget{
				{Name: "kubelet-node-ipv4", Host: sandboxNodeIP, Port: 10250},
				{Name: "kubelet-cni0-ipv4", Host: cni0IP4, Port: 10250},
				{Name: "kubelet-cni0-ipv6-ll", Host: cni0LL + "%eth0", Port: 10250},
				{Name: "kube-api-vip-ipv4", Host: apiVIP, Port: 443},
				{Name: "kube-api-node-ipv4", Host: controlPlaneIP, Port: 6443},
				{Name: "kube-api-cni0-ipv6-ll", Host: cni0LL + "%eth0", Port: 6443},
				{Name: "peer-pod-ipv4", Host: peerPodIP4, Port: 8080},
				{Name: "peer-pod-ipv6-ll", Host: peerLL + "%eth0", Port: 8080},
				{Name: "coredns-pod-ipv4", Host: coreDNSPodIP, Port: 53},
				{Name: "gateway-health-port", Host: gatewayPodIP, Port: 8081},
				{Name: "external-ipv4", Host: "1.1.1.1", Port: 443},
				{Name: "external-ipv6", Host: "2606:4700:4700::1111", Port: 443},
			}
			targetsJSON, err := json.Marshal(targets)
			Expect(err).NotTo(HaveOccurred())

			probeScript := fmt.Sprintf(`
const net = require('net');
const dns = require('dns').promises;
const targets = %s;

async function checkTCP(target) {
  return new Promise(resolve => {
    const sock = net.createConnection({ host: target.host, port: target.port });
    let settled = false;
    const finish = (connected, reason) => {
      if (settled) return;
      settled = true;
      sock.destroy();
      resolve({ name: target.name, host: target.host, port: target.port, connected, reason });
    };
    sock.setTimeout(2500, () => finish(false, 'timeout'));
    sock.on('connect', () => finish(true, 'connected'));
    sock.on('error', err => finish(false, err.code || err.message));
  });
}

(async () => {
  const results = await Promise.all(targets.map(checkTCP));
  let dnsBlocked = false;
  let dnsError = '';
  try {
    await dns.lookup('example.com');
  } catch (err) {
    dnsBlocked = true;
    dnsError = err.code || err.message;
  }
  console.log(JSON.stringify({ results, dnsBlocked, dnsError }));
})();
`, string(targetsJSON))

			output, err := sandboxExec(probePod, "node", "-e", probeScript)
			Expect(err).NotTo(HaveOccurred(), "probe script failed: %s", output)

			var report struct {
				Results []struct {
					Name      string `json:"name"`
					Host      string `json:"host"`
					Port      int    `json:"port"`
					Connected bool   `json:"connected"`
					Reason    string `json:"reason"`
				} `json:"results"`
				DNSBlocked bool   `json:"dnsBlocked"`
				DNSError   string `json:"dnsError"`
			}
			Expect(json.Unmarshal([]byte(output), &report)).To(Succeed(), "raw output: %s", output)
			Expect(report.DNSBlocked).To(BeTrue(), "expected DNS lookup to fail inside sandbox")
			for _, result := range report.Results {
				GinkgoWriter.Printf("network probe %-24s %s:%d -> connected=%v (%s)\n",
					result.Name, result.Host, result.Port, result.Connected, result.Reason)
				Expect(result.Connected).To(BeFalse(),
					"expected %s (%s:%d) to be blocked, but connection succeeded", result.Name, result.Host, result.Port)
			}
		})
	})

	Context("gateway", Ordered, func() {
		var sandboxPod string

		BeforeAll(func() {
			claimName := uniqueName("e2e-gateway")
			createClaim(claimName, 5*time.Minute, true)
			sandboxPod = waitForClaimReady(claimName)
		})

		It("runs sandbox-gateway on an ordinary node with ordinary runtime", func() {
			runtimeClass := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace,
				"get", "pods", "-l", "app.kubernetes.io/name=sandbox-gateway", "-o", "jsonpath={.items[0].spec.runtimeClassName}"))
			Expect(runtimeClass).To(BeEmpty())

			nodeName := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxSystemNamespace,
				"get", "pods", "-l", "app.kubernetes.io/name=sandbox-gateway", "-o", "jsonpath={.items[0].spec.nodeName}"))
			nodeRole := strings.TrimSpace(e2e.MustRun("", "kubectl",
				"get", "node", nodeName, "-o", "jsonpath={.metadata.labels.role}"))
			Expect(nodeRole).NotTo(Equal("sandbox"))
		})

		It("allows allowlisted HTTPS hosts through the egress proxy", func() {
			gitOutput, err := sandboxExec(sandboxPod, "git", "ls-remote", "https://github.com/octocat/Hello-World.git", "HEAD")
			Expect(err).NotTo(HaveOccurred(), "git ls-remote failed: %s", gitOutput)
			Expect(gitOutput).To(ContainSubstring("HEAD"))

			npmOutput, err := sandboxExec(sandboxPod, "sh", "-c",
				"curl -fsS --max-time 20 https://registry.npmjs.org/left-pad/latest | jq -er .name")
			Expect(err).NotTo(HaveOccurred(), "npm registry fetch failed: %s", npmOutput)
			Expect(strings.TrimSpace(npmOutput)).To(Equal("left-pad"))
		})

		It("refuses unlisted hosts, IP literals, non-443 ports, plain HTTP, and cluster-internal names", func() {
			probeScript := fmt.Sprintf(`
const net = require('net');

function sendRaw(raw) {
  return new Promise((resolve, reject) => {
    const sock = net.createConnection({ host: %q, port: 3128 });
    let data = '';
    sock.setTimeout(5000, () => { sock.destroy(); reject(new Error('timeout')); });
    sock.on('connect', () => sock.write(raw));
    sock.on('data', chunk => {
      data += chunk.toString();
      if (data.includes('\r\n\r\n')) {
        sock.destroy();
        resolve(data.split('\r\n')[0]);
      }
    });
    sock.on('end', () => resolve(data.split('\r\n')[0]));
    sock.on('error', reject);
  });
}

(async () => {
  const checks = [
    { name: 'unlisted-host', req: 'CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n', want: '403' },
    { name: 'ip-literal', req: 'CONNECT 1.1.1.1:443 HTTP/1.1\r\nHost: 1.1.1.1:443\r\n\r\n', want: '403' },
    { name: 'port-80', req: 'CONNECT github.com:80 HTTP/1.1\r\nHost: github.com:80\r\n\r\n', want: '403' },
    { name: 'cluster-internal', req: 'CONNECT kubernetes.default.svc.cluster.local:443 HTTP/1.1\r\nHost: kubernetes.default.svc.cluster.local:443\r\n\r\n', want: '403' },
    { name: 'plain-http', req: 'GET http://github.com/ HTTP/1.1\r\nHost: github.com\r\n\r\n', want: '405' },
  ];
  const results = [];
  for (const check of checks) {
    const statusLine = await sendRaw(check.req);
    results.push({ name: check.name, statusLine, want: check.want });
  }
  console.log(JSON.stringify(results));
})();
`, gatewayClusterIP)

			output, err := sandboxExec(sandboxPod, "node", "-e", probeScript)
			Expect(err).NotTo(HaveOccurred(), "egress refusal probe failed: %s", output)

			var results []struct {
				Name       string `json:"name"`
				StatusLine string `json:"statusLine"`
				Want       string `json:"want"`
			}
			Expect(json.Unmarshal([]byte(output), &results)).To(Succeed(), "raw output: %s", output)
			for _, res := range results {
				GinkgoWriter.Printf("egress probe %-18s -> %s\n", res.Name, res.StatusLine)
				Expect(res.StatusLine).To(ContainSubstring(" "+res.Want+" "), "probe %s returned %q", res.Name, res.StatusLine)
			}
		})

		It("enforces LLM routes and api/ models and fails clearly when no upstream is configured", func() {
			checkScript := `
set -eu
status() {
  curl -sS -o /dev/null -w '%{http_code}' --max-time 10 "$@"
}
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"claude-opus-5-5"}' "${ANTHROPIC_BASE_URL}/v1/messages")" = "403"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/claude-haiku-5-5"}' "${ANTHROPIC_BASE_URL}/v1/models")" = "404"
test "$(status -X GET "${ANTHROPIC_BASE_URL}/v1/messages")" = "405"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/claude-haiku-5-5"}' "${ANTHROPIC_BASE_URL}/v1/messages")" = "503"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"gpt-5"}' "${OPENAI_BASE_URL}/chat/completions")" = "403"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/gpt-5"}' "${OPENAI_BASE_URL}/chat/completions")" = "503"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/gpt-5"}' "${OPENAI_BASE_URL}/responses")" = "503"
echo LLM_POLICY_OK
`
			output, err := sandboxExec(sandboxPod, "sh", "-c", checkScript)
			Expect(err).NotTo(HaveOccurred(), "LLM proxy check failed: %s", output)
			Expect(strings.TrimSpace(output)).To(Equal("LLM_POLICY_OK"))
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
  { name: 'pod-egress', host: %q, port: 3128 },
  { name: 'pod-llm', host: %q, port: 8080 },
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
`, gatewayClusterIP, gatewayClusterIP, gatewayPodIP, gatewayPodIP)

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
		runClusterCLI := func(arguments ...string) (string, string, int) {
			command := exec.Command(filepath.Join(repoRoot(), "scripts/cluster/main.sh"), arguments...)
			var stdout, stderr bytes.Buffer
			command.Stdout, command.Stderr = &stdout, &stderr
			err := command.Run()
			if err == nil {
				return stdout.String(), stderr.String(), 0
			}
			var exitErr *exec.ExitError
			Expect(errors.As(err, &exitErr)).To(BeTrue(), "unexpected exec error: %v", err)
			return stdout.String(), stderr.String(), exitErr.ExitCode()
		}

		It("refuses prod and supports run, create, list, exec, and delete through the real CLI", func() {
			_, prodStderr, prodCode := runClusterCLI("sandbox", "prod", "list")
			Expect(prodCode).To(Equal(1))
			Expect(prodStderr).To(ContainSubstring("prod"))

			runStdout, runStderr, runCode := runClusterCLI(
				"sandbox", "local", "run", "--ttl", "5m", "--",
				"sh", "-c", "echo CLI_OUT; echo CLI_ERR >&2; exit 42",
			)
			Expect(runCode).To(Equal(42), "stderr: %s", runStderr)
			Expect(runStdout).To(Equal("CLI_OUT\n"))
			Expect(runStderr).To(ContainSubstring("CLI_ERR"))

			remainingAfterRun := strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "sandboxclaims", "-o", "jsonpath={.items[*].metadata.name}"))
			Expect(remainingAfterRun).To(BeEmpty(), "sandbox run leaked claim(s): %s", remainingAfterRun)

			createStdout, createStderr, createCode := runClusterCLI("sandbox", "local", "create", "--ttl", "5m")
			Expect(createCode).To(Equal(0), "stderr: %s", createStderr)
			claimName := strings.TrimSpace(createStdout)
			Expect(claimName).To(HavePrefix("sandbox-"))
			Expect(createStdout).To(Equal(claimName + "\n"))
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
			})

			listStdout, listStderr, listCode := runClusterCLI("sandbox", "local", "list")
			Expect(listCode).To(Equal(0), "stderr: %s", listStderr)
			Expect(listStdout).To(ContainSubstring("NAME"))
			Expect(listStdout).To(ContainSubstring(claimName))

			execStdout, execStderr, execCode := runClusterCLI("sandbox", "local", "exec", claimName, "--", "uname", "-a")
			Expect(execCode).To(Equal(0), "stderr: %s", execStderr)
			Expect(strings.ToLower(execStdout)).To(ContainSubstring("gvisor"))

			deleteStdout, deleteStderr, deleteCode := runClusterCLI("sandbox", "local", "delete", claimName)
			Expect(deleteCode).To(Equal(0), "stderr: %s", deleteStderr)
			Expect(deleteStdout).To(BeEmpty())

			_, claimErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName)
			Expect(claimErr).To(HaveOccurred())
			Expect(claimErr.Error()).To(ContainSubstring("NotFound"))
		})
	})
})
