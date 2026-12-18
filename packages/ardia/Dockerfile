FROM scratch AS browser

# renovate: datasource=github-releases depName=ardia-browser/ardia extractVersion=^v(?<version>[0-9.]+)$
ARG ARDIA_VERSION=0.2.51
ADD --checksum=sha256:d3da3ed0809d3bd50cfc192069246a90842d68acd36a00168048cbf5c21e4a6b \
    https://github.com/ardia-browser/ardia/releases/download/v${ARDIA_VERSION}/Ardia-${ARDIA_VERSION}-linux-x64.deb /ardia.deb

FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS builder

WORKDIR /src
COPY packages/ardia/go.mod packages/ardia/go.sum ./
RUN go mod download
COPY packages/ardia/*.go ./
COPY packages/ardia/internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/ardia-service .

FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

RUN --mount=type=bind,from=browser,source=/,target=/release \
    apt-get update && apt-get upgrade -y \
    && apt-get install -y --no-install-recommends ca-certificates tini /release/ardia.deb \
    && mkdir -p /etc/chromium/policies/managed \
    && printf '%s\n' '{"URLBlocklist":["file://*"]}' > /etc/chromium/policies/managed/agent.json \
    && mkdir /opt/cli \
    && tar -xzf /usr/lib/ardia/cli/ardia-cli-*.tar.gz -C /opt/cli --strip-components=1 \
    && rm -f /usr/lib/ardia/cli/ardia-cli-*.tar.gz \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/ardia-service /usr/local/bin/ardia-service

USER 10001:10001
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/ardia-service"]
