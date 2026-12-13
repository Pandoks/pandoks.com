package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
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
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" {
			return errors.New("empty host")
		}
		allowlist[host] = struct{}{}
		return nil
	})
	flag.StringVar(&llmUpstream, "llm-upstream", "", "base URL of the LLM upstream (empty disables forwarding)")
	flag.StringVar(&llmDialAddr, "llm-dial-addr", "", "optional host:port override for dialing the LLM upstream")
	flag.StringVar(&llmAPIKey, "llm-api-key", "", "API key injected into upstream LLM requests")
	flag.Parse()

	if err := run(allowlist, llmUpstream, llmDialAddr, llmAPIKey); err != nil {
		log.Printf("sandbox-gateway: %v", err)
		os.Exit(1)
	}
}

func run(allowlist map[string]struct{}, llmUpstream, llmDialAddr, llmAPIKey string) error {
	if len(allowlist) == 0 {
		return errors.New("at least one --allow-host is required")
	}

	llmHandler, err := newLLMProxy(llmUpstream, llmDialAddr, llmAPIKey)
	if err != nil {
		return err
	}

	egressListener, err := listenIPv4(egressAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", egressAddr, err)
	}
	llmListener, err := listenIPv4(llmAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", llmAddr, err)
	}

	egressServer := newHTTPServer(newEgressProxy(allowlist))
	llmServer := newHTTPServer(llmHandler)

	errCh := make(chan error, 2)
	go func() { errCh <- egressServer.Serve(egressListener) }()
	go func() { errCh <- llmServer.Serve(llmListener) }()

	log.Printf("sandbox-gateway listening (egress=%s llm=%s allowlist=%d upstream_configured=%t)",
		egressListener.Addr(), llmListener.Addr(), len(allowlist), llmUpstream != "")

	return <-errCh
}

func listenIPv4(addr string) (net.Listener, error) {
	return net.Listen("tcp4", addr)
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}
}
