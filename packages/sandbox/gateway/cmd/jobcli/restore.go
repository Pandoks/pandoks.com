package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	restoreTimeout   = 30 * time.Minute
	dockerTimeout    = time.Minute
	maxCheckBytes    = 1 << 20
	maxDockerMessage = 4 << 10

	// The outer shell is PID 1, which BusyBox timeout cannot kill, and its exit stops PostgreSQL.
	restoreEntrypoint = `exec 2> /dev/null
timeout -s KILL "$1" /bin/sh -c "$2"
exit "$?"`

	// NOTE: PostgreSQL's messages can quote restored rows, so only the exit status names the step that failed.
	restoreScript = `cd /tmp || exit 10
tar -xf - || exit 10

initdb --pgdata=data --username=postgres --auth=trust --encoding=UTF8 --locale=C.UTF-8 --no-sync > /dev/null || exit 11
pg_ctl --pgdata=data --silent --log=/dev/null --options="-c listen_addresses='' -c unix_socket_directories=/tmp -c fsync=off -c wal_level=minimal -c max_wal_senders=0 -c max_wal_size=128MB" start || exit 11

pg_restore --exit-on-error --no-owner --no-privileges --no-tablespaces --dbname=postgres dump > /dev/null || exit 12

tables="$(psql -XAtqc "SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog', 'information_schema')
  AND NOT EXISTS (SELECT FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
  AND query_to_xml(format('SELECT FROM ONLY %s LIMIT 1', c.oid::regclass), false, false, '')::text LIKE '%<row%'")" || exit 13
[ "${tables}" -gt 0 ] || exit 14

if [ -f check.sql ]; then
  psql -XAtq --set=ON_ERROR_STOP=1 --file=check.sql > results || exit 15
  [ "$(sort -u results)" = t ] || exit 16
fi
echo "${tables}"`
)

var (
	restoreImageRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	localPipeRe    = regexp.MustCompile(`^npipe:////\./pipe/[^/\\]+$`)
	manifestLineRe = regexp.MustCompile(`^([0-9a-f]{64}) [ *](.+)$`)
	tableCountRe   = regexp.MustCompile(`^[1-9][0-9]*\n$`)

	restoreFailures = map[int]string{
		10:  "the dump could not be copied into the container's 3 GiB",
		11:  "PostgreSQL did not start",
		12:  "pg_restore failed: the dump is damaged, comes from a newer PostgreSQL, needs an extension or role the image lacks, or does not fit in 3 GiB with its restored copy",
		13:  "pg_restore succeeded but the restored tables could not be read",
		14:  "pg_restore succeeded but no table has a row, not counting tables that belong to extensions",
		15:  "the SQL check failed to run against the restored data",
		16:  "the SQL check did not return only true",
		137: fmt.Sprintf("the container was killed for running longer than %v or using more than 4 GiB of memory", restoreTimeout),
	}
)

func restoreCommand(ctx context.Context, args []string) error {
	options := map[string]string{}
	flags := newFlagSet()
	for _, name := range []string{"image", "check", "manifest"} {
		// An empty value, as from an unset shell variable, must not silently skip a check.
		flags.Func(name, "", func(value string) error {
			if value == "" {
				return errors.New("must not be empty")
			}
			options[name] = value
			return nil
		})
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("restore needs its options first, then one pg_dump custom-format file")
	}
	if !restoreImageRe.MatchString(options["image"]) {
		return errors.New("--image must be a local PostgreSQL image ID, sha256: and 64 lowercase hex digits")
	}

	dump, size, err := openRegular(flags.Arg(0))
	if err != nil {
		return err
	}
	defer func() { _ = dump.Close() }()
	magic := make([]byte, 5)
	if _, err := dump.ReadAt(magic, 0); err != nil || string(magic) != "PGDMP" {
		return fmt.Errorf("%q is not a pg_dump custom-format file; create it with pg_dump --format=custom", flags.Arg(0))
	}
	check, err := readCheck(options["check"])
	if err != nil {
		return err
	}
	files := 0
	if options["manifest"] != "" {
		if files, err = checkManifest(ctx, options["manifest"], dump); err != nil {
			return fmt.Errorf("--manifest: %w", err)
		}
	}

	docker, err := findLocalDocker(ctx)
	if err != nil {
		return err
	}
	name := "compute-restore-" + strings.ToLower(rand.Text())
	tables, err := docker.restore(ctx, name, options["image"], dump, size, check)
	if err != nil {
		return err
	}

	fmt.Printf("Restore: passed, tables with rows: %d\n", tables)
	if check == nil {
		fmt.Println("SQL check: not requested")
	} else {
		fmt.Println("SQL check: passed")
	}
	if files == 0 {
		fmt.Println("Manifest: not requested")
	} else {
		fmt.Printf("Manifest: passed, matching files: %d\n", files)
	}
	return nil
}

func openRegular(name string) (*os.File, int64, error) {
	// Checked before opening, which would block on a named pipe.
	info, err := os.Stat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%q is not a regular file", name)
	}
	file, err := os.Open(name) // #nosec G304 -- the owner chooses the path
	return file, info.Size(), err
}

func readCheck(name string) ([]byte, error) {
	if name == "" {
		return nil, nil
	}
	file, size, err := openRegular(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	if size > maxCheckBytes {
		return nil, errors.New("--check is larger than 1 MiB")
	}
	check, err := io.ReadAll(io.LimitReader(file, maxCheckBytes))
	if err == nil && len(bytes.TrimSpace(check)) == 0 {
		err = errors.New("--check is empty")
	}
	return check, err
}

// checkManifest names files by manifest line, since file names can be private.
func checkManifest(ctx context.Context, name string, dump *os.File) (files int, err error) {
	dumpInfo, err := dump.Stat()
	if err != nil {
		return 0, err
	}
	manifest, _, err := openRegular(name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = manifest.Close() }()
	// NOTE: filepath.Dir would clean "link/.." into a directory other than the manifest's.
	directory, _ := filepath.Split(name)
	root, err := os.OpenRoot(cmp.Or(directory, "."))
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()

	failed, dumpListed := 0, false
	var first error
	lines := bufio.NewScanner(manifest)
	for lines.Scan() {
		files++
		line := manifestLineRe.FindStringSubmatch(lines.Text())
		if line == nil {
			return 0, fmt.Errorf("line %d is not sha256sum output", files)
		}
		checked, err := checkManifestFile(ctx, root, line[2], line[1])
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if err != nil {
			failed++
			if first == nil {
				first = fmt.Errorf("line %d: %w", files, err)
			}
		} else if os.SameFile(checked, dumpInfo) {
			dumpListed = true
		}
	}
	if err := lines.Err(); err != nil {
		return 0, err
	}
	if files == 0 {
		return 0, errors.New("lists no files")
	}
	if failed > 0 {
		return 0, fmt.Errorf("%d of %d files failed, first %w", failed, files, first)
	}
	if !dumpListed {
		return 0, errors.New("does not list the dump being restored")
	}
	return files, nil
}

func checkManifestFile(ctx context.Context, root *os.Root, name, want string) (fs.FileInfo, error) {
	if !filepath.IsLocal(name) {
		return nil, errors.New("the path leaves the manifest's directory")
	}
	name = filepath.ToSlash(name)
	elements := strings.Split(name, "/")
	// Cleaning would turn these into the path of a file they do not name.
	if last := elements[len(elements)-1]; last == "" || last == "." || slices.Contains(elements, "..") {
		return nil, errors.New("not a plain file path")
	}
	elements = strings.Split(path.Clean(name), "/")
	var found fs.FileInfo
	for depth := 1; depth <= len(elements); depth++ {
		var err error
		if found, err = root.Lstat(path.Join(elements[:depth]...)); err != nil {
			return nil, withoutPath(err)
		}
		if depth < len(elements) && !found.IsDir() {
			return nil, errors.New("the path goes through a link or a file")
		}
	}
	if !found.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}

	file, err := root.Open(path.Join(elements...))
	if err != nil {
		return nil, withoutPath(err)
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, withoutPath(err)
	}
	if !os.SameFile(found, opened) {
		return nil, errors.New("changed while it was read")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, contextReader{ctx, file}); err != nil {
		return nil, withoutPath(err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != want {
		return nil, errors.New("the SHA-256 differs")
	}
	return opened, nil
}

func withoutPath(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err
	}
	return err
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(chunk []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(chunk)
}

type localDocker struct{ path, host string }

// findLocalDocker pins the CLI and daemon like cmd/runner, so that switching contexts cannot move the data or strand a container.
func findLocalDocker(ctx context.Context) (localDocker, error) {
	path, err := exec.LookPath("docker")
	if err != nil {
		return localDocker{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, path, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output() // #nosec G204 -- fixed arguments to the docker CLI on PATH
	if ctx.Err() != nil {
		return localDocker{}, fmt.Errorf("docker context inspect: %w", ctx.Err())
	}
	if err != nil {
		// NOTE: stderr is left out because it can repeat credentials from DOCKER_HOST.
		return localDocker{}, fmt.Errorf("docker context inspect: %w; check DOCKER_HOST, DOCKER_CONTEXT and docker context ls", err)
	}

	endpoint := strings.TrimSpace(string(output))
	if localPipeRe.MatchString(endpoint) {
		return localDocker{path, endpoint}, nil
	}
	socket, isUnix := strings.CutPrefix(endpoint, "unix://")
	if !isUnix || !filepath.IsAbs(socket) {
		return localDocker{}, errors.New("docker must use a local unix:// or npipe:// endpoint; check DOCKER_HOST, DOCKER_CONTEXT and docker context ls")
	}
	// Docker engines switch by repointing /var/run/docker.sock.
	if socket, err = filepath.EvalSymlinks(socket); err != nil {
		return localDocker{}, fmt.Errorf("docker is not running: %w", err)
	}
	return localDocker{path, "unix://" + socket}, nil
}

func (d localDocker) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, d.path, append([]string{"--host", d.host}, args...)...) // #nosec G204 -- fixed flags, a validated image ID and a generated container name
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

func (d localDocker) output(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	output, err := d.command(ctx, args...).Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("docker %s: %w", args[0], ctx.Err())
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", fmt.Errorf("docker %s: %w: %q", args[0], err, bytes.TrimSpace(exit.Stderr))
	}
	return string(output), err
}

func (d localDocker) restore(ctx context.Context, name, image string, dump io.Reader, size int64, check []byte) (tables int, err error) {
	description, err := d.output(ctx, "image", "inspect", "--format", "{{.Os}}{{range .Config.Env}}\n{{.}}{{end}}", image)
	if err != nil {
		return 0, err
	}
	properties := strings.Split(strings.TrimSpace(description), "\n")
	major := "16"
	if slices.Contains(properties, "PG_MAJOR=18") {
		major = "18"
	} else if !slices.Contains(properties, "PG_MAJOR=16") {
		return 0, errors.New("--image must be an official PostgreSQL 16 or 18 image")
	}
	if properties[0] != "linux" {
		return 0, errors.New("--image must be a Linux image")
	}

	created := false
	defer func() {
		cleanup := d.remove(ctx, name)
		if cleanup == nil && !created {
			cleanup = fmt.Errorf("docker may still create the container; once docker responds, run docker rm --force --volumes %s", name)
		}
		if cleanup != nil {
			tables, err = 0, errors.Join(err, cleanup)
		}
	}()
	// Creation outlives a canceled ctx, so that the container exists before it is removed.
	if _, err := d.output(context.WithoutCancel(ctx), restoreCreateArgs(name, image, major)...); err != nil {
		return 0, err
	}
	created = true

	ctx, cancel := context.WithTimeout(ctx, restoreTimeout+dockerTimeout)
	defer cancel()
	cmd := d.command(ctx, "start", "--attach", "--interactive", name)
	stdout, stderr := &cappedBuffer{}, &cappedBuffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	sendErr := errors.Join(writeRestoreInput(stdin, dump, size, check), stdin.Close())
	err = cmd.Wait()
	if ctx.Err() != nil {
		return 0, fmt.Errorf("the restore was stopped: %w", ctx.Err())
	}
	if failure, ok := restoreFailures[cmd.ProcessState.ExitCode()]; ok {
		return 0, errors.New(failure)
	}
	if err != nil {
		return 0, fmt.Errorf("docker start: %w: %q", err, bytes.TrimSpace(stderr.data))
	}
	if sendErr != nil {
		return 0, fmt.Errorf("send the dump: %w", sendErr)
	}
	if !tableCountRe.Match(stdout.data) {
		return 0, errors.New("the container returned no valid result")
	}
	return strconv.Atoi(strings.TrimSpace(string(stdout.data)))
}

func restoreCreateArgs(name, image, major string) []string {
	return []string{
		"create", "--name", name, "--rm", "--interactive", "--pull", "never",
		"--network", "none", "--log-driver", "none", "--read-only", "--user", "postgres",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--cpus", "2", "--memory", "4g", "--memory-swap", "4g", "--pids-limit", "128", "--shm-size", "256m",
		"--tmpfs", "/tmp:size=3g,mode=1777",
		// These cover the volumes that the images declare, so that no data reaches a disk.
		"--tmpfs", "/var/lib/postgresql:size=1m", "--tmpfs", "/var/lib/postgresql/data:size=1m",
		// NOTE: env -i drops proxy credentials that the Docker CLI copies from its config into every container.
		"--entrypoint", "/usr/bin/env", image,
		"-i", "HOME=/tmp", "PATH=/usr/local/bin:/usr/lib/postgresql/" + major + "/bin:/usr/bin:/bin",
		"PGHOST=/tmp", "PGUSER=postgres", "PGDATABASE=postgres", "PGCLIENTENCODING=UTF8",
		"/bin/sh", "-c", restoreEntrypoint, "sh", strconv.Itoa(int(restoreTimeout.Seconds())), restoreScript,
	}
}

func writeRestoreInput(target io.Writer, dump io.Reader, size int64, check []byte) error {
	input := tar.NewWriter(target)
	if check != nil {
		if err := input.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "check.sql", Mode: 0o600, Size: int64(len(check))}); err != nil {
			return err
		}
		if _, err := input.Write(check); err != nil {
			return err
		}
	}
	if err := input.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "dump", Mode: 0o600, Size: size}); err != nil {
		return err
	}
	if _, err := io.CopyN(input, dump, size); err != nil {
		return err
	}
	return input.Close()
}

// remove returns once Docker no longer lists the container, which --rm can also be removing.
func (d localDocker) remove(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dockerTimeout)
	defer cancel()
	for {
		_, _ = d.output(ctx, "rm", "--force", "--volumes", name)
		found, err := d.output(ctx, "ps", "--all", "--quiet", "--filter", "name="+name)
		if err == nil && found == "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the container may still exist; run docker rm --force --volumes %s", name)
		case <-time.After(time.Second):
		}
	}
}

type cappedBuffer struct{ data []byte }

func (b *cappedBuffer) Write(chunk []byte) (int, error) {
	b.data = append(b.data, chunk[:min(len(chunk), maxDockerMessage-len(b.data))]...)
	return len(chunk), nil
}
