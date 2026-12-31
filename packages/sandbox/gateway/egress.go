package main

import (
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	egressDialTimeout    = 15 * time.Second
	maxConcurrentTunnels = 512
)

var (
	errDisallowedRemoteAddr = errors.New("resolved address is not allowed")

	blockedIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
)

func egressDialControl(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	addr := addrPort.Addr()
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return errDisallowedRemoteAddr
	}
	for _, prefix := range blockedIPv4Prefixes {
		if prefix.Contains(addr) {
			return errDisallowedRemoteAddr
		}
	}
	return nil
}

type egressProxy struct {
	allowlist map[string]struct{}
	dialer    *net.Dialer
	sem       chan struct{}
}

func newEgressProxy(allowlist map[string]struct{}) *egressProxy {
	return &egressProxy{
		allowlist: allowlist,
		dialer: &net.Dialer{
			Timeout: egressDialTimeout,
			Control: egressDialControl,
		},
		sem: make(chan struct{}, maxConcurrentTunnels),
	}
}

func newWorkspaceEgressProxy(allowlist, workspaceHosts map[string]struct{}) *egressProxy {
	hosts := maps.Clone(allowlist)
	maps.Copy(hosts, workspaceHosts)
	return newEgressProxy(hosts)
}

func (proxy *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		w.Header().Set("Allow", http.MethodConnect)
		http.Error(w, "only HTTP CONNECT is allowed", http.StatusMethodNotAllowed)
		return
	}

	host, port, err := net.SplitHostPort(r.URL.Host)
	if err != nil || host == "" || r.RequestURI != r.URL.Host {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}
	if port != "443" {
		http.Error(w, "only port 443 is allowed", http.StatusForbidden)
		return
	}

	normalizedHost := strings.ToLower(host)
	if _, ok := proxy.allowlist[normalizedHost]; !ok {
		http.Error(w, "host is not on the egress allowlist", http.StatusForbidden)
		return
	}

	select {
	case proxy.sem <- struct{}{}:
		defer func() { <-proxy.sem }()
	default:
		http.Error(w, "too many concurrent tunnels", http.StatusServiceUnavailable)
		return
	}

	upstreamConn, err := proxy.dialer.DialContext(r.Context(), "tcp4", net.JoinHostPort(normalizedHost, "443"))
	if err != nil {
		if errors.Is(err, errDisallowedRemoteAddr) {
			http.Error(w, "resolved address is not allowed", http.StatusForbidden)
			return
		}
		http.Error(w, "failed to connect to upstream", http.StatusBadGateway)
		return
	}
	defer func() { _ = upstreamConn.Close() }()

	clientConn, clientBuf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, "connection hijack failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = clientConn.Close() }()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		log.Printf("egress: write connect response: %v", err)
		return
	}

	tunnel(clientConn, clientBuf.Reader, upstreamConn, idleTimeout)
}

func tunnel(clientConn net.Conn, clientReader io.Reader, upstreamConn net.Conn, drainTimeout time.Duration) {
	var draining atomic.Bool

	relay := func(dst, srcConn net.Conn, src io.Reader) error {
		buffer := make([]byte, 32<<10)
		for {
			count, readErr := src.Read(buffer)
			if count > 0 {
				if draining.Load() {
					_ = dst.SetWriteDeadline(time.Now().Add(drainTimeout))
				}
				if _, err := dst.Write(buffer[:count]); err != nil {
					return err
				}
			}
			if readErr != nil {
				return readErr
			}
			if draining.Load() {
				_ = srcConn.SetReadDeadline(time.Now().Add(drainTimeout))
			}
		}
	}

	run := func(dst, srcConn net.Conn, src io.Reader) {
		if err := relay(dst, srcConn, src); !errors.Is(err, io.EOF) {
			_ = clientConn.Close()
			_ = upstreamConn.Close()
			return
		}
		_ = dst.(*net.TCPConn).CloseWrite()
		draining.Store(true)
		deadline := time.Now().Add(drainTimeout)
		_ = dst.SetReadDeadline(deadline)
		_ = srcConn.SetWriteDeadline(deadline)
	}

	var relays sync.WaitGroup
	relays.Go(func() { run(upstreamConn, clientConn, clientReader) })
	relays.Go(func() { run(clientConn, upstreamConn, upstreamConn) })
	relays.Wait()
}
