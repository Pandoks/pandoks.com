package main

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	sandboxNamespace = "sandbox"
	sandboxAPI       = "agents.x-k8s.io/v1beta1"
	sandboxesPath    = "/apis/" + sandboxAPI + "/namespaces/" + sandboxNamespace + "/sandboxes"
	templatesPath    = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/" + sandboxNamespace + "/sandboxtemplates"
	limitRangePath   = "/api/v1/namespaces/" + sandboxNamespace + "/limitranges/sandbox-limits"

	labelManagedBy    = "app.kubernetes.io/managed-by"
	labelProfile      = "app.kubernetes.io/component"
	managerName       = "workspace-access"
	annotationOwner   = "sandbox.pandoks.com/workspace-owner"
	annotationName    = "sandbox.pandoks.com/workspace-name"
	annotationKeys    = "sandbox.pandoks.com/workspace-public-keys"
	annotationHost    = "sandbox.pandoks.com/workspace-host-key"
	annotationTools   = "sandbox.pandoks.com/tools"
	annotationDevices = "sandbox.pandoks.com/device-by-tool"

	mainContainer  = "sandbox"
	ardiaContainer = "ardia"
	webProfile     = "web"
	gpuResource    = "nvidia.com/gpu"
	archLabel      = "kubernetes.io/arch"
	configVolume   = "workspace-config"
	configDir      = "/etc/workspace"
	sshPort        = 2222
	minStorage     = "1Gi"

	ardiaTmpVolume     = "ardia-tmp"
	ardiaViewerFlag    = "--viewer"
	ardiaProfileVolume = "ardia-profile"
	ardiaProfileDir    = "/var/lib/ardia"
)

var (
	//go:embed workspace_start.sh
	workspaceStart string

	gpuTools = []string{"blender-gpu", "ml-gpu"}

	cpuUnits  = map[string]int{"m": 1, "": 1000}
	byteUnits = map[string]int{"Mi": 1, "Gi": 1024}

	quantityRe = regexp.MustCompile(`^([1-9][0-9]{0,6})([A-Za-z]*)$`)
	imageRe    = regexp.MustCompile(`^([a-z0-9.-]+(?::[0-9]+)?)/[a-z0-9]+(?:[._/-]+[a-z0-9]+)*@sha256:[0-9a-f]{64}$`)
)

type ownerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

type objectMeta struct {
	Name              string            `json:"name,omitzero"`
	Namespace         string            `json:"namespace,omitzero"`
	UID               string            `json:"uid,omitzero"`
	ResourceVersion   string            `json:"resourceVersion,omitzero"`
	Generation        int64             `json:"generation,omitzero"`
	CreationTimestamp time.Time         `json:"creationTimestamp,omitzero"`
	DeletionTimestamp time.Time         `json:"deletionTimestamp,omitzero"`
	Labels            map[string]string `json:"labels,omitzero"`
	Annotations       map[string]string `json:"annotations,omitzero"`
	OwnerReferences   []ownerReference  `json:"ownerReferences,omitzero"`
}

type envVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type resources struct {
	Requests map[string]string `json:"requests,omitzero"`
	Limits   map[string]string `json:"limits,omitzero"`
}

type volumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitzero"`
}

type container struct {
	Name                     string         `json:"name"`
	Image                    string         `json:"image"`
	ImagePullPolicy          string         `json:"imagePullPolicy"`
	Command                  []string       `json:"command,omitzero"`
	Args                     []string       `json:"args,omitzero"`
	Env                      []envVar       `json:"env"`
	Ports                    []any          `json:"ports,omitzero"`
	ReadinessProbe           any            `json:"readinessProbe,omitzero"`
	TerminationMessagePolicy string         `json:"terminationMessagePolicy,omitzero"`
	SecurityContext          map[string]any `json:"securityContext"`
	Resources                resources      `json:"resources"`
	VolumeMounts             []volumeMount  `json:"volumeMounts"`
}

type volume struct {
	Name      string         `json:"name"`
	EmptyDir  map[string]any `json:"emptyDir,omitzero"`
	Projected map[string]any `json:"projected,omitzero"`
}

type podSpec struct {
	RuntimeClassName             string            `json:"runtimeClassName"`
	AutomountServiceAccountToken *bool             `json:"automountServiceAccountToken"`
	EnableServiceLinks           *bool             `json:"enableServiceLinks,omitzero"`
	DNSPolicy                    string            `json:"dnsPolicy,omitzero"`
	DNSConfig                    map[string]any    `json:"dnsConfig,omitzero"`
	SecurityContext              map[string]any    `json:"securityContext"`
	NodeSelector                 map[string]string `json:"nodeSelector,omitzero"`
	Tolerations                  []map[string]any  `json:"tolerations,omitzero"`
	Containers                   []container       `json:"containers"`
	Volumes                      []volume          `json:"volumes"`
}

type podTemplate struct {
	Metadata objectMeta `json:"metadata"`
	Spec     podSpec    `json:"spec"`
}

type volumeClaimTemplate struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		AccessModes      []string  `json:"accessModes"`
		StorageClassName string    `json:"storageClassName"`
		Resources        resources `json:"resources"`
	} `json:"spec"`
}

type blueprint struct {
	PodTemplate          podTemplate           `json:"podTemplate"`
	VolumeClaimTemplates []volumeClaimTemplate `json:"volumeClaimTemplates"`
	FailedPodPolicy      string                `json:"failedPodPolicy"`
}

type condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

type sandboxSpec struct {
	blueprint
	Service       bool   `json:"service"`
	OperatingMode string `json:"operatingMode"`
}

type sandbox struct {
	APIVersion string      `json:"apiVersion"`
	Kind       string      `json:"kind"`
	Metadata   objectMeta  `json:"metadata"`
	Spec       sandboxSpec `json:"spec"`
	Status     struct {
		Conditions []condition `json:"conditions"`
	} `json:"status,omitzero"`
}

func (item *sandbox) container() *container { return &item.Spec.PodTemplate.Spec.Containers[0] }

func (item *sandbox) storage() string {
	for _, claim := range item.Spec.VolumeClaimTemplates {
		if claim.Metadata.Name == "workspace" {
			return claim.Spec.Resources.Requests["storage"]
		}
	}
	return ""
}

// NOTE: unknown template fields are errors, so a template cannot silently hand workspaces credentials or host access.
func (srv *server) getBlueprint(ctx context.Context, profile string) (*blueprint, error) {
	var template struct {
		Spec struct {
			PodTemplate          jsontext.Value        `json:"podTemplate"`
			VolumeClaimTemplates []volumeClaimTemplate `json:"volumeClaimTemplates"`
			FailedPodPolicy      string                `json:"failedPodPolicy"`
		} `json:"spec"`
	}
	if err := srv.kube.do(ctx, http.MethodGet, templatesPath+"/workspace-"+profile, nil, &template); err != nil {
		return nil, err
	}

	result := &blueprint{
		VolumeClaimTemplates: template.Spec.VolumeClaimTemplates,
		FailedPodPolicy:      template.Spec.FailedPodPolicy,
	}
	if err := json.Unmarshal(template.Spec.PodTemplate, &result.PodTemplate, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("template workspace-%s: %w", profile, err)
	}
	containers := []string{mainContainer}
	if profile == webProfile {
		containers = append(containers, ardiaContainer)
	}
	spec := result.PodTemplate.Spec
	if spec.RuntimeClassName != "gvisor" ||
		spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken ||
		!slices.EqualFunc(spec.Containers, containers, func(found container, name string) bool { return found.Name == name }) ||
		slices.ContainsFunc(spec.Volumes, func(vol volume) bool { return vol.EmptyDir == nil || vol.Projected != nil }) {
		return nil, fmt.Errorf("template workspace-%s is not an isolated gVisor pod with containers %v", profile, containers)
	}
	return result, nil
}

func (srv *server) getMaxResources(ctx context.Context) (map[string]string, error) {
	var limitRange struct {
		Spec struct {
			Limits []struct {
				Type string            `json:"type"`
				Max  map[string]string `json:"max"`
			} `json:"limits"`
		} `json:"spec"`
	}
	if err := srv.kube.do(ctx, http.MethodGet, limitRangePath, nil, &limitRange); err != nil {
		return nil, err
	}
	for _, limit := range limitRange.Spec.Limits {
		if limit.Type == "Container" {
			return limit.Max, nil
		}
	}
	return nil, errors.New("LimitRange sandbox-limits has no Container maximum")
}

type bounds struct {
	Default string `json:"default"`
	Min     string `json:"min"`
	Max     string `json:"max"`
}

type profileOptions struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	CPU     bounds `json:"cpu"`
	Memory  bounds `json:"memory"`
	Storage bounds `json:"storage"`
}

func (srv *server) getProfileOptions(profile string, base *blueprint, maximum map[string]string) profileOptions {
	item := sandbox{Spec: sandboxSpec{blueprint: *base}}
	requests, limits := item.container().Resources.Requests, item.container().Resources.Limits
	return profileOptions{
		Name:    profile,
		Image:   item.container().Image,
		CPU:     bounds{limits["cpu"], requests["cpu"], maximum["cpu"]},
		Memory:  bounds{limits["memory"], requests["memory"], maximum["memory"]},
		Storage: bounds{item.storage(), minStorage, srv.maxStorage},
	}
}

func parseQuantity(text string, units map[string]int) (int, bool) {
	match := quantityRe.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	unit, ok := units[match[2]]
	number, err := strconv.Atoi(match[1])
	return number * unit, ok && err == nil
}

func (limit bounds) resolve(field, override string, units map[string]int) (string, error) {
	quantity := cmp.Or(override, limit.Default)
	value, valid := parseQuantity(quantity, units)
	low, lowOK := parseQuantity(limit.Min, units)
	high, highOK := parseQuantity(limit.Max, units)
	if !lowOK || !highOK {
		return "", fmt.Errorf("cannot read the %s bounds %q and %q", field, limit.Min, limit.Max)
	}
	if !valid || value < low || value > high {
		return "", httpError{http.StatusBadRequest, fmt.Sprintf("%s must be between %s and %s in that format, got %q", field, limit.Min, limit.Max, quantity)}
	}
	return quantity, nil
}

func (srv *server) checkImage(image string) error {
	match := imageRe.FindStringSubmatch(image)
	if match == nil {
		return httpError{http.StatusBadRequest, "image must be pinned by digest, such as ghcr.io/owner/name@sha256:<64 hex digits>"}
	}
	if !slices.Contains(srv.registries, match[1]) {
		return httpError{http.StatusBadRequest, fmt.Sprintf("image registry %q is not allowed; use %s", match[1], strings.Join(srv.registries, " or "))}
	}
	return nil
}

func (srv *server) buildSandbox(id string, request *createRequest, base *blueprint, maximum map[string]string) (*sandbox, error) {
	options := srv.getProfileOptions(request.Profile, base, maximum)
	cpu, err := options.CPU.resolve("cpu", request.CPU, cpuUnits)
	if err != nil {
		return nil, err
	}
	memory, err := options.Memory.resolve("memory", request.Memory, byteUnits)
	if err != nil {
		return nil, err
	}
	storage, err := options.Storage.resolve("storage", request.Storage, byteUnits)
	if err != nil {
		return nil, err
	}

	item := &sandbox{
		APIVersion: sandboxAPI,
		Kind:       "Sandbox",
		Metadata:   objectMeta{Name: id, Namespace: sandboxNamespace},
		Spec:       sandboxSpec{blueprint: *base, Service: true, OperatingMode: "Running"},
	}
	item.Spec.PodTemplate.Metadata.Labels[labelManagedBy] = managerName
	item.Metadata.Labels = item.Spec.PodTemplate.Metadata.Labels

	pod := &item.Spec.PodTemplate.Spec
	box := item.container()
	if request.Image != "" {
		if err := srv.checkImage(request.Image); err != nil {
			return nil, err
		}
		box.Image = request.Image
	}
	switch {
	case request.Hardware == "" || request.Hardware == "standard":
	case request.Hardware == "gpu" && srv.gpu:
		if arch := pod.NodeSelector[archLabel]; arch != "" && arch != "amd64" {
			return nil, httpError{http.StatusBadRequest, fmt.Sprintf(`hardware "gpu" needs amd64 nodes, but profile %q runs on %s`, request.Profile, arch)}
		}
		if pod.NodeSelector == nil {
			pod.NodeSelector = make(map[string]string)
		}
		pod.NodeSelector[archLabel] = "amd64"
		pod.Tolerations = append(pod.Tolerations, map[string]any{"key": gpuResource, "operator": "Exists", "effect": "NoSchedule"})
		box.Resources.Requests[gpuResource] = "1"
		box.Resources.Limits[gpuResource] = "1"
	default:
		return nil, httpError{http.StatusBadRequest, fmt.Sprintf("hardware %q is not available; use %s", request.Hardware, strings.Join(srv.hardware(), " or "))}
	}

	box.Resources.Limits["cpu"] = cpu
	box.Resources.Limits["memory"] = memory
	for _, claim := range item.Spec.VolumeClaimTemplates {
		if claim.Metadata.Name == "workspace" {
			claim.Spec.Resources.Requests["storage"] = storage
		}
	}

	if request.Profile == webProfile {
		tmp := slices.IndexFunc(pod.Volumes, func(vol volume) bool { return vol.Name == ardiaTmpVolume })
		if tmp < 0 {
			return nil, fmt.Errorf("template workspace-%s has no %s volume to keep in memory", request.Profile, ardiaTmpVolume)
		}
		pod.Volumes[tmp].EmptyDir["medium"] = "Memory"
		pod.Volumes[tmp].EmptyDir["sizeLimit"] = "512Mi"

		if request.Image == "" {
			ardia := &pod.Containers[1]
			ardia.Command = []string{"/usr/local/bin/workspace-ardia", ardiaViewerFlag}

			if request.SaveBrowser {
				claim := volumeClaimTemplate{Metadata: objectMeta{Name: ardiaProfileVolume}}
				claim.Spec.AccessModes = []string{"ReadWriteOnce"}
				claim.Spec.StorageClassName = "local-path"
				claim.Spec.Resources.Requests = map[string]string{"storage": "1Gi"}
				item.Spec.VolumeClaimTemplates = append(item.Spec.VolumeClaimTemplates, claim)
				ardia.VolumeMounts = append(ardia.VolumeMounts, volumeMount{Name: ardiaProfileVolume, MountPath: ardiaProfileDir})
			}
		}
	}

	box.Command = []string{"/bin/sh", "-euc", workspaceStart}
	box.Env = append(box.Env,
		envVar{"HTTPS_PROXY", "http://10.43.0.50:3129"},
		envVar{"NO_PROXY", "localhost,127.0.0.1,::1"},
	)
	box.Ports = []any{map[string]any{"name": "ssh", "containerPort": sshPort}}
	box.ReadinessProbe = map[string]any{"tcpSocket": map[string]any{"port": sshPort}, "periodSeconds": 1}
	box.TerminationMessagePolicy = "FallbackToLogsOnError"
	box.VolumeMounts = append(box.VolumeMounts, volumeMount{Name: configVolume, MountPath: configDir, ReadOnly: true})
	pod.Volumes = append(pod.Volumes, volume{
		Name: configVolume,
		Projected: map[string]any{"sources": []any{
			map[string]any{"secret": map[string]any{"name": id}},
			map[string]any{"downwardAPI": map[string]any{"items": []any{map[string]any{
				"path":     "authorized_keys",
				"fieldRef": map[string]any{"fieldPath": "metadata.annotations['" + annotationKeys + "']"},
			}}}},
			map[string]any{"secret": map[string]any{
				"name":  "sandbox-gateway-ca",
				"items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}},
			}},
			map[string]any{"serviceAccountToken": map[string]any{
				"audience":          "workspace-runs",
				"expirationSeconds": 600,
				"path":              "run_token",
			}},
		}},
	})
	// NOTE: sshd without root can only hand a terminal to group tty (5) as a member of it.
	pod.SecurityContext["supplementalGroups"] = []int{5}
	return item, nil
}
