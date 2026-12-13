# Sandbox

First-party container images, gateway, and e2e suite for coding-agent sandboxes running under gVisor
(`runsc`).

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
pnpm --filter @pandoks.com/sandbox test
```

## Gateway

`gateway/` runs in `sandbox-system` on ordinary nodes (Service `sandbox-gateway`, ClusterIP
`10.43.0.50`) over IPv4 only:

- **Egress proxy (`:3128`)**: HTTP `CONNECT` proxy on port `443` for exact hostnames passed via
  repeatable `--allow-host` args on the Deployment. A `net.Dialer.Control` hook refuses non-public
  IPv4 ranges before connecting, and concurrent tunnels are capped. The allowlist limits where a
  sandbox can connect, but it does not stop data from being sent to an allowed host.
- **LLM proxy (`:8080`)**: reverse proxy accepting `POST` only on `/v1/messages`,
  `/v1/chat/completions`, and `/v1/responses`. It enforces an `api/` model prefix, replaces caller
  credentials with `--llm-api-key`, forwards only an allowlist of request headers (`Accept`,
  `Anthropic-Beta`, `Anthropic-Version`, `Content-Type`, `Openai-Beta`) plus its own `User-Agent`
  and upstream auth header, caps body size (`16 MiB`) and concurrency, and streams responses without
  buffering. On `dev`, `k3s/overlays/dev/sandbox-gateway.yaml` routes `--llm-upstream` via a
  Tailscale egress Service (`--llm-dial-addr`); on `local`, no upstream is configured and valid
  requests return `503`.
