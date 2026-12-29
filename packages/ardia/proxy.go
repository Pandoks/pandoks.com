package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Chromium ignores credentials in --proxy-server. Add them only on the hop to the configured proxy.
func authenticatedProxy(ctx context.Context, proxyURL, credentials string) (string, error) {
	upstream, err := url.Parse(proxyURL)
	if err != nil {
		return "", err
	}
	credentials = strings.TrimRight(credentials, "\r\n")
	user, password, ok := strings.Cut(credentials, ":")
	if !ok || user == "" || password == "" || strings.ContainsAny(credentials, "\r\n") {
		return "", errors.New("proxy credentials must be username:password")
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	upstream.User = url.UserPassword(user, password)
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ClientSessionCache: tls.NewLRUClientSessionCache(0)}
	dial := dialer.DialContext
	if upstream.Scheme == "https" {
		dial = (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext
	}
	forward := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.RawQuery = request.In.URL.RawQuery
		},
		Transport: &http.Transport{
			Proxy:               http.ProxyURL(upstream),
			DialContext:         dialer.DialContext,
			TLSClientConfig:     tlsConfig,
			TLSHandshakeTimeout: dialer.Timeout,
			IdleConnTimeout:     time.Minute,
		},
	}
	authorization := "Basic " + base64.StdEncoding.EncodeToString([]byte(credentials))
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodConnect:
				if !validAddress(r.Host) {
					http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
					return
				}
				remote, err := dial(r.Context(), "tcp", upstream.Host)
				if err != nil {
					http.Error(w, "proxy unavailable", http.StatusBadGateway)
					return
				}
				connectProxy(w, r, remote, authorization)
			case r.URL.Scheme == "http":
				forward.ServeHTTP(w, r)
			default:
				http.Error(w, "expected a proxy request", http.StatusBadRequest)
			}
		}),
	}
	context.AfterFunc(ctx, func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()
	return "http://" + listener.Addr().String(), nil
}

func connectProxy(w http.ResponseWriter, r *http.Request, remote net.Conn, authorization string) {
	var response *http.Response
	defer func() {
		_ = remote.Close()
		if response != nil {
			_ = response.Body.Close()
		}
	}()
	request := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: r.Host},
		Host:   r.Host,
		Header: http.Header{"Proxy-Authorization": {authorization}},
	}
	_ = remote.SetDeadline(time.Now().Add(10 * time.Second))
	if err := request.Write(remote); err != nil {
		http.Error(w, "proxy CONNECT failed", http.StatusBadGateway)
		return
	}
	reader := bufio.NewReader(remote)
	var err error
	response, err = http.ReadResponse(reader, request)
	if err != nil || response.StatusCode/100 != 2 {
		w.Header().Set("Connection", "close")
		http.Error(w, "proxy CONNECT refused", http.StatusBadGateway)
		return
	}
	_ = remote.SetDeadline(time.Time{})

	client, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = client.Close() }()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	relay := func(destination net.Conn, source io.Reader) {
		_, err := io.Copy(destination, source)
		if writer, ok := destination.(interface{ CloseWrite() error }); ok && err == nil && writer.CloseWrite() == nil {
			return
		}
		_ = client.Close()
		_ = remote.Close()
	}

	var sending sync.WaitGroup
	sending.Go(func() { relay(remote, buffer) })
	relay(client, reader)
	sending.Wait()
}
