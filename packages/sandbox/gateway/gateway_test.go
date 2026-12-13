package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseAllowlist(t *testing.T) {
	allowed, err := parseAllowlist(strings.NewReader(`
# GitHub
GitHub.com
api.github.com

registry.npmjs.org
`))
	if err != nil {
		t.Fatalf("parseAllowlist valid input: %v", err)
	}
	for _, host := range []string{"github.com", "api.github.com", "registry.npmjs.org"} {
		if _, ok := allowed[host]; !ok {
			t.Fatalf("expected %q in allowlist", host)
		}
	}

	invalidCases := []struct {
		name  string
		input string
	}{
		{"empty", "# comment only\n\n"},
		{"wildcard", "*.github.com\n"},
		{"ipv4", "1.1.1.1\n"},
		{"ipv6", "::1\n"},
		{"port", "github.com:443\n"},
		{"scheme", "https://github.com\n"},
		{"trailing dot", "github.com.\n"},
		{"single label", "kubernetes\n"},
		{"path", "github.com/org\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseAllowlist(strings.NewReader(tc.input)); err == nil {
				t.Fatalf("expected error for %q", tc.input)
			}
		})
	}
}

func sendRawConnect(t *testing.T, proxyAddr, rawRequest string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	if _, err := io.WriteString(conn, rawRequest); err != nil {
		_ = conn.Close()
		t.Fatalf("write request: %v", err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read response: %v", err)
	}
	return conn, reader, resp
}

func TestEgressProxyRejections(t *testing.T) {
	var dialed atomic.Bool
	proxy := &egressProxy{
		allowlist: map[string]struct{}{
			"github.com": {},
		},
		lookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		dial: func(context.Context, string, string) (net.Conn, error) {
			dialed.Store(true)
			return nil, io.EOF
		},
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()

	// Plain HTTP proxying must be refused.
	plainResp, err := http.Get(srv.URL + "/path")
	if err != nil {
		t.Fatalf("plain GET: %v", err)
	}
	_ = plainResp.Body.Close()
	if plainResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("plain GET status = %d, want 405", plainResp.StatusCode)
	}

	proxyAddr := strings.TrimPrefix(srv.URL, "http://")
	cases := []struct {
		name       string
		authority  string
		wantStatus int
	}{
		{"unlisted host", "example.com:443", http.StatusForbidden},
		{"unlisted subdomain", "sub.github.com:443", http.StatusForbidden},
		{"suffix trick", "evilgithub.com:443", http.StatusForbidden},
		{"trailing dot", "github.com.:443", http.StatusForbidden},
		{"port 80", "github.com:80", http.StatusForbidden},
		{"port 8443", "github.com:8443", http.StatusForbidden},
		{"ipv4 literal", "1.1.1.1:443", http.StatusForbidden},
		{"ipv4 loopback literal", "127.0.0.1:443", http.StatusForbidden},
		{"ipv6 literal", "[2606:4700:4700::1111]:443", http.StatusForbidden},
		{"missing port", "github.com", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := "CONNECT " + tc.authority + " HTTP/1.1\r\nHost: " + tc.authority + "\r\n\r\n"
			conn, _, resp := sendRawConnect(t, proxyAddr, req)
			defer func() { _ = conn.Close() }()
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("CONNECT %s status = %d, want %d", tc.authority, resp.StatusCode, tc.wantStatus)
			}
		})
	}
	if dialed.Load() {
		t.Fatal("dial was called for rejected CONNECT request")
	}
}

func TestEgressProxyRefusesDisallowedResolvedAddresses(t *testing.T) {
	disallowedSets := []struct {
		name  string
		addrs []string
	}{
		{"ipv4 loopback", []string{"127.0.0.1"}},
		{"ipv6 loopback", []string{"::1"}},
		{"rfc1918 10/8", []string{"10.43.0.1"}},
		{"rfc1918 172.16/12", []string{"172.16.0.1"}},
		{"rfc1918 192.168/16", []string{"192.168.1.1"}},
		{"ipv6 ula", []string{"fd7a:115c:a1e0::1"}},
		{"cgnat/tailnet", []string{"100.64.0.1"}},
		{"tailnet service ip", []string{"100.117.195.10"}},
		{"cloud metadata", []string{"169.254.169.254"}},
		{"ipv6 link-local", []string{"fe80::1"}},
		{"ipv4 multicast", []string{"224.0.0.1"}},
		{"ipv6 multicast", []string{"ff02::1"}},
		{"ipv4 unspecified", []string{"0.0.0.0"}},
		{"ipv4 zero net", []string{"0.1.2.3"}},
		{"ipv6 unspecified", []string{"::"}},
		{"ipv4-mapped loopback", []string{"::ffff:127.0.0.1"}},
		{"ipv4-mapped metadata", []string{"::ffff:169.254.169.254"}},
		{"nat64 well-known", []string{"64:ff9b::1"}},
		{"mixed public and private", []string{"93.184.216.34", "10.0.0.1"}},
	}

	for _, tc := range disallowedSets {
		t.Run(tc.name, func(t *testing.T) {
			var dialed atomic.Bool
			parsed := make([]netip.Addr, 0, len(tc.addrs))
			for _, raw := range tc.addrs {
				parsed = append(parsed, netip.MustParseAddr(raw))
			}

			proxy := &egressProxy{
				allowlist: map[string]struct{}{"github.com": {}},
				lookupIP: func(context.Context, string) ([]netip.Addr, error) {
					return parsed, nil
				},
				dial: func(context.Context, string, string) (net.Conn, error) {
					dialed.Store(true)
					return nil, io.EOF
				},
			}
			srv := httptest.NewServer(proxy)
			defer srv.Close()

			conn, _, resp := sendRawConnect(t, strings.TrimPrefix(srv.URL, "http://"),
				"CONNECT github.com:443 HTTP/1.1\r\nHost: github.com:443\r\n\r\n")
			defer func() { _ = conn.Close() }()
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if dialed.Load() {
				t.Fatal("dial must not be called when any resolved IP is disallowed")
			}
		})
	}
}

func TestEgressProxyDialsValidatedAddressWithoutReResolving(t *testing.T) {
	echoListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer func() { _ = echoListener.Close() }()

	go func() {
		conn, err := echoListener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.Copy(conn, conn)
	}()

	var lookupCalls atomic.Int32
	var dialedAddr atomic.Value
	proxy := &egressProxy{
		allowlist: map[string]struct{}{"github.com": {}},
		lookupIP: func(context.Context, string) ([]netip.Addr, error) {
			if lookupCalls.Add(1) == 1 {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialedAddr.Store(address)
			return (&net.Dialer{}).DialContext(ctx, network, echoListener.Addr().String())
		},
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()

	// Pipeline payload bytes right after CONNECT to also verify buffered bytes aren't dropped.
	conn, reader, resp := sendRawConnect(t, strings.TrimPrefix(srv.URL, "http://"),
		"CONNECT GitHub.com:443 HTTP/1.1\r\nHost: GitHub.com:443\r\n\r\npipelined-hello\n")
	defer func() { _ = conn.Close() }()
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if calls := lookupCalls.Load(); calls != 1 {
		t.Fatalf("lookupIP calls = %d, want 1", calls)
	}
	if got := dialedAddr.Load(); got != "93.184.216.34:443" {
		t.Fatalf("dialed address = %v, want 93.184.216.34:443", got)
	}

	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read echoed line: %v", err)
	}
	if line != "pipelined-hello\n" {
		t.Fatalf("echoed = %q, want %q", line, "pipelined-hello\n")
	}

	if _, err := io.WriteString(conn, "second-message\n"); err != nil {
		t.Fatalf("write second message: %v", err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read second echoed line: %v", err)
	}
	if line2 != "second-message\n" {
		t.Fatalf("echoed = %q, want %q", line2, "second-message\n")
	}
}

func TestLLMProxyRouteMethodModelAndBodyValidation(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer upstream.Close()

	handler, err := newLLMProxy(upstream.URL, "", "real-upstream-key", 128)
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{"disallowed route", http.MethodPost, "/v1/models", `{"model":"api/claude-haiku-5-5"}`, http.StatusNotFound},
		{"disallowed management route", http.MethodPost, "/v0/management/config", `{"model":"api/claude-haiku-5-5"}`, http.StatusNotFound},
		{"disallowed count_tokens", http.MethodPost, "/v1/messages/count_tokens", `{"model":"api/claude-haiku-5-5"}`, http.StatusNotFound},
		{"GET on messages", http.MethodGet, "/v1/messages", "", http.StatusMethodNotAllowed},
		{"PUT on responses", http.MethodPut, "/v1/responses", `{"model":"api/gpt-5"}`, http.StatusMethodNotAllowed},
		{"unprefixed model", http.MethodPost, "/v1/messages", `{"model":"claude-opus-5-5"}`, http.StatusForbidden},
		{"bare api prefix", http.MethodPost, "/v1/messages", `{"model":"api/"}`, http.StatusForbidden},
		{"uppercase API prefix", http.MethodPost, "/v1/messages", `{"model":"API/claude-haiku-5-5"}`, http.StatusForbidden},
		{"missing model", http.MethodPost, "/v1/messages", `{"max_tokens":1}`, http.StatusBadRequest},
		{"non-string model", http.MethodPost, "/v1/messages", `{"model":123}`, http.StatusBadRequest},
		{"null model", http.MethodPost, "/v1/messages", `{"model":null}`, http.StatusBadRequest},
		{"malformed json", http.MethodPost, "/v1/messages", `{"model":"api/x"`, http.StatusBadRequest},
		{"non-object json", http.MethodPost, "/v1/messages", `["api/x"]`, http.StatusBadRequest},
		{"trailing garbage", http.MethodPost, "/v1/messages", `{"model":"api/x"} trailing`, http.StatusBadRequest},
		{"duplicate model key", http.MethodPost, "/v1/messages", `{"model":"claude-opus-5-5","model":"api/claude-haiku-5-5"}`, http.StatusBadRequest},
		{"case-variant model key", http.MethodPost, "/v1/messages", `{"Model":"claude-opus-5-5","model":"api/claude-haiku-5-5"}`, http.StatusBadRequest},
		{"oversized body", http.MethodPost, "/v1/messages", `{"model":"api/claude-haiku-5-5","pad":"` + strings.Repeat("a", 200) + `"}`, http.StatusRequestEntityTooLarge},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, gateway.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.wantStatus)
			}
		})
	}
	if hits := upstreamHits.Load(); hits != 0 {
		t.Fatalf("upstream received %d hits for rejected requests, want 0", hits)
	}

	// Verify exact original bytes (including whitespace and nested model key) are forwarded unchanged.
	exactBody := "{\n  \"nested\": {\"model\": \"ignored\"},\n  \"model\": \"api/claude-haiku-5-5\",\n  \"max_tokens\": 8\n}"
	resp, err := http.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(exactBody))
	if err != nil {
		t.Fatalf("valid POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	gotBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid POST status = %d, want 200", resp.StatusCode)
	}
	if string(gotBody) != exactBody {
		t.Fatalf("forwarded body = %q, want exact original %q", string(gotBody), exactBody)
	}
}

func TestLLMProxyUnconfiguredUpstreamFailsClearly(t *testing.T) {
	handler, err := newLLMProxy("", "", "", defaultLLMMaxBodyBytes)
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	// Policy checks still run before the unconfigured-upstream 503.
	badModelResp, err := http.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"claude-opus-5-5"}`))
	if err != nil {
		t.Fatalf("bad model POST: %v", err)
	}
	_ = badModelResp.Body.Close()
	if badModelResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad model status = %d, want 403", badModelResp.StatusCode)
	}

	validResp, err := http.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"api/claude-haiku-5-5"}`))
	if err != nil {
		t.Fatalf("valid POST: %v", err)
	}
	_ = validResp.Body.Close()
	if validResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured upstream status = %d, want 503", validResp.StatusCode)
	}
}

func TestLLMProxyReplacesCredentialsAndStripsRoutingHeaders(t *testing.T) {
	type capturedRequest struct {
		path    string
		query   string
		headers http.Header
	}
	capturedCh := make(chan capturedRequest, 4)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedCh <- capturedRequest{
			path:    r.URL.Path,
			query:   r.URL.RawQuery,
			headers: r.Header.Clone(),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	handler, err := newLLMProxy(upstream.URL, "", "upstream-secret-key", defaultLLMMaxBodyBytes)
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	routes := []struct {
		path         string
		rawQuery     string
		wantQuery    string
		wantAuth     string
		wantXAPIKey  string
		extraAllowed string
	}{
		{"/v1/messages", "beta=true&key=leaked&auth_token=leaked", "beta=true", "", "upstream-secret-key", "Anthropic-Version"},
		{"/v1/chat/completions", "beta=true&key=leaked", "", "Bearer upstream-secret-key", "", "Openai-Beta"},
		{"/v1/responses", "auth_token=leaked", "", "Bearer upstream-secret-key", "", "Openai-Beta"},
	}

	for _, tc := range routes {
		t.Run(tc.path, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, gateway.URL+tc.path+"?"+tc.rawQuery,
				strings.NewReader(`{"model":"api/claude-haiku-5-5"}`))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Anthropic-Version", "2023-06-01")
			req.Header.Set("Anthropic-Beta", "prompt-caching-2024-07-31")
			req.Header.Set("Openai-Beta", "responses=v1")
			// Caller credentials and routing/identity headers that must never reach upstream:
			req.Header.Set("Authorization", "Bearer sandbox-placeholder")
			req.Header.Set("X-Api-Key", "sandbox-placeholder")
			req.Header.Set("X-Goog-Api-Key", "spoofed-goog")
			req.Header.Set("X-Management-Key", "spoofed-mgmt")
			req.Header.Set("X-Forwarded-For", "127.0.0.1")
			req.Header.Set("X-Forwarded-Host", "internal.local")
			req.Header.Set("X-Real-IP", "10.0.0.1")
			req.Header.Set("Forwarded", "for=127.0.0.1")
			req.Header.Set("X-Session-Id", "steered-session")
			req.Header.Set("X-Session-Affinity", "steered-affinity")
			req.Header.Set("X-Claude-Code-Session-Id", "steered-cc")
			req.Header.Set("Session-Id", "steered")
			req.Header.Set("X-OpenWebUI-User-Name", "victim")
			req.Header.Set("X-CPA-Custom", "steered")
			req.Header.Set("Cookie", "session=stolen")
			req.Header.Set("User-Agent", "spoofed-agent")

			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			got := <-capturedCh
			if got.path != tc.path {
				t.Fatalf("path = %q, want %q", got.path, tc.path)
			}
			if got.query != tc.wantQuery {
				t.Fatalf("query = %q, want %q", got.query, tc.wantQuery)
			}
			if got.headers.Get("Authorization") != tc.wantAuth {
				t.Fatalf("Authorization = %q, want %q", got.headers.Get("Authorization"), tc.wantAuth)
			}
			if got.headers.Get("X-Api-Key") != tc.wantXAPIKey {
				t.Fatalf("X-Api-Key = %q, want %q", got.headers.Get("X-Api-Key"), tc.wantXAPIKey)
			}
			if got.headers.Get("User-Agent") != "sandbox-gateway" {
				t.Fatalf("User-Agent = %q, want sandbox-gateway", got.headers.Get("User-Agent"))
			}
			if got.headers.Get(tc.extraAllowed) == "" {
				t.Fatalf("expected allowed header %q to be forwarded", tc.extraAllowed)
			}

			stripped := []string{
				"X-Goog-Api-Key", "X-Management-Key",
				"X-Forwarded-For", "X-Forwarded-Host", "X-Real-IP", "Forwarded",
				"X-Session-Id", "X-Session-Affinity", "X-Claude-Code-Session-Id", "Session-Id",
				"X-OpenWebUI-User-Name", "X-CPA-Custom", "Cookie",
			}
			for _, name := range stripped {
				if value := got.headers.Get(name); value != "" {
					t.Fatalf("header %q was not stripped: %q", name, value)
				}
			}
		})
	}
}

func TestLLMProxyStreamsResponsesWithoutBuffering(t *testing.T) {
	releaseSecondChunk := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		controller := http.NewResponseController(w)
		_, _ = io.WriteString(w, "data: chunk-1\n\n")
		_ = controller.Flush()

		<-releaseSecondChunk
		_, _ = io.WriteString(w, "data: chunk-2\n\n")
		_ = controller.Flush()
	}))
	defer upstream.Close()

	handler, err := newLLMProxy(upstream.URL, "", "key", defaultLLMMaxBodyBytes)
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL+"/v1/messages",
		strings.NewReader(`{"model":"api/claude-haiku-5-5","stream":true}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read first chunk before upstream finishes: %v", err)
	}
	if firstLine != "data: chunk-1\n" {
		t.Fatalf("first chunk = %q, want %q", firstLine, "data: chunk-1\n")
	}

	// Only release chunk 2 after proving chunk 1 arrived incrementally.
	close(releaseSecondChunk)

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if !bytes.Contains(rest, []byte("data: chunk-2\n")) {
		t.Fatalf("remainder %q missing chunk-2", string(rest))
	}
}

func TestLLMProxyDialAddrPreservesTLSSNIAndHost(t *testing.T) {
	const upstreamHost = "cliproxyapi.example.ts.net"

	privKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: upstreamHost},
		DNSNames:              []string{upstreamHost},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, template, template, &privKey.PublicKey, privKey)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(derBytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}

	var gotHost, gotSNI string
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	tlsSrv.TLS = &tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{derBytes},
			PrivateKey:  privKey,
		}},
		MinVersion: tls.VersionTLS12,
	}
	tlsSrv.StartTLS()
	defer tlsSrv.Close()

	handler, err := newLLMProxy("https://"+upstreamHost, tlsSrv.Listener.Addr().String(), "cliproxyapi", defaultLLMMaxBodyBytes)
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	handler.client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}

	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	resp, err := http.Post(gateway.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"api/claude-haiku-5-5"}`))
	if err != nil {
		t.Fatalf("POST via dialAddr: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotHost != upstreamHost || gotSNI != upstreamHost {
		t.Fatalf("got Host=%q SNI=%q, want both %q", gotHost, gotSNI, upstreamHost)
	}
}
