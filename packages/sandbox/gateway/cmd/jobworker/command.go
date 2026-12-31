package main

import (
	"archive/tar"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"strings"
	"syscall"
	"time"
)

const (
	statusUnusable   = 125 // the archive, the output or a transfer, as docker run reports its own failures
	statusCannotRun  = 126
	statusNotFound   = 127
	outputDrainDelay = 2 * time.Second
)

type tailBuffer struct{ data []byte }

func (tail *tailBuffer) Write(chunk []byte) (int, error) {
	tail.data = append(tail.data, chunk...)
	tail.data = tail.data[max(0, len(tail.data)-maxLogBytes):]
	return len(chunk), nil
}

// runCommand reports a failed job instead of failing, because publish only starts after this container succeeds.
func (p pod) runCommand() error {
	var tail tailBuffer
	status := p.runJob(&tail)
	return os.WriteFile(p.path(reportFile), fmt.Appendf(nil, "%d\n%s", status, tail.data), 0o600)
}

func (p pod) runJob(tail *tailBuffer) int {
	argv, err := p.unpack()
	if err != nil {
		_, _ = fmt.Fprintf(tail, "jobworker: invalid job archive: %v\n", err)
		return statusUnusable
	}

	cmd := exec.Command(argv[0], argv[1:]...) // #nosec G204 -- this container exists to run the owner's command, without a shell or credentials
	cmd.Dir = p.path("workspace", projectDir)
	cmd.Env = append(os.Environ(), "RUN_OUTPUT="+p.path("workspace", outputFile))
	cmd.Stdout, cmd.Stderr = tail, tail
	// A background process can hold the pipe open after the command itself exits.
	cmd.WaitDelay = outputDrainDelay
	err = cmd.Run()
	if cmd.ProcessState == nil {
		_, _ = fmt.Fprintf(tail, "jobworker: %v\n", err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return statusNotFound
		}
		return statusCannotRun
	}
	if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signaled() {
		return 128 + int(status.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

func (p pod) unpack() ([]string, error) {
	archive, err := os.Open(p.path(archiveFile))
	if err != nil {
		return nil, err
	}
	defer func() { _ = archive.Close() }()
	workspace, err := os.OpenRoot(p.path("workspace"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = workspace.Close() }()
	if err := workspace.Mkdir(projectDir, 0o755); err != nil {
		return nil, err
	}

	entries := tar.NewReader(archive)
	header, err := entries.Next()
	if err != nil {
		return nil, err
	}
	if header.Name != "job.json" || header.Typeflag != tar.TypeReg {
		return nil, errors.New("the first entry must be the regular file job.json")
	}
	var job struct {
		Argv []string `json:"argv"`
	}
	if err := json.UnmarshalRead(entries, &job, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("job.json: %w", err)
	}
	if len(job.Argv) == 0 || job.Argv[0] == "" {
		return nil, errors.New("job.json: argv must name a program")
	}

	for remaining := int64(maxFileBytes); ; remaining -= header.Size {
		header, err = entries.Next()
		if errors.Is(err, io.EOF) {
			return job.Argv, nil
		}
		if err != nil {
			return nil, err
		}
		// A sparse entry can claim far more than the archive holds.
		if header.Size > remaining {
			return nil, errors.New("the files are larger than 256 MiB")
		}
		if err := unpackEntry(workspace, header, entries); err != nil {
			return nil, fmt.Errorf("%q: %w", header.Name, err)
		}
	}
}

func unpackEntry(workspace *os.Root, header *tar.Header, content io.Reader) error {
	name := strings.TrimSuffix(header.Name, "/")
	if !fs.ValidPath(name) || (name != "files" && !strings.HasPrefix(name, "files/")) {
		return errors.New("must be a clean relative path under files/")
	}
	target := projectDir + strings.TrimPrefix(name, "files")
	switch header.Typeflag {
	case tar.TypeDir:
		return workspace.MkdirAll(target, 0o755)
	case tar.TypeReg:
	default:
		return errors.New("not a regular file or directory")
	}

	if err := workspace.MkdirAll(path.Dir(target), 0o755); err != nil {
		return err
	}
	executable := header.FileInfo().Mode() & 0o111
	file, err := workspace.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644|executable)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, content)
	return errors.Join(err, file.Close())
}
