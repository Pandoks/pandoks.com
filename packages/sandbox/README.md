# Sandbox

First-party container image and end-to-end suite for isolated coding-agent sandboxes running under
gVisor (`runsc`) via `kubernetes-sigs/agent-sandbox` (local k3d and dev only).

## Image

`Dockerfile` builds on the pinned Node LTS slim image with `git`, `gh`, `curl`, `ca-certificates`,
`jq`, `ripgrep`, `pnpm`, and the Claude Code CLI. It runs as non-root `sandbox` (UID/GID `1000`)
with `/workspace` as the working directory and a signal-handling sleep as PID 1.

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
```

## Cluster Manifests

`k3s/overlays/sandbox/` provisions the `gvisor` `RuntimeClass`, `sandbox` namespace (Pod Security
`restricted`, `ResourceQuota`, `LimitRange`, `ValidatingAdmissionPolicy` requiring
`runtimeClassName: gvisor`, default-deny `NetworkPolicy`), `SandboxTemplate/sandbox`, and
`SandboxWarmPool/sandbox` (`2` replicas on dev, patched to `1` on local). `scripts/cluster/k3d.sh`
installs an `nftables` `ip6` `prerouting` drop on `cni0` on `agent-2` so link-local IPv6 cannot
bypass K3s's IPv4-only NetworkPolicy controller.

## E2E Suite

Run against a running `local-cluster` (see [packages/e2e/README.md](../e2e/README.md)):

```sh
mise exec -- go tool ginkgo -p ./packages/sandbox/e2e -- \
  --sandbox-image=local-registry:5000/sandbox:latest
```
