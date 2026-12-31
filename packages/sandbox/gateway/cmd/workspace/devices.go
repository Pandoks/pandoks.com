package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/http/httputil"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	gatewayURL             = "http://sandbox-gateway.sandbox-system.svc.cluster.local:8083"
	gatewayCallTimeout     = 15 * time.Second
	gatewayIdleTimeout     = 30 * time.Second
	transferTimeout        = 10 * time.Minute
	maxTransferBytes       = 256 << 20
	maxDeviceResponseBytes = 1 << 20
	maxJobSeconds          = 2700
	downloadsDir           = "/opt/downloads"
	nextRunPattern         = "POST /api/runner/{id}/next"
	nextRunPreference      = "wait=10"
	submitJobPattern       = "POST /api/jobs/{tool}"
	jobLogsPattern         = "GET /api/jobs/{name}/logs"
	jobOutputPattern       = "GET /api/jobs/{name}/output"

	idempotencyKeyHeader = "Idempotency-Key"
	jobTargetHeader      = "X-Compute-Target"
	jobTimeoutHeader     = "X-Compute-Timeout-Seconds"

	routeCluster          = "cluster"
	routeDevices          = "devices"
	routeDevicesOrCluster = "devices-or-cluster"
)

var (
	deviceIDRe     = regexp.MustCompile(`^dev-[a-z0-9]{16}$`)
	runNameRe      = regexp.MustCompile(`^run-[a-z0-9]([a-z0-9-]{0,57}[a-z0-9])?$`)
	runnerBearerRe = regexp.MustCompile(`^Bearer [0-9a-f]{64}$`)
	jobKeyRe       = regexp.MustCompile(`^[0-9a-f]{32}$`)

	// NOTE: must match deviceTools in sandbox-gateway, which refuses to register any other tool.
	deviceTools = []string{"blender", "blender-gpu", "js-check", "video-frame"}

	downloadFiles = []string{
		"compute-linux-amd64",
		"compute-linux-arm64",
		"compute-darwin-amd64",
		"compute-darwin-arm64",
		"compute-windows-amd64.exe",
		"compute-windows-arm64.exe",
		"workspace-runner-linux-amd64",
		"workspace-runner-linux-arm64",
		"workspace-runner-darwin-amd64",
		"workspace-runner-darwin-arm64",
		"workspace-runner-windows-amd64.exe",
		"workspace-runner-windows-arm64.exe",
	}

	errQuery = httpError{http.StatusBadRequest, "query parameters are not allowed"}
)

type device struct {
	ID    string   `json:"id"`
	Tools []string `json:"tools"`
}

type gatewayRoute struct {
	pattern   string
	runner    bool
	bodyLimit int64
	timeout   time.Duration
}

var gatewayRoutes = []gatewayRoute{
	{"GET /api/devices", false, 0, gatewayCallTimeout},
	{"PUT /api/devices/{id}", false, maxRequestBytes, gatewayCallTimeout},
	{"DELETE /api/devices/{id}", false, 0, gatewayCallTimeout},
	{"PUT /api/devices/{id}/rental-preview", false, maxRequestBytes, gatewayCallTimeout},
	{"DELETE /api/devices/{id}/rental-preview", false, 0, gatewayCallTimeout},
	{"POST /api/runner/register", true, maxRequestBytes, gatewayCallTimeout},
	{nextRunPattern, true, 0, gatewayCallTimeout},
	{"POST /api/runner/{id}/drain", true, 0, gatewayCallTimeout},
	{"POST /api/runner/{id}/runs/{name}/heartbeat", true, 0, gatewayCallTimeout},
	{"GET /api/runner/{id}/runs/{name}/input", true, 0, transferTimeout},
	{"PUT /api/runner/{id}/runs/{name}/output", true, maxTransferBytes, transferTimeout},
	{"POST /api/runner/{id}/runs/{name}/fail", true, 0, gatewayCallTimeout},
	{"GET /api/jobs", false, 0, gatewayCallTimeout},
	{submitJobPattern, false, maxTransferBytes, transferTimeout},
	{"GET /api/jobs/{name}", false, 0, gatewayCallTimeout},
	{jobLogsPattern, false, 0, gatewayCallTimeout},
	{jobOutputPattern, false, 0, transferTimeout},
	{"POST /api/jobs/{name}/cancel", false, 0, gatewayCallTimeout},
	{"DELETE /api/jobs/{name}", false, 0, gatewayCallTimeout},
}

func newGatewayTransport() *http.Transport {
	return &http.Transport{DisableCompression: true, IdleConnTimeout: gatewayIdleTimeout}
}

func (route *gatewayRoute) check(r *http.Request) error {
	id, name := r.PathValue("id"), r.PathValue("name")
	contentType := "application/json"
	if route.pattern == submitJobPattern {
		contentType = "application/octet-stream"
	}

	switch {
	case strings.Contains(route.pattern, "{id}") && !deviceIDRe.MatchString(id):
		return httpError{http.StatusNotFound, "device not found"}
	case strings.Contains(route.pattern, "{name}") && !runNameRe.MatchString(name):
		return httpError{http.StatusNotFound, "run not found"}
	case route.pattern == submitJobPattern && !toolRe.MatchString(r.PathValue("tool")):
		return httpError{http.StatusNotFound, "tool not found"}
	case r.URL.RawQuery != "":
		return errQuery
	case route.bodyLimit == 0 && r.ContentLength != 0:
		return httpError{http.StatusBadRequest, "a request body is not allowed"}
	case r.ContentLength > route.bodyLimit:
		return httpError{http.StatusRequestEntityTooLarge, "payload exceeds maximum size"}
	case !route.runner && route.bodyLimit > 0 && !hasMediaType(r.Header, contentType):
		return httpError{http.StatusUnsupportedMediaType, "Content-Type must be " + contentType}
	}

	authorization := r.Header.Values("Authorization")
	switch {
	case !route.runner && len(authorization) != 0:
		return httpError{http.StatusBadRequest, "an Authorization header is not allowed"}
	case route.runner && (len(authorization) != 1 || !runnerBearerRe.MatchString(authorization[0])):
		return httpError{http.StatusUnauthorized, "a runner bearer secret is required"}
	case route.pattern == submitJobPattern:
		return checkJobHeaders(r.Header)
	}
	return nil
}

func checkJobHeaders(header http.Header) error {
	if keys := header.Values(idempotencyKeyHeader); len(keys) != 1 || !jobKeyRe.MatchString(keys[0]) {
		return httpError{http.StatusBadRequest, idempotencyKeyHeader + " must be 32 lowercase hexadecimal characters"}
	}
	if targets := header.Values(jobTargetHeader); len(targets) > 0 {
		isRoute := slices.Contains([]string{routeCluster, routeDevices, routeDevicesOrCluster}, targets[0])
		if len(targets) > 1 || (!isRoute && !deviceIDRe.MatchString(targets[0])) {
			return httpError{http.StatusBadRequest, fmt.Sprintf("%s must be %s, %s, %s or a device ID", jobTargetHeader, routeCluster, routeDevices, routeDevicesOrCluster)}
		}
	}
	if timeouts := header.Values(jobTimeoutHeader); len(timeouts) > 0 {
		seconds, err := strconv.Atoi(timeouts[0])
		if len(timeouts) > 1 || err != nil || strconv.Itoa(seconds) != timeouts[0] || seconds < 1 || seconds > maxJobSeconds {
			return httpError{http.StatusBadRequest, fmt.Sprintf("%s must be a whole number from 1 to %d", jobTimeoutHeader, maxJobSeconds)}
		}
	}
	return nil
}

func hasMediaType(header http.Header, want string) bool {
	mediaType, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	return err == nil && mediaType == want
}

func (srv *server) proxyToGateway(route gatewayRoute) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: srv.gatewayTransport,
		Rewrite: func(proxied *httputil.ProxyRequest) {
			proxied.SetURL(srv.gateway)
			proxied.Out.Header = http.Header{identityHeader: {proxied.In.Header.Get(identityHeader)}}
			forwarded := []string{"Authorization", "Content-Type"}
			if route.pattern == submitJobPattern {
				forwarded = append(forwarded, idempotencyKeyHeader, jobTargetHeader, jobTimeoutHeader)
			}
			for _, name := range forwarded {
				if value := proxied.In.Header.Get(name); value != "" {
					proxied.Out.Header.Set(name, value)
				}
			}
			if route.pattern == nextRunPattern && slices.Equal(proxied.In.Header.Values("Prefer"), []string{nextRunPreference}) {
				proxied.Out.Header.Set("Prefer", nextRunPreference)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if err := normalizeGatewayResponse(resp); err != nil || resp.StatusCode >= 300 {
				return err
			}
			switch route.pattern {
			case jobLogsPattern:
				resp.Header.Set("Content-Type", "text/plain; charset=utf-8")
			case jobOutputPattern:
				resp.Header.Set("Content-Type", "application/octet-stream")
				resp.Header.Set("Content-Disposition", "attachment")
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				err = httpError{http.StatusRequestEntityTooLarge, "payload exceeds maximum size"}
			}
			writeError(w, err)
		},
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := route.check(r); err != nil {
			writeError(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), route.timeout)
		defer cancel()
		if err := setDeadlines(w, route.timeout+gatewayCallTimeout); err != nil {
			writeError(w, err)
			return
		}
		if route.bodyLimit > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, route.bodyLimit)
		}
		proxy.ServeHTTP(w, r.WithContext(ctx))
	})
}

// NOTE: these must outlast the request's own timeout, or its JSON error can no longer be written.
func setDeadlines(w http.ResponseWriter, timeout time.Duration) error {
	controller, deadline := http.NewResponseController(w), time.Now().Add(timeout)
	return errors.Join(controller.SetReadDeadline(deadline), controller.SetWriteDeadline(deadline))
}

// NOTE: the gateway answers errors in plain text, but clients of this API expect {"error": ...}.
func normalizeGatewayResponse(resp *http.Response) error {
	contentType := resp.Header.Get("Content-Type")
	resp.Header = http.Header{}
	if contentType != "" {
		resp.Header.Set("Content-Type", contentType)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if resp.ContentLength >= 0 && resp.StatusCode != http.StatusNoContent {
			resp.Header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
		return nil
	}
	if resp.StatusCode < 400 {
		return fmt.Errorf("sandbox-gateway returned status %d", resp.StatusCode)
	}

	if hasMediaType(resp.Header, "application/json") {
		return nil
	}
	message, err := io.ReadAll(io.LimitReader(resp.Body, maxRequestBytes))
	if err != nil {
		return err
	}
	data, err := json.Marshal(map[string]string{"error": cmp.Or(strings.TrimSpace(string(message)), http.StatusText(resp.StatusCode))})
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	return nil
}

func (srv *server) listDevices(ctx context.Context, owner string) ([]device, error) {
	ctx, cancel := context.WithTimeout(ctx, gatewayCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.gateway.JoinPath("/api/devices").String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(identityHeader, owner)
	resp, err := srv.gatewayTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sandbox-gateway returned status %d for devices", resp.StatusCode)
	}
	var list struct {
		Devices []device `json:"devices"`
	}
	err = json.UnmarshalRead(io.LimitReader(resp.Body, maxDeviceResponseBytes), &list)
	return list.Devices, err
}

func (srv *server) encodeDevices(ctx context.Context, owner string, tools []string, deviceByTool map[string]string) (string, error) {
	if deviceByTool == nil {
		return "", httpError{http.StatusBadRequest, "deviceByTool must be an object; omit it or send {} to run every tool on the cluster"}
	}
	if len(deviceByTool) == 0 {
		return "{}", nil
	}

	pins := map[string]string{}
	for tool, route := range deviceByTool {
		switch {
		case !slices.Contains(tools, tool):
			return "", httpError{http.StatusBadRequest, fmt.Sprintf("deviceByTool names %q, which is not in tools", tool)}
		case route != routeDevices && route != routeDevicesOrCluster:
			pins[tool] = route
		case !slices.Contains(deviceTools, tool):
			return "", httpError{http.StatusBadRequest, fmt.Sprintf("tool %q cannot run on devices; choose from %v or remove it from deviceByTool", tool, deviceTools)}
		case route == routeDevicesOrCluster && !slices.Contains(srv.availableTools(), tool):
			return "", httpError{http.StatusBadRequest, fmt.Sprintf("tool %q is not available on the cluster; use %q", tool, routeDevices)}
		}
	}
	if err := srv.checkPins(ctx, owner, pins); err != nil {
		return "", err
	}
	data, err := json.Marshal(deviceByTool, json.Deterministic(true))
	return string(data), err
}

func (srv *server) checkPins(ctx context.Context, owner string, pins map[string]string) error {
	if len(pins) == 0 {
		return nil
	}
	devices, err := srv.listDevices(ctx, owner)
	if err != nil {
		return err
	}
	for tool, id := range pins {
		index := slices.IndexFunc(devices, func(found device) bool { return found.ID == id })
		if index < 0 {
			return httpError{http.StatusBadRequest, fmt.Sprintf("device %q for tool %q is not one of your devices; choose another device or remove it from deviceByTool", id, tool)}
		}
		if !slices.Contains(devices[index].Tools, tool) {
			return httpError{http.StatusBadRequest, fmt.Sprintf("device %q does not offer tool %q", id, tool)}
		}
	}
	return nil
}

func (srv *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	index := slices.Index(downloadFiles, r.PathValue("filename"))
	switch {
	case index < 0:
		writeError(w, httpError{http.StatusNotFound, "unknown download"})
		return
	case r.URL.RawQuery != "":
		writeError(w, errQuery)
		return
	}
	if err := setDeadlines(w, transferTimeout); err != nil {
		writeError(w, err)
		return
	}
	filename := downloadFiles[index]
	log.Printf("workspace-access: download %s by %s", filename, r.Header.Get(identityHeader)) // #nosec G706 -- both values are allowlisted
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	http.ServeFileFS(w, r, srv.downloads, filename)
}
