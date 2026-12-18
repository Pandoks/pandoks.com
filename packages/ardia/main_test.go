package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestWorkerAdmission(t *testing.T) {
	var worker service
	server := mcp.NewServer(&mcp.Implementation{Name: "worker", Version: "1"}, nil)
	endpoint := httptest.NewServer(worker.handler(server, "secret", time.Minute))
	defer endpoint.Close()

	for _, test := range []struct {
		method string
		tokens []string
		origin string
		want   int
	}{
		{"POST", nil, "", 401},
		{"GET", []string{"Bearer wrong"}, "", 401},
		{"DELETE", []string{"Bearer secret", "Bearer wrong"}, "", 401},
		{"POST", []string{"Bearer secret"}, "https://example.com", 403},
	} {
		request, err := http.NewRequestWithContext(t.Context(), test.method, endpoint.URL+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header["Authorization"] = test.tokens
		if test.origin != "" {
			request.Header.Set("Origin", test.origin)
		}
		response, err := endpoint.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != test.want {
			t.Errorf("%s returned %d, want %d", test.method, response.StatusCode, test.want)
		}
	}

	start := remotePool([]string{strings.TrimPrefix(endpoint.URL, "http://")}, "secret")
	worker.busy.Store(true)
	if _, _, err := start(t.Context()); !errors.Is(err, errBusy) {
		t.Fatalf("busy worker accepted a new session: %v", err)
	}
	worker.busy.Store(false)
	session, release, err := start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSingleProxy(t *testing.T) {
	for _, test := range []struct {
		address       string
		authenticated bool
		want          bool
	}{
		{"", false, true},
		{"", true, false},
		{"http://proxy.local:8080", true, true},
		{"https://[::1]:443", true, true},
		{"socks5://127.0.0.1:1080", false, true},
		{"socks5://127.0.0.1:1080", true, false},
		{"http://user:password@proxy:80", false, false},
		{"http://proxy:80,direct://", false, false},
		{"http://[fe80::1%zone,direct]:80", false, false},
		{"http://proxy:65536", false, false},
	} {
		if got := validProxy(test.address, test.authenticated); got != test.want {
			t.Errorf("%q with authenticated=%t: got %t, want %t", test.address, test.authenticated, got, test.want)
		}
	}
}

func TestProxyAuthorization(t *testing.T) {
	received := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("proxy credentials sent to the destination")
		}
		r.Header.Set("Authorization", r.Header.Get("Proxy-Authorization"))
		if user, password, ok := r.BasicAuth(); !ok || user != "proxy" || password != "pass:word" {
			t.Error("missing or incorrect proxy credentials")
		}
		received <- r.Method
		w.WriteHeader(http.StatusForbidden)
	}))
	defer upstream.Close()
	address, err := authenticatedProxy(t.Context(), upstream.URL, []byte("proxy:pass:word\n"))
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	for scheme, method := range map[string]string{"http": "GET", "https": "CONNECT"} {
		response, err := client.Get(scheme + "://example.invalid/")
		if response != nil {
			_ = response.Body.Close()
		}
		select {
		case got := <-received:
			if got != method {
				t.Errorf("%s went through %s, want %s", scheme, got, method)
			}
		default:
			t.Fatalf("%s did not reach the upstream proxy: %v", scheme, err)
		}
	}
}
