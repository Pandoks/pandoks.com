package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

type config struct {
	egressAddr      string
	llmAddr         string
	healthAddr      string
	allowlistFile   string
	llmUpstream     string
	llmDialAddr     string
	llmAPIKey       string
	llmMaxBodyBytes int64
}

func main() {
	var cfg config
	flag.StringVar(&cfg.egressAddr, "egress-addr", ":3128", "listen address for the HTTP CONNECT egress proxy")
	flag.StringVar(&cfg.llmAddr, "llm-addr", ":8080", "listen address for the LLM reverse proxy")
	flag.StringVar(&cfg.healthAddr, "health-addr", ":8081", "listen address for the /healthz probe server")
	flag.StringVar(&cfg.allowlistFile, "allowlist-file", "", "path to newline-delimited exact hostname allowlist")
	flag.StringVar(&cfg.llmUpstream, "llm-upstream", "", "base URL of the LLM upstream (empty disables forwarding)")
	flag.StringVar(&cfg.llmDialAddr, "llm-dial-addr", "", "optional host:port override for dialing the LLM upstream")
	flag.StringVar(&cfg.llmAPIKey, "llm-api-key", "", "API key injected into upstream LLM requests")
	flag.Int64Var(&cfg.llmMaxBodyBytes, "llm-max-body-bytes", defaultLLMMaxBodyBytes, "maximum LLM request body size in bytes")
	flag.Parse()

	if err := run(cfg); err != nil {
		log.Printf("sandbox-gateway: %v", err)
		os.Exit(1)
	}
}

func run(cfg config) error {
	if cfg.allowlistFile == "" {
		return errors.New("--allowlist-file is required")
	}

	allowlist, err := loadAllowlist(cfg.allowlistFile)
	if err != nil {
		return err
	}

	llmHandler, err := newLLMProxy(cfg.llmUpstream, cfg.llmDialAddr, cfg.llmAPIKey, cfg.llmMaxBodyBytes)
	if err != nil {
		return err
	}

	egressHandler := newEgressProxy(allowlist)

	healthMux := http.NewServeMux()
	healthMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	servers := []*http.Server{
		newHTTPServer(cfg.egressAddr, egressHandler),
		newHTTPServer(cfg.llmAddr, llmHandler),
		newHTTPServer(cfg.healthAddr, healthMux),
	}

	listeners := make([]net.Listener, 0, len(servers))
	for _, srv := range servers {
		listener, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			for _, open := range listeners {
				_ = open.Close()
			}
			return fmt.Errorf("listen %s: %w", srv.Addr, err)
		}
		listeners = append(listeners, listener)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Add(1)
		go func(server *http.Server, listener net.Listener) {
			defer wg.Done()
			if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(srv, listeners[i])
	}

	log.Printf("sandbox-gateway listening (egress=%s llm=%s health=%s allowlist=%d upstream_configured=%t)",
		listeners[0].Addr(), listeners[1].Addr(), listeners[2].Addr(), len(allowlist), cfg.llmUpstream != "")

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errCh:
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shutdownCtx)
	}
	wg.Wait()

	return serveErr
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}
