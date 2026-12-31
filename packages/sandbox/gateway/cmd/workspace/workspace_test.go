package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	testHost = "workspaces.example.ts.net"
	alice    = "alice@example.com"
	bob      = "bob@example.com"
	mallory  = "mallory@example.com"

	templateJSON = `{"metadata":{"name":"workspace-coding"},"spec":{
		"networkPolicyManagement":"Unmanaged","failedPodPolicy":"Recreate",
		"podTemplate":{
			"metadata":{"labels":{"app.kubernetes.io/name":"workspace","app.kubernetes.io/part-of":"sandbox","app.kubernetes.io/component":"coding"}},
			"spec":{
				"runtimeClassName":"gvisor","automountServiceAccountToken":false,"enableServiceLinks":false,
				"dnsPolicy":"None","dnsConfig":{"nameservers":["127.0.0.1"]},
				"securityContext":{"runAsNonRoot":true,"runAsUser":1000,"runAsGroup":1000,"seccompProfile":{"type":"RuntimeDefault"}},
				"containers":[{
					"name":"sandbox","image":"registry/workspace-coding:latest","imagePullPolicy":"Always",
					"env":[{"name":"HOME","value":"/home/sandbox"}],
					"securityContext":{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}},
					"resources":{"requests":{"cpu":"500m","memory":"512Mi","ephemeral-storage":"256Mi"},"limits":{"cpu":"2","memory":"2Gi","ephemeral-storage":"4Gi"}},
					"volumeMounts":[{"name":"home","mountPath":"/home/sandbox"},{"name":"workspace","mountPath":"/workspace"},{"name":"tmp","mountPath":"/tmp"}]
				}],
				"volumes":[{"name":"tmp","emptyDir":{}}]
			}
		},
		"volumeClaimTemplates":[
			{"metadata":{"name":"home"},"spec":{"accessModes":["ReadWriteOnce"],"storageClassName":"local-path","resources":{"requests":{"storage":"10Gi"}}}},
			{"metadata":{"name":"workspace"},"spec":{"accessModes":["ReadWriteOnce"],"storageClassName":"local-path","resources":{"requests":{"storage":"20Gi"}}}}
		]}}`
)

var webTemplateJSON = strings.NewReplacer(
	`workspace-coding`, `workspace-web`,
	`"app.kubernetes.io/component":"coding"`, `"app.kubernetes.io/component":"web"`,
	`"volumes":[`, `"nodeSelector":{"sandbox.pandoks.com/ardia":"true"},"volumes":[
		{"name":"ardia-tmp","emptyDir":{}},{"name":"ardia-shm","emptyDir":{"medium":"Memory","sizeLimit":"256Mi"}},`,
	`"mountPath":"/tmp"}]
				}]`, `"mountPath":"/tmp"}]
				},{
					"name":"ardia","image":"registry/workspace-ardia:latest","imagePullPolicy":"Always",
					"env":[{"name":"HTTPS_PROXY","value":"http://10.43.0.50:3129"}],
					"readinessProbe":{"exec":{"command":["curl","-fsS","-o","/dev/null","http://127.0.0.1:9222/json/version"]},"periodSeconds":5,"timeoutSeconds":5},
					"securityContext":{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]},"seccompProfile":{"type":"Localhost","localhostProfile":"ardia.json"}},
					"resources":{"requests":{"cpu":"250m","memory":"256Mi","ephemeral-storage":"256Mi"},"limits":{"cpu":"2","memory":"2Gi","ephemeral-storage":"4Gi"}},
					"volumeMounts":[{"name":"ardia-tmp","mountPath":"/tmp"},{"name":"ardia-shm","mountPath":"/dev/shm"}]
				}]`,
).Replace(templateJSON)

// fakeKube stores what the API writes, applies JSON merge patches, refuses stale ones and filters and pages lists like the Kubernetes API.
type fakeKube struct {
	mu          sync.Mutex
	objects     map[string]map[string]any
	template    string
	webTemplate string
	version     int
	fail        func(method, path string, input map[string]any) int
	loseReply   string
}

func (fake *fakeKube) store(path string, object map[string]any) {
	fake.version++
	object["metadata"].(map[string]any)["resourceVersion"] = strconv.Itoa(fake.version)
	fake.objects[path] = object
}

func merge(target, patch map[string]any) {
	for key, value := range patch {
		child, isMap := value.(map[string]any)
		existing, hasMap := target[key].(map[string]any)
		if isMap && hasMap {
			merge(existing, child)
		} else {
			target[key] = value
		}
	}
}

func (fake *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var input map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPatch {
		if err := json.UnmarshalRead(r.Body, &input); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	path, failure := r.URL.Path, 0
	if fake.fail != nil {
		failure = fake.fail(r.Method, path, input)
	}
	object := fake.objects[path]
	patched, _ := input["metadata"].(map[string]any)
	switch {
	case r.Header.Get("Authorization") != "Bearer test-token":
		http.Error(w, "", http.StatusUnauthorized)
	case path == templatesPath+"/workspace-web":
		_, _ = io.WriteString(w, fake.webTemplate)
	case strings.HasPrefix(path, templatesPath+"/"):
		_, _ = io.WriteString(w, fake.template)
	case path == limitRangePath:
		_, _ = io.WriteString(w, `{"spec":{"limits":[{"type":"Container","max":{"cpu":"2","memory":"2Gi"}}]}}`)
	case failure != 0:
		w.WriteHeader(failure)
	case r.Method == http.MethodPost:
		metadata := input["metadata"].(map[string]any)
		metadata["uid"] = "uid-" + metadata["name"].(string)
		fake.store(path+"/"+metadata["name"].(string), input)
		if path == fake.loseReply {
			panic(http.ErrAbortHandler)
		}
		_ = json.MarshalWrite(w, input)
	case path == sandboxesPath || path == podsPath:
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		label, value, _ := strings.Cut(r.URL.Query().Get("labelSelector"), "=")
		items, metadata, last := []any{}, map[string]any{}, ""
		for _, key := range slices.Sorted(maps.Keys(fake.objects)) {
			if !strings.HasPrefix(key, path+"/") || key <= r.URL.Query().Get("continue") {
				continue
			}
			labels, _ := fake.objects[key]["metadata"].(map[string]any)["labels"].(map[string]any)
			if label != "" && labels[label] != value {
				continue
			}
			if limit > 0 && len(items) == limit {
				metadata["continue"] = last
				break
			}
			items, last = append(items, fake.objects[key]), key
		}
		_ = json.MarshalWrite(w, map[string]any{"metadata": metadata, "items": items})
	case object == nil:
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodDelete:
		delete(fake.objects, path)
	case patched["resourceVersion"] != nil && patched["resourceVersion"] != object["metadata"].(map[string]any)["resourceVersion"]:
		w.WriteHeader(http.StatusConflict)
	default:
		merge(object, input)
		fake.store(path, object)
		_ = json.MarshalWrite(w, object)
	}
}

func newTestServer(t *testing.T) (*server, *fakeKube) {
	t.Helper()
	fake := &fakeKube{objects: map[string]map[string]any{}, template: templateJSON, webTemplate: webTemplateJSON}
	api := httptest.NewTLSServer(fake)
	t.Cleanup(api.Close)

	credentials := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	for name, data := range map[string][]byte{"ca.crt": ca, "token": []byte("test-token\n")} {
		if err := os.WriteFile(filepath.Join(credentials, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	kube, err := newKubeClient(api.URL, credentials)
	if err != nil {
		t.Fatal(err)
	}
	return &server{
		kube: kube, host: testHost, users: []string{alice, bob}, usersFile: alice + "\n" + bob + "\n", registries: []string{"ghcr.io"}, tools: []string{"ardia", "blender"},
		maxStorage: "100Gi", relayHost: "relay.example.ts.net", relayPort: "22", relayKey: "ssh-ed25519 RELAY",
	}, fake
}

func tryCall(handler http.Handler, user, method, path string, body any) (int, map[string]any, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = testHost
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(identityHeader, user)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	var result map[string]any
	if recorder.Body.Len() > 0 {
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			return 0, nil, fmt.Errorf("%s %s returned %q: %w", method, path, recorder.Body, err)
		}
	}
	return recorder.Code, result, nil
}

func call(t *testing.T, handler http.Handler, user, method, path string, body any) (int, map[string]any) {
	t.Helper()
	status, result, err := tryCall(handler, user, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return status, result
}

func mustCreate(t *testing.T, handler http.Handler, user, name, key string) map[string]any {
	t.Helper()
	status, view := call(t, handler, user, "POST", "/api/workspaces", map[string]any{"name": name, "profile": "coding", "publicKeys": []string{key}, "tools": []string{}})
	if status != http.StatusCreated {
		t.Fatalf("create %s for %s = %d %v", name, user, status, view)
	}
	return view
}

func lookupKey(srv *server, fingerprint string) (int, string) {
	req := httptest.NewRequest("GET", "/authorized-keys", nil)
	query := req.URL.Query()
	query.Set("fingerprint", fingerprint)
	query.Set("users", srv.usersFile)
	req.URL.RawQuery = query.Encode()
	recorder := httptest.NewRecorder()
	srv.relayHandler().ServeHTTP(recorder, req)
	return recorder.Code, recorder.Body.String()
}

func TestRequestsNeedOneInvitedTailscaleUser(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()

	for _, tc := range []struct {
		name    string
		method  string
		host    string
		headers http.Header
		want    int
	}{
		{"invited", "GET", testHost, http.Header{identityHeader: {alice}}, 200},
		{"no identity", "GET", testHost, http.Header{}, 401},
		{"empty identity", "GET", testHost, http.Header{identityHeader: {""}}, 403},
		{"uninvited", "GET", testHost, http.Header{identityHeader: {mallory}}, 403},
		{"different case", "GET", testHost, http.Header{identityHeader: {"Alice@example.com"}}, 403},
		{"duplicate header", "GET", testHost, http.Header{identityHeader: {alice, alice}}, 401},
		{"joined users", "GET", testHost, http.Header{identityHeader: {alice + ", " + bob}}, 403},
		{"funnel", "GET", testHost, http.Header{identityHeader: {alice}, funnelHeader: {"?1"}}, 401},
		{"wrong host", "GET", "evil.example", http.Header{identityHeader: {alice}}, 421},
		{"cross-site post", "POST", testHost, http.Header{identityHeader: {alice}, "Sec-Fetch-Site": {"cross-site"}}, 403},
		{"cross-origin post", "POST", testHost, http.Header{identityHeader: {alice}, "Origin": {"https://evil.example"}}, 403},
		{"form post", "POST", testHost, http.Header{identityHeader: {alice}, "Content-Type": {"text/plain"}}, 415},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/workspaces", strings.NewReader("{}"))
			req.Host = tc.host
			req.Header = tc.headers
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			if recorder.Code != tc.want {
				t.Fatalf("status = %d %s, want %d", recorder.Code, recorder.Body, tc.want)
			}
		})
	}
	if len(fake.objects) != 0 {
		t.Fatalf("a refused request created %v", slices.Collect(maps.Keys(fake.objects)))
	}
}

func TestOwnersCannotTouchEachOther(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	aliceKey, bobKey, spareKey := newUserKey(t), newUserKey(t), newUserKey(t)
	first := mustCreate(t, handler, alice, "app", aliceKey.public)
	second := mustCreate(t, handler, alice, "video", aliceKey.public)
	bobID := mustCreate(t, handler, bob, "app", bobKey.public)["id"].(string)

	fake.objects[sandboxesPath+"/offline"] = map[string]any{"metadata": map[string]any{"name": "offline", "annotations": map[string]any{annotationOwner: bob}}}

	path := "/api/workspaces/" + first["id"].(string)
	before := fmt.Sprint(fake.objects)
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", path, nil},
		{"POST", path + "/suspend", nil},
		{"POST", path + "/resume", nil},
		{"PUT", path + "/keys", map[string]any{"publicKeys": []string{spareKey.public}}},
		{"PUT", path + "/tools", map[string]any{"tools": []string{"blender"}}},
		{"DELETE", path, nil},
		{"DELETE", "/api/workspaces/offline", nil},
	} {
		if status, body := call(t, handler, bob, tc.method, tc.path, tc.body); status != http.StatusNotFound {
			t.Errorf("bob %s %s = %d %v, want 404", tc.method, tc.path, status, body)
		}
	}
	if after := fmt.Sprint(fake.objects); after != before {
		t.Fatal("bob's requests changed stored objects")
	}
	if _, list := call(t, handler, bob, "GET", "/api/workspaces", nil); len(list["workspaces"].([]any)) != 1 {
		t.Fatalf("bob lists %v", list)
	}

	duplicate := map[string]any{"name": "app", "profile": "coding", "publicKeys": []string{aliceKey.public}}
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", duplicate); status != http.StatusConflict || body["error"] != `you already have a workspace named "app"` {
		t.Fatalf("alice reusing a name = %d %v, want 409", status, body)
	}
	stolen := map[string]any{"name": "steal", "profile": "coding", "publicKeys": []string{aliceKey.normalized + " renamed"}}
	if status, _ := call(t, handler, bob, "POST", "/api/workspaces", stolen); status != http.StatusConflict {
		t.Fatalf("bob registering alice's key = %d, want 409", status)
	}
	taken := map[string]any{"publicKeys": []string{bobKey.public, aliceKey.normalized + " renamed"}}
	if status, _ := call(t, handler, bob, "PUT", "/api/workspaces/"+bobID+"/keys", taken); status != http.StatusConflict {
		t.Fatalf("bob adding alice's key to his own workspace = %d, want 409", status)
	}

	status, line := lookupKey(srv, aliceKey.fingerprint)
	want := fmt.Sprintf(`permitopen="%s.sandbox.svc.cluster.local:2222"`, first["id"])
	wantSecond := fmt.Sprintf(`permitopen="%s.sandbox.svc.cluster.local:2222"`, second["id"])
	if status != 200 || !strings.HasPrefix(line, "restrict,port-forwarding,permitopen=") || strings.Count(line, "permitopen=") != 2 ||
		!strings.Contains(line, want) || !strings.Contains(line, wantSecond) {
		t.Fatalf("relay lookup = %d %q", status, line)
	}
	if status, line := lookupKey(srv, bobKey.fingerprint); status != 200 || strings.Count(line, "permitopen=") != 1 || !strings.Contains(line, bobID) {
		t.Fatalf("bob's relay lookup = %d %q", status, line)
	}
	if status, line := lookupKey(srv, spareKey.fingerprint); status != 404 {
		t.Fatalf("unknown key = %d %q", status, line)
	}

	if status, body := call(t, handler, alice, "PUT", path+"/keys", map[string]any{"publicKeys": []string{spareKey.public}}); status != 200 {
		t.Fatalf("replace keys = %d %v", status, body)
	}
	if keys := mountedFiles(t, fake, first["id"].(string))["authorized_keys"]; strings.TrimSpace(keys) != spareKey.normalized {
		t.Fatalf("authorized_keys = %q", keys)
	}

	srv.users = []string{bob}
	if status, line := lookupKey(srv, spareKey.fingerprint); status != 403 {
		t.Fatalf("a user removed from the allowlist = %d %q, want 403", status, line)
	}
}

func TestSharedKeyOpensNothing(t *testing.T) {
	srv, fake := newTestServer(t)
	aliceKey, bobKey := newUserKey(t), newUserKey(t)
	mustCreate(t, srv.publicHandler(), alice, "app", aliceKey.public)
	id := mustCreate(t, srv.publicHandler(), bob, "app", bobKey.public)["id"].(string)
	merge(fake.objects[sandboxesPath+"/"+id], map[string]any{"spec": map[string]any{"podTemplate": map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{annotationKeys: aliceKey.normalized},
	}}}})

	if status, line := lookupKey(srv, aliceKey.fingerprint); status != 403 {
		t.Fatalf("shared key = %d %q, want 403", status, line)
	}
}

func TestManyWorkspacesDoNotLockOwnersOut(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	key := newUserKey(t)
	id := mustCreate(t, handler, alice, "app", key.public)["id"].(string)
	padding := strings.Repeat("x", 64<<10)
	for i := range maxAPIResponseBytes/len(padding) + 1 {
		name := fmt.Sprintf("other-%04d", i)
		metadata := map[string]any{
			"name": name, "labels": map[string]any{labelManagedBy: managerName},
			"annotations": map[string]any{annotationOwner: bob, "padding": padding},
		}
		fake.objects[sandboxesPath+"/"+name] = map[string]any{"metadata": metadata}
		fake.objects[podsPath+"/"+name] = map[string]any{"metadata": metadata}
	}

	if status, line := lookupKey(srv, key.fingerprint); status != 200 {
		t.Errorf("relay lookup = %d %q", status, line)
	}
	if status, list := call(t, handler, alice, "GET", "/api/workspaces", nil); status != 200 || len(list["workspaces"].([]any)) != 1 {
		t.Errorf("list = %d %v", status, list)
	}
	if status, body := call(t, handler, alice, "DELETE", "/api/workspaces/"+id, nil); status != http.StatusNoContent {
		t.Errorf("delete = %d %v", status, body)
	}
}

func TestCreateKeepsTemplateLockdown(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	image := "ghcr.io/owner/tools@sha256:" + strings.Repeat("a", 64)
	status, view := call(t, handler, alice, "POST", "/api/workspaces", map[string]any{
		"name": "app", "profile": "coding", "publicKeys": []string{newUserKey(t).public},
		"cpu": "1500m", "memory": "1Gi", "storage": "40Gi", "image": image,
	})
	if status != http.StatusCreated {
		t.Fatalf("create = %d %v", status, view)
	}
	if view["cpu"] != "1500m" || view["memory"] != "1Gi" || view["storage"] != "40Gi" || view["image"] != image || view["state"] != "starting" {
		t.Fatalf("view = %v", view)
	}

	id := view["id"].(string)
	data, err := json.Marshal(fake.objects[sandboxesPath+"/"+id])
	if err != nil {
		t.Fatal(err)
	}
	var stored sandbox
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	pod := stored.Spec.PodTemplate.Spec
	if pod.RuntimeClassName != "gvisor" || *pod.AutomountServiceAccountToken || pod.SecurityContext["runAsNonRoot"] != true ||
		stored.container().SecurityContext["readOnlyRootFilesystem"] != true || pod.DNSPolicy != "None" ||
		stored.Spec.FailedPodPolicy != "Recreate" || !stored.Spec.Service || len(stored.Spec.VolumeClaimTemplates) != 2 {
		t.Fatalf("stored sandbox lost template settings: %s", data)
	}
	if requests := stored.container().Resources.Requests; requests["cpu"] != "500m" || requests["memory"] != "512Mi" {
		t.Fatalf("requests = %v", requests)
	}
	owners := fake.objects[secretsPath+"/"+id]["metadata"].(map[string]any)["ownerReferences"].([]any)
	if owner := owners[0].(map[string]any); owner["uid"] != "uid-"+id || owner["kind"] != "Sandbox" {
		t.Fatalf("secret owner = %v", owner)
	}
}

func TestOptionsListEverythingTheAPIAccepts(t *testing.T) {
	srv, _ := newTestServer(t)
	expect := func(hardware, tools []any) {
		t.Helper()
		var profiles []any
		for _, name := range []string{"coding", "blender", "video", "web"} {
			image := "registry/workspace-coding:latest"
			if name == "web" {
				image = "registry/workspace-web:latest"
			}
			profiles = append(profiles, map[string]any{
				"name":    name,
				"image":   image,
				"cpu":     map[string]any{"default": "2", "min": "500m", "max": "2"},
				"memory":  map[string]any{"default": "2Gi", "min": "512Mi", "max": "2Gi"},
				"storage": map[string]any{"default": "20Gi", "min": "1Gi", "max": "100Gi"},
			})
		}
		want := map[string]any{
			"user": alice, "profiles": profiles, "hardware": hardware, "imageRegistries": []any{"ghcr.io"}, "tools": tools,
		}
		if status, got := call(t, srv.publicHandler(), alice, "GET", "/api/options", nil); status != http.StatusOK || !reflect.DeepEqual(got, want) {
			t.Errorf("options = %d %v, want %v", status, got, want)
		}
	}

	expect([]any{"standard"}, []any{"ardia", "blender"})
	srv.gpu = true
	expect([]any{"standard", "gpu"}, []any{"ardia", "blender", "blender-gpu", "ml-gpu"})
	srv.gpu, srv.tools = false, nil
	expect([]any{"standard"}, []any{})
}

func TestToolGrantsChangeWithoutTouchingThePod(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	id := mustCreate(t, handler, alice, "app", newUserKey(t).public)["id"].(string)
	other := mustCreate(t, handler, alice, "other", newUserKey(t).public)["id"].(string)
	if status, body := call(t, handler, alice, "POST", "/api/workspaces/"+other+"/suspend", nil); status != http.StatusOK {
		t.Fatalf("suspend = %d %v", status, body)
	}
	object, path := fake.objects[sandboxesPath+"/"+id], "/api/workspaces/"+id
	spec := fmt.Sprint(object["spec"])
	expect := func(annotation string, tools ...any) {
		t.Helper()
		if tools == nil {
			tools = []any{}
		}
		if _, view := call(t, handler, alice, "GET", path, nil); !reflect.DeepEqual(view["tools"], tools) {
			t.Errorf("tools = %#v, want %#v", view["tools"], tools)
		}
		annotations := object["metadata"].(map[string]any)["annotations"].(map[string]any)
		if got := annotations["sandbox.pandoks.com/tools"]; got != annotation || annotations[annotationOwner] != alice {
			t.Errorf("annotations = %v, want tools %q", annotations, annotation)
		}
	}
	expect("")

	grant := map[string]any{"tools": []string{"blender", "ardia", "blender"}}
	if status, view := call(t, handler, alice, "PUT", path+"/tools", grant); status != http.StatusOK || !reflect.DeepEqual(view["tools"], []any{"ardia", "blender"}) {
		t.Fatalf("grant = %d %v", status, view)
	}
	expect("ardia,blender", "ardia", "blender")
	if _, view := call(t, handler, alice, "GET", "/api/workspaces/"+other, nil); !reflect.DeepEqual(view["tools"], []any{}) {
		t.Errorf("the grant reached another workspace: %v", view["tools"])
	}

	for _, body := range []any{
		map[string]any{},
		map[string]any{"tools": nil},
		map[string]any{"tools": "blender"},
		map[string]any{"tools": []any{nil}},
		map[string]any{"tools": []string{"ardia,blender"}},
		map[string]any{"tools": []string{"*"}},
		map[string]any{"tools": []string{"blender-gpu"}},
		map[string]any{"tools": []string{"ml-gpu"}},
		map[string]any{"tools": []string{}, "args": []string{"--gpu"}},
	} {
		if status, response := call(t, handler, alice, "PUT", path+"/tools", body); status != http.StatusBadRequest {
			t.Errorf("%v = %d %v, want 400", body, status, response)
		}
	}
	revoke := map[string]any{"tools": []string{}}
	for user, want := range map[string]int{"": http.StatusForbidden, mallory: http.StatusForbidden, bob: http.StatusNotFound} {
		if status, response := call(t, handler, user, "PUT", path+"/tools", revoke); status != want {
			t.Errorf("revoke by %q = %d %v, want %d", user, status, response, want)
		}
	}
	expect("ardia,blender", "ardia", "blender")

	if status, view := call(t, handler, alice, "PUT", path+"/tools", revoke); status != http.StatusOK {
		t.Fatalf("revoke = %d %v", status, view)
	}
	expect("")
	if got := fmt.Sprint(object["spec"]); got != spec {
		t.Errorf("tool grants changed the spec from %s to %s", spec, got)
	}

	srv.gpu = true
	status, view := call(t, handler, alice, "POST", "/api/workspaces", map[string]any{
		"name": "granted", "profile": "coding", "publicKeys": []string{newUserKey(t).public}, "tools": []string{"blender-gpu"},
	})
	if status != http.StatusCreated || !reflect.DeepEqual(view["tools"], []any{"blender-gpu"}) {
		t.Errorf("create with a tool = %d %v", status, view)
	}
}

func TestCreateGrantsClusterToolsUnlessToldOtherwise(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	key := newUserKey(t).public
	image := "ghcr.io/owner/tools@sha256:" + strings.Repeat("a", 64)

	for name, tc := range map[string]struct {
		gpu     bool
		request map[string]any
		want    []any
	}{
		"omitted":             {false, map[string]any{}, []any{"ardia", "blender"}},
		"omitted-gpu":         {true, map[string]any{}, []any{"ardia", "blender", "blender-gpu", "ml-gpu"}},
		"none":                {true, map[string]any{"tools": []string{}}, []any{}},
		"limited":             {true, map[string]any{"tools": []string{"blender"}}, []any{"blender"}},
		"custom-image":        {true, map[string]any{"image": image}, []any{}},
		"custom-image-chosen": {false, map[string]any{"image": image, "tools": []string{"ardia", "blender"}}, []any{"ardia", "blender"}},
	} {
		srv.gpu = tc.gpu
		tc.request["name"], tc.request["profile"], tc.request["publicKeys"] = name, "coding", []string{key}
		status, view := call(t, handler, alice, "POST", "/api/workspaces", tc.request)
		if status != http.StatusCreated || !reflect.DeepEqual(view["tools"], tc.want) || !reflect.DeepEqual(view["deviceByTool"], map[string]any{}) {
			t.Errorf("%s = %d %v, want tools %v on the cluster", name, status, view, tc.want)
		}
		clear(fake.objects)
	}

	optIn := map[string]any{"name": "opt-in", "profile": "coding", "publicKeys": []string{key}, "image": image, "deviceByTool": map[string]string{"blender": "devices"}}
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", optIn); status != http.StatusBadRequest || !strings.Contains(body["error"].(string), "is not in tools") {
		t.Errorf("custom image with a route but no tools = %d %v, want 400", status, body)
	}

	null := map[string]any{"name": "null", "profile": "coding", "publicKeys": []string{key}, "tools": nil}
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", null); status != http.StatusBadRequest || !strings.Contains(body["error"].(string), "tools must be a list") {
		t.Errorf("null = %d %v, want 400", status, body)
	}
}

func TestCreateRejections(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	digest := "@sha256:" + strings.Repeat("a", 64)
	key := newUserKey(t)
	const wrongBody = "must be a JSON object with only the documented fields and types"

	for _, tc := range []struct {
		field string
		value any
		want  string
	}{
		{"name", "App", "name must be"},
		{"name", 1, wrongBody},
		{"profile", "../sandbox", "profile must be one of"},
		{"cpu", "3", "cpu must be between 500m and 2"},
		{"cpu", "100m", "cpu must be between 500m and 2"},
		{"memory", "4Gi", "memory must be between 512Mi and 2Gi"},
		{"memory", "256Mi", "memory must be between 512Mi and 2Gi"},
		{"storage", "1Ti", "storage must be between 1Gi and 100Gi"},
		{"storage", "101Gi", "storage must be between 1Gi and 100Gi"},
		{"hardware", "gpu", `hardware "gpu" is not available; use standard`},
		{"image", "ghcr.io/owner/tools:latest", "pinned by digest"},
		{"tools", []string{"blender", "blender-gpu"}, `tool "blender-gpu" is not available`},
		{"publicKeys", []string{key.public, "ssh-ed25519 AAAA"}, "publicKeys[1]"},
		{"publicKeys", []string{}, "publicKeys needs 1 to 10 keys"},
		{"publicKeys", slices.Repeat([]string{key.public}, 11), "publicKeys needs 1 to 10 keys"},
		{"nodeName", "node-1", wrongBody},
		{"saveBrowser", true, `saveBrowser needs profile "web" without a custom image`},
	} {
		request := map[string]any{"name": "app", "profile": "coding", "publicKeys": []string{key.public}}
		request[tc.field] = tc.value
		status, body := call(t, handler, alice, "POST", "/api/workspaces", request)
		if status != http.StatusBadRequest || !strings.Contains(body["error"].(string), tc.want) {
			t.Errorf("%s=%v = %d %v, want 400 with %q", tc.field, tc.value, status, body, tc.want)
		}
	}
	for _, image := range []string{"docker.io/library/debian" + digest, "ghcr.io.evil.example/owner/tools" + digest} {
		request := map[string]any{"name": "app", "profile": "coding", "publicKeys": []string{key.public}, "image": image}
		if status, body := call(t, handler, alice, "POST", "/api/workspaces", request); status != http.StatusBadRequest || !strings.Contains(body["error"].(string), "is not allowed; use ghcr.io") {
			t.Errorf("%s = %d %v", image, status, body)
		}
	}

	request := map[string]any{"name": "app", "profile": "coding", "publicKeys": []string{key.public}}
	for _, change := range [][2]string{
		{`"dnsPolicy":"None"`, `"dnsPolicy":"None","serviceAccountName":"admin"`},
		{`"env":[`, `"envFrom":[{"secretRef":{"name":"shared"}}],"env":[`},
		{`"emptyDir":{}`, `"secret":{"secretName":"shared"}`},
		{`"emptyDir":{}`, `"projected":{"sources":[{"secret":{"name":"shared"}}]}`},
		{`"runtimeClassName":"gvisor"`, `"runtimeClassName":"runc"`},
		{`"automountServiceAccountToken":false`, `"automountServiceAccountToken":true`},
		{`"automountServiceAccountToken":false,`, ``},
	} {
		fake.template = strings.Replace(templateJSON, change[0], change[1], 1)
		if status, body := call(t, handler, alice, "POST", "/api/workspaces", request); status != http.StatusBadGateway {
			t.Errorf("template with %s = %d %v, want 502", change[1], status, body)
		}
	}

	fake.template = strings.Replace(templateJSON, `"limits":{"cpu":"2"`, `"limits":{"cpu":"4"`, 1)
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", request); status != http.StatusBadRequest || !strings.Contains(body["error"].(string), `cpu must be between 500m and 2 in that format, got "4"`) {
		t.Errorf("default CPU above the maximum = %d %v, want 400", status, body)
	}
	fake.template, srv.maxStorage = templateJSON, "10Gi"
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", request); status != http.StatusBadRequest || !strings.Contains(body["error"].(string), `storage must be between 1Gi and 10Gi in that format, got "20Gi"`) {
		t.Errorf("default storage above the maximum = %d %v, want 400", status, body)
	}
	if len(fake.objects) != 0 {
		t.Fatalf("rejected creates left %v", slices.Collect(maps.Keys(fake.objects)))
	}
}

func TestOversizedBodiesAreRefused(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	id := mustCreate(t, handler, alice, "app", newUserKey(t).public)["id"].(string)
	before := fmt.Sprint(fake.objects)

	path, name := "/api/workspaces/"+id, strings.Repeat("x", maxRequestBytes)
	for _, tc := range []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", "/api/workspaces", map[string]any{"name": name}},
		{"POST", path + "/suspend", map[string]any{"resourceVersion": name}},
		{"PUT", path + "/keys", map[string]any{"publicKeys": []string{name}}},
		{"PUT", path + "/tools", map[string]any{"tools": []string{name}}},
	} {
		if status, body := call(t, handler, alice, tc.method, tc.path, tc.body); status != http.StatusRequestEntityTooLarge || body["error"] != "payload exceeds maximum size" {
			t.Errorf("%s %s = %d %v, want 413", tc.method, tc.path, status, body)
		}
	}
	if fmt.Sprint(fake.objects) != before {
		t.Error("an oversized request changed stored objects")
	}
}

func TestOwnersRunTwoWorkspacesAtOnce(t *testing.T) {
	srv, fake := newTestServer(t)
	handler, key := srv.publicHandler(), newUserKey(t).public
	expect := func(user, method, path string, body any, want int) map[string]any {
		t.Helper()
		status, view := call(t, handler, user, method, "/api/workspaces"+path, body)
		if status != want {
			t.Fatalf("%s %s for %s = %d %v, want %d", method, path, user, status, view, want)
		}
		if message, _ := view["error"].(string); want == http.StatusConflict && !strings.Contains(message, "suspend or delete one first") {
			t.Fatalf("%s %s error = %q", method, path, message)
		}
		return view
	}
	request := func(name string) map[string]any {
		return map[string]any{"name": name, "profile": "coding", "publicKeys": []string{key}, "tools": []string{}}
	}

	expectConcurrent := func(attempts int, post func(i int) (int, map[string]any, error), want map[int]int) {
		t.Helper()
		statuses, errs := make([]int, attempts), make([]error, attempts)
		var group sync.WaitGroup
		for i := range attempts {
			group.Go(func() { statuses[i], _, errs[i] = post(i) })
		}
		group.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		counts := map[int]int{}
		for _, status := range statuses {
			counts[status]++
		}
		if !maps.Equal(counts, want) {
			t.Fatalf("concurrent requests = %v, want %v", counts, want)
		}
	}

	expectConcurrent(5, func(i int) (int, map[string]any, error) {
		return tryCall(handler, alice, "POST", "/api/workspaces", request(fmt.Sprintf("app-%d", i)))
	}, map[int]int{http.StatusCreated: 2, http.StatusConflict: 3})
	mustCreate(t, handler, bob, "app", newUserKey(t).public)

	workspaces := expect(alice, "GET", "", nil, http.StatusOK)["workspaces"].([]any)
	first, second := "/"+workspaces[0].(map[string]any)["id"].(string), "/"+workspaces[1].(map[string]any)["id"].(string)
	expect(alice, "POST", first+"/resume", nil, http.StatusOK)
	expect(alice, "POST", first+"/suspend", nil, http.StatusOK)
	third := "/" + expect(alice, "POST", "", request("third"), http.StatusCreated)["id"].(string)
	expect(alice, "POST", first+"/resume", nil, http.StatusConflict)

	fake.objects[sandboxesPath+third]["metadata"].(map[string]any)["deletionTimestamp"] = "2026-01-01T00:00:00Z"
	expect(alice, "POST", first+"/resume", nil, http.StatusOK)
	expect(alice, "POST", first+"/suspend", nil, http.StatusOK)

	expect(alice, "DELETE", third, nil, http.StatusNoContent)
	expect(alice, "POST", second+"/suspend", nil, http.StatusOK)
	mustCreate(t, handler, alice, "fourth", key)
	expectConcurrent(2, func(i int) (int, map[string]any, error) {
		return tryCall(handler, alice, "POST", "/api/workspaces"+[]string{first, second}[i]+"/resume", nil)
	}, map[int]int{http.StatusOK: 1, http.StatusConflict: 1})
}

func TestFailedCreateLeavesNoOrphan(t *testing.T) {
	key := newUserKey(t).public
	for name, tc := range map[string]struct {
		loseReply  string
		failPath   string
		failStatus int
		want       int
	}{
		"Sandbox reply lost":       {loseReply: sandboxesPath, want: http.StatusBadGateway},
		"Secret refused":           {failPath: secretsPath, failStatus: http.StatusInternalServerError, want: http.StatusBadGateway},
		"client disconnects":       {failPath: sandboxesPath, want: http.StatusCreated},
		"Sandbox name in use":      {failPath: sandboxesPath, failStatus: http.StatusConflict, want: http.StatusBadGateway},
		"Pods cannot be described": {failPath: podsPath, failStatus: http.StatusInternalServerError, want: http.StatusCreated},
	} {
		t.Run(name, func(t *testing.T) {
			srv, fake := newTestServer(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			existing := ""
			fake.loseReply = tc.loseReply
			fake.fail = func(method, path string, input map[string]any) int {
				if path != tc.failPath || (path == sandboxesPath && method != http.MethodPost) {
					return 0
				}
				switch tc.failStatus {
				case 0:
					cancel()
				case http.StatusConflict:
					existing = path + "/" + input["metadata"].(map[string]any)["name"].(string)
					fake.store(existing, map[string]any{"metadata": map[string]any{"annotations": map[string]any{annotationOwner: bob}}})
				}
				return tc.failStatus
			}

			body, err := json.Marshal(map[string]any{"name": "app", "profile": "coding", "publicKeys": []string{key}, "tools": []string{}})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequestWithContext(ctx, "POST", "/api/workspaces", bytes.NewReader(body))
			req.Host = testHost
			req.Header = http.Header{identityHeader: {alice}, "Content-Type": {"application/json"}}
			recorder := httptest.NewRecorder()
			srv.publicHandler().ServeHTTP(recorder, req)
			if recorder.Code != tc.want {
				t.Errorf("create = %d %s, want %d", recorder.Code, recorder.Body, tc.want)
			}

			fake.mu.Lock()
			defer fake.mu.Unlock()
			if existing != "" {
				if fake.objects[existing] == nil {
					t.Error("a name conflict deleted the existing Sandbox")
				}
				return
			}
			sandboxes, want := 0, 0
			if tc.want == http.StatusCreated {
				want = 1
			}
			for path := range fake.objects {
				if id, ok := strings.CutPrefix(path, sandboxesPath+"/"); ok {
					sandboxes++
					if fake.objects[secretsPath+"/"+id] == nil {
						t.Errorf("%s has no Secret", id)
					}
				}
			}
			if sandboxes != want {
				t.Errorf("create left %d Sandboxes, want %d", sandboxes, want)
			}
		})
	}
}

func TestMutationsHandleConcurrentChanges(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	id := mustCreate(t, handler, alice, "app", newUserKey(t).public)["id"].(string)
	path, object := "/api/workspaces/"+id, fake.objects[sandboxesPath+"/"+id]
	metadata := object["metadata"].(map[string]any)

	for _, tc := range []struct {
		method, action string
		body           map[string]any
	}{
		{"POST", "/suspend", map[string]any{}},
		{"POST", "/resume", map[string]any{}},
		{"PUT", "/keys", map[string]any{"publicKeys": []string{newUserKey(t).public}}},
		{"PUT", "/tools", map[string]any{"tools": []string{"blender"}}},
	} {
		t.Run(tc.action, func(t *testing.T) {
			expect := func(want int, message string) map[string]any {
				t.Helper()
				before := fmt.Sprint(object)
				status, body := call(t, handler, alice, tc.method, path+tc.action, tc.body)
				if text, _ := body["error"].(string); status != want || !strings.Contains(text, message) {
					t.Errorf("status = %d %v, want %d %q", status, body, want, message)
				}
				if changed := fmt.Sprint(object) != before; changed != (want == http.StatusOK) {
					t.Errorf("stored Sandbox changed = %t after %d", changed, status)
				}
				return body
			}

			stale := metadata["resourceVersion"]
			fake.fail = func(_, path string, _ map[string]any) int {
				if path == podsPath {
					return http.StatusInternalServerError
				}
				return 0
			}
			if view := expect(http.StatusOK, ""); view["id"] != id || view["resourceVersion"] != metadata["resourceVersion"] {
				t.Errorf("view = %v, want the stored version %v", view, metadata["resourceVersion"])
			}
			fake.fail = nil

			tc.body["resourceVersion"] = stale
			expect(http.StatusConflict, "changed since you opened it")
			tc.body["resourceVersion"] = metadata["resourceVersion"]
			expect(http.StatusOK, "")
			delete(tc.body, "resourceVersion")

			metadata["deletionTimestamp"] = "2026-01-01T00:00:00Z"
			expect(http.StatusConflict, "is being deleted")
			delete(metadata, "deletionTimestamp")

			deleting := ""
			fake.fail = func(method, path string, _ map[string]any) int {
				if method == http.MethodPatch {
					metadata["deletionTimestamp"] = "2026-01-01T00:00:00Z"
					fake.store(path, object)
					deleting = fmt.Sprint(object)
				}
				return 0
			}
			if status, body := call(t, handler, alice, tc.method, path+tc.action, tc.body); status != http.StatusConflict || fmt.Sprint(object) != deleting {
				t.Errorf("deletion between lookup and write = %d %v, want 409 and nothing stored", status, body)
			}
			delete(metadata, "deletionTimestamp")

			fake.fail = func(method, _ string, _ map[string]any) int {
				if method == http.MethodPatch {
					return http.StatusNotFound
				}
				return 0
			}
			expect(http.StatusNotFound, "workspace not found")
			fake.fail = nil
		})
	}

	fake.fail = func(method, _ string, _ map[string]any) int {
		if method == http.MethodDelete {
			return http.StatusNotFound
		}
		return 0
	}
	if status, body := call(t, handler, alice, "DELETE", path, nil); status != http.StatusNotFound {
		t.Errorf("concurrent delete = %d %v, want 404", status, body)
	}
}

func TestMaxStorageFitsTheSmallestWorkspace(t *testing.T) {
	users := writeFile(t, filepath.Join(t.TempDir(), "users.txt"), alice)
	for _, maximum := range []string{"", "1Ti", "1023Mi"} {
		if err := run(&server{host: testHost, maxStorage: maximum}, "", users); err == nil || !strings.Contains(err.Error(), "--max-storage must be at least 1Gi") {
			t.Errorf("--max-storage=%q: %v", maximum, err)
		}
	}
	if err := run(&server{host: testHost, maxStorage: "1Gi"}, "", users); err == nil || !strings.Contains(err.Error(), "--relay-address") {
		t.Errorf("--max-storage=1Gi: %v, want only the missing relay address refused", err)
	}
}

func TestStateAndMessage(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	id := mustCreate(t, handler, alice, "app", newUserKey(t).public)["id"].(string)
	object := fake.objects[sandboxesPath+"/"+id]
	setConditions := func(generation int, conditions ...map[string]any) {
		object["metadata"].(map[string]any)["generation"] = generation
		list := make([]any, 0, len(conditions))
		for _, item := range conditions {
			list = append(list, item)
		}
		object["status"] = map[string]any{"conditions": list}
	}
	expect := func(method, action, state, message string) {
		t.Helper()
		status, view := call(t, handler, alice, method, "/api/workspaces/"+id+action, nil)
		if status != 200 || view["state"] != state || view["message"] != message {
			t.Fatalf("%s%s = %d %v %q, want %s %q", method, action, status, view["state"], view["message"], state, message)
		}
	}

	setConditions(1, map[string]any{"type": "Ready", "status": "True", "observedGeneration": 1})
	expect("GET", "", "running", "")
	expect("POST", "/suspend", "suspending", "")
	annotations := object["metadata"].(map[string]any)["annotations"].(map[string]any)
	suspension, _ := annotations["sandbox.pandoks.com/suspension-id"].(string)
	if suspension == "" {
		t.Fatal("a worker that misses the pause cannot detect suspension after resume")
	}
	setConditions(2, map[string]any{"type": "Suspended", "status": "True", "observedGeneration": 2},
		map[string]any{"type": "Ready", "status": "False", "message": "Sandbox is suspended", "observedGeneration": 2})
	expect("GET", "", "suspended", "")
	object["metadata"].(map[string]any)["generation"] = 3
	expect("POST", "/resume", "starting", "")
	if annotations["sandbox.pandoks.com/suspension-id"] != suspension {
		t.Fatal("resume lost the suspension ID")
	}
	setConditions(3, map[string]any{"type": "Ready", "status": "False", "message": "exceeded quota", "observedGeneration": 3})
	expect("GET", "", "starting", "exceeded quota")
	setConditions(3, map[string]any{"type": "PodScheduled", "status": "False", "message": "0/1 nodes are available: 1 Insufficient cpu.", "observedGeneration": 3},
		map[string]any{"type": "Ready", "status": "False", "message": "Pod exists with phase: Pending", "observedGeneration": 3})
	expect("GET", "", "starting", "0/1 nodes are available: 1 Insufficient cpu.")
	fake.objects[podsPath+"/"+id] = map[string]any{
		"metadata": map[string]any{"name": id, "labels": map[string]any{labelManagedBy: managerName}},
		"status": map[string]any{"containerStatuses": []any{map[string]any{
			"state":     map[string]any{"waiting": map[string]any{"message": "back-off restarting"}},
			"lastState": map[string]any{"terminated": map[string]any{"message": "incompatible workspace image: /usr/sbin/sshd is missing\n"}},
		}}},
	}
	expect("GET", "", "starting", "incompatible workspace image: /usr/sbin/sshd is missing")
	expect("POST", "/suspend", "suspending", "")
	if annotations["sandbox.pandoks.com/suspension-id"] == suspension {
		t.Fatal("the next suspension must also invalidate earlier workers")
	}
}

func TestWebProfileRunsArdiaBesideTheAgent(t *testing.T) {
	srv, fake := newTestServer(t)
	srv.gpu = true
	handler := srv.publicHandler()
	key := newUserKey(t)
	image := "ghcr.io/owner/tools@sha256:" + strings.Repeat("a", 64)
	create := func(profile, hardware string) (int, map[string]any) {
		return call(t, handler, alice, "POST", "/api/workspaces", map[string]any{
			"name": profile + "-" + hardware, "profile": profile, "publicKeys": []string{key.public}, "hardware": hardware, "image": image,
		})
	}

	var template struct {
		Spec struct {
			PodTemplate struct {
				Spec struct {
					Containers []any `json:"containers"`
				} `json:"spec"`
			} `json:"podTemplate"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(webTemplateJSON), &template); err != nil {
		t.Fatal(err)
	}
	wantSidecar := template.Spec.PodTemplate.Spec.Containers[1]

	for _, hardware := range []string{"standard", "gpu"} {
		status, view := create("web", hardware)
		if status != http.StatusCreated || view["profile"] != "web" {
			t.Fatalf("create on %s = %d %v", hardware, status, view)
		}
		spec := fake.objects[sandboxesPath+"/"+view["id"].(string)]["spec"].(map[string]any)["podTemplate"].(map[string]any)["spec"].(map[string]any)
		selector, containers := spec["nodeSelector"].(map[string]any), spec["containers"].([]any)
		if selector["sandbox.pandoks.com/ardia"] != "true" || (selector[archLabel] == "amd64") != (hardware == "gpu") {
			t.Errorf("%s nodeSelector = %v", hardware, selector)
		}
		if len(containers) != 2 || !reflect.DeepEqual(containers[1], wantSidecar) {
			t.Fatalf("%s containers = %v, want the template's sidecar %v", hardware, containers, wantSidecar)
		}
		main := containers[0].(map[string]any)
		if main["image"] != image {
			t.Errorf("%s agent image = %v", hardware, main["image"])
		}

		var tokens []any
		for _, vol := range spec["volumes"].([]any) {
			projected, _ := vol.(map[string]any)["projected"].(map[string]any)
			sources, _ := projected["sources"].([]any)
			for _, source := range sources {
				if token := source.(map[string]any)["serviceAccountToken"]; token != nil {
					tokens = append(tokens, vol.(map[string]any)["name"], token)
				}
			}
		}
		wantTokens := []any{"workspace-config", map[string]any{"audience": "workspace-runs", "expirationSeconds": 600.0, "path": "run_token"}}
		wantMount := map[string]any{"name": "workspace-config", "mountPath": "/etc/workspace", "readOnly": true}
		if !reflect.DeepEqual(tokens, wantTokens) || !slices.ContainsFunc(main["volumeMounts"].([]any), func(mount any) bool { return reflect.DeepEqual(mount, wantMount) }) {
			t.Errorf("%s tokens = %v, agent mounts = %v", hardware, tokens, main["volumeMounts"])
		}
	}

	clear(fake.objects)
	fake.webTemplate = strings.Replace(webTemplateJSON, `"sandbox.pandoks.com/ardia":"true"`, `"kubernetes.io/arch":"arm64"`, 1)
	if status, body := create("web", "gpu"); status != 400 || body["error"] != `hardware "gpu" needs amd64 nodes, but profile "web" runs on arm64` {
		t.Errorf("gpu on an arm64 profile = %d %v", status, body)
	}
	fake.webTemplate, fake.template = templateJSON, webTemplateJSON
	for _, profile := range []string{"web", "coding"} {
		if status, body := create(profile, "standard"); status != http.StatusBadGateway {
			t.Errorf("%s with the wrong containers = %d %v, want 502", profile, status, body)
		}
	}
	if status, body := create("ardia", "standard"); status != 400 || !strings.Contains(body["error"].(string), "profile must be one of coding, blender, video, web") {
		t.Errorf("ardia profile = %d %v", status, body)
	}
}

func TestWebBrowserDataIsPrivateUnlessSaved(t *testing.T) {
	srv, fake := newTestServer(t)
	handler := srv.publicHandler()
	key := newUserKey(t).public
	image := "ghcr.io/owner/tools@sha256:" + strings.Repeat("a", 64)
	claim := func(name, storage string) any {
		return map[string]any{"metadata": map[string]any{"name": name}, "spec": map[string]any{
			"accessModes": []any{"ReadWriteOnce"}, "storageClassName": "local-path", "resources": map[string]any{"requests": map[string]any{"storage": storage}},
		}}
	}
	mount := func(name, path string) any { return map[string]any{"name": name, "mountPath": path} }
	readOnly := func(name, path string) any {
		return map[string]any{"name": name, "mountPath": path, "readOnly": true}
	}
	claims := []any{claim("home", "10Gi"), claim("workspace", "20Gi")}
	mainMounts := []any{mount("home", "/home/sandbox"), mount("workspace", "/workspace"), mount("tmp", "/tmp")}
	ardiaMounts := []any{mount("ardia-tmp", "/tmp"), mount("ardia-shm", "/dev/shm")}
	config := readOnly("workspace-config", "/etc/workspace")

	for _, tc := range []struct {
		name          string
		request       map[string]any
		saved, viewer any
		claims        []any
		mainMounts    []any
		ardiaMounts   []any
	}{
		{"private", map[string]any{}, nil, true, claims, slices.Concat(mainMounts, []any{config}), ardiaMounts},
		{
			"saved",
			map[string]any{"saveBrowser": true},
			true, true, slices.Concat(claims, []any{claim("ardia-profile", "1Gi")}),
			slices.Concat(mainMounts, []any{config}), slices.Concat(ardiaMounts, []any{mount("ardia-profile", "/var/lib/ardia")}),
		},
		{"custom-image", map[string]any{"image": image, "saveBrowser": false}, nil, nil, claims, slices.Concat(mainMounts, []any{config}), ardiaMounts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.request["name"], tc.request["profile"], tc.request["publicKeys"] = tc.name, "web", []string{key}
			status, view := call(t, handler, alice, "POST", "/api/workspaces", tc.request)
			expect := func(step string, want, status int, view map[string]any) {
				t.Helper()
				if status != want {
					t.Fatalf("%s = %d %v, want %d", step, status, view, want)
				}
				if view["saveBrowser"] != tc.saved || view["browserViewer"] != tc.viewer {
					t.Errorf("%s: saveBrowser = %v, browserViewer = %v, want %v and %v", step, view["saveBrowser"], view["browserViewer"], tc.saved, tc.viewer)
				}
			}
			expect("create", http.StatusCreated, status, view)
			path := "/api/workspaces/" + view["id"].(string)

			spec := fake.objects[sandboxesPath+"/"+view["id"].(string)]["spec"].(map[string]any)
			pod := spec["podTemplate"].(map[string]any)["spec"].(map[string]any)
			containers, volumes := pod["containers"].([]any), map[any]any{}
			for _, vol := range pod["volumes"].([]any) {
				volumes[vol.(map[string]any)["name"]] = vol.(map[string]any)["emptyDir"]
			}
			if got := containers[0].(map[string]any)["volumeMounts"]; !reflect.DeepEqual(got, tc.mainMounts) {
				t.Errorf("agent mounts = %v, want %v", got, tc.mainMounts)
			}
			if got := containers[1].(map[string]any)["volumeMounts"]; !reflect.DeepEqual(got, tc.ardiaMounts) {
				t.Errorf("ardia mounts = %v, want %v", got, tc.ardiaMounts)
			}
			wantVolumes := map[any]any{
				"tmp": map[string]any{}, "workspace-config": nil,
				"ardia-tmp": map[string]any{"medium": "Memory", "sizeLimit": "512Mi"},
				"ardia-shm": map[string]any{"medium": "Memory", "sizeLimit": "256Mi"},
			}
			launch := containers[1].(map[string]any)["command"]
			var wantLaunch any
			if tc.viewer != nil {
				wantLaunch = []any{"/usr/local/bin/workspace-ardia", "--viewer"}
			}
			if !reflect.DeepEqual(launch, wantLaunch) {
				t.Errorf("Ardia command = %v, want %v", launch, wantLaunch)
			}
			if !reflect.DeepEqual(volumes, wantVolumes) {
				t.Errorf("volumes = %v, want %v", volumes, wantVolumes)
			}

			for _, action := range []string{"/suspend", "/resume"} {
				status, view := call(t, handler, alice, "POST", path+action, nil)
				expect(action, http.StatusOK, status, view)
			}
			if got := spec["volumeClaimTemplates"]; !reflect.DeepEqual(got, tc.claims) {
				t.Errorf("claims = %v, want %v", got, tc.claims)
			}
			status, view = call(t, handler, alice, "GET", path, nil)
			expect("get", http.StatusOK, status, view)
			status, list := call(t, handler, alice, "GET", "/api/workspaces", nil)
			items, _ := list["workspaces"].([]any)
			if status != http.StatusOK || len(items) != 1 {
				t.Fatalf("list = %d %v, want 200 with one workspace", status, list)
			}
			expect("list", http.StatusOK, status, items[0].(map[string]any))
			if status, body := call(t, handler, alice, "DELETE", path, nil); status != http.StatusNoContent {
				t.Errorf("delete = %d %v", status, body)
			}
		})
	}

	_, old := call(t, handler, alice, "POST", "/api/workspaces", map[string]any{"name": "old", "profile": "web", "publicKeys": []string{key}})
	pod := fake.objects[sandboxesPath+"/"+old["id"].(string)]["spec"].(map[string]any)["podTemplate"].(map[string]any)["spec"].(map[string]any)
	delete(pod["containers"].([]any)[1].(map[string]any), "command")
	if status, view := call(t, handler, alice, "GET", "/api/workspaces/"+old["id"].(string), nil); status != http.StatusOK || view["browserViewer"] != nil || view["saveBrowser"] != nil {
		t.Errorf("web workspace from before the viewer = %d %v, want neither browser field", status, view)
	}

	clear(fake.objects)
	request := map[string]any{"name": "app", "profile": "web", "publicKeys": []string{key}, "image": image, "saveBrowser": true}
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", request); status != http.StatusBadRequest || !strings.Contains(body["error"].(string), "without a custom image") {
		t.Errorf("saving with a custom image = %d %v, want 400", status, body)
	}
	delete(request, "image")
	fake.webTemplate = strings.ReplaceAll(webTemplateJSON, "ardia-tmp", "scratch")
	if status, body := call(t, handler, alice, "POST", "/api/workspaces", request); status != http.StatusBadGateway {
		t.Errorf("template without ardia-tmp = %d %v, want 502", status, body)
	}
	if len(fake.objects) != 0 {
		t.Errorf("rejected creates left %v", slices.Collect(maps.Keys(fake.objects)))
	}
}
