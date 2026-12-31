package main

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

const (
	localServer = "http://localhost:18080"
	maxSlots    = 4
)

var (
	deviceNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	deviceIDRe   = regexp.MustCompile(`^dev-[a-z0-9]{16}$`)
	secretRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	imageRe      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	loginRe      = regexp.MustCompile(`^[^\s,*@]+@[^\s,*@]+$`)
)

type config struct {
	Server       string `json:"server"`
	LocalLogin   string `json:"localLogin,omitzero"`
	ID           string `json:"id"`
	Secret       string `json:"secret"`
	VideoImage   string `json:"videoImage,omitzero"`
	BlenderImage string `json:"blenderImage,omitzero"`
	CodingImage  string `json:"codingImage,omitzero"`
	GPU          bool   `json:"gpu,omitzero"`
	Runtime      string `json:"runtime,omitzero"`
	Slots        int    `json:"slots"`
}

func newSecret() string {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return hex.EncodeToString(secret)
}

func defaultConfigPath() string {
	userDir := os.UserConfigDir
	if runtime.GOOS == "windows" {
		userDir = os.UserCacheDir // %LocalAppData%, which does not roam to other computers
	}
	dir, err := userDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "workspace-runner", "config.json")
}

func checkConfigPath(path string) error {
	if path == "" {
		return errors.New("this user has no config directory; pass --config, or set %LocalAppData% on Windows")
	}
	// NOTE: Windows ignores mode 0600; only the per-user directory's inherited access keeps the secret private.
	if runtime.GOOS == "windows" && path != defaultConfigPath() {
		return fmt.Errorf("--config is not supported on Windows; the pairing is always in %s", defaultConfigPath())
	}
	return nil
}

func createConfig(path string) (*os.File, error) {
	if err := checkConfigPath(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil, cmp.Or(err, fs.ErrExist)
	}
	return os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
}

func loadConfig(path string) (*config, error) {
	if err := checkConfigPath(path); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s holds the device secret but other users can access it; run chmod 600 on it", path)
	}

	data, err := os.ReadFile(path) // #nosec G304 -- the device owner chooses the path
	if err != nil {
		return nil, err
	}
	cfg := &config{Slots: 1}
	if err := json.Unmarshal(data, cfg, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("%s is not a valid pairing; delete it and pair again: %w", path, err)
	}
	if !deviceIDRe.MatchString(cfg.ID) || !secretRe.MatchString(cfg.Secret) {
		return nil, fmt.Errorf("%s has no valid device ID and secret; delete it and pair again", path)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// save links the finished file into place, which fails if path already holds a pairing.
func (cfg *config) save(file *os.File, path string) error {
	if err := errors.Join(json.MarshalWrite(file, cfg), file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Link(file.Name(), path)
}

func (cfg *config) validate() error {
	cfg.Server = strings.TrimSuffix(cfg.Server, "/")
	server, err := url.Parse(cfg.Server)
	isLocal := cfg.Server == localServer
	switch {
	case err != nil || server.Hostname() == "" || cfg.Server != server.Scheme+"://"+server.Host || (server.Scheme != "https" && !isLocal):
		return fmt.Errorf("--server must be https://HOST or %s, without a path, query or credentials", localServer)
	case isLocal && !loginRe.MatchString(cfg.LocalLogin):
		return fmt.Errorf("--local-login must be one Tailscale login, such as alice@example.com, with %s", localServer)
	case !isLocal && cfg.LocalLogin != "":
		return fmt.Errorf("--local-login only works with %s; elsewhere Tailscale identifies you", localServer)
	case cfg.VideoImage == "" && cfg.BlenderImage == "" && cfg.CodingImage == "":
		return errors.New("--video-image, --blender-image or --coding-image is required")
	case cfg.VideoImage != "" && !imageRe.MatchString(cfg.VideoImage), cfg.BlenderImage != "" && !imageRe.MatchString(cfg.BlenderImage),
		cfg.CodingImage != "" && !imageRe.MatchString(cfg.CodingImage):
		return errors.New("images must be local image IDs, sha256: and 64 lowercase hex digits")
	case cfg.GPU && cfg.BlenderImage == "":
		return errors.New("--gpu needs --blender-image")
	case cfg.GPU && runtime.GOOS == "darwin":
		return errors.New("--gpu needs an NVIDIA GPU, which Docker cannot reach on macOS")
	case cfg.Runtime != "" && cfg.Runtime != "runsc":
		return errors.New("--runtime must be runsc or left out")
	case cfg.Slots < 1 || cfg.Slots > maxSlots:
		return fmt.Errorf("--slots must be between 1 and %d", maxSlots)
	}
	return nil
}

// containerName is unique in Docker, so a slot stays taken across runner processes until its container is gone.
func (cfg *config) containerName(slot string) string {
	return "workspace-runner-" + cmp.Or(cfg.ID, "pairing") + "-" + slot
}

func (cfg *config) limits() string {
	return fmt.Sprintf("%d job(s) at once with 2 CPUs and 4 GiB of memory each", cfg.Slots)
}

func (cfg *config) tools() []string {
	var tools []string
	if cfg.VideoImage != "" {
		tools = append(tools, "video-frame")
	}
	if cfg.BlenderImage != "" {
		tools = append(tools, "blender")
	}
	if cfg.GPU {
		tools = append(tools, "blender-gpu")
	}
	if cfg.CodingImage != "" {
		tools = append(tools, "js-check")
	}
	return tools
}
