package ardia_test

import (
	"ardia/internal/mcphttp"
	"bufio"
	"context"
	"e2e"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	testToken  = "ardia-test-token"
	readCookie = `return document.cookie || "clean"`
	setCookie  = `document.cookie = "owner=%s; Max-Age=3600"; return document.cookie`
)

func installArdia(values map[string]string) (string, string) {
	GinkgoHelper()
	nodeArchitecture := e2e.MustRun("", "kubectl", "get", "nodes", "-o", "jsonpath={.items[0].status.nodeInfo.architecture}")
	values["image"] = *ardiaImage
	values[`nodeSelector.kubernetes\.io/arch`] = nodeArchitecture
	values["credentials.secret"] = "ardia-creds"
	return e2e.InstallChart("ardia", "../chart", map[string]string{"token": testToken}, values), nodeArchitecture
}

func endpoint(ctx context.Context, namespace string) string {
	GinkgoHelper()
	e2e.MustRun("", "kubectl", "-n", namespace, "rollout", "status", "statefulset/ardia", "--timeout=3m")
	forward := exec.Command("kubectl", "--context", e2e.KubeContext, "-n", namespace,
		"port-forward", "--address=127.0.0.1", "service/ardia", ":8080")
	forward.Stderr = GinkgoWriter
	output, err := forward.StdoutPipe()
	Expect(err).NotTo(HaveOccurred())
	Expect(forward.Start()).To(Succeed())
	DeferCleanup(func() {
		_ = forward.Process.Kill()
		_ = forward.Wait()
	})

	// Ginkgo cancels the spec before cleanup sends DELETE through this tunnel.
	stop := context.AfterFunc(ctx, func() { _ = output.Close() })
	defer stop()

	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	Expect(err).NotTo(HaveOccurred())
	go func() { _, _ = io.Copy(GinkgoWriter, reader) }()

	var port int
	_, err = fmt.Sscanf(line, "Forwarding from 127.0.0.1:%d -> 8080", &port)
	Expect(err).NotTo(HaveOccurred())
	return fmt.Sprintf("http://127.0.0.1:%d/mcp", port)
}

func connect(ctx context.Context, url string) *mcp.ClientSession {
	GinkgoHelper()
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           mcphttp.NewClient(testToken, false),
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(session.Close)
	return session
}

func browserCookie(ctx context.Context, session *mcp.ClientSession, script string) (string, error) {
	GinkgoHelper()
	return browse(ctx, session, `return await withTab("http://127.0.0.1:8080/healthz", p => p.evaluate(() => { `+script+` }))`)
}

func browse(ctx context.Context, session *mcp.ClientSession, code string) (string, error) {
	GinkgoHelper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "browser_repl", Arguments: map[string]any{"code": code},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(result.Content).NotTo(BeEmpty())
	content, ok := result.Content[0].(*mcp.TextContent)
	Expect(ok).To(BeTrue())
	if result.IsError {
		return "", errors.New(content.Text)
	}
	return content.Text, nil
}

var _ = Describe("Ardia", Label("ardia"), func() {
	It("rejects invalid chart settings before deployment", Label("offline"), func() {
		for settings, reason := range map[string]string{
			"workers=0":                 "workers must be a positive integer",
			"workers=2,persistence=1Gi": "a saved profile needs exactly one worker",
			"tailnet=public":            "tailnet must be dev or prod",

			"exitNode.authSecret=tailscale":                                                 "set exitNode.address",
			"exitNode.address=bad host,exitNode.authSecret=tailscale":                       "exitNode.address must be a Tailscale IP or node name",
			"exitNode.address=home":                                                         "set exitNode.authSecret",
			"exitNode.address=home,exitNode.authSecret=tailscale,proxy.url=http://proxy:80": "choose either proxy or exitNode",

			"proxy.credentialsSecret=auth":                               "set proxy.url",
			"proxy.url=http://bad host:80":                               "set proxy.url",
			"proxy.url=https://proxy:0":                                  "set proxy.url",
			"proxy.url=http://proxy:65536":                               "set proxy.url",
			"proxy.url=socks5://proxy:1080,proxy.credentialsSecret=auth": "proxy.credentialsSecret requires HTTP or HTTPS",
		} {
			_, err := e2e.Run("", "helm", "template", "ardia", "../chart", "--set", "image="+*ardiaImage, "--set", settings)
			Expect(err).To(MatchError(ContainSubstring(reason)), settings)
		}
	})

	It("pins each agent to a browser and clears it before handing it back", func(ctx SpecContext) {
		namespace, _ := installArdia(map[string]string{"workers": "2"})
		e2e.MustRun("", "kubectl", "-n", namespace, "rollout", "status", "deployment/ardia-gateway", "--timeout=3m")
		url := endpoint(ctx, namespace)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
		Expect(err).NotTo(HaveOccurred())
		response, err := http.DefaultClient.Do(request)
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Body.Close()).To(Succeed())
		Expect(response.StatusCode).To(Equal(http.StatusUnauthorized))

		first, second, waiting := connect(ctx, url), connect(ctx, url), connect(ctx, url)
		Expect(browserCookie(ctx, first, fmt.Sprintf(setCookie, "first"))).To(ContainSubstring("owner=first"))
		_, err = browse(ctx, first, `return await withTab("http://ardia:8080/healthz", p => p.url())`)
		Expect(err).To(MatchError(ContainSubstring("ERR_CONNECTION_REFUSED")))
		Expect(browserCookie(ctx, second, readCookie)).To(ContainSubstring("clean"))
		Expect(browserCookie(ctx, second, fmt.Sprintf(setCookie, "second"))).To(ContainSubstring("owner=second"))
		_, err = browserCookie(ctx, waiting, readCookie)
		Expect(err).To(MatchError("all Ardia workers are busy"))
		Expect(browserCookie(ctx, first, readCookie)).To(ContainSubstring("owner=first"))

		Expect(first.Close()).To(Succeed())
		Expect(browserCookie(ctx, waiting, readCookie)).To(ContainSubstring("clean"))
		Expect(browserCookie(ctx, second, readCookie)).To(ContainSubstring("owner=second"))
	}, SpecTimeout(6*time.Minute))

	It("keeps a persistent cookie across a worker replacement", func(ctx SpecContext) {
		namespace, nodeArchitecture := installArdia(map[string]string{"persistence": "1Gi"})
		podUID := func() string {
			return e2e.MustRun("", "kubectl", "-n", namespace, "get", "pod/ardia-0", "-o", "jsonpath={.metadata.uid}")
		}
		first := connect(ctx, endpoint(ctx, namespace))
		Expect(browserCookie(ctx, first, fmt.Sprintf(setCookie, "saved"))).To(ContainSubstring("owner=saved"))
		e2e.MustRun("", "kubectl", "-n", namespace, "exec", "ardia-0", "--", "sh", "-c", "test -e /proc/1/environ && test ! -r /proc/1/environ")
		sandbox, err := browse(ctx, first, `return await withTab("chrome://sandbox", p => p.evaluate(() => document.body.innerText))`)
		Expect(err).NotTo(HaveOccurred())
		Expect(sandbox).To(ContainSubstring("PID namespaces\tYes"))
		Expect(sandbox).To(ContainSubstring("Network namespaces\tYes"))
		if nodeArchitecture == "amd64" {
			Expect(sandbox).To(ContainSubstring("Seccomp-BPF sandbox\tYes"))
		}
		_, err = browse(ctx, first, `return await withTab("file:///etc/os-release", p => p.title())`)
		Expect(err).To(MatchError(ContainSubstring("ERR_BLOCKED_BY_ADMINISTRATOR")))
		Expect(first.Close()).To(Succeed())

		e2e.MustRun("", "kubectl", "-n", namespace, "exec", "ardia-0", "--", "ln", "-sf", "previous-host-12345", "/data/SingletonLock")
		previous := podUID()
		e2e.MustRun("", "kubectl", "-n", namespace, "rollout", "restart", "statefulset/ardia")
		second := connect(ctx, endpoint(ctx, namespace))
		Expect(podUID()).NotTo(Equal(previous))
		Expect(browserCookie(ctx, second, readCookie)).To(ContainSubstring("owner=saved"))
	}, SpecTimeout(8*time.Minute))
})
