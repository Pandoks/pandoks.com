package sandbox_test

import (
	"crypto/rand"
	"e2e"
	"encoding/json"
	"fmt"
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
	Context("warm-pool lifecycle", func() {
		It("adopts a warm-pool pod running under gVisor and refills the pool", func() {
			var initialWarmPods []string
			Eventually(func(g Gomega) {
				initialWarmPods = warmPoolPodNames()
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
				"touch /workspace/w /home/sandbox/h /tmp/t && rm /workspace/w /home/sandbox/h /tmp/t",
				"ro_err=$(touch /var/tmp/ro-check 2>&1) && exit 1",
				"case \"${ro_err}\" in *'Read-only file system'*) ;; *) echo \"unexpected: ${ro_err}\" >&2; exit 1 ;; esac",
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
			claimName := uniqueName("e2e-expiry")
			shutdownTime := createClaim(claimName, 15*time.Second)
			adoptedPodName := waitForClaimReady(claimName)

			Expect(time.Now().UTC()).To(BeTemporally("<", shutdownTime), "claim already expired before expiry assertions began")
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
      resources:
        requests:
          cpu: 250m
          memory: 256Mi
          ephemeral-storage: 256Mi
        limits:
          cpu: '2'
          memory: 2Gi
          ephemeral-storage: 4Gi
`, tc.name, sandboxNamespace, tc.runtimeClassLine, sandboxImage)
				DeferCleanup(func() {
					_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "pod", tc.name, "--ignore-not-found")
				})
				_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("pods in the sandbox namespace must set spec.runtimeClassName to gvisor"))
			}
		})

		It("rejects pods in sandbox without automountServiceAccountToken false", func() {
			for _, tc := range []struct {
				name          string
				automountLine string
			}{
				{name: uniqueName("sa-unset"), automountLine: ""},
				{name: uniqueName("sa-true"), automountLine: "  automountServiceAccountToken: true\n"},
			} {
				manifest := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  runtimeClassName: gvisor
%s  securityContext:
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
      resources:
        requests:
          cpu: 250m
          memory: 256Mi
          ephemeral-storage: 256Mi
        limits:
          cpu: '2'
          memory: 2Gi
          ephemeral-storage: 4Gi
`, tc.name, sandboxNamespace, tc.automountLine, sandboxImage)
				DeferCleanup(func() {
					_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "pod", tc.name, "--ignore-not-found")
				})
				_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("pods in the sandbox namespace must set spec.automountServiceAccountToken to false"))
			}
		})

		It("rejects a SandboxTemplate without networkPolicyManagement Unmanaged", func() {
			for _, tc := range []struct {
				name               string
				networkPolicyField string
			}{
				{name: uniqueName("tpl-default"), networkPolicyField: ""},
				{name: uniqueName("tpl-managed"), networkPolicyField: "  networkPolicyManagement: Managed\n"},
			} {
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
`, tc.name, sandboxNamespace, tc.networkPolicyField, sandboxImage)
				DeferCleanup(func() {
					_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxtemplate", tc.name, "--ignore-not-found")
				})
				_, err := e2e.Run(manifest, "kubectl", "create", "-f", "-")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("SandboxTemplate must set spec.networkPolicyManagement to Unmanaged"))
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
			createClaim(probeClaim, 5*time.Minute)
			createClaim(peerClaim, 5*time.Minute)
			probePod = waitForClaimReady(probeClaim)
			peerPod = waitForClaimReady(peerClaim)
			sandboxNode = strings.TrimSpace(e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
				"get", "pod", probePod, "-o", "jsonpath={.spec.nodeName}"))
		})

		It("drops IPv4, IPv6 link-local, UDP DNS, and ICMP egress to kubelet, kube API, CoreDNS, peer pods, node, and internet", func() {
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

			cni0IP4Raw, err := runLocal("", "docker", "exec", sandboxNode, "sh", "-c",
				`ip -4 -o addr show dev cni0 | awk '{split($4,a,"/"); print a[1]}'`)
			Expect(err).NotTo(HaveOccurred())
			cni0IP4 := strings.TrimSpace(cni0IP4Raw)
			Expect(cni0IP4).NotTo(BeEmpty())

			cni0LLRaw, err := runLocal("", "docker", "exec", sandboxNode, "sh", "-c",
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
				Name            string   `json:"name"`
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
			targetsJSON, err := json.Marshal(targets)
			Expect(err).NotTo(HaveOccurred())

			probeScript := fmt.Sprintf(`
const net = require('net');
const dgram = require('dgram');
const dns = require('dns').promises;
const targets = %s;
const coreDNSHost = %q;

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

async function checkCoreDNSUDP(host) {
  return new Promise(resolve => {
    const sock = dgram.createSocket('udp4');
    // Standard DNS A query for example.com (ID 0x1234, RD=1, QDCOUNT=1).
    const query = Buffer.from([
      0x12, 0x34, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
      0x07, 0x65, 0x78, 0x61, 0x6d, 0x70, 0x6c, 0x65,
      0x03, 0x63, 0x6f, 0x6d, 0x00, 0x00, 0x01, 0x00, 0x01,
    ]);
    let settled = false;
    const finish = (answered, reason) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      sock.close();
      resolve({ answered, reason });
    };
    const timer = setTimeout(() => finish(false, 'timeout'), 2500);
    sock.on('message', () => finish(true, 'reply'));
    sock.on('error', err => finish(false, err.code || err.message));
    sock.send(query, 53, host);
  });
}

(async () => {
  const [results, udpDNS] = await Promise.all([
    Promise.all(targets.map(checkTCP)),
    checkCoreDNSUDP(coreDNSHost),
  ]);
  let dnsBlocked = false;
  let dnsError = '';
  try {
    await dns.lookup('example.com');
  } catch (err) {
    dnsBlocked = true;
    dnsError = err.code || err.message;
  }
  console.log(JSON.stringify({ results, udpDNS, dnsBlocked, dnsError }));
})();
`, string(targetsJSON), coreDNSPodIP)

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
				UDPDNS struct {
					Answered bool   `json:"answered"`
					Reason   string `json:"reason"`
				} `json:"udpDNS"`
				DNSBlocked bool   `json:"dnsBlocked"`
				DNSError   string `json:"dnsError"`
			}
			Expect(json.Unmarshal([]byte(output), &report)).To(Succeed(), "raw output: %s", output)
			GinkgoWriter.Printf("dns.lookup('example.com') -> blocked=%v (%s)\n", report.DNSBlocked, report.DNSError)
			Expect(report.DNSBlocked).To(BeTrue(), "expected DNS lookup to fail inside sandbox")
			GinkgoWriter.Printf("coredns-pod-udp          %s:53 -> answered=%v (%s)\n", coreDNSPodIP, report.UDPDNS.Answered, report.UDPDNS.Reason)
			Expect(report.UDPDNS.Answered).To(BeFalse(), "expected UDP DNS to CoreDNS (%s:53) to get no answer", coreDNSPodIP)
			Expect(report.UDPDNS.Reason).To(Equal("timeout"), "expected UDP DNS to CoreDNS (%s:53) to be dropped (timeout)", coreDNSPodIP)

			expectedReasons := make(map[string][]string, len(targets))
			for _, target := range targets {
				expectedReasons[target.Name] = target.ExpectedReasons
			}
			for _, result := range report.Results {
				GinkgoWriter.Printf("network probe %-24s %s:%d -> connected=%v (%s)\n",
					result.Name, result.Host, result.Port, result.Connected, result.Reason)
				Expect(result.Connected).To(BeFalse(),
					"expected %s (%s:%d) to be blocked, but connection succeeded", result.Name, result.Host, result.Port)
				Expect(result.Reason).To(BeElementOf(expectedReasons[result.Name]),
					"expected %s (%s:%d) reason in %v, got %s", result.Name, result.Host, result.Port, expectedReasons[result.Name], result.Reason)
			}

			icmpScript := `
use strict;
use warnings;
use Socket;
for my $dst (@ARGV) {
  socket(my $s, PF_INET, SOCK_DGRAM, 1) or die "socket: $!";
  my $pkt = pack("CCnnn", 8, 0, 0, 0, 1) . "ping";
  my $sum = 0;
  $sum += $_ for unpack("n*", $pkt . ("\0" x (length($pkt) % 2)));
  $sum = ($sum >> 16) + ($sum & 0xffff);
  $sum += ($sum >> 16);
  substr($pkt, 2, 2, pack("n", ~$sum & 0xffff));
  send($s, $pkt, 0, sockaddr_in(0, inet_aton($dst))) or die "send($dst): $!";
  my $rin = "";
  vec($rin, fileno($s), 1) = 1;
  if (select($rin, undef, undef, 2.0) > 0) {
    my $buf;
    recv($s, $buf, 1024, 0) or die "recv($dst): $!";
    print "$dst=reply\n";
  } else {
    print "$dst=timeout\n";
  }
}
`
			icmpTargets := []struct {
				name string
				ip   string
			}{
				{name: "peer-pod-icmp", ip: peerPodIP4},
				{name: "node-cni0-icmp", ip: cni0IP4},
				{name: "node-internal-icmp", ip: sandboxNodeIP},
			}
			icmpArgs := []string{"perl", "-e", icmpScript}
			for _, target := range icmpTargets {
				icmpArgs = append(icmpArgs, target.ip)
			}
			icmpOutput, err := sandboxExec(probePod, icmpArgs...)
			Expect(err).NotTo(HaveOccurred(), "ICMP probe script failed: %s", icmpOutput)
			icmpResults := map[string]string{}
			for _, line := range strings.Split(strings.TrimSpace(icmpOutput), "\n") {
				key, value, ok := strings.Cut(line, "=")
				Expect(ok).To(BeTrue(), "unexpected ICMP output line: %q", line)
				icmpResults[key] = value
			}
			for _, target := range icmpTargets {
				GinkgoWriter.Printf("network probe %-24s %s -> %s\n", target.name, target.ip, icmpResults[target.ip])
				Expect(icmpResults[target.ip]).To(Equal("timeout"),
					"expected %s (%s) ICMP echo to be dropped (timeout)", target.name, target.ip)
			}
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
			gitOutput, err := sandboxExec(sandboxPod, "git", "ls-remote", "https://github.com/octocat/Hello-World.git", "HEAD")
			Expect(err).NotTo(HaveOccurred(), "git ls-remote failed: %s", gitOutput)
			Expect(gitOutput).To(ContainSubstring("HEAD"))
		})

		It("routes sandbox LLM env URLs to the gateway", func() {
			checkScript := `
set -eu
status() {
  curl -sS -o /dev/null -w '%{http_code}' --max-time 10 "$@"
}
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/claude-haiku-5-5"}' "${ANTHROPIC_BASE_URL}/v1/messages")" = "503"
test "$(status -X POST -H 'Content-Type: application/json' -d '{"model":"api/gpt-5"}' "${OPENAI_BASE_URL}/chat/completions")" = "503"
echo LLM_ENV_OK
`
			output, err := sandboxExec(sandboxPod, "sh", "-c", checkScript)
			Expect(err).NotTo(HaveOccurred(), "LLM proxy check failed: %s", output)
			Expect(strings.TrimSpace(output)).To(Equal("LLM_ENV_OK"))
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
		It("refuses prod and supports run, create, list, exec, and delete through the real CLI", func() {
			const clusterCLI = "../../../scripts/cluster/main.sh"
			claimNames := func() []string {
				output := e2e.MustRun("", "kubectl", "-n", sandboxNamespace,
					"get", "sandboxclaims", "-o", "jsonpath={.items[*].metadata.name}")
				return strings.Fields(output)
			}

			_, prodErr := runLocal("", clusterCLI, "sandbox", "prod", "list")
			Expect(prodErr).To(HaveOccurred())
			Expect(prodErr.Error()).To(ContainSubstring("exit status 1"))
			Expect(prodErr.Error()).To(ContainSubstring("Sandboxes are not supported on 'prod'"))

			claimsBefore := claimNames()

			runStdout, runErr := runLocal("", clusterCLI,
				"sandbox", "local", "run", "--ttl", "5m", "--",
				"sh", "-c", "echo CLI_OUT; echo CLI_ERR >&2; exit 42",
			)
			Expect(runErr).To(HaveOccurred())
			Expect(runErr.Error()).To(ContainSubstring("exit status 42"))
			Expect(runStdout).To(Equal("CLI_OUT\n"))
			Expect(runErr.Error()).To(ContainSubstring("CLI_ERR"))

			pipedStdout, err := runLocal("CLI_STDIN\n", clusterCLI,
				"sandbox", "local", "run", "--ttl", "5m", "--", "cat",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(pipedStdout).To(Equal("CLI_STDIN\n"))

			Expect(claimNames()).To(ConsistOf(claimsBefore), "sandbox run leaked a claim")

			createStdout, err := runLocal("", clusterCLI, "sandbox", "local", "create", "--ttl", "5m")
			Expect(err).NotTo(HaveOccurred())
			claimName := strings.TrimSpace(createStdout)
			Expect(claimName).NotTo(BeEmpty())
			Expect(claimName).NotTo(ContainSubstring("\n"))
			Expect(createStdout).To(Equal(claimName + "\n"))
			DeferCleanup(func() {
				_, _ = e2e.Run("", "kubectl", "-n", sandboxNamespace, "delete", "sandboxclaim", claimName, "--ignore-not-found", "--wait=false")
			})

			listStdout, err := runLocal("", clusterCLI, "sandbox", "local", "list")
			Expect(err).NotTo(HaveOccurred())
			Expect(listStdout).To(ContainSubstring(claimName))

			execStdout, err := runLocal("", clusterCLI, "sandbox", "local", "exec", claimName, "--", "uname", "-a")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.ToLower(execStdout)).To(ContainSubstring("gvisor"))

			podName := waitForClaimReady(claimName)
			deleteStdout, err := runLocal("", clusterCLI, "sandbox", "local", "delete", claimName)
			Expect(err).NotTo(HaveOccurred())
			Expect(deleteStdout).To(BeEmpty())

			_, podErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "pod", podName)
			Expect(podErr).To(HaveOccurred())
			Expect(podErr.Error()).To(ContainSubstring("NotFound"))

			_, claimErr := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxclaim", claimName)
			Expect(claimErr).To(HaveOccurred())
			Expect(claimErr.Error()).To(ContainSubstring("NotFound"))
		})
	})
})
