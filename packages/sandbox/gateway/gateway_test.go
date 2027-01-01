package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestLLMProxyDialAddrPreservesTLSSNIAndHost(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9")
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
		{"userinfo", "user@github.com:443", http.StatusBadRequest},
		{"path", "github.com:443/path", http.StatusBadRequest},
		{"query", "github.com:443?query", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := "CONNECT " + tc.authority + " HTTP/1.1\r\nHost: github.com:443\r\n\r\n"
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

func TestWorkspaceHostsStayOffSharedEgress(t *testing.T) {
	allowlist := map[string]struct{}{"github.com": {}}
	workspace := newWorkspaceEgressProxy(allowlist, map[string]struct{}{"api.anthropic.com": {}})
	shared := newEgressProxy(allowlist)

	for _, tc := range []struct {
		name       string
		proxy      *egressProxy
		host       string
		wantStatus int
	}{
		{"workspace provider host", workspace, "api.anthropic.com", http.StatusBadGateway},
		{"workspace developer host", workspace, "github.com", http.StatusBadGateway},
		{"workspace unlisted subdomain", workspace, "sub.api.anthropic.com", http.StatusForbidden},
		{"shared provider host", shared, "api.anthropic.com", http.StatusForbidden},
		{"shared developer host", shared, "github.com", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.proxy.dialer.Resolver = &net.Resolver{
				PreferGo: true,
				Dial: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("resolver unavailable")
				},
			}
			srv := httptest.NewServer(tc.proxy)
			defer srv.Close()

			conn, _, resp := sendRawConnect(t, strings.TrimPrefix(srv.URL, "http://"),
				"CONNECT "+tc.host+":443 HTTP/1.1\r\nHost: "+tc.host+":443\r\n\r\n")
			defer func() { _ = conn.Close() }()
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("CONNECT %s status = %d, want %d", tc.host, resp.StatusCode, tc.wantStatus)
			}
		})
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

func TestEgressProxyRefusesLocalhost(t *testing.T) {
	proxy := newEgressProxy(map[string]struct{}{"localhost": {}})
	srv := httptest.NewServer(proxy)
	defer srv.Close()

	conn, _, resp := sendRawConnect(t, strings.TrimPrefix(srv.URL, "http://"),
		"CONNECT localhost:443 HTTP/1.1\r\nHost: localhost:443\r\n\r\n")
	defer func() { _ = conn.Close() }()
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func dialTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen pair: %v", err)
	}
	defer func() { _ = listener.Close() }()

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptedCh := make(chan acceptResult, 1)
	go func() {
		conn, err := listener.Accept()
		acceptedCh <- acceptResult{conn, err}
	}()

	dialed, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial pair: %v", err)
	}
	t.Cleanup(func() { _ = dialed.Close() })
	accepted := <-acceptedCh
	if accepted.err != nil {
		t.Fatalf("accept pair: %v", accepted.err)
	}
	t.Cleanup(func() { _ = accepted.conn.Close() })
	return dialed, accepted.conn
}

func TestTunnelClosesBothSides(t *testing.T) {
	const drainTimeout = 500 * time.Millisecond

	for _, name := range []string{"client half-close keeps upstream reply", "upstream half-close keeps client upload"} {
		t.Run(name, func(t *testing.T) {
			clientPeer, proxyClient := dialTCPPair(t)
			proxyUpstream, upstreamPeer := dialTCPPair(t)
			closer, replier := clientPeer, upstreamPeer
			if strings.HasPrefix(name, "upstream") {
				closer, replier = upstreamPeer, clientPeer
			}

			done := make(chan struct{})
			go func() {
				tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream, drainTimeout)
				close(done)
			}()

			if _, err := io.WriteString(closer, "ping"); err != nil {
				t.Fatalf("write before half-close: %v", err)
			}
			if err := closer.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatalf("half-close: %v", err)
			}
			_ = replier.SetReadDeadline(time.Now().Add(2 * time.Second))
			if got, err := io.ReadAll(replier); err != nil || string(got) != "ping" {
				t.Fatalf("read before reply = %q, %v, want ping", got, err)
			}

			go func() {
				for range 8 {
					time.Sleep(drainTimeout / 5)
					_, _ = io.WriteString(replier, "pong")
				}
				_ = replier.Close()
			}()
			_ = closer.SetReadDeadline(time.Now().Add(5 * time.Second))
			if got, err := io.ReadAll(closer); err != nil || string(got) != strings.Repeat("pong", 8) {
				t.Fatalf("reply after half-close = %q, %v, want 8 pongs", got, err)
			}

			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("tunnel did not exit after both sides finished")
			}
		})
	}

	t.Run("slow reader after half-close gets every byte", func(t *testing.T) {
		clientPeer, proxyClient := dialTCPPair(t)
		proxyUpstream, upstreamPeer := dialTCPPair(t)
		_ = clientPeer.(*net.TCPConn).SetReadBuffer(64 << 10)
		_ = proxyClient.(*net.TCPConn).SetWriteBuffer(64 << 10)
		go tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream, drainTimeout)

		if err := clientPeer.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatalf("half-close: %v", err)
		}
		reply := make([]byte, 2<<20)
		for i := range reply {
			reply[i] = byte(i >> 10)
		}
		go func() {
			_, _ = upstreamPeer.Write(reply)
			_ = upstreamPeer.Close()
		}()

		_ = clientPeer.SetReadDeadline(time.Now().Add(10 * time.Second))
		var got []byte
		chunk := make([]byte, 64<<10)
		for {
			count, err := io.ReadFull(clientPeer, chunk)
			got = append(got, chunk[:count]...)
			if err != nil {
				break
			}
			time.Sleep(drainTimeout / 10)
		}
		if !bytes.Equal(got, reply) {
			t.Fatalf("slow reader got %d bytes, want %d intact", len(got), len(reply))
		}
	})

	t.Run("stalled reader after half-close ends tunnel", func(t *testing.T) {
		clientPeer, proxyClient := dialTCPPair(t)
		proxyUpstream, upstreamPeer := dialTCPPair(t)
		done := make(chan struct{})
		go func() {
			tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream, drainTimeout)
			close(done)
		}()

		if err := clientPeer.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatalf("half-close: %v", err)
		}
		go func() {
			chunk := make([]byte, 64<<10)
			for {
				if _, err := upstreamPeer.Write(chunk); err != nil {
					return
				}
			}
		}()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("tunnel did not exit while the reader was stalled")
		}
	})

	t.Run("upstream close closes idle client", func(t *testing.T) {
		clientPeer, proxyClient := dialTCPPair(t)
		proxyUpstream, upstreamPeer := dialTCPPair(t)

		done := make(chan struct{})
		go func() {
			tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream, drainTimeout)
			close(done)
		}()

		if _, err := io.WriteString(upstreamPeer, "hello"); err != nil {
			t.Fatalf("write upstream: %v", err)
		}
		_ = upstreamPeer.Close()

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
	})

	t.Run("client close closes idle upstream", func(t *testing.T) {
		clientPeer, proxyClient := dialTCPPair(t)
		proxyUpstream, upstreamPeer := dialTCPPair(t)

		done := make(chan struct{})
		go func() {
			tunnel(proxyClient, bufio.NewReader(proxyClient), proxyUpstream, drainTimeout)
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

func TestConcurrencyCaps(t *testing.T) {
	for _, tc := range []struct {
		method     string
		limit      int
		wantStatus int
	}{
		{http.MethodConnect, 512, http.StatusForbidden},
		{http.MethodPost, maxConcurrentLLMRequests, http.StatusOK},
	} {
		t.Run(tc.method, func(t *testing.T) {
			const timeout = 5 * time.Second
			entered := make(chan struct{}, tc.limit)
			release := make(chan struct{})
			var started atomic.Int32
			hold := func() {
				if int(started.Add(1)) > tc.limit {
					return
				}
				entered <- struct{}{}
				select {
				case <-release:
				case <-time.After(timeout):
					t.Error("holder timed out")
				}
			}

			var handler http.Handler
			if tc.method == http.MethodConnect {
				proxy := newEgressProxy(map[string]struct{}{"localhost": {}})
				proxy.dialer.Control = func(network, address string, conn syscall.RawConn) error {
					hold()
					return egressDialControl(network, address, conn)
				}
				handler = proxy
			} else {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hold()
					w.WriteHeader(http.StatusOK)
				}))
				defer upstream.Close()
				var err error
				handler, err = newLLMProxy(upstream.URL, upstream.Listener.Addr().String(), "key")
				if err != nil {
					t.Fatalf("newLLMProxy: %v", err)
				}
			}

			gateway := httptest.NewServer(handler)
			defer gateway.Close()
			defer close(release)
			client := &http.Client{Timeout: timeout}

			type result struct {
				status int
				err    error
			}
			request := func() result {
				var resp *http.Response
				var err error
				if tc.method == http.MethodConnect {
					req, requestErr := http.NewRequest(http.MethodConnect, gateway.URL, nil)
					if requestErr != nil {
						return result{err: requestErr}
					}
					req.Host = "localhost:443"
					resp, err = client.Do(req)
				} else {
					resp, err = client.Post(gateway.URL+"/v1/messages", "application/json", strings.NewReader(`{"model":"api/x"}`))
				}
				if err != nil {
					return result{err: err}
				}
				_ = resp.Body.Close()
				return result{status: resp.StatusCode}
			}

			done := make(chan result, tc.limit)
			for range tc.limit {
				go func() { done <- request() }()
				select {
				case <-entered:
				case got := <-done:
					t.Fatalf("holder returned early: status %d, error %v", got.status, got.err)
				case <-time.After(timeout):
					t.Fatal("timed out waiting for holder")
				}
			}
			if got := request(); got.status != http.StatusServiceUnavailable {
				t.Fatalf("over cap: status %d, error %v, want 503", got.status, got.err)
			}

			select {
			case release <- struct{}{}:
			case <-time.After(timeout):
				t.Fatal("timed out releasing holder")
			}
			select {
			case got := <-done:
				if got.status != tc.wantStatus {
					t.Fatalf("holder: status %d, error %v, want %d", got.status, got.err, tc.wantStatus)
				}
			case <-time.After(timeout):
				t.Fatal("timed out waiting for holder to finish")
			}
			if got := request(); got.status != tc.wantStatus {
				t.Fatalf("after release: status %d, error %v, want %d", got.status, got.err, tc.wantStatus)
			}
		})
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

	handler, err := newLLMProxy(upstream.URL, upstream.Listener.Addr().String(), "real-upstream-key")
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
		{"uppercase initial", http.MethodPost, "/v1/messages", `{"Model":"api/x"}`, http.StatusBadRequest},
		{"case variant before model", http.MethodPost, "/v1/messages", `{"Model":"other","model":"api/x"}`, http.StatusBadRequest},
		{"case variant after model", http.MethodPost, "/v1/messages", `{"model":"api/x","MODEL":"other"}`, http.StatusBadRequest},
		{"escaped duplicate model key", http.MethodPost, "/v1/messages", `{"\u006dodel":"other","model":"api/x"}`, http.StatusBadRequest},
		{"escaped case variant after model", http.MethodPost, "/v1/messages", `{"model":"api/x","\u004dODEL":"other"}`, http.StatusBadRequest},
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
			path:    r.URL.EscapedPath(),
			query:   r.URL.RawQuery,
			headers: r.Header.Clone(),
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	handler, err := newLLMProxy(upstream.URL, upstream.Listener.Addr().String(), "upstream-secret-key")
	if err != nil {
		t.Fatalf("newLLMProxy: %v", err)
	}
	gateway := httptest.NewServer(handler)
	defer gateway.Close()

	routes := []struct {
		path        string
		rawQuery    string
		wantQuery   string
		wantAuth    string
		wantXAPIKey string
		wantPath    string
	}{
		{"/v1/messages", "beta=true&key=leaked&auth_token=leaked", "beta=true", "", "upstream-secret-key", "/v1/messages"},
		{"/v1%2fmessages", "", "", "", "upstream-secret-key", "/v1/messages"},
		{"/v1/chat/completions", "beta=true&key=leaked", "", "Bearer upstream-secret-key", "", "/v1/chat/completions"},
		{"/v1/responses", "auth_token=leaked", "", "Bearer upstream-secret-key", "", "/v1/responses"},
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
			if got.path != tc.wantPath {
				t.Fatalf("path = %q, want %q", got.path, tc.wantPath)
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
			for _, name := range []string{"Content-Type", "Accept", "Anthropic-Version", "Anthropic-Beta", "Openai-Beta"} {
				if value, want := got.headers.Get(name), req.Header.Get(name); value != want {
					t.Errorf("%s = %q, want %q", name, value, want)
				}
			}
			if value := got.headers.Get("X-Session-Id"); value != "" {
				t.Fatalf("non-allowlisted header X-Session-Id was forwarded: %q", value)
			}
		})
	}
}

func TestLLMProxyPreservesUpstreamBasePath(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.URL.EscapedPath())
	}))
	defer upstream.Close()

	for _, tc := range []struct{ base, wantPath string }{
		{"/proxy", "/proxy/v1/messages"},
		{"/proxy/", "/proxy/v1/messages"},
		{"/team%2Fone", "/team%2Fone/v1/messages"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			handler, err := newLLMProxy(upstream.URL+tc.base, upstream.Listener.Addr().String(), "key")
			if err != nil {
				t.Fatalf("newLLMProxy: %v", err)
			}
			gateway := httptest.NewServer(handler)
			defer gateway.Close()

			resp, err := http.Post(gateway.URL+"/v1%2fmessages", "application/json", strings.NewReader(`{"model":"api/x"}`))
			if err != nil {
				t.Fatalf("POST: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || string(got) != tc.wantPath {
				t.Fatalf("status %d, path %q, error %v, want 200 and %q", resp.StatusCode, got, err, tc.wantPath)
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

	handler, err := newLLMProxy(upstream.URL, upstream.Listener.Addr().String(), "key")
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
