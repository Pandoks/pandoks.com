FROM node:24.22.2-slim@sha256:01d566e8d94d8c619591d78652babfccd3c6992a3dffa9ed5ab39e11cf6c70e9

# renovate: datasource=npm depName=playwright-core
ARG PLAYWRIGHT_VERSION=1.66.0

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

ENV PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright

RUN export DEBIAN_FRONTEND=noninteractive \
    && apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
    && mkdir -p /opt/playwright /opt/ms-playwright \
    && npm --prefix /opt/playwright install --no-audit --no-fund --omit=dev "playwright-core@${PLAYWRIGHT_VERSION}" \
    && /opt/playwright/node_modules/.bin/playwright-core install --with-deps firefox \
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
