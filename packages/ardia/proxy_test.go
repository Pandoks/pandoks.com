package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const connectRequest = "CONNECT example.invalid:443 HTTP/1.1\r\nHost: example.invalid:443\r\n\r\n"

func sendProxyRequest(t *testing.T, upstream, request string) (*net.TCPConn, *http.Response) {
	t.Helper()
	address, err := authenticatedProxy(t.Context(), upstream, "proxy:pass:word\n")
	if err != nil {
		t.Fatal(err)
	}
	client, err := net.Dial("tcp", strings.TrimPrefix(address, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, request); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	return client.(*net.TCPConn), response
}

func TestProxyAuthorization(t *testing.T) {
	const target = "http://example.invalid/search?tags=go;http&sort=asc"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", r.Header.Get("Proxy-Authorization"))
		if user, password, ok := r.BasicAuth(); !ok || user != "proxy" || password != "pass:word" {
			t.Errorf("incorrect upstream credentials for %s", r.Method)
		}
		if r.Method == http.MethodConnect {
			w.Header().Set("Proxy-Authenticate", "Basic")
			http.Error(w, "denied", http.StatusProxyAuthRequired)
			return
		}
		if r.Method != http.MethodGet || r.RequestURI != target {
			t.Error("proxy changed the GET request target")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	check := func(request string, status int) {
		t.Helper()
		_, response := sendProxyRequest(t, upstream.URL, request)
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Error(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != status {
			t.Errorf("relay returned %d, want %d", response.StatusCode, status)
		}
		if response.Header.Get("Proxy-Authenticate") != "" {
			t.Error("relay forwarded the upstream authentication challenge")
		}
	}
	check("GET "+target+" HTTP/1.1\r\nHost: example.invalid\r\n\r\n", http.StatusNoContent)
	check(strings.ReplaceAll(connectRequest, ":443", ""), http.StatusBadRequest)
	check(connectRequest, http.StatusBadGateway)
	check("GET / HTTP/1.1\r\nHost: example.invalid\r\n\r\n", http.StatusBadRequest)
	upstream.Close()
	check(connectRequest, http.StatusBadGateway)
}

func TestProxyTunnel(t *testing.T) {
	var handlers sync.WaitGroup
	t.Cleanup(handlers.Wait)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		upstreamFirst := r.Host == "first.invalid:443"
		if r.Method != http.MethodConnect || (!upstreamFirst && r.Host != "example.invalid:443") {
			t.Error("incorrect upstream CONNECT target")
		}
		connection, buffer, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = connection.Close() }()
		if err := connection.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Error(err)
			return
		}
		if _, err := io.WriteString(connection, "HTTP/1.1 201 Created\r\n\r\nready"); err != nil {
			t.Error(err)
			return
		}
		if upstreamFirst {
			if err := connection.(*net.TCPConn).CloseWrite(); err != nil {
				t.Error(err)
				return
			}
		}
		message, err := io.ReadAll(buffer)
		if err != nil {
			t.Error(err)
			return
		}
		if upstreamFirst {
			if string(message) != "late" {
				t.Error("relay dropped client bytes after the upstream half-close")
			}
		} else {
			_, _ = connection.Write(message)
		}
	}))
	defer upstream.Close()

	client, response := sendProxyRequest(t, upstream.URL, connectRequest+"payload")
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode/100 != 2 {
		t.Fatalf("CONNECT returned %d", response.StatusCode)
	}
	greeting := make([]byte, len("ready"))
	if _, err := io.ReadFull(response.Body, greeting); err != nil || string(greeting) != "ready" {
		t.Fatalf("missing buffered upstream bytes: %v", err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	message, err := io.ReadAll(response.Body)
	if err != nil || string(message) != "payload" {
		t.Fatalf("expected the tunneled payload after half-close, got %d bytes (read error: %v)", len(message), err)
	}

	client, reply := sendProxyRequest(t, upstream.URL, strings.ReplaceAll(connectRequest, "example.", "first."))
	defer func() { _ = reply.Body.Close() }()
	if greeting, err := io.ReadAll(reply.Body); err != nil || string(greeting) != "ready" {
		t.Fatalf("upstream did not half-close: %v", err)
	}
	if _, err := io.WriteString(client, "late"); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}

	client, interrupted := sendProxyRequest(t, upstream.URL, connectRequest)
	defer func() { _ = interrupted.Body.Close() }()
	if _, err := io.ReadFull(interrupted.Body, greeting); err != nil {
		t.Fatal(err)
	}
	if err := client.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	handlers.Wait()
}

func TestInvalidProxyCredentials(t *testing.T) {
	for _, credentials := range []string{"missing", ":password", "user:", "user:pw\nextra"} {
		if _, err := authenticatedProxy(t.Context(), "http://127.0.0.1:8080", credentials); err == nil {
			t.Error("accepted malformed proxy credentials")
		}
	}
}
