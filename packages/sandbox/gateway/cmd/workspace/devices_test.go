package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	aliceCPU = "dev-aaaaaaaaaaaaaaaa"
	aliceGPU = "dev-bbbbbbbbbbbbbbbb"
	bobGPU   = "dev-cccccccccccccccc"
)

var (
	testBearer = "Bearer " + strings.Repeat("0a", 32)
	testJobKey = strings.Repeat("0a", 16)
)

func newDeviceServer(t *testing.T, gateway http.HandlerFunc) (*server, *fakeKube, *httptest.Server) {
	t.Helper()
	backend := httptest.NewTLSServer(gateway)
	t.Cleanup(backend.Close)
	srv, fake := newTestServer(t)
	var err error
	if srv.gateway, err = url.Parse(backend.URL); err != nil {
		t.Fatal(err)
	}
	srv.gatewayTransport = newGatewayTransport(backend.Client().Transport.(*http.Transport).TLSClientConfig)

	access := httptest.NewUnstartedServer(srv.publicHandler())
	access.Config.ReadTimeout = 100 * time.Millisecond
	access.Start()
	t.Cleanup(access.Close)
	return srv, fake, access
}

func send(t *testing.T, access *httptest.Server, method, path string, headers map[string]string, body io.Reader) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, access.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = testHost
	req.Header.Set(identityHeader, alice)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := access.Client().Transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp.StatusCode, resp.Header, string(data)
}

func TestDeviceProxyForwardsOnlyIdentityAndCredential(t *testing.T) {
	var got string
	var headers http.Header
	_, _, access := newDeviceServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got, headers = fmt.Sprintf("%s %s %s", r.Method, r.RequestURI, body), r.Header
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Set-Cookie", "gateway=1")
		_, _ = io.WriteString(w, "result")
	})

	runner := "/api/runner/" + aliceCPU
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/devices", ""},
		{"PUT", "/api/devices/" + aliceCPU, `{"pooled":true,"costPerHour":0}`},
		{"DELETE", "/api/devices/" + aliceCPU, ""},
		{"POST", "/api/runner/register", `{"name":"render-box"}`},
		{"POST", runner + "/next", ""},
		{"POST", runner + "/drain", ""},
		{"POST", runner + "/runs/run-abc/heartbeat", ""},
		{"GET", runner + "/runs/run-abc/input", ""},
		{"PUT", runner + "/runs/run-abc/output", "rendered"},
		{"POST", runner + "/runs/run-abc/fail", ""},
		{"GET", "/api/jobs", ""},
		{"POST", "/api/jobs/command", "archive"},
		{"GET", "/api/jobs/run-abc", ""},
		{"GET", "/api/jobs/run-abc/logs", ""},
		{"GET", "/api/jobs/run-abc/output", ""},
		{"POST", "/api/jobs/run-abc/cancel", ""},
		{"DELETE", "/api/jobs/run-abc", ""},
	} {
		sent := map[string]string{
			"Cookie": "session=1", "X-Forwarded-For": "10.0.0.1", "Tailscale-User-Name": "Mallory", "Connection": identityHeader + ", Authorization",
			"Prefer": "wait=10", "Idempotency-Key": testJobKey, "X-Compute-Target": aliceCPU, "X-Compute-Timeout-Seconds": "2700",
		}
		want := http.Header{identityHeader: {alice}}
		if strings.HasPrefix(tc.path, "/api/runner/") {
			sent["Authorization"] = testBearer
			want.Set("Authorization", testBearer)
		}
		if tc.path == runner+"/next" || (tc.method == "GET" && tc.path == "/api/jobs/run-abc") {
			want.Set("Prefer", "wait=10")
		}
		if tc.body != "" {
			sent["Content-Type"] = "application/json"
			want.Set("Content-Type", "application/json")
		}
		if tc.path == "/api/jobs/command" {
			sent["Content-Type"] = "application/octet-stream"
			for _, name := range []string{"Content-Type", "Idempotency-Key", "X-Compute-Target", "X-Compute-Timeout-Seconds"} {
				want.Set(name, sent[name])
			}
		}
		var body io.Reader
		if tc.body != "" {
			body = strings.NewReader(tc.body)
		}

		status, header, result := send(t, access, tc.method, tc.path, sent, body)
		if status != http.StatusOK || result != "result" || got != fmt.Sprintf("%s %s %s", tc.method, tc.path, tc.body) {
			t.Errorf("%s %s = %d %q, gateway saw %q", tc.method, tc.path, status, result, got)
		}
		headers.Del("Content-Length")
		if !reflect.DeepEqual(headers, want) {
			t.Errorf("%s %s forwarded %v, want %v", tc.method, tc.path, headers, want)
		}
		if header.Get("Set-Cookie") != "" || !reflect.DeepEqual(header.Values("Cache-Control"), []string{"no-store"}) {
			t.Errorf("%s %s response headers = %v", tc.method, tc.path, header)
		}
	}

	for _, preference := range []string{"wait=100", "wait=10, respond-async"} {
		status, _, _ := send(t, access, "POST", runner+"/next", map[string]string{"Authorization": testBearer, "Prefer": preference}, nil)
		if status != http.StatusOK || headers.Get("Prefer") != "" {
			t.Errorf("next with Prefer %q = %d, forwarded %v", preference, status, headers)
		}
		status, _, _ = send(t, access, "GET", "/api/jobs/run-abc", map[string]string{"Prefer": preference}, nil)
		if status != http.StatusOK || headers.Get("Prefer") != "" {
			t.Errorf("job status with Prefer %q = %d, forwarded %v", preference, status, headers)
		}
	}
}

func TestDeviceProxyRefusesEverythingElse(t *testing.T) {
	reached := false
	_, _, access := newDeviceServer(t, func(http.ResponseWriter, *http.Request) { reached = true })

	next := "/api/runner/" + aliceCPU + "/next"
	run := "/api/runner/" + aliceCPU + "/runs/run-abc"
	settings, jsonType := "/api/devices/"+aliceCPU, map[string]string{"Content-Type": "application/json"}
	submit := func(name, value string) map[string]string {
		headers := map[string]string{"Content-Type": "application/octet-stream", "Idempotency-Key": testJobKey}
		headers[name] = value
		return headers
	}
	for _, tc := range []struct {
		name, method, path string
		headers            map[string]string
		body               io.Reader
		want               int
	}{
		{"uninvited", "GET", "/api/devices", map[string]string{identityHeader: mallory}, nil, 403},
		{"query", "GET", "/api/devices?owner=bob", nil, nil, 400},
		{"credential on an owner route", "GET", "/api/devices", map[string]string{"Authorization": testBearer}, nil, 400},
		{"body on a bodyless route", "DELETE", "/api/devices/" + aliceCPU, nil, strings.NewReader("x"), 400},
		{"chunked body on a bodyless route", "POST", next, map[string]string{"Authorization": testBearer}, io.MultiReader(strings.NewReader("x")), 400},
		{"cross-site revoke", "DELETE", "/api/devices/" + aliceCPU, map[string]string{"Sec-Fetch-Site": "cross-site"}, nil, 403},
		{"malformed device", "DELETE", "/api/devices/dev-1", nil, nil, 404},
		{"uninvited settings", "PUT", settings, map[string]string{"Content-Type": "application/json", identityHeader: mallory}, strings.NewReader("{}"), 403},
		{"settings with a credential", "PUT", settings, map[string]string{"Content-Type": "application/json", "Authorization": testBearer}, strings.NewReader("{}"), 400},
		{"settings with a query", "PUT", settings + "?pooled=true", jsonType, strings.NewReader("{}"), 400},
		{"settings that are not JSON", "PUT", settings, map[string]string{"Content-Type": "text/plain"}, strings.NewReader("{}"), 415},
		{"oversized settings", "PUT", settings, jsonType, strings.NewReader(strings.Repeat("x", maxRequestBytes+1)), 413},
		{"settings of a malformed device", "PUT", "/api/devices/devices", jsonType, strings.NewReader("{}"), 404},
		{"no credential", "POST", next, nil, nil, 401},
		{"short credential", "POST", next, map[string]string{"Authorization": "Bearer abc"}, nil, 401},
		{"malformed run", "GET", "/api/runner/" + aliceCPU + "/runs/devices.json/input", map[string]string{"Authorization": testBearer}, nil, 404},
		{"encoded slash", "GET", "/api/runner/" + aliceCPU + "/runs/run-abc%2F..%2Frun-b/input", map[string]string{"Authorization": testBearer}, nil, 400},
		{"dot segments", "GET", "/api/runner/../devices", nil, nil, 400},
		{"encoded dot segments", "GET", "/api/runner/%2e%2e/devices", nil, nil, 400},
		{"double slash", "GET", "/api//devices", nil, nil, 400},
		{"unknown action", "POST", run + "/exec", map[string]string{"Authorization": testBearer}, nil, 404},
		{"worker API", "GET", "/input", nil, nil, 404},
		{"wrong method", "POST", run + "/output", map[string]string{"Authorization": testBearer}, nil, 405},
		{"cross-site job", "POST", "/api/jobs/command", submit("Sec-Fetch-Site", "cross-site"), strings.NewReader("x"), 403},
		{"job for another user", "POST", "/api/jobs/command", submit(ownerHeader, bob), strings.NewReader("x"), 412},
		{"job with a credential", "POST", "/api/jobs/command", submit("Authorization", testBearer), strings.NewReader("x"), 400},
		{"job without a key", "POST", "/api/jobs/command", map[string]string{"Content-Type": "application/octet-stream"}, strings.NewReader("x"), 400},
		{"job with a short key", "POST", "/api/jobs/command", submit("Idempotency-Key", testJobKey[1:]), strings.NewReader("x"), 400},
		{"job with an uppercase key", "POST", "/api/jobs/command", submit("Idempotency-Key", strings.ToUpper(testJobKey)), strings.NewReader("x"), 400},
		{"job on an unknown target", "POST", "/api/jobs/command", submit("X-Compute-Target", "dev-1"), strings.NewReader("x"), 400},
		{"job without time", "POST", "/api/jobs/command", submit("X-Compute-Timeout-Seconds", "0"), strings.NewReader("x"), 400},
		{"job with too much time", "POST", "/api/jobs/command", submit("X-Compute-Timeout-Seconds", "2701"), strings.NewReader("x"), 400},
		{"job with a signed time", "POST", "/api/jobs/command", submit("X-Compute-Timeout-Seconds", "+60"), strings.NewReader("x"), 400},
		{"job that is not binary", "POST", "/api/jobs/command", submit("Content-Type", "application/json"), strings.NewReader("{}"), 415},
		{"job for a malformed tool", "POST", "/api/jobs/Command", submit("Content-Type", "application/octet-stream"), strings.NewReader("x"), 404},
		{"malformed job", "GET", "/api/jobs/devices.json/output", nil, nil, 404},
		{"cancel with a body", "POST", "/api/jobs/run-abc/cancel", nil, strings.NewReader("{}"), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, _, body := send(t, access, tc.method, tc.path, tc.headers, tc.body); status != tc.want {
				t.Errorf("status = %d %s, want %d", status, body, tc.want)
			}
		})
	}

	if reached {
		t.Error("a refused request reached the gateway")
	}
}

func TestDeviceProxyLimitsUploads(t *testing.T) {
	_, _, access := newDeviceServer(t, func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) })
	oversized := strings.Repeat("x", maxRequestBytes+1)
	for name, body := range map[string]io.Reader{"declared": strings.NewReader(oversized), "chunked": io.MultiReader(strings.NewReader(oversized))} {
		status, _, result := send(t, access, "POST", "/api/runner/register", map[string]string{"Authorization": testBearer}, body)
		if status != http.StatusRequestEntityTooLarge || result != `{"error":"payload exceeds maximum size"}` {
			t.Errorf("%s = %d %s", name, status, result)
		}
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestJobProxyLimitsInputs(t *testing.T) {
	_, _, access := newDeviceServer(t, func(w http.ResponseWriter, r *http.Request) {
		size, err := io.Copy(io.Discard, r.Body)
		if err == nil {
			_, _ = fmt.Fprint(w, size)
		}
	})
	headers := map[string]string{"Content-Type": "application/octet-stream", "Idempotency-Key": testJobKey}
	for size, want := range map[int64]string{
		256 << 20:   "200 268435456",
		256<<20 + 1: `413 {"error":"payload exceeds maximum size"}`,
	} {
		status, _, body := send(t, access, "POST", "/api/jobs/command", headers, io.LimitReader(zeroReader{}, size))
		if got := fmt.Sprintf("%d %s", status, body); got != want {
			t.Errorf("%d bytes = %s, want %s", size, got, want)
		}
	}
}

func TestJobResultsNeverRenderInTheBrowser(t *testing.T) {
	_, _, access := newDeviceServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Content-Disposition", "inline")
		_, _ = io.WriteString(w, "<script>alert(1)</script>")
	})
	for path, want := range map[string][2]string{
		"/api/jobs/run-abc/output": {"application/octet-stream", "attachment"},
		"/api/jobs/run-abc/logs":   {"text/plain; charset=utf-8", ""},
	} {
		status, header, _ := send(t, access, "GET", path, nil, nil)
		got := [2]string{header.Get("Content-Type"), header.Get("Content-Disposition")}
		if status != http.StatusOK || got != want || header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s = %d %v, want %v with nosniff", path, status, header, want)
		}
	}
}

func TestDeviceProxyAnswersErrorsAsJSON(t *testing.T) {
	for name, tc := range map[string]struct {
		gateway http.HandlerFunc
		status  int
		message string
	}{
		"plain text": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "device not found", 404) }, 404, "device not found"},
		"redirect": {
			func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://evil.example")
				w.WriteHeader(307)
			},
			502, "the cluster request failed; try again or check the workspace-access logs",
		},
		"dropped connection": {
			func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
			502, "the cluster request failed; try again or check the workspace-access logs",
		},
	} {
		_, _, access := newDeviceServer(t, tc.gateway)
		status, header, body := send(t, access, "GET", "/api/devices", nil, nil)
		var got map[string]string
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Errorf("%s: %q is not JSON: %v", name, body, err)
		}
		if status != tc.status || got["error"] != tc.message || header.Get("Location") != "" {
			t.Errorf("%s = %d %s %v", name, status, body, header)
		}
	}
}

func TestDeviceTransfersOutliveTheServerReadTimeout(t *testing.T) {
	_, _, access := newDeviceServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
			_, _ = w.Write(append([]byte("got "), body...))
		}
	})
	run, credential := "/api/runner/"+aliceCPU+"/runs/run-abc", map[string]string{"Authorization": testBearer}

	if status, _, body := send(t, access, "GET", run+"/input", credential, nil); status != 200 || body != "got " {
		t.Errorf("slow input = %d %q", status, body)
	}
	reader, writer := io.Pipe()
	go func() {
		_, _ = io.WriteString(writer, "first ")
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(writer, "second")
		_ = writer.Close()
	}()
	if status, _, body := send(t, access, "PUT", run+"/output", credential, reader); status != 200 || body != "got first second" {
		t.Errorf("slow output = %d %q", status, body)
	}
}

func TestToolsRunOnlyOnTheOwnersDevices(t *testing.T) {
	devices := map[string]string{
		alice: fmt.Sprintf(`{"devices":[{"id":%q,"name":"laptop","tools":["blender"],"online":false},{"id":%q,"name":"render-box","tools":["blender-gpu"],"online":true}]}`, aliceCPU, aliceGPU),
		bob:   fmt.Sprintf(`{"devices":[{"id":%q,"name":"bob-box","tools":["blender","blender-gpu"],"online":true}]}`, bobGPU),
	}
	gatewayUp := true
	srv, fake, _ := newDeviceServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !gatewayUp || r.URL.Path != "/api/devices" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, devices[r.Header.Get(identityHeader)])
	})
	handler := srv.publicHandler()

	key := newUserKey(t).public
	create := func(name string, tools []string, deviceByTool any) (int, map[string]any) {
		return call(t, handler, alice, "POST", "/api/workspaces", map[string]any{
			"name": name, "profile": "coding", "publicKeys": []string{key}, "tools": tools, "deviceByTool": deviceByTool,
		})
	}
	clusterTools := srv.tools
	srv.tools = nil
	status, view := create("app", []string{"blender", "blender-gpu"}, map[string]string{"blender-gpu": aliceGPU, "blender": aliceCPU})
	srv.tools = clusterTools
	want := map[string]any{"blender": aliceCPU, "blender-gpu": aliceGPU}
	if status != http.StatusCreated || !reflect.DeepEqual(view["deviceByTool"], want) || !reflect.DeepEqual(view["tools"], []any{"blender", "blender-gpu"}) {
		t.Fatalf("create = %d %v", status, view)
	}
	id := view["id"].(string)
	path := "/api/workspaces/" + id + "/tools"
	annotations := fake.objects[sandboxesPath+"/"+id]["metadata"].(map[string]any)["annotations"].(map[string]any)
	stored := func() [2]any {
		return [2]any{annotations["sandbox.pandoks.com/tools"], annotations["sandbox.pandoks.com/device-by-tool"]}
	}
	pinned := [2]any{"blender,blender-gpu", fmt.Sprintf(`{"blender":%q,"blender-gpu":%q}`, aliceCPU, aliceGPU)}
	if stored() != pinned {
		t.Fatalf("annotations = %v, want %v", stored(), pinned)
	}

	for name, tc := range map[string]struct {
		tools        []string
		deviceByTool any
		message      string
	}{
		"another owner's device": {[]string{"blender"}, map[string]string{"blender": bobGPU}, "is not one of your devices"},
		"unknown device":         {[]string{"blender"}, map[string]string{"blender": "dev-dddddddddddddddd"}, "is not one of your devices"},
		"empty device":           {[]string{"blender"}, map[string]string{"blender": ""}, "is not one of your devices"},
		"tool not on the device": {[]string{"blender"}, map[string]string{"blender": aliceGPU}, "does not offer tool"},
		"tool not granted":       {[]string{"ardia"}, map[string]string{"blender": aliceCPU}, "is not in tools"},
		"unpinned GPU":           {[]string{"blender", "blender-gpu"}, map[string]string{"blender": aliceCPU}, `tool "blender-gpu" is not available`},
		"unpinned GPU, no pins":  {[]string{"blender-gpu"}, map[string]string{}, `tool "blender-gpu" is not available`},
		"GPU tool off devices":   {[]string{"ml-gpu"}, map[string]string{"ml-gpu": aliceGPU}, "does not offer tool"},
		"null instead of pins":   {[]string{"blender"}, nil, "deviceByTool must be an object"},
	} {
		body := map[string]any{"tools": tc.tools, "deviceByTool": tc.deviceByTool}
		if status, got := call(t, handler, alice, "PUT", path, body); status != http.StatusBadRequest || !strings.Contains(got["error"].(string), tc.message) {
			t.Errorf("%s: PUT = %d %v, want 400 with %q", name, status, got, tc.message)
		}
		if status, got := create("other", tc.tools, tc.deviceByTool); status != http.StatusBadRequest || !strings.Contains(got["error"].(string), tc.message) {
			t.Errorf("%s: POST = %d %v, want 400 with %q", name, status, got, tc.message)
		}
	}

	pin := map[string]any{"tools": []string{"blender"}, "deviceByTool": map[string]string{"blender": aliceCPU}}
	gatewayUp = false
	if status, got := call(t, handler, alice, "PUT", path, pin); status != http.StatusBadGateway {
		t.Errorf("pin while the gateway is down = %d %v, want 502", status, got)
	}
	gatewayUp = true
	devices[alice] = `{"devices":[]}`
	if status, got := call(t, handler, alice, "PUT", path, pin); status != http.StatusBadRequest {
		t.Errorf("pin to a revoked device = %d %v, want 400", status, got)
	}
	if _, list := call(t, handler, alice, "GET", "/api/workspaces", nil); !reflect.DeepEqual(list["workspaces"].([]any)[0].(map[string]any)["deviceByTool"], want) {
		t.Errorf("list after a revoke = %v, want the binding kept", list)
	}
	if stored() != pinned {
		t.Fatalf("refused updates changed the annotations to %v", stored())
	}

	gatewayUp = false
	status, view = call(t, handler, alice, "PUT", path, map[string]any{"tools": []string{"blender"}})
	if status != http.StatusOK || !reflect.DeepEqual(view["deviceByTool"], map[string]any{}) || stored() != [2]any{"blender", "{}"} {
		t.Errorf("clear = %d %v, annotations %v", status, view, stored())
	}
	delete(annotations, annotationDevices)
	if _, view := call(t, handler, alice, "GET", "/api/workspaces/"+id, nil); !reflect.DeepEqual(view["deviceByTool"], map[string]any{}) {
		t.Errorf("a workspace without the annotation shows %v", view["deviceByTool"])
	}
}

func TestToolsShareTheOwnersDevices(t *testing.T) {
	gatewayUp := false
	srv, fake, _ := newDeviceServer(t, func(w http.ResponseWriter, _ *http.Request) {
		if !gatewayUp {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"devices":[{"id":%q,"tools":["blender"]}]}`, aliceCPU)
	})
	handler, key := srv.publicHandler(), newUserKey(t).public
	save := func(method, path string, tools []string, routes map[string]string) (int, map[string]any) {
		body := map[string]any{"tools": tools, "deviceByTool": routes}
		if method == "POST" {
			body["name"], body["profile"], body["publicKeys"] = fmt.Sprintf("app-%d", len(fake.objects)), "coding", []string{key}
		}
		return call(t, handler, alice, method, path, body)
	}
	id := mustCreate(t, handler, alice, "app", key)["id"].(string)
	requests := [][2]string{{"POST", "/api/workspaces"}, {"PUT", "/api/workspaces/" + id + "/tools"}}

	tools := []string{"ardia", "blender", "blender-gpu", "js-check", "video-frame"}
	routes := map[string]string{"blender": "devices-or-cluster", "blender-gpu": "devices", "js-check": "devices", "video-frame": "devices"}
	for _, request := range requests {
		status, view := save(request[0], request[1], tools, routes)
		if status >= 300 || len(view["tools"].([]any)) != len(tools) || fmt.Sprint(view["deviceByTool"]) != fmt.Sprint(routes) {
			t.Fatalf("%s without a gateway = %d %v, want %v", request[0], status, view, routes)
		}
		annotations := fake.objects[sandboxesPath+"/"+view["id"].(string)]["metadata"].(map[string]any)["annotations"].(map[string]any)
		want := `{"blender":"devices-or-cluster","blender-gpu":"devices","js-check":"devices","video-frame":"devices"}`
		if annotations["sandbox.pandoks.com/device-by-tool"] != want {
			t.Errorf("%s stored %v, want %s", request[0], annotations, want)
		}
	}

	gatewayUp = true
	for name, tc := range map[string]struct {
		tools   []string
		routes  map[string]string
		message string
	}{
		"cluster-only tool":         {[]string{"ardia"}, map[string]string{"ardia": "devices"}, `tool "ardia" cannot run on devices`},
		"cluster-only fallback":     {[]string{"ardia"}, map[string]string{"ardia": "devices-or-cluster"}, `tool "ardia" cannot run on devices`},
		"unknown tool":              {[]string{"shell"}, map[string]string{"shell": "devices"}, `tool "shell" cannot run on devices`},
		"fallback to a disabled":    {[]string{"video-frame"}, map[string]string{"video-frame": "devices-or-cluster"}, `tool "video-frame" is not available on the cluster`},
		"fallback without GPUs":     {[]string{"blender-gpu"}, map[string]string{"blender-gpu": "devices-or-cluster"}, `tool "blender-gpu" is not available on the cluster`},
		"device-only fallback":      {[]string{"js-check"}, map[string]string{"js-check": "devices-or-cluster"}, `tool "js-check" is not available on the cluster`},
		"device-only on cluster":    {[]string{"js-check"}, map[string]string{}, `tool "js-check" is not available`},
		"tool not granted":          {[]string{"ardia"}, map[string]string{"blender": "devices"}, "is not in tools"},
		"misspelled":                {[]string{"blender"}, map[string]string{"blender": "Devices"}, "is not one of your devices"},
		"another's pin beside pool": {[]string{"blender", "video-frame"}, map[string]string{"blender": bobGPU, "video-frame": "devices"}, "is not one of your devices"},
	} {
		for _, request := range requests {
			if status, got := save(request[0], request[1], tc.tools, tc.routes); status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(got["error"]), tc.message) {
				t.Errorf("%s: %s = %d %v, want 400 with %q", name, request[0], status, got, tc.message)
			}
		}
	}

	mixed := map[string]string{"blender": aliceCPU, "video-frame": "devices"}
	if status, view := save("PUT", requests[1][1], []string{"blender", "video-frame"}, mixed); status != http.StatusOK || fmt.Sprint(view["deviceByTool"]) != fmt.Sprint(mixed) {
		t.Errorf("pin beside pool = %d %v, want %v", status, view, mixed)
	}
	srv.gpu = true
	fallback := map[string]string{"blender-gpu": "devices-or-cluster"}
	if status, view := save("PUT", requests[1][1], []string{"blender-gpu"}, fallback); status != http.StatusOK || fmt.Sprint(view["deviceByTool"]) != fmt.Sprint(fallback) {
		t.Errorf("fallback to cluster GPUs = %d %v, want %v", status, view, fallback)
	}
}

func TestDownloadsStayInTheirDirectory(t *testing.T) {
	srv, _, access := newDeviceServer(t, func(http.ResponseWriter, *http.Request) {})
	dir := t.TempDir()
	downloads := filepath.Join(dir, "downloads")
	if err := os.Mkdir(downloads, 0o700); err != nil {
		t.Fatal(err)
	}
	names := []string{
		"workspace-runner-linux-amd64", "workspace-runner-linux-arm64", "workspace-runner-darwin-amd64", "workspace-runner-darwin-arm64",
		"workspace-runner-windows-amd64.exe", "workspace-runner-windows-arm64.exe",
		"compute-linux-amd64", "compute-linux-arm64", "compute-darwin-amd64", "compute-darwin-arm64", "compute-windows-amd64.exe", "compute-windows-arm64.exe",
	}
	for _, path := range append([]string{"../secret", "notes.txt"}, names...) {
		if err := os.WriteFile(filepath.Join(downloads, path), []byte("binary "+path), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(downloads)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	srv.downloads = root.FS()

	for _, name := range names {
		status, header, body := send(t, access, "GET", "/api/downloads/"+name, nil, nil)
		if status != http.StatusOK || body != "binary "+name || header.Get("Content-Type") != "application/octet-stream" ||
			header.Get("Content-Disposition") != fmt.Sprintf("attachment; filename=%q", name) {
			t.Errorf("%s = %d %q %v", name, status, body, header)
		}
	}
	for path, want := range map[string]int{
		"notes.txt": 404, "": 400, "workspace-runner-linux-amd64.exe": 404, "workspace-runner-windows-amd64": 404,
		"workspace-runner-freebsd-amd64": 404, "workspace-runner-linux-amd64%0a": 404, "%2e%2e%2fsecret": 400, "../downloads/notes.txt": 400,
		"workspace-runner-linux-amd64%2f..%2f..%2fsecret": 400, "workspace-runner-linux-amd64?os=windows": 400,
	} {
		if status, _, body := send(t, access, "GET", "/api/downloads/"+path, nil, nil); status != want {
			t.Errorf("%q = %d %q, want %d", path, status, body, want)
		}
	}
	if status, _, _ := send(t, access, "GET", "/api/downloads/"+names[0], map[string]string{identityHeader: mallory}, nil); status != http.StatusForbidden {
		t.Errorf("uninvited download = %d, want 403", status)
	}
}
