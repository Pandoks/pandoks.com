package sandbox_test

import (
	"bytes"
	"e2e"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var sandboxImage string

func init() {
	flag.StringVar(&sandboxImage, "sandbox-image", "ghcr.io/pandoks/sandbox:latest", "Sandbox image to test")
}

func TestSandbox(t *testing.T) {
	e2e.RunSuite(t, "Sandbox e2e")
}

func repoRoot() string {
	_, currentFile, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "../../.."))
}

func runLocal(executable string, arguments ...string) (string, error) {
	command := exec.Command(executable, arguments...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %v\n%s", executable, strings.Join(arguments, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

var agentSandboxURLPattern = regexp.MustCompile(`https://github\.com/kubernetes-sigs/agent-sandbox/releases/download/[^\s]+`)

var _ = SynchronizedBeforeSuite(func() {
	root := repoRoot()

	bootstrapKustomization, err := os.ReadFile(filepath.Join(root, "k3s/bootstrap/local/kustomization.yaml"))
	Expect(err).NotTo(HaveOccurred())
	controllerURL := agentSandboxURLPattern.FindString(string(bootstrapKustomization))
	Expect(controllerURL).NotTo(BeEmpty(), "agent-sandbox release URL missing from k3s/bootstrap/local/kustomization.yaml")

	if _, err := e2e.Run("", "kubectl", "get", "crd", "sandboxclaims.extensions.agents.x-k8s.io"); err != nil {
		e2e.MustRun("", "kubectl", "apply", "--server-side", "-f", controllerURL)
	}
	for _, crdName := range []string{
		"sandboxes.agents.x-k8s.io",
		"sandboxclaims.extensions.agents.x-k8s.io",
		"sandboxtemplates.extensions.agents.x-k8s.io",
		"sandboxwarmpools.extensions.agents.x-k8s.io",
	} {
		e2e.MustRun("", "kubectl", "wait", "--for=condition=Established", "crd/"+crdName, "--timeout=180s")
	}
	e2e.MustRun("", "kubectl", "-n", "agent-sandbox-system", "rollout", "status", "deploy/agent-sandbox-controller", "--timeout=180s")

	renderedSandbox, err := runLocal("kustomize", "build", filepath.Join(root, "k3s/overlays/sandbox"), "--load-restrictor", "LoadRestrictionsNone")
	Expect(err).NotTo(HaveOccurred())
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox:${ImageTag}", sandboxImage)

	e2e.MustRun(renderedSandbox, "kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")
	e2e.MustRun("", "kubectl", "-n", "sandbox", "patch", "sandboxwarmpool", "sandbox",
		"--type=merge", "--patch-file", filepath.Join(root, "k3s/overlays/local/sandbox-patch.yaml"))

	Eventually(func(g Gomega) {
		readyReplicas, err := e2e.Run("", "kubectl", "-n", "sandbox", "get", "sandboxwarmpool", "sandbox", "-o", "jsonpath={.status.readyReplicas}")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(readyReplicas)).To(Equal("1"))
	}).WithTimeout(3 * time.Minute).Should(Succeed())
}, func() {})
