# Sandbox

First-party container images, gateway, and end-to-end suite for isolated coding-agent sandboxes
running under gVisor (`runsc`) via `kubernetes-sigs/agent-sandbox` (local k3d and dev only).

## Images

- `Dockerfile` builds the sandbox image on the pinned Node LTS slim image with `git`, `gh`, `curl`,
  `ca-certificates`, `jq`, `ripgrep`, `pnpm`, and the Claude Code CLI. It runs as non-root `sandbox`
  (UID/GID `1000`) with `/workspace` as the working directory and a signal-handling sleep as PID 1.
- `gateway/Dockerfile` builds `sandbox-gateway`, a single Go stdlib binary in a `scratch` image
  running as `65532:65532` with CA certificates only.

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
```

## Gateway

`gateway/` runs in namespace `sandbox-system` on ordinary nodes (Service `sandbox-gateway`, pinned
ClusterIP `10.43.0.50`) and is the only network endpoint reachable from `sandbox` pods:

- **Egress proxy (`:3128`)**: HTTP `CONNECT` proxy limited to exact hostnames in
  `ConfigMap/sandbox-gateway-config` (`allowlist.txt`) on port `443`. It refuses IP literals, other
  ports, plain HTTP proxying, and destinations resolving to loopback, private, CGNAT/tailnet,
  link-local/metadata, multicast, or unspecified addresses, dialing the validated IP directly
  without re-resolving. The allowlist limits where a sandbox can connect, but it is not a barrier
  against sending data out through an allowed host.
- **LLM proxy (`:8080`)**: reverse proxy accepting `POST` only on `/v1/messages`,
  `/v1/chat/completions`, and `/v1/responses`. It enforces an `api/` model prefix, replaces caller
  credentials with the gateway's upstream key, strips caller routing/identity headers, and streams
  responses without buffering. On `dev`, `k3s/overlays/dev/sandbox-gateway.yaml` wires it to
  `https://cliproxyapi.tailb2c81d.ts.net` via a Tailscale operator egress Service; on `local`, no
  upstream is configured and valid requests return `503`.

Unit tests:

```sh
pnpm --filter @pandoks.com/sandbox test
```

## Cluster Manifests

`k3s/overlays/sandbox/` provisions the `gvisor` `RuntimeClass`, `sandbox` and `sandbox-system`
namespaces (Pod Security `restricted`), `ResourceQuota`, `LimitRange`, `ValidatingAdmissionPolicy`
requiring `runtimeClassName: gvisor`, default-deny `NetworkPolicy`s in both namespaces with only
`sandbox` → `sandbox-gateway` (`3128`, `8080`) allowed, `Deployment`/`Service` for
`sandbox-gateway`, `SandboxTemplate/sandbox` (setting proxy and placeholder LLM env vars), and
`SandboxWarmPool/sandbox` (`2` replicas on dev, patched to `1` on local). `scripts/cluster/k3d.sh`
installs an `nftables` `ip6` `prerouting` drop on `cni0` on `agent-2` so link-local IPv6 cannot
bypass K3s's IPv4-only NetworkPolicy controller.

## E2E Suite

Run against a running `local-cluster` (see [packages/e2e/README.md](../e2e/README.md)):

```sh
mise exec -- go tool ginkgo -p ./packages/sandbox/e2e -- \
  --sandbox-image=local-registry:5000/sandbox:latest \
  --sandbox-gateway-image=local-registry:5000/sandbox-gateway:latest
```
