package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const instructions = `Runs jobs on separate compute (browser, Blender, video, GPU) that this workspace's owner has allowed.
Code in this workspace with your own shell; use these tools for work that needs other software or hardware.

1. Call list_tools to see what is allowed now. Only the owner can allow more, under Edit tools in the workspace portal.
2. Call the tool with the same name, such as video-frame. It takes one input file and returns a run name without waiting.
   If it is missing from your tools, run "sandbox-run --detach NAME INPUT" in the shell.
3. Call run_status until phase is Succeeded or Failed, then use save_output to keep a successful result in the project.

The owner decides whether a tool runs on the cluster, on one paired device or on any eligible device in their pool. You cannot choose or change this.
A run is placed once, when you submit it, and never moves or restarts elsewhere, even if its device goes offline. For automatically placed runs, target is the device ID or "cluster".
A pool device is eligible while it is online, offers the tool and has a free slot. If none is, the submission fails unless the owner also allows the cluster. Tell the owner instead of resubmitting in a loop.

Runs belong to the workspace, so any agent or subagent can find them with list_runs and continue them, even after a disconnect.
Nothing here cancels or deletes a run. If the tool is busy or a submission gets no reply, check list_runs before attempting another job.
Only use "sandbox-run delete NAME" with the owner's approval. It cancels active work and permanently removes the saved result.`

var toolDescriptions = map[string]string{
	"coding":      "Use the shell in this workspace to edit, build and test code.",
	"ardia":       "Run a CommonJS Playwright script in a fresh Ardia browser. Connect with chromium.connectOverCDP('http://127.0.0.1:9222') from playwright-core and write the result to process.env.RUN_OUTPUT. It cannot reach this workspace's localhost.",
	"blender":     "Render frame 1 of a packed .blend file to PNG on CPU, or on the cluster only, run a Blender Python script that writes to os.environ['RUN_OUTPUT']. Personal devices reject scripts.",
	"blender-gpu": "Render frame 1 of a packed .blend file to PNG on an NVIDIA GPU. Python scripts are rejected.",
	"js-check":    "Check the syntax of one JavaScript ES module with Node.js on a personal device. It does not run the code, resolve imports or accept TypeScript.",
	"video-frame": "Extract the first frame of an MP4, MOV, MKV, WebM, AVI or MPEG-TS video as PNG.",
	"ml-gpu":      "Run a Python script with PyTorch on a cluster NVIDIA GPU. It must write its result to the file named by os.environ['RUN_OUTPUT'].",
}

var builtinTools = []string{"list_tools", "list_runs", "run_status", "save_output"}

type toolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type toolList struct {
	Tools []toolInfo `json:"tools"`
}

type runInput struct {
	Input string `json:"input" jsonschema:"absolute path of one input file under /workspace, up to 256 MiB"`
}

type runRef struct {
	Name string `json:"name" jsonschema:"run name, such as run-abc123"`
}

type runStatus struct {
	Phase    string `json:"phase"`
	ExitCode *int   `json:"exitCode"`
	Reason   string `json:"reason"`
	Target   string `json:"target,omitempty" jsonschema:"where an automatically placed run was sent: a device ID or cluster"`
}

type runList struct {
	Runs []struct {
		Name   string `json:"name"`
		Tool   string `json:"tool"`
		Phase  string `json:"phase"`
		Target string `json:"target,omitempty" jsonschema:"where an automatically placed run was sent: a device ID or cluster"`
	} `json:"runs"`
}

type outputRequest struct {
	Name string `json:"name" jsonschema:"run name, such as run-abc123"`
	Path string `json:"path" jsonschema:"absolute path of a new file under /workspace, in an existing directory"`
}

type outputFile struct {
	Path string `json:"path"`
}

type server struct {
	*mcp.Server
	mu      sync.Mutex
	granted []string
}

func newServer() *server {
	srv := &server{Server: mcp.NewServer(
		&mcp.Implementation{Name: "compute", Version: "1.0.0"},
		&mcp.ServerOptions{Instructions: instructions},
	)}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(srv.Server, &mcp.Tool{
		Name:        "list_tools",
		Description: "List the compute tools the owner allows in this workspace right now.",
		Annotations: readOnly,
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, toolList, error) {
		granted, err := srv.syncTools()
		var list toolList
		for _, name := range append([]string{"coding"}, granted...) {
			list.Tools = append(list.Tools, toolInfo{name, toolDescriptions[name]})
		}
		return nil, list, err
	})

	mcp.AddTool(srv.Server, &mcp.Tool{
		Name:        "list_runs",
		Description: "List this workspace's runs, including those started by other agents or before a disconnect.",
		Annotations: readOnly,
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, runList, error) {
		var list runList
		err := sandboxRunJSON(&list, "runs")
		return nil, list, err
	})

	mcp.AddTool(srv.Server, &mcp.Tool{
		Name:        "run_status",
		Description: "Get a run's phase (Pending, Running, Succeeded or Failed) and, if it was placed automatically, its target.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in runRef) (*mcp.CallToolResult, runStatus, error) {
		var status runStatus
		err := sandboxRunJSON(&status, "status", in.Name)
		return nil, status, err
	})

	mcp.AddTool(srv.Server, &mcp.Tool{
		Name:        "save_output",
		Description: "Save a succeeded run's output to a new file. The run is kept.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), OpenWorldHint: new(false)},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in outputRequest) (*mcp.CallToolResult, outputFile, error) {
		if err := requireAbsolute(in.Path); err != nil {
			return nil, outputFile{}, err
		}
		_, err := sandboxRun("output", in.Name, in.Path)
		return nil, outputFile{in.Path}, err
	})

	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			// NOTE: a client may call a tool it remembers without listing tools on this connection.
			call, isCall := req.(*mcp.CallToolRequest)
			if method == "tools/list" || isCall && !slices.Contains(builtinTools, call.Params.Name) {
				if _, err := srv.syncTools(); err != nil {
					return nil, err
				}
			}
			return next(ctx, method, req)
		}
	})
	return srv
}

func (srv *server) syncTools() ([]string, error) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	var list struct {
		Tools []string `json:"tools"`
	}
	if err := sandboxRunJSON(&list, "--list"); err != nil {
		return nil, err
	}

	// NOTE: clients list tools again after every change, so touch only what differs.
	for _, name := range srv.granted {
		if !slices.Contains(list.Tools, name) {
			srv.RemoveTools(name)
		}
	}
	for _, name := range list.Tools {
		if !slices.Contains(srv.granted, name) {
			srv.addRunTool(name)
		}
	}
	srv.granted = list.Tools
	return list.Tools, nil
}

func (srv *server) addRunTool(name string) {
	mcp.AddTool(srv.Server, &mcp.Tool{
		Name:        name,
		Description: toolDescriptions[name] + " Starts a run and returns its name without waiting; follow with run_status and save_output.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), OpenWorldHint: new(name == "ardia")},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in runInput) (*mcp.CallToolResult, runRef, error) {
		if err := requireAbsolute(in.Input); err != nil {
			return nil, runRef{}, err
		}
		out, err := sandboxRun("--detach", name, in.Input)
		return nil, runRef{string(bytes.TrimSpace(out))}, err
	})
}

// NOTE: clients share one server between directories, so a relative path is ambiguous.
func requireAbsolute(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("path must be absolute: %q", path)
	}
	return nil
}

func sandboxRunJSON(result any, args ...string) error {
	out, err := sandboxRun(args...)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, result)
}

// NOTE: takes no context, so a disconnect cannot interrupt a submission or a download.
func sandboxRun(args ...string) ([]byte, error) {
	cmd := exec.Command("sandbox-run", args...) // #nosec G204 -- fixed program without a shell, and it validates its arguments
	out, err := cmd.Output()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return nil, fmt.Errorf("%w: %s", err, bytes.TrimSpace(exit.Stderr))
	}
	return out, err
}
