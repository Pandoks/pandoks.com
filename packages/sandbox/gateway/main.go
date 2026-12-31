package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	egressAddr        = ":3128"
	llmAddr           = ":8080"
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 60 * time.Second
)

func main() {
	allowlist := make(map[string]struct{})
	var llmUpstream, llmDialAddr, llmAPIKey string

	flag.Func("allow-host", "allowed exact egress hostname (repeatable)", func(host string) error {
		allowlist[strings.ToLower(host)] = struct{}{}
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

	egressListener, err := net.Listen("tcp4", egressAddr) // #nosec G102 -- sandbox pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}
	llmListener, err := net.Listen("tcp4", llmAddr) // #nosec G102 -- sandbox pods must connect; NetworkPolicy restricts access
	if err != nil {
		log.Fatalf("sandbox-gateway: %v", err)
	}

	egressServer := newHTTPServer(newEgressProxy(allowlist))
	llmServer := newHTTPServer(llmHandler)

	errCh := make(chan error, 2)
	go func() { errCh <- egressServer.Serve(egressListener) }()
	go func() { errCh <- llmServer.Serve(llmListener) }()

	log.Printf("sandbox-gateway listening (egress=%s llm=%s allowlist=%d upstream_configured=%t)",
		egressListener.Addr(), llmListener.Addr(), len(allowlist), llmUpstream != "")

	log.Fatalf("sandbox-gateway: %v", <-errCh)
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}
}
