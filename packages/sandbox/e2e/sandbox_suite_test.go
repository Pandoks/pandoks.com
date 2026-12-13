package sandbox_test

import (
	"bytes"
	"e2e"
	"flag"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var sandboxImage, gatewayImage string

func init() {
	flag.StringVar(&sandboxImage, "sandbox-image", "ghcr.io/pandoks/sandbox:latest", "Sandbox image to test")
	flag.StringVar(&gatewayImage, "sandbox-gateway-image", "ghcr.io/pandoks/sandbox-gateway:latest", "Sandbox gateway image to test")
}

func TestSandbox(t *testing.T) {
	e2e.RunSuite(t, "Sandbox e2e")
}

func runLocal(stdin, executable string, arguments ...string) (string, error) {
	command := exec.Command(executable, arguments...)
	command.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %v\n%s", executable, strings.Join(arguments, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

var _ = SynchronizedBeforeSuite(func() {
	if _, err := e2e.Run("", "kubectl", "get", "crd", "sandboxtemplates.extensions.agents.x-k8s.io"); err != nil {
		e2e.MustRun("", "kubectl", "apply", "--server-side", "-k", "../../../k3s/bootstrap/sandbox")
	}
	for _, crdName := range []string{
		"sandboxtemplates.extensions.agents.x-k8s.io",
		"sandboxwarmpools.extensions.agents.x-k8s.io",
	} {
		e2e.MustRun("", "kubectl", "wait", "--for=condition=Established", "crd/"+crdName, "--timeout=180s")
	}

	renderedSandbox := e2e.MustRun("", "kubectl", "kustomize", "../../../k3s/overlays/sandbox")
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox:${ImageTag}", sandboxImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox-gateway:${ImageTag}", gatewayImage)

	e2e.MustRun(renderedSandbox, "kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
	e2e.MustRun("", "kubectl", "-n", "sandbox", "patch", "sandboxwarmpool", "sandbox",
		"--type=merge", "--patch-file", "../../../k3s/overlays/local/sandbox-patch.yaml")

	e2e.MustRun("", "kubectl", "-n", "sandbox-system", "rollout", "status", "deploy/sandbox-gateway", "--timeout=180s")

	Eventually(func(g Gomega) {
		readyReplicas, err := e2e.Run("", "kubectl", "-n", "sandbox", "get", "sandboxwarmpool", "sandbox", "-o", "jsonpath={.status.readyReplicas}")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(readyReplicas)).To(Equal("1"))
	}).WithTimeout(3 * time.Minute).Should(Succeed())
}, func() {})
