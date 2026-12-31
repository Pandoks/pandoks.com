package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
)

const usageText = `Usage:
  workspace-runner                        Run jobs with the saved pairing
  workspace-runner run [--config PATH]    Same, for services and other config files (not on Windows)
  workspace-runner pair --server URL --name NAME [--video-image ID] [--blender-image ID] [--coding-image ID] [options]

Run "workspace-runner <pair|run> --help" for all options.
`

func main() {
	log.SetPrefix("workspace-runner: ")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	command, args := "run", os.Args[1:]
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}

	cancelSignals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// NOTE: Windows sends SIGTERM when the console closes and kills the process seconds later, so jobs cannot finish there.
	if command == "run" && runtime.GOOS != "windows" {
		cancelSignals = cancelSignals[:1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), cancelSignals...)
	defer stop()
	var err error
	switch command {
	case "run":
		err = runCommand(ctx, args)
	case "pair":
		err = pairCommand(ctx, args)
	case "help", "-h", "-help", "--help":
		fmt.Print(usageText)
	default:
		fmt.Fprintf(os.Stderr, "workspace-runner: unknown command %q\n\n%s", command, usageText)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "workspace-runner: %v\n", err)
		os.Exit(1)
	}
}

func runCommand(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("run", flag.ExitOnError)
	path := flags.String("config", defaultConfigPath(), "file with the saved pairing, not supported on Windows")
	if err := parseFlags(flags, args); err != nil {
		return err
	}

	cfg, err := loadConfig(*path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("this computer is not paired (no %s)\nOpen My devices in the workspace portal and run the pairing command it shows, then start workspace-runner again", *path)
	}
	if err != nil {
		return err
	}
	accepting, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	docker, err := findDocker(accepting)
	if err != nil {
		return err
	}
	r := newRunner(cfg, docker, filepath.Dir(*path))
	if err := r.checkOutputDir(); err != nil {
		return err
	}
	if err := docker.checkContainers(accepting, cfg); err != nil {
		return err
	}

	log.Printf("%s is ready for %q from %s, running up to %s; press Ctrl-C to stop", cfg.ID, cfg.tools(), cfg.Server, cfg.limits())
	err = r.poll(ctx, accepting)
	if status, ok := errors.AsType[statusError](err); ok && status.code == http.StatusForbidden {
		return fmt.Errorf("the server refused this device: %w\nIf you revoked it, delete %s and pair again", err, *path)
	}
	return err
}

func pairCommand(ctx context.Context, args []string) (err error) {
	cfg := &config{Secret: newSecret()}
	flags := flag.NewFlagSet("pair", flag.ExitOnError)
	path := flags.String("config", defaultConfigPath(), "file to save the pairing in, not supported on Windows")
	name := flags.String("name", "", "device name, a lowercase DNS label of at most 32 characters")
	flags.StringVar(&cfg.Server, "server", "", "portal URL, https://HOST or "+localServer)
	flags.StringVar(&cfg.LocalLogin, "local-login", "", "Tailscale login to act as, only with "+localServer)
	flags.StringVar(&cfg.VideoImage, "video-image", "", "local workspace-video image ID (sha256:...), offers video-frame")
	flags.StringVar(&cfg.BlenderImage, "blender-image", "", "local sandbox-blender image ID (sha256:...), offers blender")
	flags.StringVar(&cfg.CodingImage, "coding-image", "", "local workspace-coding image ID (sha256:...), offers js-check")
	flags.BoolVar(&cfg.GPU, "gpu", false, "also offer blender-gpu on this computer's NVIDIA GPUs, after a test render")
	flags.IntVar(&cfg.Slots, "slots", 1, fmt.Sprintf("jobs to run at once, 1 to %d, each with up to 2 CPUs and 4 GiB of memory", maxSlots))
	flags.StringVar(&cfg.Runtime, "runtime", "", "container runtime, runsc (gVisor) or empty for Docker's default")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if !deviceNameRe.MatchString(*name) {
		return errors.New("--name must be a lowercase DNS label of at most 32 characters")
	}
	if err := cfg.validate(); err != nil {
		return err
	}

	file, err := createConfig(*path)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already holds a pairing; start workspace-runner to use it, or revoke the device in My devices and delete the file to pair again", *path)
	}
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		err = errors.Join(err, os.Remove(file.Name()))
	}()

	docker, err := findDocker(ctx)
	if err != nil {
		return err
	}
	if err := docker.checkContainers(ctx, cfg); err != nil {
		return err
	}
	if cfg.ID, err = newRunner(cfg, docker, filepath.Dir(*path)).register(ctx, *name); err != nil {
		return fmt.Errorf("pair with %s: %w", cfg.Server, err)
	}
	if err := cfg.save(file, *path); err != nil {
		return fmt.Errorf("save pairing, so revoke %s in My devices: %w", cfg.ID, err)
	}

	fmt.Printf("Paired %s as %s for %q, running up to %s.\nSaved to %s\nStart workspace-runner, then choose %s for a workspace's tools in the portal.\n", *name, cfg.ID, cfg.tools(), cfg.limits(), *path, *name)
	return nil
}

func parseFlags(flags *flag.FlagSet, args []string) error {
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	return nil
}
