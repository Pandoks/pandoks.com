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
    && test -n "${expected}" \
    && printf '%s  /tmp/%s\n' "${expected}" "${archive}" | sha256sum -c - \
    && tar -xzf "/tmp/${archive}" -C /tmp \
    && install -m 0755 "/tmp/gh_${gh_ver}_linux_${arch}/bin/gh" /usr/local/bin/gh \
    && rm -rf "/tmp/${archive}" /tmp/gh_checksums.txt "/tmp/gh_${gh_ver}_linux_${arch}" \
    && case "${arch}" in \
        amd64) claude_platform="linux-x64" ;; \
        arm64) claude_platform="linux-arm64" ;; \
        *) echo "Unsupported architecture: ${arch}" >&2; exit 1 ;; \
    esac \
    && claude_base="https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases/${CLAUDE_CODE_VERSION}" \
    && claude_sha="$(curl -fsSL "${claude_base}/manifest.json" | jq -er --arg p "${claude_platform}" '.platforms[$p].checksum')" \
    && curl -fsSL -o /usr/local/bin/claude "${claude_base}/${claude_platform}/claude" \
    && printf '%s  /usr/local/bin/claude\n' "${claude_sha}" | sha256sum -c - \
    && chmod 0755 /usr/local/bin/claude

COPY --from=ghcr.io/pnpm/pnpm:12.29.0@sha256:c1e1c5314d3d41c540c138073b33094f482ebbff3e8b6f80e3ad62157664377c /opt/pnpm /opt/pnpm

RUN for bin in pnpm pn pnpx pnx; do ln -s "/opt/pnpm/${bin}" "/usr/local/bin/${bin}"; done \
    && groupmod -n sandbox node \
    && usermod -l sandbox -d /home/sandbox -m node \
    && install -d -o 1000 -g 1000 /workspace

USER sandbox
WORKDIR /workspace

CMD ["sh", "-c", "trap 'exit 0' TERM INT; sleep infinity & wait"]
