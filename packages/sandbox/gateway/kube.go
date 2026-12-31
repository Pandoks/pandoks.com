package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	gatewayAudience          = "sandbox-gateway"
	workspaceRunsAudience    = "workspace-runs"
	sandboxNamespace         = "sandbox"
	sandboxAPIVersion        = "agents.x-k8s.io/v1beta1"
	sandboxClaimAPIVersion   = "extensions.agents.x-k8s.io/v1beta1"
	labelParentUID           = "sandbox.pandoks.com/parent-uid"
	annotationTools          = "sandbox.pandoks.com/tools"
	annotationDeviceByTool   = "sandbox.pandoks.com/device-by-tool"
	annotationWorkspaceOwner = "sandbox.pandoks.com/workspace-owner"
	annotationSuspensionID   = "sandbox.pandoks.com/suspension-id"
	maxAPIResponseBytes      = 8 << 20
	kubeCallTimeout          = 15 * time.Second
	podsPath                 = "/api/v1/namespaces/" + sandboxNamespace + "/pods"
	sandboxesPath            = "/apis/agents.x-k8s.io/v1beta1/namespaces/" + sandboxNamespace + "/sandboxes"
	sandboxClaimsPath        = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/" + sandboxNamespace + "/sandboxclaims"
	errNotFound              = statusError(http.StatusNotFound)
)

var (
	errUnboundSandbox = httpError{http.StatusForbidden, "sandbox is not live or bound"}
	errWorkspaceGone  = httpError{http.StatusForbidden, "workspace was deleted"}

	kubeNameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
	toolNameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,53}[a-z0-9])?$`)
	runNameRe    = regexp.MustCompile(`^run-[a-z0-9]([a-z0-9-]{0,57}[a-z0-9])?$`)
	labelValueRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
)

func isValidKubeName(name string) bool {
	return kubeNameRe.MatchString(name) && !strings.Contains(name, "..")
}

func isValidToolName(name string) bool { return name != "run" && toolNameRe.MatchString(name) }

type httpError struct {
	code int
	msg  string
}

func (err httpError) Error() string { return err.msg }

// isDenied tells a conclusive refusal from a failed Kubernetes call, which is a statusError or transport error.
func isDenied(err error) bool {
	var he httpError
	return errors.As(err, &he) && he.code == http.StatusForbidden
}

type statusError int

func (code statusError) Error() string { return fmt.Sprintf("API status %d", code) }

func writeHTTPError(w http.ResponseWriter, err error) {
	var he httpError
	var maxBytesErr *http.MaxBytesError
	var pathErr *os.PathError
	var linkErr *os.LinkError
	switch {
	case errors.As(err, &he):
		http.Error(w, he.msg, he.code)
	case errors.As(err, &maxBytesErr):
		http.Error(w, "payload exceeds maximum size", http.StatusRequestEntityTooLarge)
	case errors.As(err, &pathErr) || errors.As(err, &linkErr):
		http.Error(w, "storage error", http.StatusInternalServerError)
	default:
		http.Error(w, "upstream request failed", http.StatusBadGateway)
	}
}

type apiClient struct {
	baseURL   string
	transport *http.Transport
}

func newAPIClient(baseURL string, roots *x509.CertPool) apiClient {
	dialer := &net.Dialer{}
	return apiClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", addr)
			},
		},
	}
}

func (api apiClient) request(ctx context.Context, method, path, bearer string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, api.baseURL+path, body) // #nosec G704 -- baseURL is fixed to Kubernetes/GitHub API and path segments are validated DNS names
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := api.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || output == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return statusError(resp.StatusCode)
		}
		return nil
	}
	return json.UnmarshalRead(io.LimitReader(resp.Body, maxAPIResponseBytes), output)
}

type ownerReference struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Controller bool   `json:"controller"`
}

type objectMeta struct {
	Name              string            `json:"name"`
	UID               string            `json:"uid"`
	DeletionTimestamp string            `json:"deletionTimestamp"`
	Labels            map[string]string `json:"labels"`
	Annotations       map[string]string `json:"annotations"`
	Owners            []ownerReference  `json:"ownerReferences"`
}

type statusCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type sandboxClaim struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		WarmPoolRef struct {
			Name string `json:"name"`
		} `json:"warmPoolRef"`
		Lifecycle struct {
			ShutdownTime string `json:"shutdownTime"`
		} `json:"lifecycle"`
	} `json:"spec"`
	Status struct {
		Sandbox struct {
			Name string `json:"name"`
		} `json:"sandbox"`
		Conditions []statusCondition `json:"conditions"`
	} `json:"status"`
}

func (claim *sandboxClaim) isAgent() bool {
	pool := claim.Spec.WarmPoolRef.Name
	return (pool == "sandbox" || pool == "sandbox-run") &&
		claim.Metadata.Labels[labelParentUID] == "" &&
		!slices.ContainsFunc(claim.Metadata.Owners, func(ref ownerReference) bool {
			return ref.Kind == "SandboxClaim"
		})
}

func (claim *sandboxClaim) workerParent() (ownerReference, string, bool) {
	tool, ok := strings.CutPrefix(claim.Spec.WarmPoolRef.Name, "sandbox-")
	parentUID := claim.Metadata.Labels[labelParentUID]
	if !ok || !isValidToolName(tool) || !runNameRe.MatchString(claim.Metadata.Name) || parentUID == "" {
		return ownerReference{}, "", false
	}
	var matched ownerReference
	for _, ref := range claim.Metadata.Owners {
		if ref.Kind != "SandboxClaim" && ref.Kind != "Sandbox" {
			continue
		}
		if matched.UID != "" || ref.Controller || ref.UID != parentUID || !isValidKubeName(ref.Name) ||
			(ref.Kind == "SandboxClaim" && ref.APIVersion != "" && ref.APIVersion != sandboxClaimAPIVersion) ||
			(ref.Kind == "Sandbox" && ref.APIVersion != sandboxAPIVersion) {
			return ownerReference{}, "", false
		}
		matched = ref
	}
	return matched, tool, matched.UID != ""
}

type workspaceSandbox struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		OperatingMode string `json:"operatingMode"`
	} `json:"spec"`
}

type kubeClient struct {
	api     apiClient
	secrets fs.FS
}

func newKubeClient(secrets fs.FS) (*kubeClient, error) {
	ca, err := fs.ReadFile(secrets, "kubernetes.io/serviceaccount/ca.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot load Kubernetes CA")
	}
	return &kubeClient{
		api:     newAPIClient("https://kubernetes.default.svc", roots),
		secrets: secrets,
	}, nil
}

func (kube *kubeClient) do(ctx context.Context, method, path string, input, output any) error {
	ctx, cancel := context.WithTimeout(ctx, kubeCallTimeout)
	defer cancel()
	token, err := fs.ReadFile(kube.secrets, "kubernetes.io/serviceaccount/token")
	credential := strings.TrimSpace(string(token))
	if err != nil || credential == "" {
		return httpError{http.StatusInternalServerError, "cannot load gateway credentials"}
	}
	return kube.api.request(ctx, method, path, credential, input, output)
}

func (kube *kubeClient) authenticate(ctx context.Context, r *http.Request) (*sandboxClaim, error) {
	podName, podUID, err := kube.authenticatePod(ctx, r, gatewayAudience)
	if err != nil {
		return nil, err
	}
	return kube.resolveClaim(ctx, podName, podUID)
}

func (kube *kubeClient) authenticatePod(ctx context.Context, r *http.Request, audience string) (podName, podUID string, err error) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(bearer) == "" || !utf8.ValidString(bearer) {
		return "", "", httpError{http.StatusUnauthorized, "missing sandbox token"}
	}

	review := map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "TokenReview",
		"spec":       map[string]any{"token": bearer, "audiences": []string{audience}},
	}
	var result struct {
		Status struct {
			Authenticated bool     `json:"authenticated"`
			Audiences     []string `json:"audiences"`
			User          struct {
				Username string              `json:"username"`
				Extra    map[string][]string `json:"extra"`
			} `json:"user"`
		} `json:"status"`
	}
	if err := kube.do(ctx, http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews", review, &result); err != nil {
		return "", "", err
	}

	status := result.Status
	names := status.User.Extra["authentication.kubernetes.io/pod-name"]
	uids := status.User.Extra["authentication.kubernetes.io/pod-uid"]
	if !status.Authenticated || !slices.Contains(status.Audiences, audience) ||
		!strings.HasPrefix(status.User.Username, "system:serviceaccount:"+sandboxNamespace+":") ||
		len(names) != 1 || !isValidKubeName(names[0]) || len(uids) != 1 || uids[0] == "" {
		return "", "", httpError{http.StatusUnauthorized, "invalid sandbox identity"}
	}
	return names[0], uids[0], nil
}

func (kube *kubeClient) getController(ctx context.Context, path, name, uid, kind, group string) (ownerReference, error) {
	var obj struct {
		Metadata objectMeta `json:"metadata"`
	}
	if err := kube.do(ctx, http.MethodGet, path+"/"+name, nil, &obj); err != nil {
		if errors.Is(err, errNotFound) {
			return ownerReference{}, errUnboundSandbox
		}
		return ownerReference{}, err
	}
	if obj.Metadata.UID != uid || obj.Metadata.DeletionTimestamp != "" {
		return ownerReference{}, errUnboundSandbox
	}
	idx := slices.IndexFunc(obj.Metadata.Owners, func(ref ownerReference) bool {
		return ref.Controller && ref.Kind == kind &&
			(ref.APIVersion == "" || strings.HasPrefix(ref.APIVersion, group))
	})
	if idx < 0 {
		return ownerReference{}, errUnboundSandbox
	}
	ref := obj.Metadata.Owners[idx]
	if ref.UID == "" || !isValidKubeName(ref.Name) {
		return ownerReference{}, errUnboundSandbox
	}
	return ref, nil
}

func (kube *kubeClient) resolveClaim(ctx context.Context, podName, podUID string) (*sandboxClaim, error) {
	sandboxRef, err := kube.getController(ctx, podsPath, podName, podUID, "Sandbox", "agents.x-k8s.io/")
	if err != nil {
		return nil, err
	}
	claimRef, err := kube.getController(ctx, sandboxesPath, sandboxRef.Name, sandboxRef.UID, "SandboxClaim", "extensions.agents.x-k8s.io/")
	if err != nil {
		return nil, err
	}

	claim, err := kube.getClaim(ctx, claimRef.Name)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return nil, errUnboundSandbox
		}
		return nil, err
	}
	if claim.Metadata.UID != claimRef.UID || claim.Metadata.DeletionTimestamp != "" ||
		(claim.Status.Sandbox.Name != "" && claim.Status.Sandbox.Name != sandboxRef.Name) {
		return nil, errUnboundSandbox
	}
	return claim, nil
}

func (kube *kubeClient) getWorkspace(ctx context.Context, name, uid string) (*workspaceSandbox, error) {
	var workspace workspaceSandbox
	if err := kube.do(ctx, http.MethodGet, sandboxesPath+"/"+name, nil, &workspace); err != nil {
		if errors.Is(err, errNotFound) {
			return nil, errWorkspaceGone
		}
		return nil, err
	}
	meta := workspace.Metadata
	if meta.UID != uid || meta.DeletionTimestamp != "" {
		return nil, errWorkspaceGone
	}
	if len(meta.Owners) != 0 ||
		meta.Labels["app.kubernetes.io/name"] != "workspace" ||
		meta.Labels["app.kubernetes.io/managed-by"] != "workspace-access" ||
		meta.Annotations[annotationWorkspaceOwner] == "" || workspace.Spec.OperatingMode != "Running" {
		return nil, errUnboundSandbox
	}
	return &workspace, nil
}

func (kube *kubeClient) getClaim(ctx context.Context, name string) (*sandboxClaim, error) {
	var claim sandboxClaim
	err := kube.do(ctx, http.MethodGet, sandboxClaimsPath+"/"+name, nil, &claim)
	return &claim, err
}

func (kube *kubeClient) listClaims(ctx context.Context, labelSelector string) ([]sandboxClaim, error) {
	var list struct {
		Items []sandboxClaim `json:"items"`
	}
	err := kube.do(ctx, http.MethodGet, sandboxClaimsPath+"?labelSelector="+url.QueryEscape(labelSelector), nil, &list)
	return list.Items, err
}
