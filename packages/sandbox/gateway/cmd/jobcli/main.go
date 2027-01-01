package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"syscall"
	"time"
)

const (
	maxJobTimeout   = 45 * time.Minute
	exitUnavailable = 125 // outside what commands usually return, so scripts can tell them from compute's own failures
)

const usageText = `Run one-off jobs and fetch their results.

Usage: compute --server URL [--local-login LOGIN] COMMAND

Commands:
  run [--wait] [--git REV] [--file PATH]... [--timeout 10m] [--key KEY] -- PROGRAM [ARG]...
        Run a program offline in a new cluster sandbox and print the job name
  tool [--target TARGET] [--timeout 10m] [--key KEY] TOOL INPUT
        Run a prebuilt tool on the file INPUT and print the job name
  video --out DIR [--timeout 10m] CLIP...
        Encode each clip as its own cluster job, save it as DIR/NAME.mp4 and print that path
  restore --image IMAGE_ID [--check FILE.sql] [--manifest FILE] DUMP
        Test a database dump in local Docker, without --server
  list                  Print all jobs as JSON
  status NAME           Print one job as JSON
  wait NAME             Wait for a job, print its logs and exit with its status
  logs NAME             Print the last 64 KiB a program printed
  output NAME NEWPATH   Save a succeeded job's result as a new file, checking its SHA-256
  cancel NAME           Stop a job but keep its record, and print it as JSON
  delete NAME           Permanently delete a finished job, its logs and its result

Options:
  --server URL          https://HOST, or http://localhost:PORT with --local-login
  --local-login LOGIN   Tailscale login to act as on a localhost server
  --wait                Print the job name to stderr instead, then do the same as "wait NAME"
  --git REV             Send every file committed in REV, without .git or uncommitted changes
  --file PATH           Also send this file, relative to the current directory; repeatable.
                        With --git, it keeps its path in the repository
  --target TARGET       cluster (default), devices, devices-or-cluster or a device ID (dev-...)
  --timeout DURATION    Time until the job is stopped, counted from submission, 1s to 45m (default 45m)
  --key KEY             32 lowercase hex digits; repeating an identical job with its key returns
                        the first job instead of starting another

A program starts in /workspace/project, which holds the sent files, and saves its result to the
path in $RUN_OUTPUT. No shell is involved; use "-- sh -c '...'" for pipes or variables.

To keep GitHub Actions from treating logs as workflow commands, "run --wait", "wait" and "logs"
insert a space in leading :: and in ##[ anywhere on a line, even with combining marks in between.

Video takes 1–64 clips per command and encodes them as H.264 and AAC. Your jobs and workspace runs
share 64 records and 2 GiB + 4 MiB. Each new clip uses one record and reserves the full input and
output limits (256 MiB each), so a large batch can run out of space first. Save results, then delete
finished jobs with "compute delete NAME" to free space. Delete failed or canceled jobs before retrying.

Repeat the command to reuse retained jobs and skip clips whose input and output SHA-256 hashes
still match DIR/NAME.mp4.json. If only the record remains, this downloads the MP4 again. If the job
is gone, move the record aside to re-encode. Video never overwrites existing files.

For restore, a --manifest file must list DUMP and may list other regular files. A Docker timeout
can leave a stopped container or one that never started. Compute prints its name for cleanup.

Compute exits with 125 when it fails itself or a job ends without an exit status.

Example:
  compute() { command compute --server https://HOST "$@"; }
  compute run --wait --git HEAD --timeout 10m -- node --test
  compute video --out encoded intro.mov interview.mov
`

var (
	runNameRe  = regexp.MustCompile(`^run-[a-z0-9]([a-z0-9-]{0,57}[a-z0-9])?$`)
	toolNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,53}[a-z0-9])?$`)
	deviceIDRe = regexp.MustCompile(`^dev-[a-z0-9]{16}$`)
	keyRe      = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	status, err := execute(ctx, os.Args[1:])
	stop()
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Print(usageText)
	case err != nil:
		fmt.Fprintf(os.Stderr, "compute: %v\n", err)
		status = exitUnavailable
	}
	os.Exit(status)
}

func execute(ctx context.Context, args []string) (int, error) {
	flags := newFlagSet()
	server := flags.String("server", "", "")
	localLogin := flags.String("local-login", "", "")
	if err := flags.Parse(args); err != nil {
		return 0, err
	}
	if flags.NArg() == 0 {
		return 0, errors.New("a command is required; see compute --help")
	}
	command, args := flags.Arg(0), flags.Args()[1:]
	if command == "help" || len(args) > 0 && slices.Contains([]string{"-h", "-help", "--help"}, args[0]) {
		return 0, flag.ErrHelp
	}
	if command == "restore" {
		return 0, restoreCommand(ctx, args)
	}
	c, err := newClient(*server, *localLogin)
	if err != nil {
		return 0, err
	}

	switch command {
	case "run":
		return runCommand(ctx, c, args)
	case "video":
		return 0, videoCommand(ctx, c, args)
	case "tool":
		return 0, toolCommand(ctx, c, args)
	case "list":
		if len(args) > 0 {
			return 0, errors.New("list takes no arguments")
		}
		return 0, c.printJSON(ctx, "GET", "/api/jobs")
	case "output":
		if len(args) != 2 {
			return 0, errors.New("output needs a job name and a new file path")
		}
	case "status", "wait", "logs", "cancel", "delete":
		if len(args) != 1 {
			return 0, fmt.Errorf("%s needs exactly one job name", command)
		}
	default:
		return 0, fmt.Errorf("unknown command %q; see compute --help", command)
	}

	name := args[0]
	if !runNameRe.MatchString(name) {
		return 0, fmt.Errorf("%q is not a job name, such as run-abc123", name)
	}
	switch command {
	case "wait":
		return c.wait(ctx, name)
	case "logs":
		return 0, c.printLogs(ctx, os.Stdout, name)
	case "output":
		_, err := c.saveOutput(ctx, name, args[1])
		return 0, err
	case "cancel":
		return 0, c.printJSON(ctx, "POST", "/api/jobs/"+name+"/cancel")
	case "delete":
		return 0, c.delete(ctx, name)
	default:
		return 0, c.printJSON(ctx, "GET", "/api/jobs/"+name)
	}
}

func newFlagSet() *flag.FlagSet {
	flags := flag.NewFlagSet("compute", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	return flags
}

func submissionFlags(flags *flag.FlagSet, job *submission) {
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	job.key = hex.EncodeToString(key)
	timeoutFlag(flags, job)

	// An empty value, as from an unset shell variable, must not silently start a second job.
	flags.Func("key", "", func(value string) error {
		if !keyRe.MatchString(value) {
			return errors.New("must be 32 lowercase hex digits")
		}
		job.key = value
		return nil
	})
}

func timeoutFlag(flags *flag.FlagSet, job *submission) {
	job.timeout = maxJobTimeout
	flags.Func("timeout", "", func(value string) error {
		timeout, err := time.ParseDuration(value)
		if err != nil || timeout < time.Second || timeout > maxJobTimeout || timeout%time.Second != 0 {
			return errors.New("must be whole seconds from 1s to 45m, such as 90s or 10m")
		}
		job.timeout = timeout
		return nil
	})
}

func runCommand(ctx context.Context, c *client, args []string) (int, error) {
	job := submission{tool: "command", target: "cluster"}
	var revision string
	var files []string
	flags := newFlagSet()
	submissionFlags(flags, &job)
	wait := flags.Bool("wait", false, "")
	flags.Func("git", "", func(value string) error {
		if value == "" || value[0] == '-' {
			return errors.New("must be a commit, branch or tag")
		}
		revision = value
		return nil
	})
	flags.Func("file", "", func(value string) error {
		files = append(files, value)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return 0, err
	}
	if flags.NArg() == 0 {
		return 0, errors.New("run needs a program after --, such as: compute run --git HEAD -- node --test")
	}

	var name string
	err := withTempFile(func(input *os.File) (err error) {
		if err := writeCommandInput(ctx, input, flags.Args(), revision, files); err != nil {
			return err
		}
		name, err = c.submitOnce(ctx, job, input)
		return err
	})
	if err != nil {
		return 0, err
	}
	if *wait {
		fmt.Fprintf(os.Stderr, "compute: waiting for %s\n", name)
		return c.wait(ctx, name)
	}
	fmt.Println(name)
	return 0, nil
}

func withTempFile(use func(*os.File) error) error {
	file, err := os.CreateTemp("", "compute-*")
	if err != nil {
		return err
	}
	defer func() {
		_ = file.Close()
		_ = os.Remove(file.Name())
	}()
	return use(file)
}

func toolCommand(ctx context.Context, c *client, args []string) error {
	job := submission{target: "cluster"}
	flags := newFlagSet()
	submissionFlags(flags, &job)
	flags.Func("target", "", func(value string) error {
		if !slices.Contains([]string{"cluster", "devices", "devices-or-cluster"}, value) && !deviceIDRe.MatchString(value) {
			return errors.New("must be cluster, devices, devices-or-cluster or a device ID")
		}
		job.target = value
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 2 {
		return errors.New("tool needs its options first, then a tool name and an input file")
	}
	job.tool = flags.Arg(0)
	if !toolNameRe.MatchString(job.tool) {
		return fmt.Errorf("%q is not a tool name", job.tool)
	}

	input, _, err := openRegular(flags.Arg(1))
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	name, err := c.submitOnce(ctx, job, input)
	if err != nil {
		return err
	}
	fmt.Println(name)
	return nil
}
