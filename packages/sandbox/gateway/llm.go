package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

const (
	llmMaxBodyBytes          = 16 << 20
	maxConcurrentLLMRequests = 8
	requiredModelPrefix      = "api/"
)

var allowedLLMRequestHeaders = []string{
	"Accept",
	"Anthropic-Beta",
	"Anthropic-Version",
	"Content-Type",
	"Openai-Beta",
}

type llmRouteKind int

const (
	llmRouteAnthropic llmRouteKind = iota + 1
	llmRouteOpenAI
)

var allowedLLMRoutes = map[string]llmRouteKind{
	"/v1/messages":         llmRouteAnthropic,
	"/v1/chat/completions": llmRouteOpenAI,
	"/v1/responses":        llmRouteOpenAI,
}

type llmProxy struct {
	reverseProxy *httputil.ReverseProxy
	sem          chan struct{}
}

func newLLMProxy(upstreamRaw, dialAddr, apiKey string) (*llmProxy, error) {
	proxy := &llmProxy{
		sem: make(chan struct{}, maxConcurrentLLMRequests),
	}
	if upstreamRaw == "" {
		return proxy, nil
	}

	upstream, err := url.Parse(upstreamRaw)
	if err != nil {
		return nil, fmt.Errorf("parse llm upstream %q: %w", upstreamRaw, err)
	}
	if (upstream.Scheme != "http" && upstream.Scheme != "https") || upstream.Host == "" {
		return nil, fmt.Errorf("llm upstream %q must be an http or https URL with a host", upstreamRaw)
	}

	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		if dialAddr != "" {
			addr = dialAddr
		}
		return dialer.DialContext(ctx, "tcp4", addr)
	}

	proxy.reverseProxy = &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(preq *httputil.ProxyRequest) {
			routeKind := allowedLLMRoutes[preq.In.URL.Path]

			preq.SetURL(upstream)
			preq.Out.URL.RawQuery = filterQuery(routeKind, preq.In.URL.Query())
			preq.Out.URL.Fragment = ""

			headers := make(http.Header)
			for _, name := range allowedLLMRequestHeaders {
				for _, value := range preq.In.Header.Values(name) {
					headers.Add(name, value)
				}
			}
			if headers.Get("Content-Type") == "" {
				headers.Set("Content-Type", "application/json")
			}
			headers.Set("User-Agent", "sandbox-gateway")

			switch routeKind {
			case llmRouteAnthropic:
				headers.Set("X-Api-Key", apiKey)
			case llmRouteOpenAI:
				headers.Set("Authorization", "Bearer "+apiKey)
			}
			preq.Out.Header = headers
		},
	}

	return proxy, nil
}

func (proxy *llmProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if _, allowed := allowedLLMRoutes[r.URL.Path]; !allowed {
		http.Error(w, "route not allowed", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "only POST is allowed", http.StatusMethodNotAllowed)
		return
	}

	select {
	case proxy.sem <- struct{}{}:
		defer func() { <-proxy.sem }()
	default:
		http.Error(w, "too many concurrent LLM requests", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, llmMaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	model, err := extractModel(body)
	if err != nil {
		http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(model, requiredModelPrefix) || len(model) == len(requiredModelPrefix) {
		http.Error(w, "model must start with api/", http.StatusForbidden)
		return
	}

	if proxy.reverseProxy == nil {
		http.Error(w, "llm upstream is not configured", http.StatusServiceUnavailable)
		return
	}

	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}

	proxy.reverseProxy.ServeHTTP(w, r)
}

func extractModel(body []byte) (string, error) {
	var payload struct {
		Model *string `json:"model"`
	}
	if err := json.Unmarshal(body, &payload, json.MatchCaseInsensitiveNames(true)); err != nil {
		return "", err
	}
	if payload.Model == nil {
		return "", errors.New("missing model field")
	}
	return *payload.Model, nil
}

func filterQuery(routeKind llmRouteKind, query url.Values) string {
	if routeKind != llmRouteAnthropic {
		return ""
	}
	betaValues, ok := query["beta"]
	if !ok || len(betaValues) == 0 {
		return ""
	}
	filtered := url.Values{}
	for _, value := range betaValues {
		filtered.Add("beta", value)
	}
	return filtered.Encode()
}
