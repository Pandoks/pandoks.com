FROM node:24.22.2-slim@sha256:01d566e8d94d8c619591d78652babfccd3c6992a3dffa9ed5ab39e11cf6c70e9 AS node

FROM node AS sandbox

# renovate: datasource=github-releases depName=cli/cli
ARG GH_VERSION=v2.108.0

# renovate: datasource=npm depName=@anthropic-ai/claude-code
ARG CLAUDE_CODE_VERSION=2.1.346

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN rm -rf /usr/local/lib/node_modules/npm /usr/local/bin/npm /usr/local/bin/npx \
    && apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    git \
    jq \
    ripgrep \
    && rm -rf /var/lib/apt/lists/* \
    && gh_ver="${GH_VERSION#v}" \
    && arch="$(dpkg --print-architecture)" \
    && archive="gh_${gh_ver}_linux_${arch}.tar.gz" \
    && base_url="https://github.com/cli/cli/releases/download/${GH_VERSION}" \
    && curl -fsSL -o "/tmp/${archive}" "${base_url}/${archive}" \
    && curl -fsSL -o /tmp/gh_checksums.txt "${base_url}/gh_${gh_ver}_checksums.txt" \
    && expected="$(awk -v file="${archive}" '$2 == file {print $1}' /tmp/gh_checksums.txt)" \
    && printf '%s  /tmp/%s\n' "${expected}" "${archive}" | sha256sum -c - \
    && tar -xzf "/tmp/${archive}" -C /tmp \
    && install -m 0755 "/tmp/gh_${gh_ver}_linux_${arch}/bin/gh" /usr/local/bin/gh \
    && rm -rf "/tmp/${archive}" /tmp/gh_checksums.txt "/tmp/gh_${gh_ver}_linux_${arch}" \
    && case "${arch}" in \
        amd64) claude_platform="linux-x64" ;; \
        arm64) claude_platform="linux-arm64" ;; \
    esac \
    && claude_base="https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases/${CLAUDE_CODE_VERSION}" \
    && claude_sha="$(curl -fsSL "${claude_base}/manifest.json" | jq -er --arg p "${claude_platform}" '.platforms[$p].checksum')" \
    && curl -fsSL -o /usr/local/lib/claude "${claude_base}/${claude_platform}/claude" \
    && printf '%s  /usr/local/lib/claude\n' "${claude_sha}" | sha256sum -c - \
    && chmod 0755 /usr/local/lib/claude \
    && ln -s ../lib/claude /usr/local/bin/claude \
    && corepack enable pnpm \
    && git config --system credential.https://github.com.helper /usr/local/bin/sandbox-github-token \
    && groupmod -n sandbox node \
    && usermod -l sandbox -d /home/sandbox -m node \
    && install -d -o 1000 -g 1000 /workspace

COPY --chmod=755 <<'SCRIPT' /usr/local/bin/sandbox-github-token
#!/bin/sh
set -eu

case "${1:-}" in
  store | erase) exit 0 ;;
esac

# NOTE: persistent workspaces share this image without a gateway token, so let git try its other credentials.
if [ ! -e /var/run/secrets/sandbox-gateway/token ]; then
  [ "${1:-}" != get ] || exit 0
  printf '%s\n' 'sandbox-github-token: only temporary sandboxes have GitHub access' >&2
  exit 1
fi

token=$(
  curl -sS --noproxy '*' --connect-timeout 5 --max-time 20 --fail-with-body \
    -X POST -H @- http://10.43.0.50:8080/github/token << EOF
Authorization: Bearer $(cat /var/run/secrets/sandbox-gateway/token)
EOF
) || {
  status=$?
  if [ "${status}" -eq 22 ]; then
    printf '%s\n' "${token}" >&2
  fi
  exit "${status}"
}

if [ "${1:-}" = get ]; then
  printf 'username=x-access-token\npassword=%s\n' "${token}"
else
  printf '%s\n' "${token}"
fi
SCRIPT

COPY --chmod=755 ./packages/sandbox/sandbox-run.sh /usr/local/bin/sandbox-run

ENV NODE_USE_ENV_PROXY=1 COREPACK_ENABLE_DOWNLOAD_PROMPT=0

USER sandbox
WORKDIR /workspace

CMD ["sh", "-c", "trap 'exit 0' TERM INT; sleep infinity & wait"]

FROM node AS agent-clis

# renovate: datasource=npm depName=@openai/codex
ARG CODEX_VERSION=0.180.0

# renovate: datasource=npm depName=@opencode/cli
ARG OPENCODE_VERSION=2.6.7

RUN arch="$(node -p process.arch)" \
    && npm --prefix /opt/agent-clis install --no-audit --no-fund \
        "codex@npm:@openai/codex@${CODEX_VERSION}-linux-${arch}" \
        "opencode@npm:@opencode/cli-linux-${arch}@${OPENCODE_VERSION}"

FROM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS compute-mcp

WORKDIR /src
COPY packages/sandbox/gateway/go.mod packages/sandbox/gateway/go.sum ./
COPY packages/sandbox/gateway/cmd/compute ./cmd/compute

RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/compute-mcp ./cmd/compute

FROM compute-mcp AS jobworker

COPY packages/sandbox/gateway/cmd/jobworker ./cmd/jobworker

RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/jobworker ./cmd/jobworker

FROM sandbox AS t3

# renovate: datasource=github-releases depName=pingdotgg/t3code
ARG T3_VERSION=v0.1.18

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN case "$(dpkg --print-architecture)" in \
        amd64) t3_arch="x64" ;; \
        arm64) t3_arch="arm64" ;; \
    esac \
    && archive="t3-${T3_VERSION#v}-linux-${t3_arch}.tar.gz" \
    && base_url="https://github.com/pingdotgg/t3code/releases/download/${T3_VERSION}" \
    && curl -fsSL -o "/tmp/${archive}" "${base_url}/${archive}" \
    && expected="$(curl -fsSL "${base_url}/SHA256SUMS" | awk -v file="${archive}" '$2 == file {print $1}')" \
    && printf '%s  /tmp/%s\n' "${expected}" "${archive}" | sha256sum -c - \
    && mkdir /tmp/t3 \
    && tar -xzf "/tmp/${archive}" --strip-components=1 -C /tmp/t3 \
    && printf '%s\n' "${T3_VERSION#v}" > /tmp/t3/.install-complete

FROM sandbox AS workspace-coding

USER root

RUN apt-get update && apt-get install -y --no-install-recommends \
        openbox \
        openssh-server \
        scrot \
        tigervnc-standalone-server \
        xdotool \
    && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_* \
    && corepack enable npm

COPY --from=agent-clis /opt/agent-clis /opt/agent-clis
COPY --from=t3 /tmp/t3 /opt/t3

RUN ln -s /opt/t3/t3 /usr/local/bin/t3 \
    && ln -s /opt/agent-clis/node_modules/codex/vendor/*/bin/codex /usr/local/bin/codex

COPY --chmod=755 ./packages/sandbox/workspace-display.sh /usr/local/bin/workspace-display
COPY --from=compute-mcp /out/compute-mcp /usr/local/bin/compute-mcp

COPY --chmod=755 <<'SCRIPT' /usr/local/lib/claude-launcher
#!/bin/sh
set -eu

# NOTE: Claude Code has no additive system setting for stdio servers, so add ours once, on first use.
marker="${CLAUDE_CONFIG_DIR:-${HOME}/.claude}/.compute-mcp-added"
case "${1:-} ${2:-}" in
  '-v '* | '--version '* | 'mcp add'*) ;;
  *)
    if [ -e /etc/workspace/run_token ] && [ ! -e "${marker}" ]; then
      result=$(/usr/local/lib/claude mcp add --scope user compute -- /usr/local/bin/compute-mcp 2>&1 < /dev/null) || true
      case "${result}" in
        *'Added stdio MCP server compute '* | *'MCP server compute already exists '*)
          mkdir -p "${marker%/*}" && touch "${marker}" \
            || printf '%s\n' 'Could not mark Claude compute setup complete.' >&2
          ;;
        *) printf 'Could not add the Claude compute server: %s\n' "${result}" >&2 ;;
      esac
    fi
    ;;
esac

exec /usr/local/lib/claude "$@"
SCRIPT

COPY --chmod=755 <<'SCRIPT' /usr/local/bin/opencode
#!/bin/sh
set -eu

# NOTE: OPENCODE_CONFIG outranks the user's global config and a running service keeps it, so link ours only while theirs has no compute.
ours=/etc/workspace/opencode.json
link="${XDG_STATE_HOME:-${HOME}/.local/state}/pandoks-workspace/opencode.json"
if [ -e "${ours}" ] && [ "${OPENCODE_CONFIG:-${link}}" = "${link}" ] \
  && mkdir -p "${link%/*}" && [ -w "${link%/*}" ] \
  && { [ "$(readlink "${link}")" = "${ours}" ] || { [ ! -e "${link}" ] && [ ! -L "${link}" ]; }; }; then
  global="${OPENCODE_CONFIG_DIR:-${XDG_CONFIG_HOME:-${HOME}/.config}/opencode}"
  if node - "${global}/opencode.json" "${global}/opencode.jsonc" 2> /dev/null << 'EOF'
const { existsSync, readFileSync } = require('node:fs');
for (const file of process.argv.slice(2).filter(existsSync)) {
  const json = readFileSync(file, 'utf8')
    .replace(/("(?:\\.|[^"\\])*")|\/\/.*|\/\*[^]*?\*\//g, '$1')
    .replace(/("(?:\\.|[^"\\])*")|,(?=\s*[}\]])/g, '$1');
  const { mcp } = JSON.parse(json);
  if (mcp?.compute !== undefined || mcp?.servers?.compute !== undefined) process.exit(1);
}
EOF
  then
    [ -L "${link}" ] || ln -sT "${ours}" "${link}" || [ -L "${link}" ]
  else
    rm -f "${link}"
  fi
  export OPENCODE_CONFIG="${link}"
fi

exec /opt/agent-clis/node_modules/opencode/bin/opencode "$@"
SCRIPT

# NOTE: only managed workspaces mount /etc/workspace, so offline claims load no compute server.
RUN ln -sf ../lib/claude-launcher /usr/local/bin/claude \
    && mkdir /etc/codex \
    && ln -s /etc/workspace/codex.toml /etc/codex/config.toml

USER 1000:1000

FROM workspace-coding AS workspace-video

USER root

RUN apt-get update && apt-get install -y --no-install-recommends ffmpeg \
    && rm -rf /var/lib/apt/lists/*

COPY --chmod=755 ./packages/sandbox/worker.sh /usr/local/bin/sandbox-worker
COPY --from=jobworker /out/jobworker /usr/local/bin/jobworker

USER 1000:1000

FROM node AS sandbox-ardia

# renovate: datasource=npm depName=playwright-core
ARG PLAYWRIGHT_VERSION=1.66.0

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN export DEBIAN_FRONTEND=noninteractive \
    && apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
    && npm --prefix /opt/playwright install --no-audit --no-fund --omit=dev "playwright-core@${PLAYWRIGHT_VERSION}" \
    && rm -rf /var/lib/apt/lists/* /root/.npm /usr/local/lib/node_modules/npm /usr/local/bin/npm /usr/local/bin/npx \
    && groupmod -n sandbox node \
    && usermod -l sandbox -d /home/sandbox -m node \
    && install -d -o 1000 -g 1000 /workspace

COPY --chmod=755 ./packages/sandbox/worker.sh /usr/local/bin/sandbox-worker

ENV HOME=/home/sandbox \
    NODE_PATH=/opt/playwright/node_modules

USER 1000:1000
WORKDIR /workspace

ENTRYPOINT ["/usr/local/bin/sandbox-worker"]
CMD ["node", "/workspace/input"]

FROM workspace-coding AS workspace-web

COPY --from=sandbox-ardia /opt/playwright /opt/playwright

ENV NODE_PATH=/opt/playwright/node_modules

FROM ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd AS blender

# renovate: datasource=github-tags depName=blender/blender
ARG BLENDER_VERSION=v5.3.1
ARG BLENDER_SHA256=32949925325bb85ee4273ea4c05841aa7abad81c5549c1543409f6824bc182fe

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN export DEBIAN_FRONTEND=noninteractive \
    && apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
    && if [ "$(dpkg --print-architecture)" = amd64 ]; then \
        apt-get install -y --no-install-recommends \
            xz-utils \
            libgl1 \
            libx11-6 \
            libxi6 \
            libxrender1 \
            libxfixes3 \
            libxkbcommon0 \
            libsm6 \
            libxxf86vm1 \
            libxrandr2 \
            libxext6 \
            libxcursor1 \
            libfontconfig1 \
            libegl1 \
            libwayland-client0 \
            libdecor-0-0 \
        && version="${BLENDER_VERSION#v}" \
        && curl -fsSL -o /tmp/blender.tar.xz \
            "https://mirrors.ocf.berkeley.edu/blender/release/Blender${version%.*}/blender-${version}-linux-x64.tar.xz" \
        && printf '%s  /tmp/blender.tar.xz\n' "${BLENDER_SHA256}" | sha256sum -c - \
        && mkdir /opt/blender \
        && tar -xJf /tmp/blender.tar.xz --strip-components=1 -C /opt/blender \
        && rm -rf /opt/blender/*/python/bin/pip* /opt/blender/*/python/lib/python*/ensurepip \
            /opt/blender/*/python/lib/python*/site-packages/{docutils*,pip*,setuptools*,_distutils_hack,distutils-precedence.pth,pkg_resources,requests*,urllib3*} \
        && rm /tmp/blender.tar.xz \
        && ln -s /opt/blender/blender /usr/local/bin/blender; \
    else \
        apt-get install -y --no-install-recommends blender; \
    fi \
    && rm -rf /var/lib/apt/lists/* /usr/bin/pebble \
    && blender --version \
    && groupmod -n sandbox ubuntu \
    && usermod -l sandbox -d /home/sandbox -m ubuntu \
    && install -d -o 1000 -g 1000 /workspace

ENV HOME=/home/sandbox

WORKDIR /workspace

FROM blender AS sandbox-blender

COPY --chmod=755 ./packages/sandbox/worker.sh /usr/local/bin/sandbox-worker
COPY --chmod=755 ./packages/sandbox/blender/render.sh /usr/local/bin/sandbox-blender

USER 1000:1000

ENTRYPOINT ["/usr/local/bin/sandbox-worker"]
CMD ["/usr/local/bin/sandbox-blender"]

FROM blender AS workspace-blender

RUN apt-get update && apt-get install -y --no-install-recommends \
        git \
        jq \
        openbox \
        openssh-server \
        ripgrep \
        scrot \
        tigervnc-standalone-server \
        xdotool \
    && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_*

COPY --from=workspace-coding /etc/codex /etc/codex
COPY --from=workspace-coding /etc/gitconfig /etc/gitconfig
COPY --from=workspace-coding /opt/agent-clis /opt/agent-clis
COPY --from=workspace-coding /opt/t3 /opt/t3
COPY --from=workspace-coding /usr/local /usr/local

ENV NODE_USE_ENV_PROXY=1 COREPACK_ENABLE_DOWNLOAD_PROMPT=0

USER 1000:1000

CMD ["sh", "-c", "trap 'exit 0' TERM INT; sleep infinity & wait"]
