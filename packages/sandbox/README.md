# Sandbox

Local and dev run temporary jobs and persistent workspaces under gVisor (`runsc`). The package
`Dockerfile` builds `sandbox`, `sandbox-blender`, `sandbox-firefox`, and the four workspace images
as named targets. `gateway/Dockerfile` builds `sandbox-gateway`.

`pnpm` is a Corepack shim that needs registry egress on first use to fetch the version named in the
repository's `packageManager` field. Manage sandboxes with
[`pnpm cluster sandbox`](../../scripts/cluster/README.md#sandbox).

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
pnpm --filter @pandoks.com/sandbox test
```

Run the [sandbox e2e suite](../e2e/README.md#running-a-suite) with all eight local images.

## Persistent Workspaces

Each profile has an on-demand pool with zero idle pods. `workspace-coding` includes Git, `gh`,
Node.js, T3 Code (`t3`), Claude Code (`claude`), Codex (`codex`), and OpenCode (`opencode`). The
other profiles add Blender (`workspace-blender`), FFmpeg and ffprobe (`workspace-video`), or
Playwright Core and Firefox (`workspace-web`).

Workspaces deny ingress and egress, including DNS and the sandbox gateway. They receive no gateway
token or model credentials. Provider sign-in and remote model calls are unavailable. Agent CLIs can
run concurrently in separate Git worktrees and share the pod's 2 CPUs and 2 GiB of memory. Codex's
command sandbox cannot create a nested user namespace under this gVisor configuration.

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

Keep repositories in subdirectories because root owns `/workspace`. Suspension and failed pod
replacement preserve `/home/sandbox` (including any saved credentials) and `/workspace` on the same
healthy node. Processes and `/tmp` are lost. `local-path` neither enforces the 10 GiB home and 20
GiB workspace requests nor protects against node loss.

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

## Gateway

`gateway/` runs in `sandbox-system` on ordinary nodes as a single `Recreate` Deployment backed by a
`4Gi` `ReadWriteOnce` `local-path` PVC (`/data`, short retention, no backups; Service
`sandbox-gateway`, ClusterIP `10.43.0.50`) over IPv4 only:

- **Egress proxy (`:3128`)**: HTTP `CONNECT` proxy on port `443` for the `--allow-host` entries in
  `k3s/overlays/sandbox/gateway.yaml`. A `net.Dialer.Control` hook refuses non-public IPv4 ranges
  before connecting, and concurrent tunnels are capped. The allowlist limits where a sandbox can
  connect, but it does not stop data from being sent to an allowed host.
- **LLM proxy (`:8080`)**: reverse proxy accepting `POST` only on `/v1/messages`,
  `/v1/chat/completions`, and `/v1/responses`. It enforces an `api/` model prefix, replaces caller
  credentials with `--llm-api-key`, forwards only allowed request headers, caps bodies at `16 MiB`,
  and streams responses. `k3s/overlays/sandbox/template/template.yaml` sets Claude Code's
  `ANTHROPIC_DEFAULT_*_MODEL` aliases to `api/` models so default `claude` invocations pass that
  check. `k3s/overlays/dev/` adds the upstream flags and the Tailscale egress Service. On `local`,
  no upstream is configured and valid requests return `503`.
- **GitHub tokens (`:8080`)**: `sandbox-github-token` sends the projected ServiceAccount token to
  `POST /github/token`. The gateway verifies its `sandbox-gateway` audience and pod binding with
  TokenReview, follows the pod's Sandbox and SandboxClaim owners, and requests a one-hour GitHub App
  token with `contents: read` for the claim's `sandbox.pandoks.com/github-repositories` names.
  Invalid identity returns `401`, no repositories `403`, an unconfigured App (local) `503`, and a
  failed Kubernetes or GitHub request `502`. Git uses the helper automatically for
  `https://github.com`. For the GitHub CLI, run
  `GH_TOKEN="$(sandbox-github-token)" gh repo view OWNER/REPO`.
- **Tool runs (`:8080` agent API, `:8081` worker API)**: top-level agent claims (`sandbox` or
  `sandbox-run`) whose `sandbox.pandoks.com/tools` annotation grants an enabled `--tool` name
  (`blender`, `blender-gpu`, or `firefox`) can call `POST /v1/runs/{tool}`, `GET /v1/runs/{name}`,
  `GET /v1/runs/{name}/output` (only after `Succeeded` with `exitCode` 0), and
  `DELETE /v1/runs/{name}`. Workers authenticate on `:8081` for `GET /input` and single-write
  `PUT /output` (removing `input` once stored); every worker call re-verifies that the parent claim
  is still live, unexpired, and still grants that tool. Each run transfers one file up to `256 MiB`
  each way and each parent may have at most one active or retained child run (`409` otherwise).
  Child `run-*` claims target `sandbox-<tool>` (`envVarsInjectionPolicy: Disallowed`,
  `failedPodPolicy: Retain`, `restartPolicy: Never`), carry a non-controller `ownerReference` and
  `sandbox.pandoks.com/parent-uid` label for the parent, expire at
  `min(now + 1h, parent.shutdownTime)` with `ttlSecondsAfterFinished: 300`, and enforce
  `activeDeadlineSeconds` (`2700` / 45m for tool workers). Deleting or expiring the parent revokes
  worker auth and garbage-collects the child claim; gateway GC removes orphaned `/data/run-*`
  directories every minute. Operator `sandbox <env> status <run>` (JSON) and `logs <run>` inspect
  worker claims directly.

**Network and RBAC:** `sandbox-worker` pods (`blender`, `blender-gpu`) can only connect to
`sandbox-gateway:8081` (no `:3128` internet egress, no `:8080` LLM/GitHub/runs API, no DNS).
`sandbox-firefox` pods also carry `app.kubernetes.io/component=firefox` and can reach allowlisted
HTTPS hosts through `sandbox-gateway:3128` with no `:8080` access and no DNS. Gateway RBAC grants
`create` on `tokenreviews` cluster-wide plus `get` on `pods`/`sandboxes` and
`get,list,create,delete` on `sandboxclaims` in `sandbox`.

Gateway clients share the gateway's 512 tunnel slots, 8 LLM request slots, and 8 concurrent run
transfer slots, so if one sandbox holds all slots of a kind, others get `503` for those requests
until that sandbox finishes, is deleted, or expires. `/github/token` has no request cap, so one
sandbox can exhaust the App's GitHub rate limit for all. Very large requests from one sandbox can
exhaust gateway memory and force a restart, dropping every sandbox's connections for a few seconds.

## Tool Workers

Temporary agent sandboxes include `sandbox-run`:

```sh
sandbox-run <tool> <input-path> <output-path>
sandbox-run --detach <tool> [<input-path>]
sandbox-run <tool> <input >output
sandbox-run output <run-name> [<output-path>]
sandbox-run <status|delete> <run-name>
```

File path modes run without shell redirection (for agents with `Bash(sandbox-run:*)`), reading an
existing regular file and creating a new file under `/workspace` (refusing symlink escapes,
overwrites, and special files). `sandbox-run <tool> <input-path> <output-path>` runs synchronously
and deletes the run; without paths, `sandbox-run <tool>` reads stdin and streams output to stdout.
Both blocking modes delete the worker on success, failure, or interruption so the agent can retry.
With `--detach`, `sandbox-run --detach <tool> [<input-path>]` reads `<input-path>` or stdin and
prints `run-...` immediately. Inside the same live parent, use `status`, `output <run-name>`
(stdout) or `output <run-name> <output-path>` (atomic no-clobber file without deleting the run), and
`delete`. Failed detached runs retain logs until deletion or expiry.

### Blender (CPU)

`sandbox-blender` runs under `sandbox-worker`, which downloads `RUN_INPUT` (`/workspace/input`),
executes `sandbox-blender`, and uploads regular file `RUN_OUTPUT` (`/workspace/output`).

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

`blender-gpu` targets `sandbox-blender-gpu` and runs `/usr/local/bin/sandbox-blender --gpu` in the
`sandbox-blender` image. It accepts one packed `.blend` file (uncompressed `BLENDER`, zstd, or gzip
magic) and rejects Python scripts, rendering frame 1 with
`--factory-startup --disable-autoexec --threads 2` and `--cycles-device CUDA` to PNG at
`RUN_OUTPUT`.

The template requests `nvidia.com/gpu=1` on `kubernetes.io/arch=amd64` `role=sandbox` gVisor nodes
with no CPU fallback. Without compatible hardware, runs stay `Pending` (`Unschedulable`) until
deleted or expired. Grant `--tool blender-gpu` on the parent claim and use detached mode (for
example `sandbox-run --detach blender-gpu scene.blend`) to inspect `status`, fetch `output` after
`Succeeded`, or `delete` a `Pending` run. See [k3s/README.md](../../k3s/README.md#cloud-clusters)
for GPU node prerequisites.

### Firefox (Playwright)

`firefox` targets `sandbox-firefox` and runs `node /workspace/input` under `sandbox-worker` with
Node 24, `playwright-core` on `NODE_PATH`, and Playwright Firefox. Grant `--tool firefox` on the
parent claim. Input scripts run as CommonJS using `require('playwright-core')`.

`sandbox-firefox` sets `HTTPS_PROXY=http://10.43.0.50:3128` for allowlisted public HTTPS hosts
through `sandbox-gateway:3128`. Unlisted hosts, direct connections, `:8080`, and DNS are blocked.
Pass `proxy: { server: process.env.HTTPS_PROXY }` to `firefox.launch` and write the output file to
`process.env.RUN_OUTPUT` with `type: 'png'` because `/workspace/output` has no file extension.

```js
const { firefox } = require('playwright-core');

(async () => {
  const browser = await firefox.launch({
    proxy: { server: process.env.HTTPS_PROXY }
  });
  try {
    const page = await browser.newPage({ viewport: { width: 800, height: 600 } });
    await page.setContent(
      '<body style="margin:0;background:#0f172a;color:#e2e8f0"><h1>OK</h1></body>'
    );
    await page.screenshot({ path: process.env.RUN_OUTPUT, type: 'png' });
  } finally {
    await browser.close();
  }
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
```
