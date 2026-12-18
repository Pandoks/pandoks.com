package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	errBusy  = errors.New("all Ardia workers are busy")
	hostname = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)
)

func validAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return false
	}
	if strings.HasPrefix(address, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	return hostname.MatchString(host)
}

func validProxy(proxy string, authenticated bool) bool {
	if proxy == "" {
		return !authenticated
	}
	scheme, address, ok := strings.Cut(proxy, "://")
	return ok && (scheme == "http" || scheme == "https" || (scheme == "socks5" && !authenticated)) && validAddress(address)
}

func connect(ctx context.Context, transport mcp.Transport) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "ardia-service", Version: "1"}, nil)
	return client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
}

type lease struct {
	mu       sync.Mutex
	client   *mcp.ClientSession
	release  func()
	lifetime context.Context
	cancel   context.CancelFunc
	done     chan struct{}
}

func (browser *lease) close() {
	if browser.release != nil {
		if err := browser.client.Close(); err != nil {
			log.Printf("closing Ardia connection: %v", err)
		}
		browser.release()
		browser.release = nil
	}
}

type service struct {
	start    func(context.Context) (*mcp.ClientSession, func(), error)
	sessions sync.Map
	busy     atomic.Bool
}

func (s *service) call(lifetime, ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	session := request.Session
	id := session.ID()
	lifetime, cancel := context.WithCancel(lifetime)
	value, loaded := s.sessions.LoadOrStore(id, &lease{lifetime: lifetime, cancel: cancel, done: make(chan struct{})})
	browser := value.(*lease)
	if loaded {
		cancel()
	} else {
		go func() {
			_ = session.Wait()
			cancel()
			browser.close()
			close(browser.done)
			s.sessions.Delete(id)
		}()
	}

	browser.mu.Lock()
	defer browser.mu.Unlock()
	if err := errors.Join(browser.lifetime.Err(), ctx.Err()); err != nil {
		return nil, err
	}
	// Allow the full ten-minute Ardia script timeout plus browser startup.
	ctx, cancelCall := context.WithTimeout(ctx, 11*time.Minute)
	defer cancelCall()
	stop := context.AfterFunc(browser.lifetime, cancelCall)
	defer stop()
	if browser.client == nil {
		client, release, err := s.start(ctx)
		if err != nil {
			result := &mcp.CallToolResult{}
			result.SetError(err)
			return result, nil
		}
		browser.client = client
		browser.release = release
	}
	result, err := browser.client.CallTool(ctx, &mcp.CallToolParams{
		Name: request.Params.Name, Arguments: request.Params.Arguments,
	})
	if errors.Is(err, mcp.ErrSessionMissing) || errors.Is(err, mcp.ErrConnectionClosed) {
		// Retain the closed client so this session can never acquire a different browser.
		browser.close()
		return nil, errors.New("browser connection lost, start a new MCP session")
	}
	return result, err
}

func (s *service) discover(ctx context.Context) (*mcp.Server, error) {
	directory, err := os.MkdirTemp("", "ardia-discovery-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	discovery, err := connect(ctx, ardiaTransport(directory))
	if err != nil {
		return nil, err
	}
	defer func() { _ = discovery.Close() }()
	info := discovery.InitializeResult()
	server := mcp.NewServer(info.ServerInfo, &mcp.ServerOptions{Instructions: info.Instructions, Capabilities: info.Capabilities})
	for tool, err := range discovery.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		server.AddTool(tool, func(callCtx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return s.call(ctx, callCtx, request)
		})
	}
	return server, nil
}

// The SDK closes the session before replying, but the browser must also release its profile.
type deleteResponse struct {
	http.ResponseWriter
	wait func()
}

func (response deleteResponse) WriteHeader(code int) {
	if code == http.StatusNoContent {
		response.wait()
	}
	response.ResponseWriter.WriteHeader(code)
}

func (s *service) handler(server *mcp.Server, token string, idle time.Duration) http.Handler {
	api := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{SessionTimeout: idle, JSONResponse: true})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	authorization := []byte("Bearer " + token)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Values("Origin") != nil {
			http.Error(w, "origin forbidden", http.StatusForbidden)
			return
		}
		headers := r.Header.Values("Authorization")
		if len(headers) != 1 || subtle.ConstantTimeCompare([]byte(headers[0]), authorization) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id := r.Header.Get("Mcp-Session-Id")
		if id == "" && r.Method == http.MethodPost && r.Header.Get("X-Ardia-Worker") == "1" && s.busy.Load() {
			http.Error(w, errBusy.Error(), http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodDelete {
			version := r.Header.Get("Mcp-Protocol-Version")
			if version == "" || slices.Contains(mcp.SupportedProtocolVersions(), version) {
				if value, ok := s.sessions.Load(id); ok {
					value.(*lease).cancel()
				}
			}
			w = deleteResponse{w, func() {
				if value, ok := s.sessions.Load(id); ok {
					<-value.(*lease).done
				}
			}}
		}
		api.ServeHTTP(w, r)
	})
	return mux
}

func run(ctx context.Context) error {
	tokenFile := flag.String("token-file", "", "file containing the API bearer token")
	profile := flag.String("profile-dir", "", "persistent browser directory (default disposable)")
	proxy := flag.String("proxy", "", "HTTP, HTTPS or SOCKS5 proxy URL with port")
	credentials := flag.String("proxy-credentials-file", "", "HTTP proxy username:password file")
	workers := flag.String("workers", "", "comma-separated worker host:port addresses")
	idle := flag.Duration("idle-timeout", 5*time.Minute, "MCP session idle timeout")
	flag.Parse()
	if flag.NArg() != 0 || *tokenFile == "" || *idle <= 0 {
		return errors.New("expected --token-file and a positive idle timeout")
	}
	data, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return errors.New("empty bearer token")
	}

	var service service
	if *workers != "" {
		if *profile != "" || *proxy != "" || *credentials != "" {
			return errors.New("--workers cannot be combined with browser flags")
		}
		addresses := strings.Split(*workers, ",")
		for _, address := range addresses {
			if !validAddress(address) {
				return errors.New("expected worker host:port")
			}
		}
		service.start = remotePool(addresses, token)
	} else {
		if *profile != "" && !filepath.IsAbs(*profile) {
			return errors.New("--profile-dir must be absolute")
		}
		if !validProxy(*proxy, *credentials != "") {
			return errors.New("expected a single HTTP(S) or unauthenticated SOCKS5 proxy with port")
		}
		if *credentials != "" {
			credentialsData, err := os.ReadFile(*credentials)
			if err != nil {
				return err
			}
			*proxy, err = authenticatedProxy(ctx, *proxy, credentialsData)
			if err != nil {
				return err
			}
		}
		service.start = func(startup context.Context) (*mcp.ClientSession, func(), error) {
			if !service.busy.CompareAndSwap(false, true) {
				return nil, nil, errBusy
			}
			client, closeBrowser, err := startBrowser(ctx, startup, *profile, *proxy)
			if err != nil {
				service.busy.Store(false)
				return nil, nil, err
			}
			return client, func() {
				closeBrowser()
				service.busy.Store(false)
			}, nil
		}
	}

	server, err := service.discover(ctx)
	if err != nil {
		return fmt.Errorf("discovering Ardia tools: %w", err)
	}
	httpServer := &http.Server{
		Addr:              ":8080",
		Handler:           service.handler(server, token, *idle),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	stop := context.AfterFunc(ctx, func() { _ = httpServer.Close() })
	defer stop()
	err = httpServer.ListenAndServe()
	for session := range server.Sessions() {
		_ = session.Close()
	}
	service.sessions.Range(func(_, value any) bool {
		<-value.(*lease).done
		return true
	})
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
