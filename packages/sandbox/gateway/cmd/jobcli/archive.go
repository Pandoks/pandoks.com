package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const maxInputBytes = 256 << 20

var errInputTooLarge = errors.New("the input is larger than 256 MiB")

// archive holds no times or owners, so identical files give the identical bytes that repeating a key needs.
type archive struct {
	tar   *tar.Writer
	names map[string]bool
	bytes int64
}

func newArchive(target io.Writer, argv []string) (*archive, error) {
	job, err := json.Marshal(map[string][]string{"argv": argv})
	if err != nil {
		return nil, errors.New("the program and its arguments must be valid UTF-8")
	}
	input := &archive{tar: tar.NewWriter(target), names: map[string]bool{}}
	return input, input.add("job.json", false, int64(len(job)), bytes.NewReader(job))
}

func writeCommandInput(ctx context.Context, target io.Writer, argv []string, revision string, files []string) error {
	input, err := newArchive(target, argv)
	if err != nil {
		return err
	}
	if revision != "" {
		if err := input.addCommit(ctx, revision); err != nil {
			return err
		}
	}
	var prefix string
	if revision != "" && len(files) > 0 {
		output, err := gitCommand(ctx, "rev-parse", "--show-prefix").Output()
		if err != nil {
			return fmt.Errorf("find the current directory in the repository: %w", err)
		}
		prefix = strings.TrimSuffix(string(output), "\n")
	}

	root, err := os.OpenRoot(".")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := input.addFile(root, prefix, file); err != nil {
			return fmt.Errorf("--file %q: %w", file, err)
		}
	}
	return input.tar.Close()
}

func (a *archive) add(name string, executable bool, size int64, content io.Reader) error {
	if a.names[name] {
		return errors.New("this file is already included")
	}
	a.names[name] = true
	if a.bytes += size; a.bytes > maxInputBytes {
		return errInputTooLarge
	}

	mode := int64(0o644)
	if executable {
		mode = 0o755
	}
	if err := a.tar.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: size}); err != nil {
		return err
	}
	written, err := io.Copy(a.tar, content)
	if err == nil && written != size {
		err = io.ErrUnexpectedEOF
	}
	return err
}

func (a *archive) addProjectFile(name string, executable bool, size int64, content io.Reader) error {
	isGit := func(element string) bool { return strings.EqualFold(element, ".git") }
	if !fs.ValidPath(name) || slices.ContainsFunc(strings.Split(name, "/"), isGit) {
		return errors.New("paths must be valid UTF-8, stay inside the project and not be in .git")
	}
	return a.add("files/"+name, executable, size, content)
}

func (a *archive) addFile(root *os.Root, prefix, file string) error {
	if !filepath.IsLocal(file) {
		return errors.New("must be a relative path inside the current directory")
	}
	name := filepath.ToSlash(filepath.Clean(file))
	for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%q is a symbolic link or not a directory", parent)
		}
	}
	found, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !found.Mode().IsRegular() {
		return errors.New("not a regular file")
	}

	content, err := root.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	opened, err := content.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(found, opened) {
		return errors.New("changed while it was read")
	}
	return a.addProjectFile(prefix+name, opened.Mode()&0o111 != 0, opened.Size(), content)
}

type committedFile struct {
	name       string
	executable bool
}

// addCommit reads stored blobs, since git archive and checkouts run configured filters and apply attributes.
func (a *archive) addCommit(ctx context.Context, revision string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listing, err := gitCommand(ctx, "ls-tree", "-r", "-z", "--full-tree", revision+"^{commit}").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			err = fmt.Errorf("%q", bytes.TrimSpace(exit.Stderr))
		}
		return fmt.Errorf("--git %q: %w", revision, err)
	}

	var files []committedFile
	var blobIDs strings.Builder
	for record := range strings.SplitSeq(strings.TrimSuffix(string(listing), "\x00"), "\x00") {
		if record == "" {
			break
		}
		attributes, name, _ := strings.Cut(record, "\t")
		var mode, kind, id string
		if _, err := fmt.Sscan(attributes, &mode, &kind, &id); err != nil {
			return fmt.Errorf("read git ls-tree: %w", err)
		}
		if !strings.HasPrefix(mode, "100") {
			return fmt.Errorf("--git %q: %q is a symbolic link or submodule, which jobs cannot use", revision, name)
		}
		files = append(files, committedFile{name, mode == "100755"})
		blobIDs.WriteString(id + "\n")
	}

	blobs := gitCommand(ctx, "cat-file", "--batch", "--buffer")
	blobs.Stdin = strings.NewReader(blobIDs.String())
	stdout, err := blobs.StdoutPipe()
	if err != nil {
		return err
	}
	if err := blobs.Start(); err != nil {
		return err
	}
	if err := a.addBlobs(bufio.NewReader(stdout), files); err != nil {
		cancel()
		_ = blobs.Wait()
		return fmt.Errorf("--git %q: %w", revision, err)
	}
	return blobs.Wait()
}

func (a *archive) addBlobs(blobs *bufio.Reader, files []committedFile) error {
	for _, file := range files {
		header, err := blobs.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read %q: %w", file.name, err)
		}
		var id string
		var size int64
		if _, err := fmt.Sscanf(header, "%s blob %d\n", &id, &size); err != nil {
			return fmt.Errorf("%q is missing from this repository", file.name)
		}
		if err := a.addProjectFile(file.name, file.executable, size, io.LimitReader(blobs, size)); err != nil {
			return fmt.Errorf("%q: %w", file.name, err)
		}
		if _, err := blobs.Discard(1); err != nil {
			return fmt.Errorf("read %q: %w", file.name, err)
		}
	}
	return nil
}

func gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects"}, args...)...) // #nosec G204 -- fixed subcommands, and the revision cannot start with a dash
}
