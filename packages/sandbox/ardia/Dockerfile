FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS debian

FROM --platform=$BUILDPLATFORM debian AS seccomp-build

# renovate: datasource=github-tags depName=moby/profiles extractVersion=^seccomp/v(?<version>.+)$
ARG SECCOMP_VERSION=0.3.0
ADD --checksum=sha256:6416b47770785a41ac59073cdc77d9fe98517df2799dc83ef207e622de3053f6 \
    https://raw.githubusercontent.com/moby/profiles/seccomp/v${SECCOMP_VERSION}/seccomp/default.json /default.json

RUN apt-get update && apt-get install -y --no-install-recommends jq \
    && rm -rf /var/lib/apt/lists/*

ARG TARGETARCH

# NOTE: container runtimes ignore Moby's conditions, so resolve them for a container without capabilities. The additions let Chromium build its own sandbox.
RUN jq --arg arch "${TARGETARCH}" ' \
    del(.archMap) \
    | .syscalls |= map( \
        select(.includes.caps == null and .includes.minKernel == null) \
        | select(.includes.arches == null or (.includes.arches | index($arch))) \
        | del(.includes, .excludes)) \
    | .syscalls += [ \
        {names: ["chroot"], action: "SCMP_ACT_ALLOW"}, \
        {names: ["unshare"], action: "SCMP_ACT_ALLOW", args: [{index: 0, op: "SCMP_CMP_EQ", value: 268435456}]}, \
        ((268435456, 536870912, 1879048192) as $namespaces \
            | {names: ["clone"], action: "SCMP_ACT_ALLOW", args: [ \
                {index: 0, op: "SCMP_CMP_MASKED_EQ", value: 2114060288, valueTwo: $namespaces}]})]' \
    /default.json > /ardia.json

FROM scratch AS seccomp

COPY --from=seccomp-build /ardia.json /

FROM debian

# renovate: datasource=github-releases depName=ardia-browser/ardia extractVersion=^v(?<version>.+)$
ARG ARDIA_VERSION=0.2.53

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        openbox \
        python3-websockets \
        tigervnc-standalone-server \
        xvfb \
    && case "$(dpkg --print-architecture)" in \
        amd64) \
            ardia_arch="x64" \
            && ardia_sha="f7e854922571c8c557d34307f538ca1291ab7a5bc8f5e790ddf4932b0c1b2afc" ;; \
        arm64) \
            ardia_arch="arm64" \
            && ardia_sha="19500ac739f96d5d3f1d94d3ebf53140736e675b809b9e31e40c9f9e7a6302e9" ;; \
    esac \
    && curl -fsSL -o /tmp/ardia.deb \
        "https://github.com/ardia-browser/ardia/releases/download/v${ARDIA_VERSION}/Ardia-${ARDIA_VERSION}-linux-${ardia_arch}.deb" \
    && printf '%s  /tmp/ardia.deb\n' "${ardia_sha}" | sha256sum -c - \
    && apt-get install -y --no-install-recommends /tmp/ardia.deb \
    && rm -rf /tmp/ardia.deb /var/lib/apt/lists/* /usr/lib/ardia/cli

COPY --chmod=755 <<'SCRIPT' /usr/local/bin/close-ardia
#!/usr/bin/python3 -I
import json
from http.client import HTTPConnection
from urllib.parse import urlsplit

from websockets.sync.client import connect

version = HTTPConnection("127.0.0.1", 9222, timeout=5)
version.request("GET", "/json/version")
path = urlsplit(json.load(version.getresponse())["webSocketDebuggerUrl"]).path
if not path.startswith("/devtools/browser/"):
    raise SystemExit(f"unexpected DevTools browser path: {path}")

devtools = connect(f"ws://127.0.0.1:9222{path}", proxy=None, open_timeout=5)
devtools.send(json.dumps({"id": 1, "method": "Browser.close"}))
reply = json.loads(devtools.recv(timeout=5))
if reply != {"id": 1, "result": {}}:
    raise SystemExit(f"Browser.close failed: {reply}")
SCRIPT

COPY --chmod=755 <<'SCRIPT' /usr/local/bin/workspace-ardia
#!/bin/sh
set -eu

# NOTE: Both scratch volumes outlive container restarts.
export TMPDIR=/tmp/ardia
find /tmp /dev/shm -xdev -mindepth 1 -delete
mkdir -m 0700 "${TMPDIR}"
if [ -d /var/lib/ardia ]; then
  HOME=/var/lib/ardia/home
  install -d -m 0700 "${HOME}"
else
  HOME="${TMPDIR}"
fi
export HOME

# NOTE: Ardia exits unless the engine keeps its profile exactly here.
profile="${HOME}/.local/share/ardia-gpui/Chromium"
mkdir -p "${profile}"

# NOTE: Reserve both X sockets so a workspace display cannot take over the browser window.
export XAUTHORITY="${TMPDIR}/Xauthority"
cookie=$(mcookie)
xauth add :0 . "${cookie}"
mkfifo "${TMPDIR}/display"
if [ "${1:-}" = --viewer ]; then
  Xtigervnc -displayfd 3 -geometry 1280x800 -depth 24 -nolisten tcp -auth "${XAUTHORITY}" \
    -rfbport 5902 -interface 127.0.0.1 -UseIPv6=0 -localhost -SecurityTypes None \
    -AlwaysShared -AcceptSetDesktopSize=0 -AcceptCutText=0 -SendCutText=0 3> "${TMPDIR}/display" &
else
  Xvfb -displayfd 3 -screen 0 1280x800x24 -nolisten tcp -auth "${XAUTHORITY}" 3> "${TMPDIR}/display" &
fi
read -r display < "${TMPDIR}/display"
export DISPLAY=":${display}"
xauth add "${DISPLAY}" . "${cookie}"

if [ "${1:-}" = --viewer ]; then
  openbox &
fi

set -- /usr/lib/ardia/ardia --no-onboarding --remote-debugging-address=127.0.0.1 --remote-debugging-port=9222 \
  --proxy-server="${HTTPS_PROXY}" --user-data-dir="${profile}" about:blank
if [ ! -d /var/lib/ardia ]; then
  exec "$@"
fi

# NOTE: Chromium drops recent cookies on SIGTERM, so close a saved browser through DevTools instead.
"$@" &
browser=$!
trap 'close-ardia; wait "${browser}"; exit $?' TERM
wait "${browser}"
SCRIPT

ENV ARDIA_TELEMETRY=off

USER 1000:1000

CMD ["/usr/local/bin/workspace-ardia"]
