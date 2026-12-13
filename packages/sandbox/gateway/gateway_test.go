package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func sendRawConnect(t *testing.T, proxyAddr, rawRequest string) (net.Conn, *bufio.Reader, *http.Response) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", proxyAddr, 5*time.Second)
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

func startFakeDNS(t *testing.T, ips []netip.Addr) *net.Resolver {
	t.Helper()
	packetConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake dns: %v", err)
	}
	t.Cleanup(func() { _ = packetConn.Close() })

	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := packetConn.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			questionEnd := 12
			for questionEnd < n && buf[questionEnd] != 0 {
				questionEnd += int(buf[questionEnd]) + 1
			}
			questionEnd += 5 // null label + qtype + qclass
			if questionEnd > n {
				continue
			}

			resp := make([]byte, 0, questionEnd+len(ips)*16)
			resp = append(resp, buf[0], buf[1], 0x81, 0x80, 0x00, 0x01)
			resp = binary.BigEndian.AppendUint16(resp, uint16(len(ips)))
			resp = append(resp, 0x00, 0x00, 0x00, 0x00)
			resp = append(resp, buf[12:questionEnd]...)
			for _, ip := range ips {
				v4 := ip.As4()
				resp = append(resp, 0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3c, 0x00, 0x04)
				resp = append(resp, v4[:]...)
			}
			_, _ = packetConn.WriteTo(resp, addr)
		}
	}()

	dnsAddr := packetConn.LocalAddr().String()
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp4", dnsAddr)
		},
	}
}

func TestListenIPv4RejectsIPv6(t *testing.T) {
	listener, err := listenIPv4(":0")
	if err != nil {
		t.Fatalf("listenIPv4: %v", err)
	}
	defer func() { _ = listener.Close() }()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener addr: %v", err)
	}

	v4Conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", port), time.Second)
	if err != nil {
		t.Fatalf("dial IPv4 listener: %v", err)
	}
	_ = v4Conn.Close()

	v6Conn, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", port), time.Second)
	if err == nil {
		_ = v6Conn.Close()
		t.Fatalf("IPv4-only listener unexpectedly accepted IPv6 connection on [::1]:%s", port)
	}
}

func TestEgressProxyRejections(t *testing.T) {
	var resolved atomic.Bool
	proxy := newEgressProxy(map[string]struct{}{"github.com": {}})
	proxy.dialer.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(context.Context, string, string) (net.Conn, error) {
			resolved.Store(true)
			return nil, errors.New("resolver must not be called")
		},
	}

	srv := httptest.NewServer(proxy)
	defer srv.Close()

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
	if resolved.Load() {
		t.Fatal("dialer resolved an address for a rejected CONNECT request")
	}
}

func TestEgressDialControl(t *testing.T) {
	cases := []struct {
		name        string
		address     string
		wantAllowed bool
	}{
		{"public ipv4", "93.184.216.34:443", true},
		{"ipv4 loopback", "127.0.0.1:443", false},
		{"rfc1918 10/8", "10.43.0.1:443", false},
		{"rfc1918 172.16/12", "172.16.0.1:443", false},
		{"rfc1918 192.168/16", "192.168.1.1:443", false},
		{"cgnat/tailnet", "100.64.0.1:443", false},
		{"tailnet service ip", "100.117.195.10:443", false},
		{"cloud metadata", "169.254.169.254:443", false},
		{"ipv4 multicast", "224.0.0.1:443", false},
		{"ipv4 unspecified", "0.0.0.0:443", false},
		{"ipv4 zero net", "0.1.2.3:443", false},
		{"ipv4 reserved 192.0.0/24", "192.0.0.1:443", false},
		{"ipv4 test-net-1", "192.0.2.1:443", false},
		{"ipv4 benchmark", "198.18.0.1:443", false},
		{"ipv4 test-net-2", "198.51.100.1:443", false},
		{"ipv4 test-net-3", "203.0.113.1:443", false},
		{"ipv4 future use", "240.0.0.1:443", false},
		{"ipv4-mapped loopback", "[::ffff:127.0.0.1]:443", false},
		{"ipv4-mapped metadata", "[::ffff:169.254.169.254]:443", false},
		{"ipv6 loopback", "[::1]:443", false},
		{"ipv6 link-local", "[fe80::1]:443", false},
		{"ipv6 global", "[2606:4700:4700::1111]:443", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := egressDialControl("tcp4", tc.address, nil)
			if tc.wantAllowed && err != nil {
				t.Fatalf("egressDialControl(%s) = %v, want nil", tc.address, err)
			}
			if !tc.wantAllowed && !errors.Is(err, errDisallowedRemoteAddr) {
				t.Fatalf("egressDialControl(%s) = %v, want errDisallowedRemoteAddr", tc.address, err)
			}
		})
	}
}

func TestEgressProxyMixedAndAllRefusedDNS(t *testing.T) {
	t.Run("all refused returns 403", func(t *testing.T) {
		proxy := newEgressProxy(map[string]struct{}{"github.com": {}})
		proxy.dialer.Resolver = startFakeDNS(t, []netip.Addr{
			netip.MustParseAddr("10.0.0.1"),
			netip.MustParseAddr("169.254.169.254"),
		})

		srv := httptest.NewServer(proxy)
		defer srv.Close()

		conn, _, resp := sendRawConnect(t, strings.TrimPrefix(srv.URL, "http://"),
			"CONNECT github.com:443 HTTP/1.1\r\nHost: github.com:443\r\n\r\n")
		defer func() { _ = conn.Close() }()
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", resp.StatusCode)
		}
	})

	t.Run("mixed private and public skips private and attempts public", func(t *testing.T) {
		var mu sync.Mutex
		var refusedAddrs, allowedAddrs []string
		errStopBeforeConnect := errors.New("stop before external connect")

		proxy := newEgressProxy(map[string]struct{}{"github.com": {}})
		proxy.dialer.Resolver = startFakeDNS(t, []netip.Addr{
			netip.MustParseAddr("10.0.0.1"),
			netip.MustParseAddr("93.184.216.34"),
		})
		baseControl := proxy.dialer.Control
		proxy.dialer.Control = func(network, address string, rawConn syscall.RawConn) error {
			if err := baseControl(network, address, rawConn); err != nil {
				mu.Lock()
				refusedAddrs = append(refusedAddrs, address)
				mu.Unlock()
				return err
			}
			mu.Lock()
			allowedAddrs = append(allowedAddrs, address)
			mu.Unlock()
			return errStopBeforeConnect
		}

		srv := httptest.NewServer(proxy)
		defer srv.Close()

		conn, _, resp := sendRawConnect(t, strings.TrimPrefix(srv.URL, "http://"),
			"CONNECT github.com:443 HTTP/1.1\r\nHost: github.com:443\r\n\r\n")
		defer func() { _ = conn.Close() }()
		_ = resp.Body.Close()

		mu.Lock()
		defer mu.Unlock()
		if len(refusedAddrs) != 1 || refusedAddrs[0] != "10.0.0.1:443" {
			t.Fatalf("refusedAddrs = %v, want [10.0.0.1:443]", refusedAddrs)
		}
		if len(allowedAddrs) != 1 || allowedAddrs[0] != "93.184.216.34:443" {
			t.Fatalf("allowedAddrs = %v, want [93.184.216.34:443]", allowedAddrs)
		}
	})
}

func dialTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := listenIPv4("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen pair: %v", err)
	}
	defer func() { _ = listener.Close() }()

	acceptedCh := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			acceptedCh <- conn
		}
	}()

	dialed, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial pair: %v", err)
	}
	accepted := <-acceptedCh
	t.Cleanup(func() {
		_ = dialed.Close()
		_ = accepted.Close()
	})
	return dialed, accepted
}

func TestTunnelClosesBothSides(t *testing.T) {
	t.Run("upstream close closes idle client and exits goroutines", func(t *testing.T) {
		before := runtime.NumGoroutine()

		clientPeer, proxyClient := dialTCPPair(t)
		proxyUpstream, upstreamPeer := dialTCPPair(t)

		done := make(chan struct{})
		go func() {
			tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream)
			close(done)
		}()

		if _, err := io.WriteString(upstreamPeer, "hello"); err != nil {
			t.Fatalf("write upstream: %v", err)
		}
		_ = upstreamPeer.Close()

		// Client reads the payload and EOF without closing its own side first.
		_ = clientPeer.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, err := io.ReadAll(clientPeer)
		if err != nil {
			t.Fatalf("client ReadAll: %v", err)
		}
		if string(got) != "hello" {
			t.Fatalf("client read %q, want %q", string(got), "hello")
		}

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("tunnel did not exit after upstream closed while client remained open")
		}

		deadline := time.Now().Add(time.Second)
		for runtime.NumGoroutine() > before+1 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if after := runtime.NumGoroutine(); after > before+1 {
			t.Fatalf("goroutines leaked: before=%d after=%d", before, after)
		}
	})

	t.Run("client close closes idle upstream", func(t *testing.T) {
		clientPeer, proxyClient := dialTCPPair(t)
		proxyUpstream, upstreamPeer := dialTCPPair(t)

		done := make(chan struct{})
		go func() {
			tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream)
			close(done)
		}()

		if _, err := io.WriteString(clientPeer, "ping"); err != nil {
			t.Fatalf("write client: %v", err)
		}
		_ = clientPeer.Close()

		_ = upstreamPeer.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, err := io.ReadAll(upstreamPeer)
		if err != nil {
			t.Fatalf("upstream ReadAll: %v", err)
		}
		if string(got) != "ping" {
			t.Fatalf("upstream read %q, want %q", string(got), "ping")
		}

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("tunnel did not exit after client closed while upstream remained open")
		}
	})
}

func TestHTTPServerReadTimeoutsWithoutCuttingStreams(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		controller := http.NewResponseController(w)
		_, _ = io.WriteString(w, "data: first\n\n")
		_ = controller.Flush()
		time.Sleep(350 * time.Millisecond)
		_, _ = io.WriteString(w, "data: second\n\n")
		_ = controller.Flush()
	}))
	defer upstream.Close()

	handler, err := newLLMProxy(upstream.URL, "", "key")
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}

	listener, err := listenIPv4("127.0.0.1:0")
	if err != nil {
		t.Fatalf("listenIPv4: %v", err)
	}
	defer func() { _ = listener.Close() }()

	srv := newHTTPServer(handler)
	srv.ReadHeaderTimeout = 100 * time.Millisecond
	srv.ReadTimeout = 200 * time.Millisecond
	go func() { _ = srv.Serve(listener) }()
	defer func() { _ = srv.Close() }()

	addr := listener.Addr().String()

	t.Run("slow headers are dropped", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp4", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "POST /v1/messages HTTP/1.1\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 64)
		_, err = conn.Read(buf)
		if err == nil {
			t.Fatal("expected slow header connection to be closed")
		}
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			t.Fatalf("server did not drop slow headers before client deadline: %v", err)
		}
	})

	t.Run("stalled body upload is dropped", func(t *testing.T) {
		conn, err := net.DialTimeout("tcp4", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "POST /v1/messages HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n{\"mo")
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
		if err != nil {
			if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
				t.Fatalf("server did not drop stalled body before client deadline: %v", err)
			}
			return
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("stalled upload status = %d, want 400 or closed connection", resp.StatusCode)
		}
	})

	t.Run("streaming response longer than ReadTimeout completes", func(t *testing.T) {
		resp, err := http.Post("http://"+addr+"/v1/messages", "application/json",
			strings.NewReader(`{"model":"api/claude-haiku-5-5","stream":true}`))
		if err != nil {
			t.Fatalf("POST stream: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("ReadAll stream: %v", err)
		}
		if !bytes.Contains(body, []byte("data: first")) || !bytes.Contains(body, []byte("data: second")) {
			t.Fatalf("stream body = %q, want both chunks", string(body))
		}
	})
}

func TestConcurrencyCaps(t *testing.T) {
	t.Run("egress tunnel cap returns 503", func(t *testing.T) {
		inDial := make(chan struct{}, 2)
		releaseDial := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseDial) }) }

		proxy := newEgressProxy(map[string]struct{}{"github.com": {}})
		proxy.sem = make(chan struct{}, 2)
		proxy.dialer.Resolver = startFakeDNS(t, []netip.Addr{netip.MustParseAddr("93.184.216.34")})
		proxy.dialer.Control = func(string, string, syscall.RawConn) error {
			inDial <- struct{}{}
			<-releaseDial
			return errors.New("test dial aborted")
		}

		srv := httptest.NewServer(proxy)
		defer srv.Close()
		defer release()

		proxyAddr := strings.TrimPrefix(srv.URL, "http://")
		req := "CONNECT github.com:443 HTTP/1.1\r\nHost: github.com:443\r\n\r\n"

		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				conn, _, resp := sendRawConnect(t, proxyAddr, req)
				_ = resp.Body.Close()
				_ = conn.Close()
			}()
		}
		for range 2 {
			<-inDial
		}

		conn, _, resp := sendRawConnect(t, proxyAddr, req)
		_ = resp.Body.Close()
		_ = conn.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("over-cap CONNECT status = %d, want 503", resp.StatusCode)
		}

		release()
		wg.Wait()
	})

	t.Run("llm request cap returns 503", func(t *testing.T) {
		inUpstream := make(chan struct{}, 2)
		releaseUpstream := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseUpstream) }) }

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			inUpstream <- struct{}{}
			<-releaseUpstream
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()
		defer release()

		handler, err := newLLMProxy(upstream.URL, "", "key")
		if err != nil {
			t.Fatalf("newLLMProxy: %v", err)
		}
		handler.sem = make(chan struct{}, 2)

		gateway := httptest.NewServer(handler)
		defer gateway.Close()

		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := http.Post(gateway.URL+"/v1/messages", "application/json",
					strings.NewReader(`{"model":"api/claude-haiku-5-5"}`))
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
		}
		for range 2 {
			<-inUpstream
		}

		overResp, err := http.Post(gateway.URL+"/v1/messages", "application/json",
			strings.NewReader(`{"model":"api/claude-haiku-5-5"}`))
		if err != nil {
			t.Fatalf("over-cap POST: %v", err)
		}
		_ = overResp.Body.Close()
		if overResp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("over-cap LLM status = %d, want 503", overResp.StatusCode)
		}

		release()
		wg.Wait()

		afterResp, err := http.Post(gateway.URL+"/v1/messages", "application/json",
			strings.NewReader(`{"model":"api/claude-haiku-5-5"}`))
		if err != nil {
			t.Fatalf("post-release POST: %v", err)
		}
		_ = afterResp.Body.Close()
		if afterResp.StatusCode != http.StatusOK {
			t.Fatalf("post-release LLM status = %d, want 200", afterResp.StatusCode)
		}
	})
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

	handler, err := newLLMProxy(upstream.URL, "", "real-upstream-key")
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
		{"oversized body", http.MethodPost, "/v1/messages", `{"model":"api/claude-haiku-5-5","pad":"` + strings.Repeat("a", llmMaxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge},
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
	handler, err := newLLMProxy("", "", "")
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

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

func TestLLMProxyReplacesCredentialsAndForwardsOnlyAllowedHeaders(t *testing.T) {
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

	handler, err := newLLMProxy(upstream.URL, "", "upstream-secret-key")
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
			req.Header.Set("Authorization", "Bearer sandbox-placeholder")
			req.Header.Set("X-Api-Key", "sandbox-placeholder")
			req.Header.Set("User-Agent", "spoofed-agent")
			req.Header.Set("X-Session-Id", "steered-session")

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
			if value := got.headers.Get("X-Session-Id"); value != "" {
				t.Fatalf("non-allowlisted header X-Session-Id was forwarded: %q", value)
			}
		})
	}
}

func TestLLMProxyStreamsResponsesWithoutBuffering(t *testing.T) {
	releaseSecondChunk := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecondChunk) }) }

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
	defer release()

	handler, err := newLLMProxy(upstream.URL, "", "key")
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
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

	release()

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	if !bytes.Contains(rest, []byte("data: chunk-2\n")) {
		t.Fatalf("remainder %q missing chunk-2", string(rest))
	}
}

func TestLLMProxySurfacesMidStreamUpstreamFailure(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: 100\r\n\r\ndata: partial\n")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer upstream.Close()

	handler, err := newLLMProxy(upstream.URL, "", "key")
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	resp, err := http.Post(gateway.URL+"/v1/messages", "application/json",
		strings.NewReader(`{"model":"api/claude-haiku-5-5","stream":true}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Fatal("mid-stream upstream failure surfaced as clean 200 EOF; expected read error")
	}
}

func TestLLMProxyDialAddrPreservesTLSSNIAndHost(t *testing.T) {
	const upstreamHost = "cliproxyapi.example.com"

	var gotHost, gotSNI string
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		if r.TLS != nil {
			gotSNI = r.TLS.ServerName
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tlsSrv.Close()

	handler, err := newLLMProxy("https://"+upstreamHost, tlsSrv.Listener.Addr().String(), "cliproxyapi")
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	handler.reverseProxy.Transport.(*http.Transport).TLSClientConfig = &tls.Config{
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
