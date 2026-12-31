package main

import (
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	secretsPath          = "/api/v1/namespaces/" + sandboxNamespace + "/secrets"
	podsPath             = "/api/v1/namespaces/" + sandboxNamespace + "/pods"
	maxPublicKeys        = 10
	maxRunningWorkspaces = 2
)

var (
	//go:embed workspace_sshd_config
	workspaceSSHDConfig string

	profiles = []string{"coding", "blender", "video", webProfile}

	workspaceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

	errNoWorkspace = httpError{http.StatusNotFound, "workspace not found"}
)

type server struct {
	kube             *kubeClient
	host             string
	users            []string
	usersFile        string
	registries       []string
	tools            []string
	gpu              bool
	maxStorage       string
	relayHost        string
	relayPort        string
	relayKey         string
	gateway          *url.URL
	gatewayTransport *http.Transport
	downloads        fs.FS
	// NOTE: serializes checks for duplicate names, shared keys and running workspaces, which only works with a single replica.
	mu sync.Mutex
}

type createRequest struct {
	Name         string            `json:"name"`
	Profile      string            `json:"profile"`
	PublicKeys   []string          `json:"publicKeys"`
	CPU          string            `json:"cpu"`
	Memory       string            `json:"memory"`
	Storage      string            `json:"storage"`
	Hardware     string            `json:"hardware"`
	Image        string            `json:"image"`
	Tools        *[]string         `json:"tools"`
	DeviceByTool map[string]string `json:"deviceByTool"`
	SaveBrowser  bool              `json:"saveBrowser"`
}

type modeRequest struct {
	ResourceVersion string `json:"resourceVersion"`
}

type keysRequest struct {
	PublicKeys      []string `json:"publicKeys"`
	ResourceVersion string   `json:"resourceVersion"`
}

type toolsRequest struct {
	Tools           []string          `json:"tools"`
	DeviceByTool    map[string]string `json:"deviceByTool"`
	ResourceVersion string            `json:"resourceVersion"`
}

type sshAccess struct {
	Host       string `json:"host"`
	Config     string `json:"config"`
	KnownHosts string `json:"knownHosts"`
}

type workspace struct {
	ID              string            `json:"id"`
	ResourceVersion string            `json:"resourceVersion"`
	Name            string            `json:"name"`
	Profile         string            `json:"profile"`
	Image           string            `json:"image"`
	CPU             string            `json:"cpu"`
	Memory          string            `json:"memory"`
	Storage         string            `json:"storage"`
	Hardware        string            `json:"hardware"`
	Tools           []string          `json:"tools"`
	DeviceByTool    map[string]string `json:"deviceByTool"`
	SaveBrowser     bool              `json:"saveBrowser,omitzero"`
	BrowserViewer   bool              `json:"browserViewer,omitzero"`
	CreatedAt       time.Time         `json:"createdAt"`
	State           string            `json:"state"`
	Message         string            `json:"message"`
	Keys            []publicKey       `json:"keys"`
	SSH             sshAccess         `json:"ssh"`
}

func (srv *server) hardware() []string {
	if srv.gpu {
		return []string{"standard", "gpu"}
	}
	return []string{"standard"}
}

func (srv *server) availableTools() []string {
	tools := slices.Clone(srv.tools)
	if srv.gpu {
		tools = append(tools, gpuTools...)
	}
	return tools
}

func (srv *server) parseTools(names []string, deviceByTool map[string]string) (string, error) {
	available := srv.availableTools()
	for _, name := range names {
		if slices.Contains(available, name) {
			continue
		}
		if _, pinned := deviceByTool[name]; !pinned {
			return "", httpError{http.StatusBadRequest, fmt.Sprintf("tool %q is not available; choose from %v", name, available)}
		}
		available = append(available, name)
	}
	granted := slices.DeleteFunc(available, func(tool string) bool { return !slices.Contains(names, tool) })
	return strings.Join(granted, ","), nil
}

func (srv *server) listSandboxes(ctx context.Context) ([]sandbox, error) {
	return listManaged[sandbox](ctx, srv.kube, sandboxesPath)
}

func (srv *server) findSandbox(r *http.Request, owner string) (*sandbox, error) {
	items, err := srv.listSandboxes(r.Context())
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.Metadata.Name == r.PathValue("id") && item.Metadata.Annotations[annotationOwner] == owner {
			return &item, nil
		}
	}
	return nil, errNoWorkspace
}

func (item *sandbox) publicKeys() []publicKey {
	var keys []publicKey
	for line := range strings.Lines(item.Spec.PodTemplate.Metadata.Annotations[annotationKeys]) {
		if key, err := parsePublicKey(line); err == nil {
			keys = append(keys, key)
		}
	}
	return keys
}

func (item *sandbox) hasKey(fingerprint string) bool {
	return slices.ContainsFunc(item.publicKeys(), func(key publicKey) bool { return key.Fingerprint == fingerprint })
}

func (item *sandbox) address() string { return item.Metadata.Name + ".sandbox.svc.cluster.local" }

func (item *sandbox) condition(kind string) condition {
	for _, found := range item.Status.Conditions {
		if found.Type == kind && found.ObservedGeneration == item.Metadata.Generation {
			return found
		}
	}
	return condition{}
}

func (item *sandbox) state() string {
	switch {
	case !item.Metadata.DeletionTimestamp.IsZero():
		return "deleting"
	case item.Spec.OperatingMode == "Suspended" && item.condition("Suspended").Status == "True":
		return "suspended"
	case item.Spec.OperatingMode == "Suspended":
		return "suspending"
	case item.condition("Ready").Status == "True":
		return "running"
	default:
		return "starting"
	}
}

type podStatus struct {
	Metadata objectMeta `json:"metadata"`
	Status   struct {
		ContainerStatuses []struct {
			Name  string `json:"name"`
			State struct {
				Waiting struct {
					Message string `json:"message"`
				} `json:"waiting"`
			} `json:"state"`
			LastState struct {
				Terminated struct {
					Message string `json:"message"`
				} `json:"terminated"`
			} `json:"lastState"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

func (srv *server) describe(ctx context.Context, items ...sandbox) ([]workspace, error) {
	pods, err := listManaged[podStatus](ctx, srv.kube, podsPath)
	if err != nil {
		return nil, err
	}
	messages := make(map[string]string)
	for _, pod := range pods {
		for _, status := range pod.Status.ContainerStatuses {
			message := cmp.Or(status.LastState.Terminated.Message, status.State.Waiting.Message)
			if message != "" && (status.Name == mainContainer || messages[pod.Metadata.Name] == "") {
				messages[pod.Metadata.Name] = message
			}
		}
	}

	result := make([]workspace, 0, len(items))
	for _, item := range items {
		view, err := srv.describeSandbox(&item, messages[item.Metadata.Name])
		if err != nil {
			return nil, err
		}
		result = append(result, view)
	}
	return result, nil
}

func (srv *server) describeSandbox(item *sandbox, podMessage string) (workspace, error) {
	annotations, limits := item.Metadata.Annotations, item.container().Resources.Limits
	view := workspace{
		ID:              item.Metadata.Name,
		ResourceVersion: item.Metadata.ResourceVersion,
		Name:            annotations[annotationName],
		Profile:         item.Metadata.Labels[labelProfile],
		Image:           item.container().Image,
		CPU:             limits["cpu"],
		Memory:          limits["memory"],
		Storage:         item.storage(),
		Hardware:        "standard",
		Tools:           strings.FieldsFunc(annotations[annotationTools], func(char rune) bool { return char == ',' }),
		SaveBrowser: slices.ContainsFunc(item.Spec.VolumeClaimTemplates, func(claim volumeClaimTemplate) bool {
			return claim.Metadata.Name == ardiaProfileVolume
		}),
		BrowserViewer: slices.ContainsFunc(item.Spec.PodTemplate.Spec.Containers, func(c container) bool {
			return c.Name == ardiaContainer && slices.Contains(c.Command, ardiaViewerFlag)
		}),
		CreatedAt: item.Metadata.CreationTimestamp,
		State:     item.state(),
		Keys:      item.publicKeys(),
		SSH:       srv.describeSSH(item),
	}
	if routes := annotations[annotationDevices]; routes != "" {
		if err := json.Unmarshal([]byte(routes), &view.DeviceByTool); err != nil {
			return workspace{}, fmt.Errorf("workspace %s: %s: %w", view.ID, annotationDevices, err)
		}
	}
	if limits[gpuResource] != "" {
		view.Hardware = "gpu"
	}
	if view.State == "starting" {
		unscheduled := item.condition("PodScheduled")
		if unscheduled.Status != "False" {
			unscheduled.Message = ""
		}
		view.Message = strings.TrimSpace(cmp.Or(podMessage, unscheduled.Message, item.condition("Ready").Message))
	}
	return view, nil
}

func (srv *server) describeSSH(item *sandbox) sshAccess {
	alias := "workspace-" + item.Metadata.Annotations[annotationName]
	relay := srv.relayHost
	if srv.relayPort != "22" {
		relay = fmt.Sprintf("[%s]:%s", srv.relayHost, srv.relayPort)
	}
	return sshAccess{
		Host: alias,
		Config: fmt.Sprintf(`Host pandoks-workspace-relay
  HostName %s
  Port %s
  User jump
  StrictHostKeyChecking yes

Host %s
  HostName %s
  Port %d
  User sandbox
  ProxyJump pandoks-workspace-relay
  StrictHostKeyChecking yes
  ServerAliveInterval 30
`, srv.relayHost, srv.relayPort, alias, item.address(), sshPort),
		KnownHosts: fmt.Sprintf("%s %s\n[%s]:%d %s\n",
			relay, srv.relayKey, item.address(), sshPort, item.Metadata.Annotations[annotationHost]),
	}
}

// NOTE: patches must carry a resourceVersion, or one could land on a workspace whose deletion began after this check.
// The response needs no further reads, so a write that succeeded is never reported as failed.
func (srv *server) patchSandbox(ctx context.Context, item *sandbox, patch map[string]any) (int, any, error) {
	if !item.Metadata.DeletionTimestamp.IsZero() {
		return 0, nil, httpError{http.StatusConflict, "this workspace is being deleted, so nothing was saved"}
	}
	var updated sandbox
	err := srv.kube.do(ctx, http.MethodPatch, sandboxesPath+"/"+item.Metadata.Name, patch, &updated)
	switch {
	case isNotFound(err):
		return 0, nil, errNoWorkspace
	case isConflict(err):
		return 0, nil, httpError{http.StatusConflict, "this workspace changed since you opened it, so nothing was saved; check its current state and try again"}
	case err != nil:
		return 0, nil, err
	}
	view, err := srv.describeSandbox(&updated, "")
	return http.StatusOK, view, err
}

func (srv *server) cleanUpCreate(ctx context.Context, id string) {
	if err := srv.kube.do(ctx, http.MethodDelete, sandboxesPath+"/"+id, nil, nil); err != nil && !isNotFound(err) {
		log.Printf("workspace-access: delete %s after a failed create: %v", id, err)
	}
}

func parseKeys(lines []string) (string, []publicKey, error) {
	if len(lines) == 0 || len(lines) > maxPublicKeys {
		return "", nil, httpError{http.StatusBadRequest, fmt.Sprintf("publicKeys needs 1 to %d keys", maxPublicKeys)}
	}
	var authorized strings.Builder
	keys := make([]publicKey, 0, len(lines))
	for i, line := range lines {
		key, err := parsePublicKey(line)
		if err != nil {
			return "", nil, httpError{http.StatusBadRequest, fmt.Sprintf("publicKeys[%d]: %v", i, err)}
		}
		keys = append(keys, key)
		authorized.WriteString(key.line + "\n")
	}
	return authorized.String(), keys, nil
}

func checkKeysUnshared(items []sandbox, owner string, keys []publicKey) error {
	for _, item := range items {
		if item.Metadata.Annotations[annotationOwner] == owner {
			continue
		}
		for _, key := range keys {
			if item.hasKey(key.Fingerprint) {
				return httpError{http.StatusConflict, fmt.Sprintf("public key %s cannot be used; generate a new key", key.Fingerprint)}
			}
		}
	}
	return nil
}

func checkRunningLimit(items []sandbox, owner, id string) error {
	running := 0
	for _, item := range items {
		if item.Metadata.Annotations[annotationOwner] == owner && item.Metadata.Name != id &&
			item.Spec.OperatingMode != "Suspended" && item.Metadata.DeletionTimestamp.IsZero() {
			running++
		}
	}
	if running >= maxRunningWorkspaces {
		return httpError{http.StatusConflict, fmt.Sprintf("you can run %d workspaces at once; suspend or delete one first", maxRunningWorkspaces)}
	}
	return nil
}

func (srv *server) handleOptions(r *http.Request, owner string) (int, any, error) {
	maximum, err := srv.getMaxResources(r.Context())
	if err != nil {
		return 0, nil, err
	}
	var options []profileOptions
	for _, profile := range profiles {
		base, err := srv.getBlueprint(r.Context(), profile)
		if err != nil {
			return 0, nil, err
		}
		options = append(options, srv.getProfileOptions(profile, base, maximum))
	}
	return http.StatusOK, map[string]any{
		"user":            owner,
		"profiles":        options,
		"hardware":        srv.hardware(),
		"tools":           srv.availableTools(),
		"imageRegistries": srv.registries,
	}, nil
}

func (srv *server) handleList(r *http.Request, owner string) (int, any, error) {
	items, err := srv.listSandboxes(r.Context())
	if err != nil {
		return 0, nil, err
	}
	items = slices.DeleteFunc(items, func(item sandbox) bool { return item.Metadata.Annotations[annotationOwner] != owner })
	views, err := srv.describe(r.Context(), items...)
	return http.StatusOK, map[string]any{"workspaces": views}, err
}

func (srv *server) handleCreate(r *http.Request, owner string) (int, any, error) {
	request := createRequest{Tools: new([]string), DeviceByTool: map[string]string{}}
	if err := readJSON(r, &request); err != nil {
		return 0, nil, err
	}
	if !workspaceNameRe.MatchString(request.Name) {
		return 0, nil, httpError{http.StatusBadRequest, "name must be 1 to 32 lowercase letters, digits or hyphens, and start and end with a letter or digit"}
	}
	if !slices.Contains(profiles, request.Profile) {
		return 0, nil, httpError{http.StatusBadRequest, "profile must be one of " + strings.Join(profiles, ", ")}
	}
	if request.SaveBrowser && (request.Profile != webProfile || request.Image != "") {
		return 0, nil, httpError{http.StatusBadRequest, `saveBrowser needs profile "web" without a custom image`}
	}
	authorizedKeys, keys, err := parseKeys(request.PublicKeys)
	if err != nil {
		return 0, nil, err
	}
	if request.Tools == nil {
		return 0, nil, httpError{http.StatusBadRequest, "tools must be a list; omit it for the default tools or send [] for none"}
	}
	names := *request.Tools
	if names == nil && request.Image == "" {
		names = srv.availableTools()
	}
	tools, err := srv.parseTools(names, request.DeviceByTool)
	if err != nil {
		return 0, nil, err
	}
	devices, err := srv.encodeDevices(r.Context(), owner, names, request.DeviceByTool)
	if err != nil {
		return 0, nil, err
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	items, err := srv.listSandboxes(r.Context())
	if err != nil {
		return 0, nil, err
	}
	if err := checkKeysUnshared(items, owner, keys); err != nil {
		return 0, nil, err
	}
	for _, item := range items {
		if item.Metadata.Annotations[annotationOwner] == owner && item.Metadata.Annotations[annotationName] == request.Name {
			return 0, nil, httpError{http.StatusConflict, fmt.Sprintf("you already have a workspace named %q", request.Name)}
		}
	}
	if err := checkRunningLimit(items, owner, ""); err != nil {
		return 0, nil, err
	}

	base, err := srv.getBlueprint(r.Context(), request.Profile)
	if err != nil {
		return 0, nil, err
	}
	maximum, err := srv.getMaxResources(r.Context())
	if err != nil {
		return 0, nil, err
	}
	id := "ws-" + strings.ToLower(rand.Text()[:16])
	item, err := srv.buildSandbox(id, &request, base, maximum)
	if err != nil {
		return 0, nil, err
	}
	privateHostKey, publicHostKey, err := generateHostKey()
	if err != nil {
		return 0, nil, err
	}
	item.Metadata.Annotations = map[string]string{
		annotationOwner:   owner,
		annotationName:    request.Name,
		annotationHost:    publicHostKey,
		annotationTools:   tools,
		annotationDevices: devices,
	}
	item.Spec.PodTemplate.Metadata.Annotations = map[string]string{annotationKeys: authorizedKeys}

	// NOTE: a client that disconnects must not leave a Sandbox without its Secret.
	ctx := context.WithoutCancel(r.Context())
	var created sandbox
	if err := srv.kube.do(ctx, http.MethodPost, sandboxesPath, item, &created); err != nil {
		// NOTE: a 4xx stored nothing, and a 409 means the name belongs to another Sandbox. Any other failure may have lost the reply.
		var status statusError
		if !errors.As(err, &status) || status.code >= http.StatusInternalServerError {
			srv.cleanUpCreate(ctx, id)
		}
		return 0, nil, err
	}
	secret := map[string]any{
		"metadata": objectMeta{
			Name:            id,
			OwnerReferences: []ownerReference{{APIVersion: sandboxAPI, Kind: "Sandbox", Name: id, UID: created.Metadata.UID}},
		},
		"stringData": map[string]string{
			"host_key":      privateHostKey,
			"sshd_config":   workspaceSSHDConfig,
			"codex.toml":    "[mcp_servers.compute]\ncommand = \"/usr/local/bin/compute-mcp\"\n",
			"opencode.json": `{"mcp":{"servers":{"compute":{"type":"local","command":["/usr/local/bin/compute-mcp"]}}}}`,
		},
	}
	if err := srv.kube.do(ctx, http.MethodPost, secretsPath, secret, nil); err != nil {
		srv.cleanUpCreate(ctx, id)
		return 0, nil, err
	}
	view, err := srv.describeSandbox(&created, "")
	return http.StatusCreated, view, err
}

func (srv *server) handleGet(r *http.Request, owner string) (int, any, error) {
	item, err := srv.findSandbox(r, owner)
	if err != nil {
		return 0, nil, err
	}
	views, err := srv.describe(r.Context(), *item)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, views[0], nil
}

func (srv *server) handleMode(mode string) apiHandler {
	return func(r *http.Request, owner string) (int, any, error) {
		var request modeRequest
		if r.ContentLength != 0 {
			if err := readJSON(r, &request); err != nil {
				return 0, nil, err
			}
		}
		item, err := srv.findSandbox(r, owner)
		if err != nil {
			return 0, nil, err
		}
		if mode == "Running" {
			srv.mu.Lock()
			defer srv.mu.Unlock()
			items, err := srv.listSandboxes(r.Context())
			if err != nil {
				return 0, nil, err
			}
			if err := checkRunningLimit(items, owner, item.Metadata.Name); err != nil {
				return 0, nil, err
			}
		}
		metadata := objectMeta{ResourceVersion: cmp.Or(request.ResourceVersion, item.Metadata.ResourceVersion)}
		if mode == "Suspended" {
			// A worker can miss the entire pause between authorization checks.
			metadata.Annotations = map[string]string{"sandbox.pandoks.com/suspension-id": rand.Text()}
		}
		return srv.patchSandbox(r.Context(), item, map[string]any{"metadata": metadata, "spec": map[string]any{"operatingMode": mode}})
	}
}

func (srv *server) handleKeys(r *http.Request, owner string) (int, any, error) {
	var request keysRequest
	if err := readJSON(r, &request); err != nil {
		return 0, nil, err
	}
	authorizedKeys, keys, err := parseKeys(request.PublicKeys)
	if err != nil {
		return 0, nil, err
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	item, err := srv.findSandbox(r, owner)
	if err != nil {
		return 0, nil, err
	}
	items, err := srv.listSandboxes(r.Context())
	if err != nil {
		return 0, nil, err
	}
	if err := checkKeysUnshared(items, owner, keys); err != nil {
		return 0, nil, err
	}

	// NOTE: the relay reads this field and the pod mounts it, so one write moves both to the new keys.
	return srv.patchSandbox(r.Context(), item, map[string]any{
		"metadata": objectMeta{ResourceVersion: cmp.Or(request.ResourceVersion, item.Metadata.ResourceVersion)},
		"spec": map[string]any{"podTemplate": map[string]any{"metadata": map[string]any{
			"annotations": map[string]string{annotationKeys: authorizedKeys},
		}}},
	})
}

func (srv *server) handleTools(r *http.Request, owner string) (int, any, error) {
	request := toolsRequest{DeviceByTool: map[string]string{}}
	if err := readJSON(r, &request); err != nil {
		return 0, nil, err
	}
	if request.Tools == nil {
		return 0, nil, httpError{http.StatusBadRequest, "tools must be a list; send [] to revoke every tool"}
	}
	tools, err := srv.parseTools(request.Tools, request.DeviceByTool)
	if err != nil {
		return 0, nil, err
	}

	devices, err := srv.encodeDevices(r.Context(), owner, request.Tools, request.DeviceByTool)
	if err != nil {
		return 0, nil, err
	}
	item, err := srv.findSandbox(r, owner)
	if err != nil {
		return 0, nil, err
	}
	// NOTE: one write moves both, so a tool pinned to a device never reaches the cluster in between.
	return srv.patchSandbox(r.Context(), item, map[string]any{"metadata": objectMeta{
		ResourceVersion: cmp.Or(request.ResourceVersion, item.Metadata.ResourceVersion),
		Annotations:     map[string]string{annotationTools: tools, annotationDevices: devices},
	}})
}

func (srv *server) handleDelete(r *http.Request, owner string) (int, any, error) {
	item, err := srv.findSandbox(r, owner)
	if err != nil {
		return 0, nil, err
	}
	err = srv.kube.do(r.Context(), http.MethodDelete, sandboxesPath+"/"+item.Metadata.Name, nil, nil)
	if isNotFound(err) {
		return 0, nil, errNoWorkspace
	}
	return http.StatusNoContent, nil, err
}
