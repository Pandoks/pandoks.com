package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"
)

const egressDialTimeout = 15 * time.Second

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func loadAllowlist(path string) (map[string]struct{}, error) {
	// G304: path comes from the gateway's own CLI flag in its pod manifest
	file, err := os.Open(path) //nolint:gosec
	if err != nil {
		return nil, fmt.Errorf("open allowlist %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	return parseAllowlist(file)
}

func parseAllowlist(reader io.Reader) (map[string]struct{}, error) {
	allowed := make(map[string]struct{})
	scanner := bufio.NewScanner(reader)
	lineNumber := 0

	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		host := strings.ToLower(line)
		if !isValidExactHostname(host) {
			return nil, fmt.Errorf("allowlist line %d: invalid exact hostname %q", lineNumber, line)
		}
		allowed[host] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read allowlist: %w", err)
	}
	if len(allowed) == 0 {
		return nil, errors.New("allowlist is empty")
	}
	return allowed, nil
}

func isValidExactHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return false
	}

	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			ch := label[i]
			isLower := ch >= 'a' && ch <= 'z'
			isDigit := ch >= '0' && ch <= '9'
			if !isLower && !isDigit && ch != '-' {
				return false
			}
		}
	}
	return true
}

func isAllowedRemoteAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() {
		return false
	}
	if addr.IsPrivate() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

type egressProxy struct {
	allowlist map[string]struct{}
	lookupIP  func(ctx context.Context, host string) ([]netip.Addr, error)
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
}

func newEgressProxy(allowlist map[string]struct{}) *egressProxy {
	dialer := &net.Dialer{
		Timeout:   egressDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	return &egressProxy{
		allowlist: allowlist,
		lookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial: dialer.DialContext,
	}
}

func (proxy *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		w.Header().Set("Allow", http.MethodConnect)
		http.Error(w, "only HTTP CONNECT is allowed", http.StatusMethodNotAllowed)
		return
	}

	authority := r.URL.Host
	if authority == "" || (r.Host != "" && !strings.EqualFold(r.Host, authority)) {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}

	host, port, err := net.SplitHostPort(authority)
	if err != nil || host == "" {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}
	if port != "443" {
		http.Error(w, "only port 443 is allowed", http.StatusForbidden)
		return
	}
	if _, err := netip.ParseAddr(host); err == nil {
		http.Error(w, "IP literals are not allowed", http.StatusForbidden)
		return
	}

	normalizedHost := strings.ToLower(host)
	if _, ok := proxy.allowlist[normalizedHost]; !ok {
		http.Error(w, "host is not on the egress allowlist", http.StatusForbidden)
		return
	}

	resolveCtx, cancelResolve := context.WithTimeout(r.Context(), egressDialTimeout)
	addrs, err := proxy.lookupIP(resolveCtx, normalizedHost)
	cancelResolve()
	if err != nil || len(addrs) == 0 {
		http.Error(w, "failed to resolve host", http.StatusBadGateway)
		return
	}

	validatedAddrs := make([]netip.Addr, 0, len(addrs))
	for _, rawAddr := range addrs {
		addr := rawAddr.Unmap()
		if !isAllowedRemoteAddr(addr) {
			http.Error(w, "resolved address is not allowed", http.StatusForbidden)
			return
		}
		validatedAddrs = append(validatedAddrs, addr)
	}

	orderedAddrs := orderIPv4First(validatedAddrs)

	upstreamConn, err := proxy.dialValidated(r.Context(), orderedAddrs)
	if err != nil {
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

func (proxy *egressProxy) dialValidated(ctx context.Context, addrs []netip.Addr) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, egressDialTimeout)
	defer cancel()

	var lastErr error
	for _, addr := range addrs {
		conn, err := proxy.dial(dialCtx, "tcp", net.JoinHostPort(addr.String(), "443"))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func orderIPv4First(addrs []netip.Addr) []netip.Addr {
	ordered := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if addr.Is4() {
			ordered = append(ordered, addr)
		}
	}
	for _, addr := range addrs {
		if !addr.Is4() {
			ordered = append(ordered, addr)
		}
	}
	return ordered
}

func tunnel(clientConn net.Conn, clientReader io.Reader, upstreamConn net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstreamConn, clientReader)
		closeWrite(upstreamConn)
	}()

	go func() {
		defer wg.Done()
		_, _ = io.Copy(clientConn, upstreamConn)
		closeWrite(clientConn)
	}()

	wg.Wait()
}

func closeWrite(conn net.Conn) {
	if halfCloser, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = halfCloser.CloseWrite()
	}
}
