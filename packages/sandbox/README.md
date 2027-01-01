# Sandbox

Local k3d runs temporary jobs and persistent workspaces under gVisor (`runsc`). On dev, their pods
stay `Pending` until a [gVisor worker](../../k3s/README.md#cloud-clusters) is prepared with
`role=sandbox` ([#359](https://github.com/Pandoks/pandoks.com/pull/359)). Web workspaces and Ardia
workers also need the `ardia.json` seccomp profile and the `sandbox.pandoks.com/ardia=true` label.

The package `Dockerfile` builds `sandbox`, `sandbox-blender`, `sandbox-ardia`, and the four
workspace images as named targets. `gateway/Dockerfile` builds `sandbox-gateway`. The API and SSH
relay share the `workspace-access` image from `gateway/cmd/workspace/Dockerfile`. Both browser
workloads use the `workspace-ardia` sidecar image from `ardia/Dockerfile`.

Corepack provides `pnpm` and, in workspace images, `npm` and `npx`. First use can require registry
access to download the version specified by the project's `packageManager` field. Offline, use
Node's built-in `node --run test` to run a project's `test` script if its dependencies are
available.

The first `claude` run in each home directory downloads the pinned release (about 300 MB) through
the gateway and checks its SHA-256, so the public images do not contain the binary. Manage sandboxes
with [`pnpm cluster sandbox`](../../scripts/cluster/README.md#sandbox).

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
pnpm --filter @pandoks.com/sandbox test
```

Run the [sandbox e2e suite](../e2e/README.md#running-a-suite) with the local images. The gateway
tests start OpenSSH locally and need `/usr/sbin/sshd`, `ssh`, `ssh-keygen`, `sftp`, and `curl`.

The default local build and push skip the amd64 PyTorch image (`ml-gpu/Dockerfile`). To use it on a
[GPU node](../../k3s/README.md#cloud-clusters), build and push it separately before running the
[PyTorch example](#pytorch-gpu). The e2e suite expects a CPU-only cluster and verifies that GPU
requests stay unscheduled.

```sh
pnpm --filter @pandoks.com/sandbox local:ml-gpu:build
pnpm --filter @pandoks.com/sandbox local:ml-gpu:push
```

## Persistent Workspaces

Dev is for one owner on a [trusted tailnet](../../k3s/README.md#workspace-access). The API allows
two managed workspaces per owner to start or run at once. To create or resume a third, suspend or
delete one first. Workspaces being suspended or deleted no longer count.

Each profile has an on-demand pool with zero idle pods. `workspace-coding` includes Git, `gh`,
Node.js, T3 Code (`t3`), Claude Code (`claude`), Codex (`codex`), and OpenCode (`opencode`). The
other profiles add Blender (`workspace-blender`), FFmpeg and ffprobe (`workspace-video`), or
Playwright Core (`workspace-web`). The Blender workspace and worker use the pinned official build on
amd64 and Ubuntu's Blender package on arm64. Check `blender --version` before switching
architectures.

The `web` profile starts Ardia in a separate container. It shares the workspace's loopback network
but has its own display and no mounts for the agent's home, project or SSH keys. Connect over the
Chrome DevTools Protocol (CDP) at `http://127.0.0.1:9222`. In the workspace shell, run the
[example script](#ardia-playwright) with `RUN_OUTPUT=page.png node script.cjs`. You can browse a
local app on `127.0.0.1`. Managed workspaces use the [workspace proxy](#gateway) on `:3129` for
allowlisted public HTTPS. Offline claims have no external access.

Managed workspaces keep the pod template and image references from creation. On resume, a tag can
point to a newer build. If a workspace uses a branch tag, save a snapshot before deleting the
branch. Once cleanup removes the image, the workspace may fail to resume.

Agent CLIs can run concurrently in separate Git worktrees and share the pod's resources. Codex's
command sandbox cannot create a nested user namespace under this gVisor configuration.

Keep repositories in subdirectories because root owns `/workspace`. Suspension and failed pod
replacement preserve `/home/sandbox` (including any saved credentials) and `/workspace` on the same
healthy node. Processes and `/tmp` are lost. A [saved Ardia profile](#browser-sessions) stays on
that node too. `local-path` neither enforces the 10 GiB home and default 20 GiB workspace requests
nor protects against node loss. To recover files on another node,
[save encrypted snapshots to your computer](../../scripts/cluster/README.md#workspace) and restore
one into a new, empty workspace. Save tool results under `/workspace` first. Snapshots exclude the
gateway's copy.

### SSH access

Before deploying to dev,
[prepare a `role=sandbox` gVisor worker](../../k3s/README.md#cloud-clusters). For Ardia, install its
seccomp profile and label the worker `sandbox.pandoks.com/ardia=true`. After deployment, sign in to
Tailscale with your [invited account](../../k3s/README.md#workspace-access) and open the
[dev portal](https://dev-workspaces.tailb2c81d.ts.net/) in your browser. Choose **New workspace**,
launch with your SSH public key and follow the SSH and desktop app instructions. Keep the private
key local. Direct port forwarding doesn't supply the Tailscale identity the portal requires.

You can also create a workspace through the API. Workspace requests accept JSON bodies up to 64 KiB
(`413` if larger) and reject unknown fields (`400`).

```sh
api=https://dev-workspaces.tailb2c81d.ts.net/api
curl -fsS "$api/options"
jq -n --arg key "$(cat ~/.ssh/id_ed25519.pub)" '{name:"app",profile:"coding",publicKeys:[$key]}' |
  curl -sS --fail-with-body --json @- "$api/workspaces" | jq
```

Creation returns `201` with the workspace. Check `GET /api/workspaces/{id}` using the returned `id`
until `state` is `running`. Check `message` if it stays `starting`. Use
`curl -fsS "$api/workspaces/<id>" | jq -r '.ssh.config, .ssh.knownHosts'` to decode the two SSH
entries. Copy the config into `~/.ssh/config` (include the relay only once) and the host keys into
`~/.ssh/known_hosts`. Run `ssh workspace-app` or use the same `ssh.host` alias in a desktop client.
OpenSSH uses `ProxyJump` through a relay with no shell. Any of your registered keys can reach your
workspaces through the relay. Each workspace then checks its own keys.

For local testing after deploy, keep these running in separate terminals. Use
`api=http://localhost:18080/api` above and add `-H 'Tailscale-User-Login: alice@example.com'` to
each local curl command. Anyone who can reach that port can impersonate a local user.

```sh
kubectl --context k3d-local-cluster -n sandbox-system port-forward deploy/workspace-access 18080:8080
kubectl --context k3d-local-cluster -n sandbox-system port-forward deploy/workspace-relay 2222:2222
```

`GET /api/options` lists your login (`user`), `profiles` with defaults and bounds, `hardware`,
`tools`, and `imageRegistries`. Choose `coding`, `blender`, `video`, or `web`. Request
`hardware: gpu` only if the workspace itself needs a GPU. [GPU workers](#pytorch-gpu) run
separately. At creation you can set `cpu` and `memory` limits, `storage` for `/workspace`,
`hardware`, `image`, and `tools`. The API keeps the profile's resource requests and gVisor
restrictions.

A custom image needs an allowed registry and digest (`ghcr.io/owner/name@sha256:<64 hex digits>`),
user `sandbox` (UID/GID 1000, home `/home/sandbox`, executable login shell), `/usr/sbin/sshd`,
`/bin/sh`, `env -0`, `grep`, and `tr`. To call workers, include a compatible `sandbox-run`, `curl`,
and `jq`. Use the HTTPS client and mount the public CA at `/etc/workspace/ca.crt` before running
tools in an older workspace. **Never sign in to accounts in an unreviewed image.** Code in the
workspace can read saved credentials and send them to allowed hosts.

`GET /api/workspaces` returns your `workspaces` array. For a workspace at `/api/workspaces/{id}`:

- `POST` to `/suspend` or `/resume` under that path to stop or restart the pod.
- `PUT` to `/keys` with `{"publicKeys":["ssh-ed25519 …"]}` replaces all keys (1–10, no sharing
  between owners). A running workspace can briefly report `starting` without restarting the pod. The
  pod sees changes after the kubelet refreshes its Downward API volume. Suspend to end existing
  sessions.
- **`DELETE` the workspace itself to remove all its volumes and its SSH host key** (`204`).

To prevent stale edits, include the `resourceVersion` from `GET /api/workspaces/{id}` in the JSON
body of `PUT` to `/keys` or [`/tools`](#workspace-tools), or `POST` to `/suspend` or `/resume`. If
omitted, including on a bodyless `POST`, the API uses the version it reads during the request. Any
change since that version, including a status update, returns `409` and saves nothing. Fetch the
workspace again and review the change before retrying.

### Browser sessions

**Private** is the default. Ardia clears its temporary files before each launch. The workspace API
limits Ardia's RAM-backed `/tmp` to 512 MiB per Web workspace. Offline claims use node disk. Closing
the viewer leaves the browser running. Suspend the workspace to end the session. Files an agent
saved to the project, screenshots, job results and records at websites can remain.

**Saved** is for a trusted, dedicated Web workspace. At creation, choose it in the portal or send
`"profile":"web","saveBrowser":true` without a custom image. This adds a separate 1 GiB storage
request for Ardia. Suspend closes Ardia so it can save persistent cookies and site data. Save your
work first, as pages can close without prompting. Session cookies, expired logins and recent changes
after a crash may require another sign-in. Changing modes takes a new workspace. The separate
`sandbox-run ardia` worker always starts fresh.

Browser downloads stay outside the project. Saved mode can keep them with the rest of Ardia's home.
The viewer listens only on the pod's loopback address. Keep its local SSH endpoint on a private Unix
socket.

**Every process in the workspace can use the signed-in browser through CDP**, even without tool
grants. Cluster operators can read its disk. Keep personal accounts and payment details off the
cluster. Workspace snapshots exclude the browser profile. Sign out at the site before deleting a
saved workspace.

For personal shopping, use a separate
[local Ardia profile](https://github.com/ardia-browser/ardia/blob/main/apps/docs/docs/spaces-and-profiles.md)
and a local agent. The cluster proxy blocks retail sites. Sign in yourself and review the order
before you pay.
[Ardia control](https://github.com/ardia-browser/ardia/blob/main/apps/docs/docs/cli/index.md) can
reach other tabs and accounts on your computer. Turn it off when finished.

If `GET /api/workspaces/{id}` returns `"browserViewer":true`, use your [SSH alias](#ssh-access) in
place of `workspace-shop` below. Keep this tunnel open in one terminal. Use a private Unix socket
because the viewer relies on SSH for authentication.

```sh
ssh -N -o ExitOnForwardFailure=yes -o StreamLocalBindUnlink=yes \
  -L "$HOME/.ssh/workspace-shop.ardia.sock:127.0.0.1:5902" workspace-shop
```

In a second terminal, open [TigerVNC](https://tigervnc.org/doc/vncviewer.html) with Unix socket
support. Pause the agent before taking control. On macOS, use the viewer path under
[Shared desktop](#shared-desktop).

```sh
vncviewer -SendClipboard=0 -AcceptClipboard=0 "$HOME/.ssh/workspace-shop.ardia.sock"
```

### Shared desktop

You and an agent can share display `:1` inside a workspace on the updated `coding`, `web`, `video`
and `blender` images. Ardia's browser has its own display.

Apps and agents share up to 2 GiB of memory. In an arm64 gVisor workspace, Blender alone used 1.72
GB of resident memory after two edits to the default scene. Running other apps or agents alongside
it can exhaust the workspace's memory.

For example, create a `blender` workspace named `studio`. In its SSH shell, start the display and
detach Blender so it keeps running when you disconnect.

```sh
workspace-display start
export DISPLAY=:1
setsid -f blender > /tmp/blender.log 2>&1 < /dev/null
```

Wait for Blender to draw the scene before taking a screenshot. An agent in the same workspace can
inspect the screen and move the shared pointer.

```sh
DISPLAY=:1 scrot -o /tmp/screen.png
DISPLAY=:1 xdotool mousemove 500 500
```

On your computer, keep this SSH tunnel open. VNC relies on SSH authentication and a private Unix
socket (mode `0600`). **Never forward it to a TCP port.** VNC has no separate password.

```sh
ssh -N -o ExitOnForwardFailure=yes -o StreamLocalBindUnlink=yes \
  -L "$HOME/.ssh/workspace-studio.vnc.sock:/tmp/display/vnc.sock" workspace-studio
```

In another local terminal, watch with [TigerVNC](https://tigervnc.org/doc/vncviewer.html). On Linux,
use a viewer with Unix socket support.

```sh
vncviewer -ViewOnly -SendClipboard=0 -AcceptClipboard=0 "$HOME/.ssh/workspace-studio.vnc.sock"
```

On macOS, if you installed TigerVNC in `/Applications`, run this instead.

```sh
/Applications/TigerVNC.app/Contents/MacOS/vncviewer -ViewOnly -SendClipboard=0 -AcceptClipboard=0 \
  "$HOME/.ssh/workspace-studio.vnc.sock"
```

To take control, pause the agent's input and reconnect without `-ViewOnly`. Keep both clipboard
flags to prevent sharing in either direction. Everyone on the display shares one keyboard and
pointer.

Close the viewer and tunnel to leave the desktop running. Save your work before running
`workspace-display stop` in the workspace, suspending it or replacing the pod. All three close the
GUI apps.

### Workspace tools

A profile selects the software available inside the workspace. By default tools run in separate
pods, so even a `coding` workspace can extract a video frame without installing FFmpeg. Each worker
receives one input and returns one output (up to 256 MiB each). It never mounts your home or project
volumes.

At launch, **Automatic** (omit `tools` and `deviceByTool`) grants a built-in image every cluster
tool listed by `GET /api/options` at creation. Custom images get none by default. **Choose tools**
to grant a specific list (`"tools":[]` for none), or choose a
[personal device or pool](#personal-devices). Every agent in the workspace can call the tools you
grant. These choices apply only to that workspace. The `command` worker is exclusive to
[owner jobs](#owner-jobs).

Use **Edit tools** or `PUT /api/workspaces/{id}/tools` to replace the list without restarting the
workspace. For the new `app` workspace above, substitute its ID for `<id>` and run these commands
locally with a clip in the current directory.

```sh
curl -fsS -X PUT "$api/workspaces/<id>/tools" --json '{"tools":["video-frame"]}' | jq .tools
ssh workspace-app mkdir -p /workspace/app
scp clip.mp4 workspace-app:/workspace/app/
ssh workspace-app sandbox-run video-frame /workspace/app/clip.mp4 /workspace/app/first.png
```

If your connection drops or K3s replaces the workspace pod, reconnect and use
[`sandbox-run runs`](#tool-workers) to find jobs and results. Workers belong to the workspace and
can keep running. Choosing **Suspend** in the portal or calling `POST /api/workspaces/{id}/suspend`
cancels unfinished jobs even if you resume immediately. Successful outputs remain available after
resume and after a gateway restart as long as the gateway disk survives. Deleting the workspace
discards its results.

Send `{"tools":[]}` to revoke all tools. Revoking a tool blocks status and output reads until you
restore the grant. Changing its assignment also blocks access to previous results unless they came
from a pool selection. Both changes cancel unfinished work on revalidation. The gateway checks
workers every minute and on device polls and heartbeats. Cluster workers, including Ardia with its
HTTPS access, can keep running until terminated. `sandbox-run delete <run-name>` still works while
access is revoked.

Each workspace can have one active or failed run **per tool**. Successful results free that slot.
Cluster workers can request up to 2 CPUs and 2 GiB in total. Workspaces, temporary agents and their
warm pods can request up to 2.25 CPUs and 2.25 GiB in total. Each group has its own
[eight-pod quota](../../k3s/overlays/sandbox/quota.yaml). Both share ephemeral storage. Grants
reserve no capacity.

The gateway keeps successful results without a time limit. They count toward the
[storage limits](#limits) shared with owner jobs. Save and verify results before deleting runs to
free space.

### Compute MCP

New managed workspaces with built-in images configure the `compute` stdio server. Codex reads
`/etc/codex/config.toml`. OpenCode uses the built-in server unless you set `OPENCODE_CONFIG` or
define a global `compute` entry, even a disabled one. On first use, Claude Code runs
`claude mcp add --scope user` and keeps any existing user-level `compute` server. T3 Code uses its
provider's tools. Start a new agent session to pick up configuration changes. Offline claims lack
gateway access. Older workspaces may lack the configuration or the run token. Save your files and
create a new workspace for the built-in setup.

Use `list_tools` to see current grants. Use the workspace shell for `coding`. Worker inputs and
outputs require absolute paths under `/workspace`. Call `video-frame` with
`{"input":"/workspace/app/clip.mp4"}` to get a run name. Check `run_status` with that name, then
call `save_output` with the name and a new `path` after `Succeeded`. Use `list_runs` to find jobs
after a disconnect or a submission with no reply. For pooled runs, both `run_status` and `list_runs`
show the chosen `target` (device ID or `cluster`). Saving keeps the run. To cancel it or delete its
saved result, use [`sandbox-run delete`](#tool-workers).

### Personal devices

To send jobs to a paired device, pin a tool to it or add it to your pool and assign a tool to the
pool.

**Only my pool** keeps tool execution off K3s. Your workspace and agents still run there. **Cluster
operators can read job inputs and outputs** because the shared gateway stores them in plaintext. Use
only trusted inputs and a [trusted tailnet](../../k3s/README.md#workspace-access).

Devices can extract a frame (`video-frame`) or render a packed `.blend` file (`blender` or NVIDIA
`blender-gpu`). The device-only `js-check` returns a syntax report for one JavaScript ES module
without running it or resolving imports. Ardia, Python scripts and temporary sandbox jobs require
cluster workers.

If you need no inbound Tailscale access, turn off **Allow incoming connections** in
[Tailscale preferences](https://tailscale.com/docs/features/client/manage-preferences) or run
`tailscale set --shields-up` on Linux. This blocks even your own remote SSH access over Tailscale.
Your computer stays visible and can still poll for work.

Before upgrading from a version without job slots, save your results and remove those devices from
**My devices**. The gateway requires a slot count in every saved registration. Pair each device
again with the new runner after upgrading.

1. On your untagged computer, sign in to Tailscale with your invited account. Start Docker with
   Linux containers over a local Unix socket or Windows named pipe. In
   [My devices](https://dev-workspaces.tailb2c81d.ts.net/#devices), open **Add a device** and choose
   your OS, processor, tools and **Jobs at once**. Start with one. Each job can use 2 CPUs and 4 GiB
   of memory. Only one GPU job can run per registration.
2. Follow the portal commands to build the images from a trusted checkout, download the unsigned
   runner for Linux, macOS or Windows (amd64 or arm64), pair and start it. Keep platform security
   enabled. Leave the terminal open. The runner opens no inbound port. Each job runs offline in a
   container with no host mounts. Agents get no host shell. Keep the pairing directory private. It
   must stay writable and support hard links. Allow 256 MiB per slot for temporary outputs. A crash
   or a Docker timeout can leave `output-*` files there or a `workspace-runner-<device-id>-<slot>`
   container that blocks a slot. On multi-slot GPU devices the GPU container ends in `-gpu`. Check
   for active jobs before removing an abandoned container with `docker rm --force <name>`. To
   restart, run the downloaded binary without arguments.
3. Turn on **In my pool** for each device you want to share across your workspaces. Pairing alone
   leaves it off. Enter a cost in cents per hour (default zero) and click **Save**. Cost only sets
   priority. The gateway considers online pool members with the tool and a free slot. It picks the
   lowest cost, then the fewest busy slots, then the lowest device ID.
4. In **New workspace** or **Edit tools**, choose **Only my pool** to reject jobs when no device
   qualifies, or **My pool, then the shared cluster** to allow K3s when the cluster offers the tool.
   At launch a pool preset enables every tool it supports, even with a custom image. On edit it
   keeps existing pins, turns off unsupported tools and leaves disabled tools off. Review the list
   before saving. You can pin a tool to one device even outside the pool. A pin queues when busy and
   fails when offline. Jobs never move or replay after assignment.
5. Try `sandbox-run video-frame /workspace/app/clip.mp4 /workspace/app/device.png` in the workspace
   with the [example clip](#workspace-tools) and `video-frame` enabled.

For manual setup, download `/api/downloads/workspace-runner-{linux|darwin|windows}-{amd64|arm64}`
(add `.exe` on Windows). Pass `pair --server <portal-url> --name <device-name>` and at least one
local image ID with `--video-image` (`workspace-video`), `--blender-image` (`sandbox-blender`) or
`--coding-image` (`workspace-coding`). `--slots` accepts 1–4 and defaults to 1. Add
`--runtime runsc` for gVisor if configured. On Linux or macOS you can use the same `--config <path>`
for `pair` and `run`. For the [local port forward](#ssh-access), use
`--server http://localhost:18080 --local-login alice@example.com`.

`--gpu` requires Docker access to a CUDA-capable NVIDIA GPU and a Blender image with CUDA support.
The runner renders a test scene at pairing and startup. The bundled amd64 image uses the official
Blender build. CUDA on arm64 is unverified. macOS cannot offer GPU jobs. Device GPU access is
independent of the cluster GPU flag.

`GET /api/devices` lists your devices, `pooled`, `costPerHour`, `slots` and `busy`. The busy count
includes input uploads, queued jobs and running jobs. To add a device to your pool and let one
workspace use only your pool for video, substitute the two IDs below. The first request requires
both settings (cost from 0 to 1,000,000 whole cents per hour). The second replaces **all** tools and
assignments for that workspace.

```sh
curl -fsS -X PUT "$api/devices/<device-id>" --json '{"pooled":true,"costPerHour":5}'
curl -fsS -X PUT "$api/workspaces/<id>/tools" \
  --json '{"tools":["video-frame"],"deviceByTool":{"video-frame":"devices"}}'
```

To avoid overwriting a more recent edit, include the settings you last read as
`"previous":{"pooled":false,"costPerHour":0}` in the first request. On HTTP 409, refresh before
saving again.

For tools also listed by `GET /api/options`, use `devices-or-cluster` to allow K3s as a second
choice. Set a `dev-…` ID for a pin or omit the tool from `deviceByTool` for K3s alone. You can save
a pool choice before pairing any devices.

Turn off **In my pool** to stop new pool assignments. Leave the runner open to finish accepted work.
Pins still apply. Before stopping the runner, stop sending it pinned jobs and wait for `busy` to
reach zero. Ctrl-C cancels active jobs. On Linux and macOS, `SIGTERM` lets claimed jobs finish. Give
service managers more than the 45-minute job deadline to allow for cleanup. On Windows, `SIGTERM`
cancels jobs. Both stops ask the gateway to mark the device offline. Once notified, the gateway
fails queued jobs with `DeviceOffline`. Restarting the runner makes it available on its next poll.

**Remove** (`DELETE /api/devices/{id}`) revokes the device. For workspace tools it cancels
unfinished work and deletes pinned runs and results. Successful pooled results survive removal.
[Owner jobs](#owner-jobs) keep their records and results even when pinned. To change images or
slots, remove the device, stop the runner and delete the config file printed during pairing. Pair
again, then add the new ID to your pool or update your pins.

A running job keeps its original deadline across a gateway restart if its next heartbeat reaches the
gateway before its 30-second lease expires. A restart can interrupt an input download or output
upload and fail the job. Queued jobs allow 30 seconds for the device to reconnect. A restart also
loses workspace device failure reports and submissions the gateway has yet to accept.

When Kubernetes can't confirm a workspace grant, the gateway accepts heartbeats, failure reports and
output uploads for claimed workspace runs. It blocks new workspace claims, input downloads and
result access until it can check the grant. If a run shows `VerifyingOutput`, the gateway has the
file. Wait for `Succeeded` before suspending.

A machine owner can inspect the jobs on that machine, so the gateway sends each device only its
owner's work.

### Offline claims

Native claims deny ingress and egress, including DNS and the gateway. They receive no gateway token
or model credentials. Provider sign-in, remote model calls and the `claude` download are
unavailable.

Create a claim without `spec.lifecycle.shutdownTime` for no expiry. The CLI's `create` and `run`
still create temporary sandboxes. For dev, replace `k3d-local-cluster` with
`dev-cluster.tailb2c81d.ts.net` and `sandbox local` with `sandbox dev`.

```sh
kubectl --context k3d-local-cluster -n sandbox create -f - <<'YAML'
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: my-workspace
spec:
  warmPoolRef:
    name: workspace-coding
YAML
kubectl --context k3d-local-cluster -n sandbox wait --for=condition=Ready sandboxclaim/my-workspace --timeout=5m
pnpm cluster sandbox local status my-workspace
pnpm cluster sandbox local exec my-workspace -- git init /workspace/app
```

Patch the backing `Sandbox` to suspend and resume, then check that the repository survived.

```sh
kubectl --context k3d-local-cluster -n sandbox patch sandbox my-workspace --type=merge -p '{"spec":{"operatingMode":"Suspended"}}'
kubectl --context k3d-local-cluster -n sandbox wait --for=delete pod/my-workspace --timeout=90s

kubectl --context k3d-local-cluster -n sandbox patch sandbox my-workspace --type=merge -p '{"spec":{"operatingMode":"Running"}}'
kubectl --context k3d-local-cluster -n sandbox wait --for=condition=Ready sandboxclaim/my-workspace --timeout=5m
pnpm cluster sandbox local exec my-workspace -- git -C /workspace/app status
```

**Deleting the claim removes both volumes and their contents.** Release it with
`pnpm cluster sandbox local delete my-workspace`.

## Owner jobs

Run a command or a [tool](#tool-workers) without a workspace. On dev, sign in to Tailscale on an
untagged computer with your [invited account](../../k3s/README.md#workspace-access). The API limits
job access to that login. Anyone using that computer can submit jobs and read your results.

**Keep secrets out of commands, uploads and logs.** Even for [personal devices](#personal-devices),
the gateway stores data in plaintext on one cluster node without backups. Trust both the cluster
operators and the machine running the job. Either can read your data.

Download the unsigned client from `/api/downloads/compute-{linux|darwin|windows}-{amd64|arm64}` (add
`.exe` on Windows). For example, save the
[Apple silicon build](https://dev-workspaces.tailb2c81d.ts.net/api/downloads/compute-darwin-arm64)
in Downloads and set it up for this terminal session.

```sh
chmod +x "$HOME/Downloads/compute-darwin-arm64"
compute() {
  "$HOME/Downloads/compute-darwin-arm64" --server https://dev-workspaces.tailb2c81d.ts.net "$@"
}
compute list
```

If macOS can’t verify `compute` on first launch, follow
[Apple’s guidance](https://support.apple.com/en-us/102445) and approve it only if you trust the
download from your own portal.

For local k3d, use only the [API port forward](#ssh-access) on loopback. Replace the server flags
with `--server http://localhost:18080 --local-login alice@example.com`. Keep that port private.

### Run a command

From a directory containing `README.md`, count its bytes and save the answer locally.

```sh
job="$(compute run --file README.md -- sh -c 'wc -c < README.md > "$RUN_OUTPUT"')" &&
  compute wait "$job" &&
  compute output "$job" bytes.txt &&
  cat bytes.txt
```

Commands run directly in `/workspace/project` in a fresh cluster pod with gVisor, Node.js and
FFmpeg. Use `sh -c` for shell syntax. The pod can reach only the gateway's worker API on port 8081.
Separate containers fetch the input and publish the result. The command gets no gateway token or
private key.

Repeat `--file` to send regular files with paths relative to the current directory. `--git HEAD`
sends the entire committed tree, excluding `.git` and local edits. With both flags, extra files keep
their paths from the repo root. From `src/`, `--git HEAD --file extra.js` adds `src/extra.js`.
Symlinks, submodules and duplicate paths fail.

Write one regular file to `$RUN_OUTPUT` or leave it absent for an empty result. Only successful jobs
publish a result. `output` checks its SHA-256 and requires a new path.

### Run a tool

Extract the first frame of `clip.mp4` on the cluster.

```sh
job="$(compute tool video-frame clip.mp4)" &&
  compute wait "$job" &&
  compute output "$job" first.png
```

The cluster offers `video-frame`, `blender`, `ardia`, `blender-gpu` and `ml-gpu` independently of
[workspace grants](#workspace-tools). GPU jobs can stay pending until the deadline without a
[GPU node](../../k3s/README.md#cloud-clusters).

For `video-frame`, packed Blender scenes (`blender`, `blender-gpu`) or the device-only `js-check`,
insert `--target devices` before the tool name to use your [personal pool](#personal-devices). Use
`--target devices-or-cluster` to allow a cluster worker when available, or `--target` with your
device ID to pin the job. Jobs never move after assignment.

### Recover and clean up

Ctrl-C stops waiting. Reconnect with `compute list`, then check `compute status "$job"`. The JSON
shows the chosen `target`, `phase`, `reason` when available, `exitCode`, `submittedAt`, `deadline`,
`startedAt` and `finishedAt` when known, and `inputBytes`. Success adds `outputBytes` and
`outputSHA256`. The start time records the command container starting, a cluster tool requesting
input or a device claiming work. These times measure elapsed time, including transfers.

`compute wait "$job"` returns zero on success, the command's nonzero status on failure or 125 for
client errors, cancellation or failure without a usable status. After a command exits, `wait` and
`compute logs "$job"` print the last 64 KiB of combined stdout and stderr if uploaded. Prebuilt
tools have no command logs.

- `compute cancel "$job"` stops work and keeps the record. Worker cleanup can take longer. After
  saving the result, use `compute delete "$job"` to remove the finished record, logs, result and
  submission key. Workspace deletion has no effect on these jobs.
- The gateway drops inputs when jobs end. Accepted jobs, logs and results survive a gateway restart
  on the same disk. Interrupted transfers can fail. Lost workers fail the job without replay.
  Removing a device or losing its lease fails unfinished work and keeps the records and results.

### Limits

- Each owner has four active job slots, including uploads and workers awaiting release. `--timeout`
  accepts whole seconds from 1s to 45m (default 45m). Time starts after input upload and includes
  the queue and result transfer.
- Input (including archive headers) and output are each limited to 256 MiB. New submissions reserve
  both limits plus 64 KiB for command logs. Stored files count at actual size.
- Jobs and [workspace runs](#workspace-tools) share 64 records and 2 GiB + 4 MiB per owner. The
  gateway-wide limit is 3.5 GiB + 4 MiB, including temporary sandbox runs. Both byte limits include
  logs. If submission returns `507`, save results and delete finished jobs or runs to free space.

### Jobs API

`POST /api/jobs/{tool}` takes `application/octet-stream` and an `Idempotency-Key` of 32 lowercase
hex digits. Send the tool's file or, for `command`, an uncompressed tar starting with `job.json`
(`{"argv":["node","--test"]}`) followed by files under `files/`. The optional headers
`X-Compute-Target` and `X-Compute-Timeout-Seconds` default to `cluster` and `2700`.

The CLI generates a key per submission. If you lose the reply, check `compute list` before repeating
the same submission with the printed `--key`. The API returns 202 for a new job and 200 for an
identical request while the record exists.

If the pinned device is offline or the pool has no free device for the tool and the cluster can't
take the job, the API returns 409 with `"refused": true`. On the first submission, this means the
job didn't start. Reusing the key during upload or changing the input, tool, target or timeout
returns 409 without `refused`. The earlier job may have started.

Send `Prefer: wait=10` with `GET /api/jobs/{name}` to wait up to ten seconds for the job to end. The
gateway holds up to four requests per job and returns the current status immediately for any extra
requests. `compute wait` repeats the request while the job is pending or running.

`GET /api/jobs` lists your jobs. At `/api/jobs/{name}`, use `GET` for status, `GET` on `/logs` or
`/output` for command logs or a successful result, an empty `POST` to `/cancel` to stop work, and
`DELETE` on the job itself after it ends.

## Job workflows

In [Jobs](https://dev-workspaces.tailb2c81d.ts.net/#jobs), choose **Video frame** and **Shared
cluster**, select `clip.mp4` and click **Submit job**. When it succeeds, open the job and choose
**Download result** for a PNG of the first frame. The browser checks its SHA-256 before saving.

**Your jobs** also lists [CLI jobs](#owner-jobs). Open a job to read command logs, cancel active
work or delete a finished job. Expand **Run your own programs from a terminal** to download
`compute`.

### GitHub Actions

Use an existing trusted self-hosted runner with Git and `compute` on `PATH`. Sign in to Tailscale on
that untagged machine as the invited owner. Anyone running code there can act as you. Keep untrusted
pull requests off it. Compute has no GitHub integration and registers no runners.

For a Node.js project whose tests run offline using only committed files, add this step after
checkout.

```yaml
- name: Test the checked-out commit
  run: compute --server https://dev-workspaces.tailb2c81d.ts.net run --wait --git HEAD -- node --test
```

`--wait` prints the job name to stderr and the last 64 KiB of available command logs to stdout.
`run --wait`, `wait` and `logs` insert a space in leading `::` and in `##[` anywhere on a line, even
with combining marks between characters. This keeps GitHub Actions from treating log text as
workflow commands.

A nonzero exit fails the step. Keep secrets out of the commit and logs. Canceling the workflow can
leave a job running. Stop it in **Jobs**.

### Encode clips with FFmpeg

After [terminal setup](#owner-jobs), pass 1–64 clips per command. Use distinct names before the
extension, ignoring case. The cluster encodes up to four clips at once.

```sh
compute video --out encoded intro.mov interview.mov
```

Your jobs and workspace runs [share 64 records and 2 GiB + 4 MiB](#limits). Each new clip uses one
record and reserves 256 MiB for input and 256 MiB for output, so a large batch can hit the storage
limit first. Leave a few KiB of the input limit for archive headers and job metadata.

FFmpeg encodes the first video stream as H.264 and the first audio stream, if present, as AAC. Keep
each MP4 with its record, for example `encoded/intro.mp4` and `encoded/intro.mp4.json`.

- After Ctrl-C or a disconnect, repeat the same command. It reuses retained jobs and skips clips
  whose input and output hashes still match the record. Delete failed or canceled jobs before
  retrying.
- If only the `.mp4.json` record remains, repeat the command to download the MP4 again. If the job
  is gone, move the record aside first to re-encode the clip.
- On exFAT and other disks, a hard stop during the final copy can leave a partial file. If a file
  conflicts, move it aside or choose another `--out`. The client never overwrites it.
- Save and play the clips to verify them, then delete finished jobs in **Jobs** to free space.

### Check a PostgreSQL backup locally

`compute restore` uses only local Docker. It needs Linux containers, a Unix socket or Windows named
pipe and an official PostgreSQL 16 or 18 image already on the machine. Use only trusted images,
custom-format dumps (`pg_dump --format=custom`) and checks. The dump and SQL can execute code.

For a backup of 5,000 photos, save `SELECT count(*) = 5000 FROM public.photos` in `check.sql` and
use the `SHA256SUMS` file saved with the backup.

```sh
image="$(docker image inspect --format '{{.Id}}' postgres:18-trixie)" &&
  compute restore --image "$image" --check check.sql --manifest SHA256SUMS library.dump
```

The restore must find at least one row in an ordinary user table. Tables owned by extensions don't
count. It skips ownership, privileges and tablespaces. Both extra checks are optional.

- `--manifest` verifies every file listed by `sha256sum` before restore. The manifest must list the
  dump and may list other regular files. Paths must stay under its directory and avoid symlinks.
- `--check` runs up to 1 MiB of SQL after restore. It must print at least one line and only `t` on
  each line.

The offline container has 30 minutes, 2 CPUs and 4 GiB of RAM. The dump and restored database must
fit together in 3 GiB of temporary memory. The client tries to remove the container even on Ctrl-C.
A Docker timeout can leave a stopped container or one that never started. Once Docker responds, run
the cleanup command printed with the container name.

## Gateway

`gateway/` runs in `sandbox-system` on ordinary nodes as a single `Recreate` Deployment backed by a
`4Gi` `ReadWriteOnce` `local-path` PVC (`/data`, no backups, Service `sandbox-gateway`, ClusterIP
`10.43.0.50`) over IPv4 only.

Ports `:8080`–`:8083` use HTTPS with certificates from `internal-ca-issuer`. Workers and temporary
sandboxes mount the CA certificate alongside their projected token. In temporary sandboxes,
`NODE_EXTRA_CA_CERTS` points Node.js to `/var/run/secrets/sandbox-gateway/ca.crt`. Configure other
clients to trust that CA for gateway requests. Managed workspaces use `/etc/workspace/ca.crt`. Only
`workspace-access` has the client identity required for mutual TLS on `:8083`. Both CONNECT proxies
still use plain HTTP.

- **Egress proxy (`:3128`)**: HTTP `CONNECT` proxy on port `443` for the `--allow-host` entries in
  `k3s/overlays/sandbox/gateway.yaml`. A `net.Dialer.Control` hook refuses non-public IPv4 ranges
  before connecting, and concurrent tunnels are capped. The allowlist limits where a sandbox can
  connect, but it does not stop data from being sent to an allowed host.
- **Workspace proxy (`:3129`)**: only API-managed workspaces get
  `HTTPS_PROXY=http://10.43.0.50:3129`. It adds `--workspace-allow-host` entries for OpenAI and
  Anthropic to the standard HTTPS allowlist. Use your own accounts. Workspaces have no direct
  internet or DNS. Their only other gateway port is `:8082`.
- **LLM proxy (`:8080`)**: reverse proxy accepting `POST` only on `/v1/messages`,
  `/v1/chat/completions`, and `/v1/responses`. It enforces an `api/` model prefix, replaces caller
  credentials with `--llm-api-key`, forwards only allowed request headers, caps bodies at `16 MiB`,
  and streams responses. `k3s/overlays/sandbox/template/template.yaml` sets Claude Code's
  `ANTHROPIC_DEFAULT_*_MODEL` aliases to `api/` models so default `claude` invocations pass that
  check. `k3s/overlays/dev/` adds the upstream flags and the Tailscale egress Service. On `local`,
  no upstream is configured and valid requests return `503`.
- **Owner jobs and personal devices (`:8083`)** go through `workspace-access`. The gateway checks
  the owner's login and, for runner requests, the device credential. For workspace runs it also
  checks the running workspace, tool grant and `sandbox.pandoks.com/device-by-tool` assignment.
  Owners submit [jobs](#owner-jobs) directly without a workspace. Idle polls with `Prefer: wait=10`
  wait up to ten seconds. A wake-up (`200 {}`) tells the runner to poll again to claim work. The
  runner sends heartbeats every five seconds and stops the job on refusal or expiry of its 30-second
  lease. Device work shares four slots per owner and eight overall. Failed workspace device runs
  hold a slot for up to five minutes. Failed owner jobs release the device slot and keep their
  records.
- **Tool runs**: temporary agent sandboxes (`:8080`) and managed workspaces (`:8082`) can call
  `GET /v1/tools`, `POST /v1/runs/{tool}`, `GET /v1/runs/{name}`, `GET /v1/runs/{name}/output` (only
  after `Succeeded` with `exitCode` 0 for cluster workers or `null` for devices), and
  `DELETE /v1/runs/{name}`. Managed workspaces can also list accessible runs with `GET /v1/runs`.
  They use a projected pod token at `/etc/workspace/run_token` with audience `workspace-runs`.
  Temporary jobs use `/var/run/secrets/sandbox-gateway/token` with audience `sandbox-gateway`. The
  gateway verifies the audience and pod binding with TokenReview, follows the pod's owners to the
  managed Sandbox or SandboxClaim (`401` or `403` on failure), then checks
  `sandbox.pandoks.com/tools` on the managed Sandbox or the temporary job's SandboxClaim. Workers
  authenticate on `:8081` for `GET /input` and `PUT /output`. Command jobs also use `PUT /logs`. The
  gateway removes `input` after storing the output and accepts repeat uploads only for identical
  bytes. For workspace and temporary sandbox runs each worker request rechecks the live parent's
  grant. Temporary jobs allow one active or retained run **total**. Managed workspaces allow one
  active or failed run per tool (`409` on conflict). The resulting child `run-*` claims target
  `sandbox-<tool>` (`envVarsInjectionPolicy: Disallowed`, `failedPodPolicy: Retain`,
  `restartPolicy: Never`), carry a non-controller `ownerReference` and
  `sandbox.pandoks.com/parent-uid` label for the workspace Sandbox or temporary claim, expire after
  an hour (or sooner at the temporary claim's shutdown time) with `ttlSecondsAfterFinished: 300`,
  and enforce `activeDeadlineSeconds` (`2700` / 45m for tool workers). Deleting or expiring the
  parent revokes worker auth and garbage-collects the child claim. Gateway GC removes orphaned
  `/data/run-*` directories every minute. Operator `sandbox <env> status <run>` (JSON) and
  `logs <run>` inspect worker claims directly.

**Network and RBAC:** `sandbox-worker` pods (`command`, `blender`, `blender-gpu`, `ml-gpu`,
`video-frame`) can only connect to `sandbox-gateway:8081` (no `:3128` internet egress, no `:8080`
LLM/runs API, no DNS). Neither the command container nor the Ardia sidecar mounts a gateway token or
key. `sandbox-ardia` pods also carry `app.kubernetes.io/component=ardia` and can reach allowlisted
HTTPS hosts through `sandbox-gateway:3128` with no `:8080` access and no DNS. Gateway RBAC grants
`create` on `tokenreviews` cluster-wide plus `get` on `pods`/`sandboxes` and
`get,list,create,delete` on `sandboxclaims` in `sandbox`.

Each egress proxy has 512 tunnel slots. Gateway clients share 8 LLM request slots and 8 concurrent
run transfer slots, so if one sandbox holds all slots of a kind, others get `503` for those requests
until that sandbox finishes, is deleted, or expires. Very large requests from one sandbox can
exhaust gateway memory and force a restart, dropping every sandbox's connections for a few seconds.

## Tool Workers

Temporary agent sandboxes and built-in SSH workspace images include `sandbox-run`. Use
`sandbox-run --list` to print granted tools in alphabetical order. The list includes enabled cluster
tools and, in managed workspaces, tools assigned to personal devices, for example
`{"tools":["ardia","js-check","video-frame"]}`.

```sh
sandbox-run <tool> <input-path> <output-path>
sandbox-run --detach <tool> [<input-path>]
sandbox-run video-frame <clip.mp4 >first.png
sandbox-run runs
sandbox-run output <run-name> [<output-path>]
sandbox-run <status|delete> <run-name>
```

With file paths, `sandbox-run` reads an existing regular file and creates a new file atomically
under `/workspace`, refusing symlink escapes, overwrites, and special files. This works without
shell redirection for agents with `Bash(sandbox-run:*)`. Without paths it reads stdin and writes
stdout. `--detach` reads the input file or stdin and prints the run name immediately.

In a **managed workspace**, reconnect to the same workspace and check `sandbox-run runs` before
retrying a submission. It lists accessible runs, including detached jobs, as
`{"runs":[{"name":"run-abc","tool":"video-frame","phase":"Succeeded"}]}`. Blocking commands delete
the run only after saving to an explicit output path under `/workspace`. If they fail, are
interrupted or write to stdout, even when redirected to a file, they keep it. A failure prints the
recovery commands. Check `status` again, because a run reported as `Failed` can still finish storing
its output and become `Succeeded`. If it stays `Failed`, delete it to free the tool for a retry.

In a **temporary sandbox**, blocking commands delete the run on completion or if interrupted while
waiting. If a status check or download fails, they keep the run and print its name on stderr. For
recovery, keep the parent sandbox alive with `create` and use `sandbox-run --detach` inside it. The
`pnpm cluster sandbox` commands `tool` and attached `run` delete their parent sandbox on exit. Fetch
results within five minutes of worker exit and before either claim expires. Only managed workspaces
support `sandbox-run runs`. If a submission gets no reply, retry in the same temporary sandbox. If
an active or retained run blocks the retry, the `409` response names it.

Check `sandbox-run status <run-name>` for a retained run or one named in a submission error. On
success, use `sandbox-run output <run-name> [<output-path>]` to save the result or stream it to
stdout. Verify the output, then run `sandbox-run delete <run-name>` to free space. Failed cluster
runs keep logs until deletion or expiry. For device failures, check the runner terminal for the
error and `status` for the reason.

### Video frame (CPU)

`video-frame` uses FFmpeg in `workspace-video` to extract the first frame as a PNG. Input is limited
to MP4/MOV, MKV/WebM, AVI, and MPEG-TS. See the [workspace example](#workspace-tools).

### Blender (CPU)

In K3s, `sandbox-blender` runs under `sandbox-worker`, which downloads `RUN_INPUT`
(`/workspace/input`), executes `sandbox-blender`, and uploads regular file `RUN_OUTPUT`
(`/workspace/output`).

- **Packed `.blend` input** (uncompressed `BLENDER`, zstd, or gzip magic): renders frame 1 with
  Cycles CPU (`--factory-startup --disable-autoexec --threads 2`) to PNG at `RUN_OUTPUT`.
- **Python script input** (any other non-empty file): runs with
  `--factory-startup --threads 2 --python-exit-code 1` and writes a regular file to `RUN_OUTPUT` (if
  Blender appends `.png`, `sandbox-blender` moves `${RUN_OUTPUT}.png` to `RUN_OUTPUT`):

```python
import os
import bpy

scene = bpy.context.scene
scene.render.engine = "CYCLES"
scene.cycles.device = "CPU"
scene.cycles.samples = 16
scene.render.image_settings.file_format = "PNG"
scene.render.filepath = os.environ["RUN_OUTPUT"]
bpy.ops.render.render(write_still=True)
```

### Blender (GPU)

In K3s, `blender-gpu` targets `sandbox-blender-gpu` and runs `/usr/local/bin/sandbox-blender --gpu`
in the `sandbox-blender` image. It accepts one packed `.blend` file (uncompressed `BLENDER`, zstd,
or gzip magic) and rejects Python scripts, rendering frame 1 with
`--factory-startup --disable-autoexec --threads 2` and `--cycles-device CUDA` to PNG at
`RUN_OUTPUT`.

The template requests `nvidia.com/gpu=1` on `kubernetes.io/arch=amd64` `role=sandbox` gVisor nodes
with no CPU fallback. Without compatible hardware, runs stay `Pending` (`Unschedulable`) until
deleted or expired. For a temporary claim, pass `--tool blender-gpu`. For a
[managed workspace](#workspace-tools), the owner grants `blender-gpu` with
`PUT /api/workspaces/{id}/tools` when `workspace-access` has `--gpu`. Use detached mode (for example
`sandbox-run --detach blender-gpu scene.blend`) to inspect `status`, fetch `output` after
`Succeeded`, or `delete` a `Pending` run. See [k3s/README.md](../../k3s/README.md#cloud-clusters)
for GPU node prerequisites.

### PyTorch (GPU)

`ml-gpu` runs one Python script on a cluster NVIDIA GPU with PyTorch and CUDA. It has the same
[node requirements](../../k3s/README.md#cloud-clusters) as `blender-gpu`, with no internet or
personal device support. Use `--tool ml-gpu` for a temporary sandbox or enable `--gpu` on
`workspace-access` to offer it to standard and GPU workspaces.

Save this as `sum.py` in your project and run `sandbox-run ml-gpu sum.py sum.txt` to write `6`.

```python
import os
from pathlib import Path

import torch

total = torch.tensor([1, 2, 3], device="cuda").sum().item()
Path(os.environ["RUN_OUTPUT"]).write_text(str(total))
```

### Ardia (Playwright)

For a fresh browser in a separate pod, grant `--tool ardia` to a temporary sandbox or select `ardia`
in [workspace tools](#workspace-tools) on any profile. Run `sandbox-run ardia script.cjs page.png`.
This browser cannot reach an app on the parent workspace's loopback address.

`sandbox-ardia` runs `node /workspace/input` under `sandbox-worker` once Ardia is ready. For
allowlisted public HTTPS, use `page.goto(url)`. Ardia uses `HTTPS_PROXY=http://10.43.0.50:3128`
automatically, but the worker's Node.js `fetch()` does not. The browser stops when the worker exits.
Write a PNG to `process.env.RUN_OUTPUT` with an explicit type because `/workspace/output` has no
extension.

```js
const { chromium } = require('playwright-core');

(async () => {
  const browser = await chromium.connectOverCDP('http://127.0.0.1:9222');
  try {
    const page = await browser.contexts()[0].newPage();
    try {
      await page.setContent('<h1>OK</h1>');
      await page.screenshot({ path: process.env.RUN_OUTPUT, type: 'png' });
    } finally {
      await page.close();
    }
  } finally {
    await browser.close();
  }
})();
```
