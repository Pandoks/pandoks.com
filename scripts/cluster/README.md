# Cluster CLI

This directory contains the shell-based CLI used for managing local k3d clusters, shared
dependencies, and Kubernetes resources during development. All commands are POSIX-compliant `sh`
scripts—no Bash-specific features are required.

## Entry Point

```sh
./scripts/cluster/main.sh <command> [subcommand] [options]
```

Use `help`, `--help`, or `-h` at the top level or with `k3d`, `k3d deps`, `deploy`, `sandbox`, or
`workspace` to view detailed options. Package scripts in `package.json` are wired directly to
`./scripts/cluster/main.sh`, so you can invoke everything via `pnpm` as well.

## Top-Level Commands

| Command     | Description                                                 |
| ----------- | ----------------------------------------------------------- |
| `k3d`       | Manage the local k3d cluster and dependencies.              |
| `deploy`    | Deploy environment overlay (local, dev, or prod).           |
| `sandbox`   | Manage isolated gVisor sandboxes (local or dev).            |
| `workspace` | Save SSH workspace files to your computer and recover them. |

## k3d Subcommands

```sh
./scripts/cluster/main.sh k3d <subcommand>
```

| Subcommand | Description                                                                   |
| ---------- | ----------------------------------------------------------------------------- |
| `up`       | Create `local-cluster` on pandoks-net (`agent-2` is the gVisor sandbox node). |
| `down`     | Delete the cluster if it exists.                                              |
| `start`    | Start an existing cluster.                                                    |
| `stop`     | Stop the running cluster.                                                     |
| `restart`  | Stop and start the cluster sequentially.                                      |
| `deps`     | Manage Docker Compose dependencies (up/down/restart).                         |

## deploy

`deploy` applies environment-specific kustomize paths to the cluster:

```sh
./scripts/cluster/main.sh deploy <local|dev|prod> [--bootstrap] [--dry-run] [--kubeconfig <PATH>] [--quiet]
```

Without `--bootstrap`, deploys the **overlay** at `k3s/overlays/<env>`. With `--bootstrap`, deploys
the **bootstrap layer** at `k3s/bootstrap/<env>` instead (helm charts, CRDs, base resources). The
two are separate kustomize paths — to deploy a fresh cluster end-to-end, run
`deploy <env> --bootstrap` first, then `deploy <env>` again without the flag.

| Environment | Description                                                                                                                                                                                        |
| ----------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `local`     | Local k3d cluster. ImageRegistry: `local-registry:5000`, ImageTag: `latest`. Reads the `dev` stack.                                                                                                |
| `dev`       | Dev cloud cluster. ImageRegistry: `ghcr.io/pandoks`, ImageTag: sanitized branch name (non-`[a-zA-Z0-9._-]` runs -> `-` per `docker/metadata-action`, or `latest` on `main`/`master`). Reads `dev`. |
| `prod`      | Production cloud cluster. ImageRegistry: `ghcr.io/pandoks`, ImageTag: `latest`. Reads `production`.                                                                                                |

| Option         | Description                                                                  |
| -------------- | ---------------------------------------------------------------------------- |
| `--bootstrap`  | Apply `k3s/bootstrap/<env>` (helm charts + CRD providers) and wait for CRDs. |
| `--dry-run`    | Render templates without applying.                                           |
| `--kubeconfig` | Kubeconfig file for kubectl operations.                                      |
| `--quiet`/`-q` | Suppress status messages; with `--dry-run`, output only YAML.                |

You will be prompted to confirm the destination kubectl context before anything is applied (unless
using `--dry-run`).

### Template Variables

The `deploy` command renders templates with these substitutions before applying:

| Variable                | Description                                    |
| ----------------------- | ---------------------------------------------- |
| `${ImageRegistry}`      | Container registry (local-registry or GHCR).   |
| `${ImageTag}`           | Image tag (`latest` or sanitized branch name). |
| `${IsLocal}`            | `'true'` or `'false'` for conditional logic.   |
| `${<Output>}`           | Any Pulumi stack output by name.               |
| `${<Secret> \| base64}` | Base64 encode a secret value.                  |

## sandbox

`sandbox` creates, executes commands in, inspects, streams logs from, lists, and deletes isolated
gVisor sandboxes via `SandboxClaim`s in the `sandbox` namespace. It refuses `prod`. For
[offline claims](../../packages/sandbox/README.md#offline-claims), use `kubectl` to create, suspend,
and resume. Use `list`, `status`, `exec`, and `logs` as usual. **`delete` removes both persistent
volumes.** Manage [SSH workspaces](../../packages/sandbox/README.md#ssh-access) through their API.

```sh
./scripts/cluster/main.sh sandbox <local|dev> <subcommand> [options] [args...]
```

| Subcommand | Description                                                                                                                 |
| ---------- | --------------------------------------------------------------------------------------------------------------------------- |
| `create`   | Claim a sandbox from the warm pool, wait until Ready, and print only its name to stdout.                                    |
| `exec`     | Run a command in a sandbox and return its exit code.                                                                        |
| `run`      | Run a command or shell in a new sandbox and delete it on exit, or submit with `--detach` and print only its name.           |
| `tool`     | Run one tool via `sandbox-run <name>` over binary noninteractive stdin/stdout in a temporary sandbox and delete it on exit. |
| `status`   | Print JSON status (`name`, `pod`, `phase`, `exitCode`, `reason`, `message`, `expiresAt`).                                   |
| `logs`     | Print or `--follow` container logs for a sandbox.                                                                           |
| `list`     | Print active claims (`NAME`, `READY`, `CREATED`, `EXPIRES`).                                                                |
| `delete`   | Delete a claim and wait until its backing pod is gone.                                                                      |

| Option          | Subcommands     | Description                                                                                                                          |
| --------------- | --------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| `--detach`      | `run`           | Submit `<command>` to the cold `sandbox-run` pool without waiting.                                                                   |
| `--follow`/`-f` | `logs`          | Stream logs until the container exits.                                                                                               |
| `--ttl`         | `create`, `run` | Lifetime from claim creation (`<N><s\|m\|h>`, default `1h`). Expiry deletes the sandbox. Dates after 9999 are invalid.               |
| `--repo`        | `create`, `run` | GitHub repository name without the owner (`[A-Za-z0-9._-]+` except `.` and `..`). Repeat for each repository.                        |
| `--tool`        | `create`, `run` | Async worker tool name (lowercase DNS label, not `run`). Repeat for each tool; sets `sandbox.pandoks.com/tools` (absent by default). |

On dev, `--repo` grants every process in the sandbox read access to the named repositories in the
GitHub App installation. Git over HTTPS uses the [gateway](../../packages/sandbox/README.md#gateway)
automatically. Local records the names but has no GitHub App.

`--tool` sets `sandbox.pandoks.com/tools` on the `SandboxClaim`; the gateway controls which tool
names are enabled (`ardia`, `blender`, `blender-gpu`, `ml-gpu`, and `video-frame`). `tool <name>`
runs `run --tool <name> -- sandbox-run <name>` with no TTY so stdin/stdout stay binary-clean and
stderr stays separate; invoke `./scripts/cluster/main.sh` or `pnpm --silent cluster` when
redirecting binary streams so `pnpm` does not write a header to stdout. Each tool run transfers one
file up to 256 MiB each way, allows one active or retained `run-*` child per temporary sandbox, and
can be inspected directly from the host CLI with `status` (JSON) and `logs`.

`blender-gpu` accepts one packed `.blend` file and requests `nvidia.com/gpu=1` on an `amd64`
`role=sandbox` gVisor node with no CPU fallback (see
[k3s/README.md](../../k3s/README.md#cloud-clusters) for GPU node prerequisites).
[`ml-gpu`](../../packages/sandbox/README.md#pytorch-gpu) runs one PyTorch script with the same GPU
requirements. On a CPU-only cluster both jobs stay Pending until deleted or expired. For local GPU
testing, [build and push the ML image separately](../../packages/sandbox/README.md).

`ardia` runs a CommonJS `playwright-core` script that connects to Ardia on `127.0.0.1:9222` in the
worker pod. Public HTTPS requests go through the allowlist on `sandbox-gateway:3128`. `video-frame`
extracts the first frame as a PNG using FFmpeg on CPU. It accepts only MP4/MOV, MKV/WebM, AVI, and
MPEG-TS.

`exec` and attached `run` always forward stdin. They allocate a TTY only when stdin and stdout are
both terminals. Otherwise stdout and stderr stay separate. With no command, both require a terminal
and open `/bin/bash`.

`run --detach` requires a command and passes argv in `SANDBOX_ARGV` on the `SandboxClaim` (executed
directly without shell evaluation). **Do not pass secrets in argv**, since claim and pod specs are
readable in Kubernetes. Pods cap runtime at 55m. Logs and status stay available for 5m after exit or
until the claim expires, whichever comes first.

If the CLI warns that a sandbox may exist, check `status` with the name printed on stderr. A
leftover sandbox expires at its `--ttl`. A signal to `exec` stops the local `kubectl`. The command
inside the sandbox can keep running until the sandbox is deleted.

## workspace

`workspace` saves encrypted snapshots of `/workspace` and `/home/sandbox` from an
[SSH workspace](../../packages/sandbox/README.md#ssh-access) to your computer, so losing the node or
deleting the workspace doesn't lose your files. Your computer connects out with your existing SSH
alias, and the workspace never receives the snapshot password. Snapshots exclude the separate Ardia
profile. Sign in again after restoring to a new workspace.

```sh
./scripts/cluster/main.sh workspace <init|save|watch|list|restore> [args...]
```

| Subcommand                              | Description                                                                          |
| --------------------------------------- | ------------------------------------------------------------------------------------ |
| `init`                                  | Create the repository and a random password in `~/.pandoks/workspace-recovery`.      |
| `save <ssh-alias>`                      | Save one snapshot of a running workspace.                                            |
| `watch <ssh-alias>`                     | Save now and again 15 minutes after each attempt ends, until you press Ctrl-C.       |
| `list`                                  | List snapshots with their ID, time, SSH alias (`Host`), and size.                    |
| `restore <snapshot-id> <new-ssh-alias>` | Copy a snapshot into a new workspace. It refuses a workspace that already has files. |

Use macOS, Linux, or Windows through WSL, with OpenSSH and
[restic](https://restic.readthedocs.io/en/stable/020_installation.html) 0.19 or newer. Custom
workspace images also need GNU `find` and GNU `tar`.

Run `init` once and copy `~/.pandoks/workspace-recovery/password` to your password manager. Then
leave `watch` running in a terminal for each workspace.

```sh
./scripts/cluster/main.sh workspace init
./scripts/cluster/main.sh workspace watch workspace-app
```

`save`, `watch`, and `restore` use SSH without prompts. Add the host keys to `~/.ssh/known_hosts`
and load passphrase-protected keys into `ssh-agent`. For cron, launchd, or a systemd timer, put
`restic` on the job's `PATH` and check that SSH works without prompts in the job's environment.
Scheduled jobs may lack access to your `ssh-agent`.

To recover, create a new workspace, add its SSH entries, and restore an ID from `list`. Don't open
the new workspace in an editor or agent first, since that can create files in its home.

```sh
./scripts/cluster/main.sh workspace list
./scripts/cluster/main.sh workspace restore 1a2b3c4d workspace-app-recovered
```

Files are unpacked only inside the new workspace, never on your computer. If a restore fails
partway, create another new workspace and try again.

- **You can lose changes made since the last successful save.** Nothing is saved while your computer
  is asleep or offline, or while the workspace is suspended. Check `list` for the latest time.
- `watch` exits if it can't open the repository at startup. After that it reports failed saves and
  keeps running. Saves fail on unreadable files or if only directories and sockets are present.
  Failed or interrupted saves add no snapshot and leave earlier ones unchanged.
- Files can change during a save. Stop databases and other writers first if their files must match
  each other. Running processes and `/tmp` aren't saved.
- **Snapshots include credentials saved in the home directory**, such as agent logins. The password
  sits beside the repository, so encryption protects copies of the repository but not a stolen
  unlocked computer. The snapshots are also lost if that disk fails, unless you copy them elsewhere.
- Every save reads and transfers all files, but stores only new data. Nothing is deleted
  automatically. To thin old snapshots, use
  [`restic forget --prune`](https://restic.readthedocs.io/en/stable/060_forget.html) with
  `--repo ~/.pandoks/workspace-recovery/repository` and
  `--password-file ~/.pandoks/workspace-recovery/password`. If an interrupted command leaves a stale
  lock, run `restic unlock` with the same two options.

## Examples

### One-Shot and Detached Sandboxes

```sh
./scripts/cluster/main.sh sandbox local run --ttl 15m -- sh -c 'uname -a && git clone --depth 1 https://github.com/octocat/Hello-World.git /workspace/hello && ls /workspace/hello'
./scripts/cluster/main.sh sandbox dev run --repo example -- git clone https://github.com/OWNER/example.git

claim=$(./scripts/cluster/main.sh sandbox local run --detach --ttl 10m -- sh -c 'echo hello && uname -a')
./scripts/cluster/main.sh sandbox local logs "${claim}" --follow
./scripts/cluster/main.sh sandbox local status "${claim}"
./scripts/cluster/main.sh sandbox local delete "${claim}"
```

### Tool Workers

Use `./scripts/cluster/main.sh` or `pnpm --silent cluster` for clean binary input/output. See
[packages/sandbox/README.md](../../packages/sandbox/README.md#tool-workers) for Blender CPU/GPU
inputs and [Ardia scripts](../../packages/sandbox/README.md#ardia-playwright), and
[k3s/README.md](../../k3s/README.md#cloud-clusters) for Ardia and GPU node prerequisites.

```sh
# Direct one-shot runs (binary stdin/stdout)
pnpm --silent cluster sandbox local tool blender <scene.blend >frame.png
pnpm --silent cluster sandbox local tool ardia <script.cjs >page.png
pnpm --silent cluster sandbox local tool video-frame <clip.mp4 >first.png

# Detached Blender CPU run inside a named live parent (max 256 MiB each way, 1 child per parent)
parent=$(pnpm --silent cluster sandbox local create --ttl 30m --tool blender)
run=$(pnpm --silent cluster sandbox local exec "${parent}" -- sandbox-run --detach blender <scene.blend)
pnpm --silent cluster sandbox local exec "${parent}" -- sandbox-run status "${run}"
pnpm --silent cluster sandbox local status "${run}"
pnpm --silent cluster sandbox local logs "${run}" --follow
pnpm --silent cluster sandbox local exec "${parent}" -- sandbox-run output "${run}" >frame.png
pnpm --silent cluster sandbox local exec "${parent}" -- sandbox-run delete "${run}"
pnpm --silent cluster sandbox local delete "${parent}"

# Detached Blender GPU run (stays Pending without a compatible GPU node)
gpu_parent=$(pnpm --silent cluster sandbox local create --ttl 15m --tool blender-gpu)
pnpm --silent cluster sandbox local exec "${gpu_parent}" -- sh -c 'cat >/workspace/scene.blend' <scene.blend
gpu_run=$(pnpm --silent cluster sandbox local exec "${gpu_parent}" -- sandbox-run --detach blender-gpu scene.blend)
pnpm --silent cluster sandbox local exec "${gpu_parent}" -- sandbox-run status "${gpu_run}"
if pnpm --silent cluster sandbox local status "${gpu_run}" | jq -e '.phase == "Succeeded"'; then
  pnpm --silent cluster sandbox local exec "${gpu_parent}" -- sandbox-run output "${gpu_run}" >gpu.png &&
    pnpm --silent cluster sandbox local delete "${gpu_parent}"
fi
# To cancel a pending run, delete the parent
# pnpm --silent cluster sandbox local delete "${gpu_parent}"

# Agent workflow using /workspace paths (requires dev LLM proxy upstream, default local leaves it unset and returns 503)
parent=$(pnpm --silent cluster sandbox dev create --tool blender --tool ardia)
pnpm --silent cluster sandbox dev exec "${parent}" -- sh -c 'cat >/workspace/scene.py' <scene.py
pnpm --silent cluster sandbox dev exec "${parent}" -- sh -c 'cat >/workspace/page.cjs' <page.cjs
pnpm --silent cluster sandbox dev exec "${parent}" -- claude -p --tools Bash --allowedTools 'Bash(sandbox-run:*)' \
  'Run sandbox-run blender scene.py render.png and sandbox-run ardia page.cjs page.png'
pnpm --silent cluster sandbox dev exec "${parent}" -- cat /workspace/render.png >render.png
pnpm --silent cluster sandbox dev exec "${parent}" -- cat /workspace/page.png >page.png
pnpm --silent cluster sandbox dev delete "${parent}"
```

### Local k3d Cluster

`local` and `dev` read shared cluster outputs from the `dev` Pulumi stack.

```sh
# Start dependencies and create the k3d cluster
./scripts/cluster/main.sh k3d deps up
./scripts/cluster/main.sh k3d up

# Build and push images/charts to the local registry
pnpm local:build && pnpm local:push

# Deploy in two steps: bootstrap (helm charts + CRDs), then overlay
./scripts/cluster/main.sh deploy local --bootstrap
./scripts/cluster/main.sh deploy local

# Tear down everything, local S3 data included
./scripts/cluster/main.sh k3d down
./scripts/cluster/main.sh k3d deps destroy
```

`k3d up` caches gVisor in `~/.pandoks/gvisor` and builds the Ardia seccomp profile in
`~/.pandoks/ardia`. It bind-mounts both into `agent-2`. If either directory is deleted, recreate the
cluster with `k3d down` and `k3d up`. Use `--skip-ardia` only for clusters that won't run `web`
workspaces or `ardia` workers. Both stay `Pending` without the profile and node label.

### Cloud Cluster (Hetzner via Tailscale)

```sh
# Switch to the prod cluster context in your tailnet
tailscale configure kubeconfig prod-cluster

# Two-step deploy on a fresh cluster
./scripts/cluster/main.sh deploy prod --bootstrap
./scripts/cluster/main.sh deploy prod

# Re-apply just the overlay (no bootstrap) on subsequent deploys
./scripts/cluster/main.sh deploy prod
```

For dev, connect to `dev-cluster` and use `deploy dev` in both steps, keeping `--bootstrap` on the
first.

The first prod overlay deploy creates the `prod-cluster` ArgoCD Application, which then keeps prod
in sync with `k3s/overlays/prod` on `main` (`deploy-infra.yaml` triggers a hard refresh when
`k3s/**`, `apps/*/kube/**`, or `scripts/cluster/**` changes, then waits for prod to be Synced and
Healthy).

### Preview Without Applying

```sh
./scripts/cluster/main.sh deploy prod --dry-run
./scripts/cluster/main.sh deploy prod --bootstrap --dry-run
```

---

If you add new commands or options, update `usage.sh` so help output stays accurate, and document
anything notable here for future contributors.
