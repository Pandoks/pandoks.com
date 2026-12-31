package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testPostgresImage = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

var restoreImage string

func init() {
	flag.Func("restore-image", "Local image ID of postgres 16 or 18 to run the restore drill with", func(value string) error {
		if !restoreImageRe.MatchString(value) {
			return errors.New("must be sha256: and 64 lowercase hex digits")
		}
		restoreImage = value
		return nil
	})
}

func TestRestoreChecksLocalFilesFirst(t *testing.T) {
	outside, dir := t.TempDir(), t.TempDir()
	write(t, outside, "secret.jpg", "original")
	write(t, dir, "library.dump", "PGDMP")
	write(t, dir, "library.sql", "CREATE TABLE photos ();")
	write(t, dir, "blank.sql", " \n")
	write(t, dir, "photos/one.jpg", "original")
	write(t, dir, "one.jpg", "original")
	write(t, dir, "backup/one.jpg", "changed")
	write(t, dir, "backup/children/two.jpg", "original")
	for link, target := range map[string]string{
		"photos/link.jpg": "one.jpg",
		"album":           "photos",
		"outside":         outside,
		"view":            "backup/children",
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	original := fmt.Sprintf("%x", sha256.Sum256([]byte("original")))
	write(t, dir, "backup/SHA256SUMS", original+"  one.jpg\n")
	t.Setenv("PATH", "")

	for _, test := range []struct {
		name, manifest, dump string
		options              []string
		want                 string
	}{
		{name: "good files reach Docker", manifest: original + "  ./photos/one.jpg\n" + original + " *photos/one.jpg\n", want: "executable file not found"},
		{name: "changed file", manifest: original + "  photos/one.jpg\n" + strings.Repeat("0", 64) + "  photos/one.jpg\n", want: "1 of 2 files failed, first line 2: the SHA-256 differs"},
		{name: "missing file", manifest: original + "  photos/listed-name-sentinel.jpg\n", want: "line 1: "},
		{name: "linked file", manifest: original + "  photos/link.jpg\n", want: "not a regular file"},
		{name: "linked directory", manifest: original + "  album/one.jpg\n", want: "goes through a link"},
		{name: "linked outside directory", manifest: original + "  outside/secret.jpg\n", want: "goes through a link"},
		{name: "parent directory", manifest: original + "  ../" + filepath.Base(outside) + "/secret.jpg\n", want: "leaves the manifest's directory"},
		{name: "absolute path", manifest: original + "  " + filepath.Join(outside, "secret.jpg") + "\n", want: "leaves the manifest's directory"},
		{name: "missing parent directory", manifest: original + "  missing/../photos/one.jpg\n", want: "not a plain file path"},
		{name: "trailing slash", manifest: original + "  photos/one.jpg/\n", want: "not a plain file path"},
		{name: "trailing dot", manifest: original + "  photos/one.jpg/.\n", want: "not a plain file path"},
		{name: "malformed line", manifest: original + "  photos/one.jpg\nphotos/listed-name-sentinel.jpg\n", want: "line 2 is not sha256sum output"},
		{name: "empty manifest", manifest: "\n", want: "line 1 is not sha256sum output"},
		{name: "manifest path through a link's parent", options: []string{"--manifest", filepath.Join(dir, "view") + "/../SHA256SUMS"}, want: "1 of 1 files failed, first line 1: the SHA-256 differs"},
		{name: "blank SQL check", options: []string{"--check", filepath.Join(dir, "blank.sql")}, want: "--check is empty"},
		{name: "unset SQL check", options: []string{"--check", ""}, want: "must not be empty"},
		{name: "image tag", options: []string{"--image", "postgres:16-alpine"}, want: "--image must be"},
		{name: "plain SQL dump", dump: "library.sql", want: "not a pg_dump custom-format file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := append([]string{"--image", testPostgresImage}, test.options...)
			if test.manifest != "" {
				write(t, dir, "SHA256SUMS", test.manifest)
				args = append(args, "--manifest", filepath.Join(dir, "SHA256SUMS"))
			}
			dump := "library.dump"
			if test.dump != "" {
				dump = test.dump
			}
			err := restoreCommand(t.Context(), append(args, filepath.Join(dir, dump)))
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if strings.Contains(err.Error(), "listed-name-sentinel") {
				t.Errorf("error reveals a listed file name: %v", err)
			}
		})
	}
}

func TestRestoreRefusesRemoteDocker(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("needs the docker CLI, but no daemon")
	}
	dir := t.TempDir()
	write(t, dir, "library.dump", "PGDMP")
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "tcp://owner:hunter2@127.0.0.1:1")

	err := restoreCommand(t.Context(), []string{"--image", testPostgresImage, filepath.Join(dir, "library.dump")})
	if err == nil || !strings.Contains(err.Error(), "docker must use a local") || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("error = %v, want a refusal without the endpoint", err)
	}
}

// The role, grant and extension fail or add rows on restore unless restoreScript handles them.
const createTestLibrary = `set -eu
cd /tmp
export PGHOST=/tmp PGUSER=postgres
{
  initdb --pgdata=data --username=postgres --auth=trust --no-sync
  pg_ctl --pgdata=data --log=/dev/null --options="-c listen_addresses='' -c unix_socket_directories=/tmp" start
  psql --set=ON_ERROR_STOP=1 --command="CREATE EXTENSION pg_trgm; CREATE ROLE app;
    CREATE TABLE photos (id int PRIMARY KEY, caption text NOT NULL);
    CREATE INDEX ON photos USING gin (caption gin_trgm_ops);
    ALTER TABLE photos OWNER TO app; GRANT SELECT ON photos TO PUBLIC; $1
    INSERT INTO photos SELECT id, 'restored-row-sentinel ' || md5(id::text) FROM generate_series(1, 5000) id;"
} > /dev/null
pg_dump --format=custom "$2"`

func TestRestoreDrill(t *testing.T) {
	if restoreImage == "" {
		t.Skip("needs Docker and -restore-image")
	}
	docker, err := findLocalDocker(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", docker.host)

	dir := t.TempDir()
	for name, options := range map[string][]string{
		"complete": {"", "--verbose"},
		"schema":   {"", "--schema-only"},
		// Restoring refreshes the view, whose DELETE leaves a table with a size but no rows.
		"purged": {`CREATE FUNCTION purge() RETURNS SETOF int LANGUAGE sql AS 'DELETE FROM public.photos RETURNING id';
			CREATE MATERIALIZED VIEW purged AS SELECT * FROM purge() id;`, "--verbose"},
	} {
		container := "compute-restore-fixture-" + strings.ToLower(rand.Text())
		t.Cleanup(func() {
			if err := docker.remove(t.Context(), container); err != nil {
				t.Error(err)
			}
		})
		dump, err := docker.output(t.Context(), append([]string{
			"run", "--name", container, "--rm", "--pull=never", "--network=none", "--memory=1g", "--pids-limit=128",
			"--user=postgres", "--tmpfs=/tmp:size=512m,mode=1777", "--entrypoint=/bin/sh", restoreImage, "-c", createTestLibrary, "sh",
		}, options...)...)
		if err != nil {
			t.Fatal(err)
		}
		write(t, dir, name+".dump", dump)
	}
	complete, err := os.ReadFile(filepath.Join(dir, "complete.dump"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "truncated.dump", string(complete[:len(complete)*7/10]))

	restore := func(t *testing.T, dump, check string) error {
		args := []string{"--image", restoreImage}
		if check != "" {
			write(t, dir, "check.sql", check)
			args = append(args, "--check", filepath.Join(dir, "check.sql"))
		}
		return restoreCommand(t.Context(), append(args, filepath.Join(dir, dump+".dump")))
	}

	for _, test := range []struct{ name, dump, check, want string }{
		{name: "no SQL check", dump: "complete"},
		{name: "true SQL checks", dump: "complete", check: "SELECT count(*) = 5000 FROM photos;\nSELECT EXISTS (SELECT FROM photos WHERE id = 7 AND caption = 'restored-row-sentinel ' || md5('7'))"},
		{name: "truncated dump", dump: "truncated", want: "pg_restore failed"},
		{name: "schema without rows", dump: "schema", want: "no table has a row"},
		{name: "rows deleted during restore", dump: "purged", want: "no table has a row"},
		{name: "wrong data", dump: "complete", check: "SELECT true; SELECT count(*) = 4999 FROM photos;", want: "did not return only true"},
		{name: "missing row", dump: "complete", check: "SELECT true; SELECT EXISTS (SELECT FROM photos WHERE id = 7 AND caption = 'restored-row-sentinel ' || md5('8'));", want: "did not return only true"},
		{name: "null result", dump: "complete", check: "SELECT max(id) = 5000 FROM photos WHERE id < 0;", want: "did not return only true"},
		{name: "no result", dump: "complete", check: "-- SELECT true;", want: "did not return only true"},
		{name: "failing SQL", dump: "complete", check: "SELECT true; SELECT caption::int = 1 FROM photos; SELECT true;", want: "failed to run"},
		{name: "isolated container", dump: "complete", check: `\! [ "$(id -u)" != 0 ] && grep -q '^CapEff:.0*$' /proc/self/status && echo t
\! [ "$(wc -l < /proc/net/route)" -le 1 ] && echo t
\! awk '$2 == "/" && $4 !~ /^ro(,|$)/ || $2 ~ "^/var/lib/postgresql" && $3 != "tmpfs" { bad = 1 } END { print bad ? "f" : "t" }' /proc/mounts
\! [ "$(env | grep -ci proxy)" = 0 ] && echo t
SELECT count(*) = 4 FROM regexp_split_to_table(trim(pg_read_file('/tmp/results'), E'\n'), E'\n');`},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := restore(t, test.dump, test.check)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if err != nil && strings.Contains(err.Error(), "restored-row-sentinel") {
				t.Errorf("error reveals restored data: %v", err)
			}
		})
	}

	t.Run("cancellation removes the container", func(t *testing.T) {
		container := "compute-restore-drill-" + strings.ToLower(rand.Text())
		list := func(options ...string) string {
			t.Helper()
			found, err := docker.output(t.Context(), append([]string{"ps", "--quiet", "--filter", "name=" + container}, options...)...)
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			_, err := docker.restore(ctx, container, restoreImage, bytes.NewReader(complete), int64(len(complete)), []byte("SELECT pg_sleep(600) IS NULL;"))
			done <- err
		}()
		defer func() {
			cancel()
			for range done {
			}
		}()
		for list() == "" {
			select {
			case err := <-done:
				t.Fatalf("ended before cancellation: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
		}

		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want a cancellation", err)
		}
		if left := list("--all"); left != "" {
			t.Errorf("container left behind: %s", left)
		}
	})
}
