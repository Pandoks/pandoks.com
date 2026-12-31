package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMain lets the test binary stand in for compute-mcp and the sandbox-run CLI it finds on PATH.
func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "compute-mcp":
		main()
	case "sandbox-run":
		os.Exit(fakeSandboxRun(os.Args[1:]))
	default:
		os.Exit(m.Run())
	}
}

func fakeSandboxRun(args []string) int {
	command := strings.Join(args, " ")
	if command == "--detach ml-gpu /workspace/slow.py" {
		time.Sleep(time.Second)
	}
	if command != "--list" {
		file, err := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 1
		}
		_, _ = file.WriteString(command + "\n")
		_ = file.Close()
	}

	switch command {
	case "--list":
		tools, err := os.ReadFile(os.Getenv("FAKE_TOOLS"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "gateway unreachable")
			return 7
		}
		fmt.Printf(`{"tools":%s}`, tools)
	case "--detach ml-gpu /workspace/train.py":
		fmt.Println("run-abc123")
	case "--detach js-check /workspace/app.mjs":
		fmt.Println("run-pool1")
	case "runs":
		fmt.Print(`{"runs":[{"name":"run-abc123","tool":"ml-gpu","phase":"Running"},{"name":"run-pool1","tool":"js-check","phase":"Pending","target":"dev-abc123"}]}`)
	case "status run-pool1":
		fmt.Print(`{"phase":"Pending","exitCode":null,"reason":"","target":"dev-abc123"}`)
	case "status run-abc123":
		fmt.Print(`{"phase":"Running","exitCode":null,"reason":""}`)
	case "output run-abc123 /workspace/model.bin":
	default:
		fmt.Fprintln(os.Stderr, "run not found")
		return 22
	}
	return 0
}

type testClient struct {
	*mcp.ClientSession
	t       *testing.T
	changed chan struct{}
}

func startClient(t *testing.T, tools string) *testClient {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_LOG", filepath.Join(dir, "log"))
	t.Setenv("FAKE_TOOLS", filepath.Join(dir, "tools"))
	setTools(t, tools)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compute-mcp", "sandbox-run"} {
		if err := os.Symlink(binary, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	changed := make(chan struct{}, 10)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, &mcp.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} },
	})
	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: exec.Command("compute-mcp")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return &testClient{session, t, changed}
}

func setTools(t *testing.T, tools string) {
	t.Helper()
	if err := os.WriteFile(os.Getenv("FAKE_TOOLS"), []byte(tools), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readLog(t *testing.T) string {
	t.Helper()
	log, err := os.ReadFile(os.Getenv("FAKE_LOG"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(log)
}

func (client *testClient) expectTools(want ...string) {
	client.t.Helper()
	list, err := client.ListTools(client.t.Context(), nil)
	if err != nil {
		client.t.Fatal(err)
	}
	var got []string
	for _, tool := range list.Tools {
		got = append(got, tool.Name)
	}
	want = append(want, "list_runs", "list_tools", "run_status", "save_output")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		client.t.Fatalf("tools = %q, want %q", got, want)
	}
}

func (client *testClient) call(name string, arguments map[string]any) (text string, isError bool) {
	client.t.Helper()
	result, err := client.CallTool(client.t.Context(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return err.Error(), true
	}
	return result.Content[0].(*mcp.TextContent).Text, result.IsError
}

func TestFollowsTheOwnersToolGrants(t *testing.T) {
	client := startClient(t, `["video-frame"]`)
	client.expectTools("video-frame")
	for len(client.changed) > 0 {
		<-client.changed
	}

	setTools(t, `["ml-gpu"]`)
	text, isError := client.call("list_tools", nil)
	var list toolList
	if err := json.Unmarshal([]byte(text), &list); err != nil || isError {
		t.Fatalf("list_tools = %q, %v", text, err)
	}
	if len(list.Tools) != 2 || list.Tools[0].Name != "coding" || list.Tools[1].Name != "ml-gpu" {
		t.Fatalf("list_tools = %+v, want coding and ml-gpu", list.Tools)
	}
	select {
	case <-client.changed:
	case <-time.After(5 * time.Second):
		t.Fatal("client was not told that the tools changed")
	}
	client.expectTools("ml-gpu")
	if text, isError := client.call("video-frame", map[string]any{"input": "/workspace/clip.mp4"}); !isError {
		t.Fatalf("revoked tool returned %q", text)
	}
	if log := readLog(t); log != "" {
		t.Fatalf("revoked tool reached sandbox-run: %q", log)
	}
}

func TestStartsAndFollowsARunWithoutDeletingIt(t *testing.T) {
	client := startClient(t, `["js-check","ml-gpu"]`)

	for _, step := range []struct {
		tool      string
		arguments map[string]any
		want      string
		isError   bool
	}{
		{"ml-gpu", map[string]any{"input": "/workspace/train.py"}, `{"name":"run-abc123"}`, false},
		{"js-check", map[string]any{"input": "/workspace/app.mjs"}, `{"name":"run-pool1"}`, false},
		{"list_runs", nil, `{"runs":[{"name":"run-abc123","phase":"Running","tool":"ml-gpu"},{"name":"run-pool1","phase":"Pending","target":"dev-abc123","tool":"js-check"}]}`, false},
		{"run_status", map[string]any{"name": "run-abc123"}, `{"exitCode":null,"phase":"Running","reason":""}`, false},
		{"run_status", map[string]any{"name": "run-pool1"}, `{"exitCode":null,"phase":"Pending","reason":"","target":"dev-abc123"}`, false},
		{"save_output", map[string]any{"name": "run-abc123", "path": "/workspace/model.bin"}, `{"path":"/workspace/model.bin"}`, false},
		{"ml-gpu", map[string]any{"input": "workspace/train.py"}, `path must be absolute: "workspace/train.py"`, true},
		{"save_output", map[string]any{"name": "run-abc123", "path": "workspace/model.bin"}, `path must be absolute: "workspace/model.bin"`, true},
		{"run_status", map[string]any{"name": "run-gone"}, "exit status 22: run not found", true},
	} {
		if text, isError := client.call(step.tool, step.arguments); text != step.want || isError != step.isError {
			t.Errorf("%s = %q (error %t), want %q (error %t)", step.tool, text, isError, step.want, step.isError)
		}
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}

	want := `--detach ml-gpu /workspace/train.py
--detach js-check /workspace/app.mjs
runs
status run-abc123
status run-pool1
output run-abc123 /workspace/model.bin
status run-gone
`
	if log := readLog(t); log != want {
		t.Fatalf("sandbox-run calls:\n%s\nwant:\n%s", log, want)
	}
}

func TestDisconnectKeepsASubmissionInProgress(t *testing.T) {
	client := startClient(t, `["ml-gpu"]`)
	client.expectTools("ml-gpu")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "ml-gpu", Arguments: map[string]any{"input": "/workspace/slow.py"}}); err == nil {
		t.Fatal("submission finished before the disconnect")
	}
	_ = client.Close()

	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(readLog(t), "slow.py"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("disconnect stopped the submission")
		}
	}
}
