package main

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"
)

const (
	egressDialTimeout    = 15 * time.Second
	maxConcurrentTunnels = 64
)

var (
	errDisallowedRemoteAddr = errors.New("resolved address is not allowed")

	blockedIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
)

func isAllowedRemoteAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.Is4() || !addr.IsGlobalUnicast() {
		return false
	}
	if addr.IsPrivate() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedIPv4Prefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

func egressDialControl(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil || !isAllowedRemoteAddr(addrPort.Addr()) {
		return errDisallowedRemoteAddr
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
			Timeout:   egressDialTimeout,
			KeepAlive: 30 * time.Second,
			Control:   egressDialControl,
		},
		sem: make(chan struct{}, maxConcurrentTunnels),
	}
}

func (proxy *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		w.Header().Set("Allow", http.MethodConnect)
		http.Error(w, "only HTTP CONNECT is allowed", http.StatusMethodNotAllowed)
		return
	}

	host, port, err := net.SplitHostPort(r.URL.Host)
	if err != nil || host == "" {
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

	tunnel(clientConn, clientBuf.Reader, upstreamConn)
}

func tunnel(clientConn net.Conn, clientReader io.Reader, upstreamConn net.Conn) {
	done := make(chan struct{}, 2)

	go func() {
		_, _ = io.Copy(upstreamConn, clientReader)
		done <- struct{}{}
	}()

	go func() {
		_, _ = io.Copy(clientConn, upstreamConn)
		done <- struct{}{}
	}()

	<-done
	_ = clientConn.Close()
	_ = upstreamConn.Close()
	<-done
}
