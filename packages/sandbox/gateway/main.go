package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sandbox/gateway/internal/servicetls"
	"strings"
	"time"
)

const (
	egressAddr        = ":3128"
	workspaceAddr     = ":3129"
	apiAddr           = ":8080"
	workerAddr        = ":8081"
	workspaceRunsAddr = ":8082"
	deviceAddr        = ":8083"
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 60 * time.Second

	tlsDir              = "/etc/sandbox-gateway"
	workspaceAccessName = "workspace-access.sandbox-system.svc.cluster.local"
)

func main() {
	allowlist := make(map[string]struct{})
	workspaceHosts := make(map[string]struct{})
	tools := make(map[string]struct{})
	var llmUpstream, llmDialAddr, llmAPIKey string

	flag.Func("allow-host", "allowed exact egress hostname (repeatable)", func(host string) error {
		allowlist[strings.ToLower(host)] = struct{}{}
		return nil
	})
	flag.Func("workspace-allow-host", "exact egress hostname allowed only for workspaces, in addition to --allow-host (repeatable)", func(host string) error {
		workspaceHosts[strings.ToLower(host)] = struct{}{}
		return nil
	})
	flag.Func("tool", "allowed async run tool name (repeatable); command is only for an owner's own jobs", func(tool string) error {
		if !isValidToolName(tool) {
			return fmt.Errorf("invalid --tool %q (must be a lowercase DNS label other than run)", tool)
		}
		tools[tool] = struct{}{}
		return nil
	})
	flag.StringVar(&llmUpstream, "llm-upstream", "", "base URL of the LLM upstream (empty disables forwarding)")
	flag.StringVar(&llmDialAddr, "llm-dial-addr", "", "host:port for dialing the LLM upstream")
	flag.StringVar(&llmAPIKey, "llm-api-key", "", "API key injected into upstream LLM requests")
	flag.Parse()

	if len(allowlist) == 0 {
		log.Fatalf("sandbox-gateway: at least one --allow-host is required")
	}

	llmHandler, err := newLLMProxy(llmUpstream, llmDialAddr, llmAPIKey)
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	secrets := os.DirFS("/var/run/secrets")
	kube, err := newKubeClient(secrets)
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	runs, err := newRunGateway(kube, runDataDir, tools)
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}

	api := http.NewServeMux()
	runs.registerRunRoutes(api, runs.authenticateAgent)
	api.Handle("/", llmHandler)

	serverTLS, err := servicetls.Load(tlsDir)
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}

	egressListener, err := net.Listen("tcp4", egressAddr) // #nosec G102 -- sandbox pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	workspaceListener, err := net.Listen("tcp4", workspaceAddr) // #nosec G102 -- workspace pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	apiListener, err := tls.Listen("tcp4", apiAddr, serverTLS) // #nosec G102 -- sandbox pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	workerListener, err := tls.Listen("tcp4", workerAddr, serverTLS) // #nosec G102 -- worker pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	workspaceRunsListener, err := tls.Listen("tcp4", workspaceRunsAddr, serverTLS) // #nosec G102 -- workspace pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}

	deviceListener, err := tls.Listen("tcp4", deviceAddr, requireWorkspaceAccess(serverTLS)) // #nosec G102 -- workspace-access must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}

	errCh := make(chan error, 6)
	go func() { errCh <- newHTTPServer(newEgressProxy(allowlist)).Serve(egressListener) }()
	go func() {
		errCh <- newHTTPServer(newWorkspaceEgressProxy(allowlist, workspaceHosts)).Serve(workspaceListener)
	}()
	go func() { errCh <- newHTTPServer(api).Serve(apiListener) }()
	go func() { errCh <- newHTTPServer(runs.workerHandler()).Serve(workerListener) }()
	go func() { errCh <- newHTTPServer(runs.workspaceHandler()).Serve(workspaceRunsListener) }()
	go func() { errCh <- newHTTPServer(runs.deviceHandler()).Serve(deviceListener) }()
	go runs.startGC(context.Background())
	go runs.startDeviceRunExpiry(context.Background())
	go runs.startJobChecks(context.Background())

	log.Printf("sandbox-gateway listening (egress=%s workspace=%s api=%s worker=%s workspace_runs=%s devices=%s allowlist=%d workspace_hosts=%d tools=%d upstream_configured=%t)",
		egressListener.Addr(), workspaceListener.Addr(), apiListener.Addr(), workerListener.Addr(), workspaceRunsListener.Addr(), deviceListener.Addr(), len(allowlist), len(workspaceHosts), len(tools), llmUpstream != "")

	log.Fatalf("sandbox-gateway: %v", <-errCh)
}

// requireWorkspaceAccess also checks the client's name, because the issuer signs other services' client certificates.
func requireWorkspaceAccess(config *tls.Config) *tls.Config {
	config = config.Clone()
	config.ClientAuth = tls.RequireAndVerifyClientCert
	config.VerifyConnection = func(state tls.ConnectionState) error {
		return state.PeerCertificates[0].VerifyHostname(workspaceAccessName)
	}
	return config
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}
}
