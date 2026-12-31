FROM node:24.22.2-slim@sha256:01d566e8d94d8c619591d78652babfccd3c6992a3dffa9ed5ab39e11cf6c70e9

# renovate: datasource=github-releases depName=cli/cli
ARG GH_VERSION=v2.107.0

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
    && printf '%s %s\n' "${claude_sha}" "${claude_base}/${claude_platform}/claude" > /usr/local/share/claude-release \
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

token=$(
  curl -sS --fail-with-body -X POST -H @- http://10.43.0.50:8080/github/token << EOF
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

# NOTE: Claude Code's licence grants no redistribution, so this public image downloads it on first use instead.
COPY --chmod=755 <<'SCRIPT' /usr/local/bin/claude
#!/bin/sh
set -eu

read -r checksum url < /usr/local/share/claude-release
binary="${HOME}/.cache/claude/${checksum}/claude"

if [ ! -x "${binary}" ]; then
  mkdir -p "${binary%/*}"
  download=$(mktemp "${binary}.XXXXXX")
  trap 'rm -f "${download}"' EXIT
  curl -fsSL -o "${download}" "${url}"
  printf '%s  %s\n' "${checksum}" "${download}" | sha256sum -c - > /dev/null
  chmod 755 "${download}"
  mv "${download}" "${binary}"
fi

exec "${binary}" "$@"
SCRIPT

ENV NODE_USE_ENV_PROXY=1 COREPACK_ENABLE_DOWNLOAD_PROMPT=0

USER sandbox
WORKDIR /workspace

CMD ["sh", "-c", "trap 'exit 0' TERM INT; sleep infinity & wait"]
