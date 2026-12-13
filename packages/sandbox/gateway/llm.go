package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultLLMMaxBodyBytes = 16 << 20
	requiredModelPrefix    = "api/"
)

var allowedLLMRequestHeaders = []string{
	"Accept",
	"Anthropic-Beta",
	"Anthropic-Version",
	"Content-Type",
	"Openai-Beta",
}

var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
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
	upstream     *url.URL
	apiKey       string
	maxBodyBytes int64
	client       *http.Client
}

func newLLMProxy(upstreamRaw, dialAddr, apiKey string, maxBodyBytes int64) (*llmProxy, error) {
	if maxBodyBytes <= 0 {
		return nil, errors.New("llm max body bytes must be positive")
	}

	var upstream *url.URL
	if upstreamRaw != "" {
		parsed, err := url.Parse(upstreamRaw)
		if err != nil {
			return nil, fmt.Errorf("parse llm upstream %q: %w", upstreamRaw, err)
		}
		if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("llm upstream %q must be an http or https URL with a host", upstreamRaw)
		}
		upstream = parsed
	}

	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dialAddr != "" {
				addr = dialAddr
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}

	return &llmProxy{
		upstream:     upstream,
		apiKey:       apiKey,
		maxBodyBytes: maxBodyBytes,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (proxy *llmProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	routeKind, allowed := allowedLLMRoutes[r.URL.Path]
	if !allowed {
		http.Error(w, "route not allowed", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "only POST is allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, proxy.maxBodyBytes+1))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > proxy.maxBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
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

	if proxy.upstream == nil {
		http.Error(w, "llm upstream is not configured", http.StatusServiceUnavailable)
		return
	}

	targetURL := *proxy.upstream
	targetURL.Path = strings.TrimSuffix(proxy.upstream.Path, "/") + r.URL.Path
	targetURL.RawPath = ""
	targetURL.RawQuery = filterQuery(routeKind, r.URL.Query())
	targetURL.Fragment = ""

	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	outReq.ContentLength = int64(len(body))

	for _, name := range allowedLLMRequestHeaders {
		for _, value := range r.Header.Values(name) {
			outReq.Header.Add(name, value)
		}
	}
	if outReq.Header.Get("Content-Type") == "" {
		outReq.Header.Set("Content-Type", "application/json")
	}
	outReq.Header.Set("User-Agent", "sandbox-gateway")

	if proxy.apiKey != "" {
		switch routeKind {
		case llmRouteAnthropic:
			outReq.Header.Set("X-Api-Key", proxy.apiKey)
		case llmRouteOpenAI:
			outReq.Header.Set("Authorization", "Bearer "+proxy.apiKey)
		}
	}

	// G704: targetURL is constructed strictly from the gateway's configured --llm-upstream flag and an allowlisted path
	resp, err := proxy.client.Do(outReq) //nolint:gosec
	if err != nil {
		http.Error(w, "upstream request failed", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	controller := http.NewResponseController(w)
	_ = controller.Flush()

	streamCopy(w, resp.Body, controller)
}

func extractModel(body []byte) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))

	openToken, err := decoder.Token()
	if err != nil {
		return "", errors.New("body must be valid JSON")
	}
	if delim, ok := openToken.(json.Delim); !ok || delim != '{' {
		return "", errors.New("body must be a JSON object")
	}

	var model string
	foundModel := false

	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return "", errors.New("malformed JSON object")
		}
		key, ok := keyToken.(string)
		if !ok {
			return "", errors.New("malformed JSON object key")
		}

		if strings.EqualFold(key, "model") {
			if key != "model" || foundModel {
				return "", errors.New("duplicate or ambiguous model field")
			}
			valueToken, err := decoder.Token()
			if err != nil {
				return "", errors.New("malformed model value")
			}
			modelValue, ok := valueToken.(string)
			if !ok {
				return "", errors.New("model must be a string")
			}
			model = modelValue
			foundModel = true
			continue
		}

		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return "", errors.New("malformed JSON value")
		}
	}

	closeToken, err := decoder.Token()
	if err != nil {
		return "", errors.New("malformed JSON object")
	}
	if delim, ok := closeToken.(json.Delim); !ok || delim != '}' {
		return "", errors.New("malformed JSON object")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("unexpected trailing data")
	}

	if !foundModel {
		return "", errors.New("missing model field")
	}
	return model, nil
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

func copyResponseHeaders(dst, src http.Header) {
	connectionTokens := make(map[string]struct{})
	for _, headerValue := range src.Values("Connection") {
		for token := range strings.SplitSeq(headerValue, ",") {
			if trimmed := strings.TrimSpace(token); trimmed != "" {
				connectionTokens[http.CanonicalHeaderKey(trimmed)] = struct{}{}
			}
		}
	}

	for name, values := range src {
		canonical := http.CanonicalHeaderKey(name)
		if _, skip := hopByHopHeaders[canonical]; skip {
			continue
		}
		if _, skip := connectionTokens[canonical]; skip {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func streamCopy(dst io.Writer, src io.Reader, controller *http.ResponseController) {
	buf := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return
			}
			_ = controller.Flush()
		}
		if readErr != nil {
			return
		}
	}
}
