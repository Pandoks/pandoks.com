package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const ardiaCLI = "/opt/cli/bin/ardia"

func ardiaTransport(home string) *mcp.CommandTransport {
	command := exec.Command("/usr/bin/tini", "-s", "--", ardiaCLI, "mcp", "--port", "9222", "--session", "worker")
	command.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"TMPDIR=" + home,
		"XDG_RUNTIME_DIR=" + home,
		"ARDIA_DATA_DIR=" + home,
		"ARDIA_TELEMETRY=off",
	}

	return &mcp.CommandTransport{Command: command, TerminateDuration: time.Second}
}

func startBrowser(startupCtx context.Context, profileDir, proxy string) (*mcp.ClientSession, func(), error) {
	home := filepath.Join(os.TempDir(), "ardia-worker")
	if err := os.RemoveAll(home); err != nil {
		return nil, nil, err
	}
	if err := os.Mkdir(home, 0o700); err != nil {
		return nil, nil, err
	}

	var profile *os.File
	release := func() {
		if profile != nil {
			_ = profile.Close()
		}
		if err := os.RemoveAll(home); err != nil {
			log.Fatalf("remove browser workspace: %v", err)
		}
	}

	if profileDir == "" {
		profileDir = filepath.Join(home, "Chromium")
	} else {
		var err error
		profile, err = os.Open(filepath.Clean(profileDir))
		if err != nil {
			release()
			return nil, nil, err
		}
		if err := syscall.Flock(int(profile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			release()
			return nil, nil, fmt.Errorf("lock browser profile: %w", err)
		}

		// Chromium leaves a hostname-bound lock behind when a container exits.
		lock := filepath.Join(profileDir, "SingletonLock")
		if err := os.Remove(lock); err != nil && !os.IsNotExist(err) {
			release()
			return nil, nil, err
		}
	}

	transport := ardiaTransport(home)
	lifetime, stop := context.WithCancel(context.Background())
	browser := exec.CommandContext(lifetime, "/usr/bin/tini", "-s", "--", "/usr/lib/ardia/ardia", "--headless=new", "--no-startup-window", "--log-level=3",
		"--remote-debugging-address=127.0.0.1", "--remote-debugging-port=9222")
	browser.Args = append(browser.Args, "--user-data-dir="+profileDir)
	if proxy != "" {
		browser.Args = append(browser.Args, "--proxy-server="+proxy, "--proxy-bypass-list=<-loopback>")
	}
	browser.Env = transport.Command.Env
	browser.Stderr = os.Stderr
	browser.Cancel = func() error { return browser.Process.Signal(syscall.SIGTERM) }
	browser.WaitDelay = 10 * time.Second
	if err := browser.Start(); err != nil {
		stop()
		release()
		return nil, nil, err
	}

	startup, cancel := context.WithTimeout(startupCtx, 30*time.Second)
	defer cancel()
	exited := make(chan struct{})
	go func() {
		_ = browser.Wait()
		close(exited)
		cancel()
	}()
	cleanup := func() {
		// Closing MCP stdin alone leaves the session daemon and script runners alive.
		if transport.Command.Process != nil {
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			command := exec.CommandContext(shutdown, ardiaCLI, "browse", "--port", "9222", "--session", "worker", "close")
			command.Env = transport.Command.Env
			if err := command.Run(); err != nil {
				log.Printf("close Ardia session: %v", err)
			}
			cancel()
		}
		stop()
		<-exited

		// The CLI daemon starts a new session. PID 1 owns this worker's entire PID namespace.
		for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
			_ = syscall.Kill(-1, signal)
			if reapChildren(time.Now().Add(2 * time.Second)) {
				release()
				return
			}
		}
		log.Fatal("browser processes survived shutdown")
	}

	client, err := connect(startup, transport)
	if err == nil {
		err = waitForBrowser(startup, client, "http://127.0.0.1:9222/json/version")
		if err == nil {
			return client, cleanup, nil
		}
		_ = client.Close()
	}
	select {
	case <-exited:
		err = fmt.Errorf("browser exited during launch: %s", browser.ProcessState)
	default:
	}
	cleanup()
	return nil, nil, fmt.Errorf("browser action not sent, startup failed: %w", err)
}

func waitForBrowser(ctx context.Context, client *mcp.ClientSession, versionURL string) error {
	// Initialize the CLI's lazy daemon and script runner while Chromium starts.
	probe, err := client.CallTool(ctx, &mcp.CallToolParams{
		Name: "browser_repl", Arguments: map[string]string{"code": "return null"},
	})
	if err != nil {
		return err
	}
	if probe.IsError {
		for _, content := range probe.Content {
			if detail, ok := content.(*mcp.TextContent); ok {
				return fmt.Errorf("script runner unavailable: %s", detail.Text)
			}
		}
		return errors.New("script runner unavailable")
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, versionURL, nil)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func reapChildren(deadline time.Time) bool {
	for {
		pid, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.ECHILD) {
			return true
		}
		if err != nil && !errors.Is(err, syscall.EINTR) {
			log.Fatalf("wait for browser processes: %v", err)
		}
		if pid == 0 {
			if !time.Now().Before(deadline) {
				return false
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}
