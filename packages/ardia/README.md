# Ardia

Run the [official Linux browser and CLI](https://github.com/ardia-browser/ardia/releases) as a
private
[Streamable HTTP MCP](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)
endpoint. Each agent gets a browser on its first tool call. The two tools, `browser_repl` and
`browser_act`, come from `ardia mcp`.

## Docker

From the repo root with Docker running. The image is Linux AMD64. On Apple Silicon, enable AMD64
emulation in Docker Desktop. The host must allow unprivileged user namespaces. The seccomp script
extends the pinned Docker profile so Chromium can start its sandbox with all capabilities dropped.

```sh
mise exec -- pnpm --filter @pandoks.com/ardia local:build
directory="$(mktemp -d)"
openssl rand -hex 32 > "${directory}/token"
chmod 0444 "${directory}/token"
mise exec -- ./packages/ardia/seccomp.sh docker > "${directory}/seccomp.json"
docker run --rm -d --name ardia --platform linux/amd64 \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --security-opt "seccomp=${directory}/seccomp.json" \
  --tmpfs /tmp:rw,mode=1777,size=1g --shm-size 256m --memory 2g --pids-limit 512 \
  -p 127.0.0.1:17871:8080 -v "${directory}/token:/run/ardia/token:ro" \
  localhost:12345/ardia:latest --token-file /run/ardia/token
```

## Connect an agent

Give trusted agents the URL and bearer token. Anyone with the token can act as the signed-in user.
Keep the API on loopback or behind private HTTPS. Keep DevTools on loopback.

```sh
export ARDIA_TOKEN="$(cat "${directory}/token")"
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
  authentication, mount a separate `username:password` file and pass `--proxy-credentials-file`. Use
  HTTPS to protect credentials in transit. Keep credentials out of the URL.
- **Pool** disposable workers by starting one more container with the same token and
  `--workers worker-1:8080,worker-2:8080` on a private Docker network. Publish only that gateway.
  Set the workers' idle timeout longer than the gateway's. Choose the route on each worker.

## Cleanup

```sh
codex mcp remove ardia
docker stop --timeout 30 ardia
unset ARDIA_TOKEN
rm "${directory}/token" "${directory}/seccomp.json"
rmdir "${directory}"
```
