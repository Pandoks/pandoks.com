package sandbox_test

import (
	"e2e"
	"flag"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	sandboxImage, gatewayImage, blenderImage, ardiaImage, mlGPUImage                    string
	workspaceCodingImage, workspaceBlenderImage, workspaceVideoImage, workspaceWebImage string
	workspaceArdiaImage                                                                 string
)

func init() {
	flag.StringVar(&sandboxImage, "sandbox-image", "ghcr.io/pandoks/sandbox:latest", "Sandbox image to test")
	flag.StringVar(&gatewayImage, "sandbox-gateway-image", "ghcr.io/pandoks/sandbox-gateway:latest", "Sandbox gateway image to test")
	flag.StringVar(&blenderImage, "sandbox-blender-image", "ghcr.io/pandoks/sandbox-blender:latest", "Sandbox blender image to test")
	flag.StringVar(&mlGPUImage, "sandbox-ml-gpu-image", "ghcr.io/pandoks/sandbox-ml-gpu:latest", "PyTorch worker image to test")
	flag.StringVar(&ardiaImage, "sandbox-ardia-image", "ghcr.io/pandoks/sandbox-ardia:latest", "Sandbox ardia script image to test")
	flag.StringVar(&workspaceCodingImage, "workspace-coding-image", "ghcr.io/pandoks/workspace-coding:latest", "Coding workspace image to test")
	flag.StringVar(&workspaceBlenderImage, "workspace-blender-image", "ghcr.io/pandoks/workspace-blender:latest", "Blender workspace image to test")
	flag.StringVar(&workspaceVideoImage, "workspace-video-image", "ghcr.io/pandoks/workspace-video:latest", "Video workspace image to test")
	flag.StringVar(&workspaceWebImage, "workspace-web-image", "ghcr.io/pandoks/workspace-web:latest", "Web workspace image to test")
	flag.StringVar(&workspaceArdiaImage, "workspace-ardia-image", "ghcr.io/pandoks/workspace-ardia:latest", "Ardia browser image to test")
}

func TestSandbox(t *testing.T) {
	e2e.RunSuite(t, "Sandbox e2e")
}

var _ = SynchronizedBeforeSuite(func() {
	e2e.MustRun("", "kubectl", "apply", "--server-side", "-k", "../../../k3s/bootstrap/sandbox")
	crdNames := []string{
		"sandboxes.agents.x-k8s.io",
		"sandboxclaims.extensions.agents.x-k8s.io",
		"sandboxtemplates.extensions.agents.x-k8s.io",
		"sandboxwarmpools.extensions.agents.x-k8s.io",
	}
	for _, crdName := range crdNames {
		e2e.MustRun("", "kubectl", "wait", "--for=condition=Established", "crd/"+crdName, "--timeout=180s")
	}

	// Every API server refuses its own first unpaged LIST of a new CRD, and k3d's load balancer hides which one answers.
	serverNodes := strings.Fields(e2e.MustRun("", "kubectl", "get", "nodes",
		"-l", "node-role.kubernetes.io/control-plane", "-o", "jsonpath={.items[*].metadata.name}"))
	Expect(serverNodes).NotTo(BeEmpty())
	for _, serverNode := range serverNodes {
		Eventually(func() error {
			_, err := runLocal("docker", "exec", serverNode, "kubectl", "get", strings.Join(crdNames, ","), "--all-namespaces", "--chunk-size=0")
			return err
		}).WithTimeout(3 * time.Minute).Should(Succeed())
	}

	renderedSandbox := e2e.MustRun("", "kubectl", "kustomize", "../../../k3s/overlays/sandbox")
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox:${ImageTag}", sandboxImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox-gateway:${ImageTag}", gatewayImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox-blender:${ImageTag}", blenderImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox-ml-gpu:${ImageTag}", mlGPUImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/sandbox-ardia:${ImageTag}", ardiaImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/workspace-coding:${ImageTag}", workspaceCodingImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/workspace-blender:${ImageTag}", workspaceBlenderImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/workspace-video:${ImageTag}", workspaceVideoImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/workspace-web:${ImageTag}", workspaceWebImage)
	renderedSandbox = strings.ReplaceAll(renderedSandbox, "${ImageRegistry}/workspace-ardia:${ImageTag}", workspaceArdiaImage)
	renderedSandbox = strings.Replace(renderedSandbox, "replicas: 2", "replicas: 1", 1)

	e2e.MustRun(renderedSandbox, "kubectl", "apply", "--server-side", "--force-conflicts", "-f", "-")

	e2e.MustRun("", "kubectl", "-n", "sandbox-system", "rollout", "status", "deploy/sandbox-gateway", "--timeout=180s")

	Eventually(func(g Gomega) {
		readyReplicas, err := e2e.Run("", "kubectl", "-n", sandboxNamespace, "get", "sandboxwarmpool", "sandbox", "-o", "jsonpath={.status.readyReplicas}")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.TrimSpace(readyReplicas)).To(Equal("1"))
	}).WithTimeout(3 * time.Minute).Should(Succeed())
}, func() {})
