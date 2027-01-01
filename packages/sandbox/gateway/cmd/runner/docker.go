package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	dockerTimeout   = time.Minute
	gpuCheckTimeout = 5 * time.Minute
	slotInterval    = time.Second
	maxStderrBytes  = 4 << 10

	gpuCheck = "blender-gpu check" // never offered to the server

	containerScript = `set -eu
cat > /workspace/input
"$@" >&2
[ ! -L /workspace/output-0001 ]
[ -f /workspace/output-0001 ]
exec cat /workspace/output-0001`

	jsCheckScript = `/usr/local/bin/node --input-type=module --check < /workspace/input > /tmp/errors 2>&1
status=$?
case "${status}" in
  0) echo 'Valid ES module syntax.' ;;
  1) echo 'Invalid ES module syntax:' && cat /tmp/errors ;;
  *) cat /tmp/errors >&2 && exit "${status}" ;;
esac > /workspace/output-0001`

	gpuCheckScene = `import bpy
bpy.context.scene.cycles.samples = 1
bpy.context.scene.render.resolution_percentage = 5`
)

var (
	errSlotsFull  = errors.New("all slots are occupied")
	containerIDRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	localPipeRe   = regexp.MustCompile(`^npipe:////\./pipe/[^/\\]+$`)
)

// NOTE: format_whitelist keeps out playlist demuxers (hls, concat, dash), which can open other local files.
var ffmpegCommand = []string{
	"ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-abort_on", "empty_output",
	"-protocol_whitelist", "file", "-format_whitelist", "mov,matroska,avi,mpegts", "-threads", "2",
	"-i", "/workspace/input", "-map", "0:V:0", "-frames:v", "1", "-c:v", "png", "-f", "image2pipe",
	"/workspace/output-0001",
}

func blenderCommand(device string, scene ...string) []string {
	command := []string{"blender", "--background", "--factory-startup", "--disable-autoexec", "--threads", "2"}
	command = append(command, scene...)
	return append(command,
		"--engine", "CYCLES", "--render-format", "PNG", "--use-extension", "0",
		"--render-output", "/workspace/output-####", "--render-frame", "1", "--", "--cycles-device", device,
	)
}

type docker struct{ path, host string }

// findDocker pins the CLI and daemon, so that switching Docker contexts cannot move or strand a job.
func findDocker(ctx context.Context) (docker, error) {
	name := "docker"
	if runtime.GOOS == "windows" {
		name = "docker.exe"
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return docker{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	endpoint, err := exec.CommandContext(ctx, path, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output() // #nosec G204 -- fixed arguments to the docker CLI on PATH
	if err != nil {
		// NOTE: stderr is left out because it can repeat credentials from DOCKER_HOST.
		return docker{}, fmt.Errorf("docker context inspect: %w; check DOCKER_HOST, DOCKER_CONTEXT and docker context ls", err)
	}
	host, err := localEndpoint(strings.TrimSpace(string(endpoint)))
	return docker{path, host}, err
}

func localEndpoint(endpoint string) (string, error) {
	if localPipeRe.MatchString(endpoint) {
		return endpoint, nil
	}
	path, isUnix := strings.CutPrefix(endpoint, "unix://")
	if !isUnix || !filepath.IsAbs(path) {
		return "", errors.New("docker must use a local unix:// or npipe:// endpoint; check DOCKER_HOST, DOCKER_CONTEXT and docker context ls")
	}
	// Docker engines switch by repointing /var/run/docker.sock.
	socket, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("docker is not running: %w", err)
	}
	return "unix://" + socket, nil
}

func (d docker) command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, d.path, append([]string{"--host", d.host}, args...)...) // #nosec G204 -- fixed flags, validated config values and container IDs from Docker
}

func (cfg *config) createArgs(tool string) []string {
	args := []string{
		"create", "--rm", "--interactive", "--pull", "never",
		"--network", "none", "--log-driver", "none", "--read-only", "--user", "1000:1000",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--cpus", "2", "--memory", "4g", "--memory-swap", "4g", "--pids-limit", "512",
		"--tmpfs", "/workspace:size=1g,mode=1777", "--tmpfs", "/tmp:size=512m,mode=1777",
		"--tmpfs", "/home/sandbox:size=256m,mode=1777",
	}
	if cfg.Runtime != "" {
		args = append(args, "--runtime", cfg.Runtime)
	}

	image, command := cfg.BlenderImage, blenderCommand("CPU", "/workspace/input")
	switch tool {
	case "js-check":
		image, command = cfg.CodingImage, []string{"/bin/sh", "-c", jsCheckScript}
	case "video-frame":
		image, command = cfg.VideoImage, ffmpegCommand
	case "blender-gpu":
		command = blenderCommand("CUDA", "/workspace/input")
		args = append(args, "--gpus", "all")
	case gpuCheck:
		command = blenderCommand("CUDA", "--python-exit-code", "1", "--python-expr", gpuCheckScene)
		args = append(args, "--gpus", "all")
	}

	// NOTE: env -i drops proxy credentials that the Docker CLI copies from its config into every container.
	args = append(args, "--entrypoint", "/usr/bin/env", image,
		"-i", "HOME=/home/sandbox", "PATH=/usr/local/bin:/usr/bin:/bin",
		"timeout", "--signal=KILL", strconv.Itoa(int(jobTimeout.Seconds())),
		"/bin/sh", "-c", containerScript, "sh")
	return append(args, command...)
}

func (d docker) checkContainers(ctx context.Context, cfg *config) error {
	for _, tool := range cfg.tools() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if tool == "blender-gpu" {
			if err := d.checkGPU(ctx, cfg); err != nil {
				return fmt.Errorf("%s cannot render with CUDA here: %w", tool, err)
			}
			continue
		}
		container, err := d.createContainer(ctx, cfg, tool)
		if err != nil {
			return fmt.Errorf("%s cannot run here: %w", tool, err)
		}
		if err := d.removeContainer(ctx, container); err != nil {
			return err
		}
	}
	return nil
}

// checkGPU renders Blender's default scene, because Docker can grant a GPU that Blender cannot use.
func (d docker) checkGPU(ctx context.Context, cfg *config) error {
	container, err := d.createContainer(ctx, cfg, gpuCheck)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, gpuCheckTimeout)
	defer cancel()
	_, err = d.runContainer(ctx, container, gpuCheck, http.NoBody, io.Discard)
	return err
}

// Count containers across processes, including those left by a crashed runner.
func (d docker) checkSlots(ctx context.Context, cfg *config, maxOccupied int) error {
	output, err := d.query(ctx, "ps", "--all", "--filter", "name="+cfg.containerName(""), "--format", "{{.Names}}")
	if err != nil {
		return err
	}
	if names := strings.Fields(string(output)); len(names) > maxOccupied {
		return fmt.Errorf("%w by containers %q", errSlotsFull, names)
	}
	return nil
}

// createContainer waits for a free slot.
func (d docker) createContainer(ctx context.Context, cfg *config, tool string) (string, error) {
	separateGPU := cfg.GPU && cfg.Slots > 1
	gpu := separateGPU && (tool == "blender-gpu" || tool == gpuCheck)
	for waiting := false; ; waiting = true {
		if waiting {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(slotInterval):
			}
			if separateGPU {
				if err := d.checkSlots(ctx, cfg, cfg.Slots-1); errors.Is(err, errSlotsFull) {
					continue
				} else if err != nil {
					return "", err
				}
			}
		}

		var taken error
		for slot := cfg.Slots; slot > 0; slot-- {
			suffix := strconv.Itoa(slot)
			if gpu {
				suffix = "gpu"
			}
			container, err := d.createNamed(ctx, cfg, tool, cfg.containerName(suffix))
			// The GPU name enforces exclusivity but must still count towards the shared limit.
			if err == nil && separateGPU {
				if taken = d.checkSlots(ctx, cfg, cfg.Slots); taken != nil {
					if cleanup := d.removeContainer(ctx, container); cleanup != nil || !errors.Is(taken, errSlotsFull) {
						return "", errors.Join(taken, cleanup)
					}
					break
				}
			}
			if err == nil {
				return container, nil
			}
			if !strings.Contains(err.Error(), "is already in use") {
				return "", err
			}
			taken = err
			if gpu {
				break
			}
		}
		if !waiting {
			log.Printf("%s waits for a slot: %v", tool, taken)
		}
	}
}

func (d docker) createNamed(ctx context.Context, cfg *config, tool, name string) (string, error) {
	label := "workspace-runner.create=" + rand.Text()
	output, err := d.output(ctx, slices.Insert(cfg.createArgs(tool), 1, "--name", name, "--label", label)...)
	container := strings.TrimSpace(string(output))
	if err == nil && containerIDRe.MatchString(container) {
		return container, nil
	}
	if err == nil {
		err = fmt.Errorf("docker create returned an invalid container ID %q", container)
	} else if strings.Contains(err.Error(), "is already in use") {
		return "", err
	}

	// A lost reply can leave a container behind. The slot name alone might now belong to another job.
	found, lookupErr := d.output(ctx, "ps", "--all", "--quiet", "--no-trunc", "--filter", "label="+label)
	if id := strings.TrimSpace(string(found)); lookupErr == nil && containerIDRe.MatchString(id) {
		return "", errors.Join(err, d.removeContainer(ctx, id))
	}
	return "", errors.Join(err, lookupErr)
}

func (d docker) removeContainer(ctx context.Context, container string) error {
	_, err := d.output(ctx, "rm", "--force", "--volumes", container)
	return err
}

// output outlives a canceled ctx, so that a job never loses track of a container it created.
func (d docker) output(ctx context.Context, args ...string) ([]byte, error) {
	return d.query(context.WithoutCancel(ctx), args...)
}

func (d docker) query(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	output, err := d.command(ctx, args...).Output()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("docker %s: %w: %s", args[0], err, bytes.TrimSpace(exitErr.Stderr))
	}
	return output, err
}

// runContainer returns the size of the output, which is only complete without an error, and removes the container.
func (d docker) runContainer(ctx context.Context, container, tool string, body io.ReadCloser, output io.Writer) (size int64, err error) {
	defer func() {
		// NOTE: a successful start returns once --rm has removed the container, and removing it again can fail.
		if err != nil {
			err = errors.Join(err, d.removeContainer(ctx, container))
		}
	}()

	input := bufio.NewReader(http.MaxBytesReader(nil, body, maxFileBytes))
	if tool == "blender" || tool == "blender-gpu" {
		magic, err := input.Peek(7)
		if !isBlend(magic) {
			return 0, errors.Join(errors.New("input is not a .blend file"), err)
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := d.command(ctx, "start", "--attach", "--interactive", container)
	cmd.WaitDelay = 10 * time.Second
	cmd.Stdin = input
	stderr := &tailBuffer{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}

	size, err = io.Copy(output, http.MaxBytesReader(nil, stdout, maxFileBytes))
	if err != nil {
		cancel()
	}
	if err := errors.Join(err, cmd.Wait()); err != nil {
		return 0, fmt.Errorf("container failed: %w (stderr %q)", err, stderr.data)
	}
	return size, nil
}

func isBlend(magic []byte) bool {
	return slices.ContainsFunc([]string{"BLENDER", "\x28\xb5\x2f\xfd", "\x1f\x8b"}, func(prefix string) bool {
		return bytes.HasPrefix(magic, []byte(prefix))
	})
}

type tailBuffer struct{ data []byte }

func (tail *tailBuffer) Write(chunk []byte) (int, error) {
	tail.data = append(tail.data, chunk...)
	tail.data = tail.data[max(0, len(tail.data)-maxStderrBytes):]
	return len(chunk), nil
}
