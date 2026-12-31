package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	publicAddr        = ":8080"
	relayAddr         = ":8081"
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 30 * time.Second
	idleTimeout       = 60 * time.Second

	relaySecretsPath = "/api/v1/namespaces/sandbox-system/secrets" // #nosec G101 -- an API path, not a credential
	relaySecretName  = "workspace-relay"
)

var (
	userRe = regexp.MustCompile(`^[^\s,*@]+@[^\s,*@]+$`)
	toolRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,53}[a-z0-9])?$`)
)

func main() {
	srv := &server{}
	var relayAddress, usersPath string

	flag.StringVar(&srv.host, "host", "", "exact Host header of the UI and API")
	flag.StringVar(&relayAddress, "relay-address", "", "host:port where users reach the SSH relay")
	flag.StringVar(&srv.maxStorage, "max-storage", "", "largest workspace volume, such as 100Gi")
	flag.BoolVar(&srv.gpu, "gpu", false, "offer GPU nodes")
	flag.StringVar(&usersPath, "users-file", "", "file with the Tailscale logins that may own workspaces, one per line")
	flag.Func("image-registry", "registry for user-supplied images (repeatable)", func(registry string) error {
		srv.registries = append(srv.registries, registry)
		return nil
	})
	flag.Func("tool", "tool that owners may grant to workspaces (repeatable)", func(tool string) error {
		if tool == "run" || slices.Contains(gpuTools, tool) || !toolRe.MatchString(tool) {
			return fmt.Errorf("must be a lowercase DNS label other than run, and %v need --gpu instead", gpuTools)
		}
		srv.tools = append(srv.tools, tool)
		return nil
	})
	flag.Parse()

	if err := run(srv, relayAddress, usersPath); err != nil {
		log.Fatalf("workspace-access: %v", err)
	}
}

func run(srv *server, relayAddress, usersPath string) error {
	if srv.host == "" {
		return errors.New("--host is required")
	}
	users, err := os.ReadFile(usersPath) // #nosec G304 -- the path comes from the Deployment's own flag
	if err != nil {
		return fmt.Errorf("--users-file: %w", err)
	}
	srv.usersFile, srv.users = string(users), strings.Fields(string(users))
	if len(srv.users) == 0 {
		return fmt.Errorf("%s lists no users", usersPath)
	}
	for _, user := range srv.users {
		if !userRe.MatchString(user) {
			return fmt.Errorf("%s: %q is not one exact Tailscale login", usersPath, user)
		}
	}
	minimum, _ := parseQuantity(minStorage, byteUnits)
	if maximum, ok := parseQuantity(srv.maxStorage, byteUnits); !ok || maximum < minimum {
		return fmt.Errorf("--max-storage must be at least %s, got %q", minStorage, srv.maxStorage)
	}
	if srv.relayHost, srv.relayPort, err = net.SplitHostPort(relayAddress); err != nil {
		return fmt.Errorf("invalid --relay-address: %w", err)
	}
	if srv.kube, err = newKubeClient("https://kubernetes.default.svc", "/var/run/secrets/kubernetes.io/serviceaccount"); err != nil {
		return err
	}
	if srv.gateway, err = url.Parse(gatewayURL); err != nil {
		return err
	}
	srv.gatewayTransport = newGatewayTransport()
	downloads, err := os.OpenRoot(downloadsDir)
	if err != nil {
		return err
	}
	srv.downloads = downloads.FS()
	if srv.relayKey, err = ensureRelayKey(context.Background(), srv.kube); err != nil {
		return fmt.Errorf("relay host key: %w", err)
	}

	errCh := make(chan error, 2)
	go func() { errCh <- newHTTPServer(publicAddr, srv.publicHandler()).ListenAndServe() }()
	go func() { errCh <- newHTTPServer(relayAddr, srv.relayHandler()).ListenAndServe() }()
	log.Printf("workspace-access listening (public=%s relay=%s users=%d gpu=%t)", publicAddr, relayAddr, len(srv.users), srv.gpu)
	return <-errCh
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}
}

func ensureRelayKey(ctx context.Context, kube *kubeClient) (string, error) {
	var secret struct {
		Data map[string][]byte `json:"data"`
	}
	err := kube.do(ctx, http.MethodGet, relaySecretsPath+"/"+relaySecretName, nil, &secret)
	if err == nil {
		return string(secret.Data["host_key.pub"]), nil
	}
	if !isNotFound(err) {
		return "", err
	}

	privateKey, publicLine, err := generateHostKey()
	if err != nil {
		return "", err
	}
	return publicLine, kube.do(ctx, http.MethodPost, relaySecretsPath, map[string]any{
		"metadata":   objectMeta{Name: relaySecretName},
		"stringData": map[string]string{"host_key": privateKey, "host_key.pub": publicLine},
	}, nil)
}
