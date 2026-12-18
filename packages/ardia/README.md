# Ardia

Run the [official Linux browser and CLI](https://github.com/ardia-browser/ardia/releases) as a
private
[Streamable HTTP MCP](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)
endpoint. Each agent gets a browser on its first tool call. The two tools, `browser_repl` and
`browser_act`, come from `ardia mcp`.

## Docker

From the repo root with Docker running. The image is Linux AMD64. On Apple Silicon, enable AMD64
emulation in Docker Desktop for local tests only. Under emulation, `chrome://sandbox` can report PID
and network namespaces without Chromium's Seccomp-BPF layer. Use native AMD64 for production. The
host must allow unprivileged user namespaces. The seccomp script extends the pinned Docker profile
so Chromium can start its sandbox with all capabilities dropped. Run the service as PID 1 in its own
container without `--init`. It waits for every browser and CLI process to exit before reusing a
worker.

```sh
mise exec -- pnpm --filter @pandoks.com/ardia docker:build
directory="$(mktemp -d)"
export ARDIA_TOKEN="$(openssl rand -hex 32)"
mise exec -- ./packages/ardia/seccomp.sh docker > "${directory}/seccomp.json"
docker run --rm -d --name ardia --platform linux/amd64 \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --security-opt "seccomp=${directory}/seccomp.json" \
  --tmpfs /tmp:rw,mode=1777,size=1g --shm-size 256m --memory 2g --pids-limit 512 \
  -p 127.0.0.1:17871:8080 --env ARDIA_TOKEN \
  localhost:12345/ardia:latest
```

The readiness endpoint is `GET /healthz`. To publish this image to the local k3d registry after
starting the cluster, run `mise exec -- pnpm --filter @pandoks.com/ardia docker:push`. Use
`mise exec -- ./packages/ardia/seccomp.sh kubernetes` for the kubelet version of the sandbox
profile.

## Connect an agent

Give trusted agents the URL and bearer token. Anyone with the token can act as the signed-in user.
Keep the API on loopback or behind private HTTPS. Keep DevTools on loopback. The service starts
Ardia with a separate environment, protects its own process memory and blocks local file navigation.
Docker administrators can inspect container environment variables. Only mount files that the agent
may upload.

```sh
codex mcp add ardia --url http://127.0.0.1:17871/mcp --bearer-token-env-var ARDIA_TOKEN
```

Start Codex from that shell. Ask it to run the following with `browser_repl`. It should return
`Example Domain`.

```js
const tab = await openTab('https://example.com/');
return await tab.title();
```

For screenshots, open a window with `browser_act` using
`{"command":"window","args":["new","https://example.com/"]}`, then call `{"command":"screenshot"}`.
Headless Ardia can time out capturing additional background tabs.

Use a separate MCP session per agent. Send `DELETE /mcp` with the session ID when finished. A
session expires after five idle minutes by default (`--idle-timeout`). If all workers are busy, wait
for one to be released. If a worker or gateway restarts, start a new session and check the previous
action's result before repeating it.

## Choose a profile and network

- **Disposable** is the default. Every session gets a fresh browser process and data directory.
- **Saved** uses `--profile-dir /data` with a dedicated writable volume owned by UID 10001. Give
  each profile its own worker, volume and token. Protect the volume like a password. Persistent
  cookies survive restarts until the site expires or revokes them. A site may require sign-in again.
- **Direct** uses the host's normal outbound route. For a fixed proxy, pass
  `--proxy https://proxy.example:8443`. HTTP and SOCKS5 are also supported. For HTTP Basic proxy
  authentication, set `ARDIA_PROXY_CREDENTIALS` to `username:password` and pass
  `--env ARDIA_PROXY_CREDENTIALS`. Use HTTPS to protect credentials in transit. Keep credentials out
  of the URL. The browser sends loopback web requests through the proxy too.
- **Pool** disposable workers by starting one more container with the same token and
  `--workers worker-1:8080,worker-2:8080` on a private Docker network. Publish only that gateway.
  Set the workers' idle timeout longer than the gateway's. Choose the route on each worker.

## Docker cleanup

```sh
codex mcp remove ardia
docker stop --timeout 30 ardia
unset ARDIA_TOKEN
rm "${directory}/seccomp.json"
rmdir "${directory}"
```

## Kubernetes

The chart is opt-in. Run one Helm release per trust boundary and route. Each release reads the
`token` key from a Secret named after the release, or from `credentials.secret`. Use distinct
tokens. For example, start two disposable browsers on [local k3d](../e2e/README.md).

```sh
mise exec -- pnpm --filter @pandoks.com/ardia docker:build
mise exec -- pnpm --filter @pandoks.com/ardia docker:push
mise exec -- ./packages/ardia/e2e/k3d-seccomp.sh
mise exec -- kubectl --context k3d-local-cluster create namespace browsers
export ARDIA_TOKEN="$(openssl rand -hex 32)"
printf '%s' "${ARDIA_TOKEN}" | mise exec -- kubectl --context k3d-local-cluster -n browsers \
  create secret generic ardia --from-file=token=/dev/stdin
architecture="$(mise exec -- kubectl --context k3d-local-cluster get nodes -o 'jsonpath={.items[0].status.nodeInfo.architecture}')"
mise exec -- helm --kube-context k3d-local-cluster -n browsers install ardia packages/ardia/chart \
  --set image=local-registry:5000/ardia:latest,workers=2 \
  --set "nodeSelector.kubernetes\.io/arch=${architecture}" --wait
```

Start the port forward in another terminal.

```sh
mise exec -- kubectl --context k3d-local-cluster -n browsers port-forward service/ardia 17871:8080
```

Connect from the first terminal using the local MCP URL above. Stop the port forward before removing
this test namespace.

```sh
mise exec -- kubectl --context k3d-local-cluster delete namespace browsers
unset ARDIA_TOKEN
```

The chart schedules on AMD64 by default. Keep this selector outside local tests. For K3s, install
the output of `mise exec -- ./packages/ardia/seccomp.sh kubernetes` at
`/var/lib/kubelet/seccomp/ardia.json` on every eligible AMD64 node. Use a CNI that enforces network
policies. Verify the container runtime’s
[AppArmor profile](https://kubernetes.io/docs/tutorials/security/apparmor/) permits Chromium user
namespaces. Keep the unconfined path rule in the e2e workflow on disposable runners only. Supply the
tested `ghcr.io/pandoks/ardia` image by digest through the deployment's Helm values. Keep production
changes in the repo's GitOps flow.

| Value                                                                     | Behavior                                                                                                                                                                                                                  |
| ------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `workers: 4`                                                              | Four independent workers behind one gateway. Scaling replaces the gateway and ends its sessions.                                                                                                                          |
| `persistence: 2Gi`                                                        | One worker with a dedicated claim. Uninstalling retains the claim and its logins.                                                                                                                                         |
| `tailnet: dev` or `prod`                                                  | The [Tailscale operator](https://tailscale.com/docs/kubernetes-operator/ingress) serves HTTPS at `https://dev-ardia.<tailnet>.ts.net/mcp` for release `ardia` in dev. Otherwise only the namespace can reach the service. |
| `proxy: {url: 'https://proxy.example:8443', credentialsSecret: provider}` | Set the Secret's `credentials` key to `username:password`. Omit `credentialsSecret` for unauthenticated proxies and SOCKS5.                                                                                               |
| `exitNode: {address: '100.64.0.1', authSecret: exit-auth}`                | Use an approved exit node through a shared userspace SOCKS5 proxy. The `authkey` key must hold a reusable, ephemeral Tailscale key with exit-node access.                                                                 |

Leave `proxy` and `exitNode` unset for normal cluster egress. Choose at most one. Direct workers can
reach cluster DNS and public IPv4 destinations. A fixed proxy limits web egress to its port. Use a
DNS name or IPv4 address. Private proxies need an explicit network policy.

In exit mode workers can reach only DNS and the exit proxy. The proxy needs DNS, public HTTPS and
UDP for Tailscale. Before enabling it, tag the auth key and restrict that tag’s grants to
[`autogroup:internet`](https://tailscale.com/docs/reference/examples/grants). Narrow the wildcard
grant in [the tailnet policy](../../infra/tailscale.ts) first. Pod network policies cannot filter
peers inside the tunnel.

### Sign in to a saved profile

Start an exclusive MCP session, open the login URL with `openTab`, and keep the session open. For a
single-worker release named `personal`, forward the pod's private debugging port locally.

```sh
mise exec -- kubectl --context k3d-local-cluster -n browsers port-forward \
  --address 127.0.0.1 pod/personal-0 9222:9222
```

Open `chrome://inspect/#devices`, inspect the tab on `localhost:9222` and use the screencast to
complete sign-in, MFA or a CAPTCHA yourself. Stop the tunnel and close the MCP session. This port
grants full browser access and is never published by the Service.
