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

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var (
	errBusy  = errors.New("all Ardia workers are busy")
	errLost  = &jsonrpc.Error{Code: -32091, Message: "browser connection lost, start a new MCP session"}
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
	session  *mcp.ServerSession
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

func (s *service) register(ctx context.Context, session *mcp.ServerSession) {
	lifetime, cancel := context.WithCancel(ctx)
	browser := &lease{session: session, lifetime: lifetime, cancel: cancel, done: make(chan struct{})}
	s.sessions.Store(session.ID(), browser)
	go func() {
		_ = session.Wait()
		cancel()
		browser.mu.Lock()
		browser.close()
		browser.mu.Unlock()
		close(browser.done)
		s.sessions.Delete(session.ID())
	}()
}

func (s *service) call(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	value, ok := s.sessions.Load(request.Session.ID())
	if !ok {
		return nil, errors.New("initialize the MCP session before using Ardia")
	}
	browser := value.(*lease)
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
	params := &mcp.CallToolParams{
		Name: request.Params.Name, Meta: request.Params.Meta,
		InputResponses: request.Params.InputResponses, RequestState: request.Params.RequestState,
	}
	if request.Params.Arguments != nil {
		params.Arguments = request.Params.Arguments
	}
	result, err := browser.client.CallTool(ctx, params)
	if errors.Is(err, mcp.ErrSessionMissing) || errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, errLost) {
		// Retain the closed client so this session can never acquire a different browser.
		browser.close()
		return nil, errLost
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
	server := mcp.NewServer(info.ServerInfo, &mcp.ServerOptions{
		Instructions: info.Instructions,
		Capabilities: info.Capabilities,
	})
	for tool, err := range discovery.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		server.AddTool(tool, s.call)
	}
	return server, nil
}

func (s *service) handler(ctx context.Context, server *mcp.Server, token string, idle time.Duration) http.Handler {
	// Register before the client receives a session ID and can send DELETE.
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(callCtx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			result, err := next(callCtx, method, request)
			if method == "initialize" && err == nil {
				s.register(ctx, request.GetSession().(*mcp.ServerSession))
			}
			return result, err
		}
	})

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
			if value, ok := s.sessions.Load(id); ok {
				version := r.Header.Get("Mcp-Protocol-Version")
				if version != "" && !slices.Contains(mcp.SupportedProtocolVersions(), version) {
					http.Error(w, "unsupported MCP protocol version", http.StatusBadRequest)
					return
				}

				// Cancel before Close waits for in-flight calls. Acknowledge only after the browser exits.
				browser := value.(*lease)
				browser.cancel()
				_ = browser.session.Close()
				<-browser.done
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		api.ServeHTTP(w, r)
	})
	return mux
}

func run(ctx context.Context) error {
	profile := flag.String("profile-dir", "", "persistent browser directory (default disposable)")
	proxy := flag.String("proxy", "", "HTTP, HTTPS or SOCKS5 proxy URL with port")
	workers := flag.String("workers", "", "comma-separated worker host:port addresses")
	idle := flag.Duration("idle-timeout", 5*time.Minute, "MCP session idle timeout")
	flag.Parse()
	token := strings.TrimSpace(os.Getenv("ARDIA_TOKEN"))
	credentials, authenticated := os.LookupEnv("ARDIA_PROXY_CREDENTIALS")
	if flag.NArg() != 0 || token == "" || strings.ContainsAny(token, "\r\n") || *idle <= 0 {
		return errors.New("expected ARDIA_TOKEN and a positive idle timeout")
	}

	var service service
	if *workers != "" {
		if *profile != "" || *proxy != "" || authenticated {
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
		if !validProxy(*proxy, authenticated) {
			return errors.New("expected a single HTTP(S) or unauthenticated SOCKS5 proxy with port")
		}
		if authenticated {
			local, err := authenticatedProxy(ctx, *proxy, credentials)
			if err != nil {
				return err
			}
			*proxy = local
		}
		service.start = func(startup context.Context) (*mcp.ClientSession, func(), error) {
			if !service.busy.CompareAndSwap(false, true) {
				return nil, nil, errBusy
			}
			client, closeBrowser, err := startBrowser(startup, *profile, *proxy)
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
		Handler:           service.handler(ctx, server, token, *idle),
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
	if os.Getpid() != 1 {
		log.Fatal("run ardia-service as PID 1 in its own container")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
