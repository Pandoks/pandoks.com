# Sandbox

First-party container images, gateway, and e2e suite for coding-agent sandboxes running under gVisor
(`runsc`). `pnpm` is a Corepack shim that needs registry egress on first use to fetch the version
named in the repository's `packageManager` field. `claude` works the same way: the first run in each
sandbox downloads the pinned release (about 300 MB) through the gateway and checks its SHA-256,
because Claude Code's [licence](https://code.claude.com/docs/en/legal-and-compliance) grants no
right to redistribute the binary in a public image. Manage sandboxes with
[`pnpm cluster sandbox`](../../scripts/cluster/README.md#sandbox).

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
pnpm --filter @pandoks.com/sandbox test
```

## Gateway

`gateway/` runs in `sandbox-system` on ordinary nodes (Service `sandbox-gateway`, ClusterIP
`10.43.0.50`) over IPv4 only:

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

All sandboxes share the gateway's 512 tunnel slots and 8 LLM request slots, so if one sandbox holds
all slots of either kind, others get `503` for those requests until that sandbox is deleted or
expires. `/github/token` has no request cap, so one sandbox can exhaust the App's GitHub rate limit
for all. Very large requests from one sandbox can exhaust gateway memory and force a restart,
dropping every sandbox's connections for a few seconds.
