package sandbox_test

import (
	"e2e"
	"flag"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var workspaceArdiaImage string

func init() {
	flag.StringVar(&workspaceArdiaImage, "workspace-ardia-image", "", "Ardia browser image to test; needs a node prepared for Ardia")
}

var _ = Describe("Ardia workspace", Label("sandbox", "workspace", "ardia"), Serial, func() {
	It("lets only the agent drive a sandboxed Ardia on its localhost pages", func() {
		if workspaceArdiaImage == "" {
			Skip("--workspace-ardia-image is not set")
		}

		rendered := e2e.MustRun("", "kubectl", "kustomize", "../../../k3s/overlays/workspace-ardia")
		rendered = strings.ReplaceAll(rendered, "${ImageRegistry}/workspace-web:${ImageTag}", workspaceWebImage)
		rendered = strings.ReplaceAll(rendered, "${ImageRegistry}/workspace-ardia:${ImageTag}", workspaceArdiaImage)
		e2e.MustRun(rendered, "kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
		DeferCleanup(func() {
			e2e.MustRun(rendered, "kubectl", "delete", "--ignore-not-found", "-f", "-")
		})

		podName := waitForWorkspace(createWorkspace("ardia"))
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
