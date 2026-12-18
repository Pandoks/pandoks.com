package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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
	check(connectRequest, http.StatusBadGateway)
	check("GET / HTTP/1.1\r\nHost: example.invalid\r\n\r\n", http.StatusBadRequest)
	upstream.Close()
	check(connectRequest, http.StatusBadGateway)
}

func TestProxyTunnel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.invalid:443" {
			t.Error("incorrect upstream CONNECT target")
		}
		connection, buffer, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = connection.Close() }()
		if _, err := io.WriteString(connection, "HTTP/1.1 201 Created\r\n\r\nready"); err != nil {
			t.Error(err)
			return
		}
		message, err := io.ReadAll(buffer)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = connection.Write(message)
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
}

func TestInvalidProxyCredentials(t *testing.T) {
	for _, credentials := range []string{"missing", ":password", "user:", "user:pw\nextra"} {
		if _, err := authenticatedProxy(t.Context(), "http://127.0.0.1:8080", credentials); err == nil {
			t.Error("accepted malformed proxy credentials")
		}
	}
}
