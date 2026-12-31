FROM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS builder

WORKDIR /src
COPY packages/sandbox/gateway .

RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/workspace-access ./cmd/workspace

RUN set -eu; \
    for os in linux darwin windows; do \
      for arch in amd64 arm64; do \
        extension="$(GOOS="${os}" go env GOEXE)"; \
        CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" go build -trimpath -buildvcs=false -ldflags="-s -w" \
          -o "/out/downloads/workspace-runner-${os}-${arch}${extension}" ./cmd/runner; \
        CGO_ENABLED=0 GOOS="${os}" GOARCH="${arch}" go build -trimpath -buildvcs=false -ldflags="-s -w" \
          -o "/out/downloads/compute-${os}-${arch}${extension}" ./cmd/jobcli; \
      done; \
    done

FROM debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979

RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
    curl \
    openssh-server \
    && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_* \
    && groupadd -g 65532 jump \
    && useradd -u 65532 -g 65532 -M -d /nonexistent -s /usr/sbin/nologin jump

COPY --from=builder /out/workspace-access /usr/local/bin/workspace-access
COPY --from=builder /out/downloads /opt/downloads
COPY packages/sandbox/gateway/cmd/workspace/relay_sshd_config /etc/ssh/relay_sshd_config

USER 65532:65532

ENTRYPOINT ["/usr/local/bin/workspace-access"]
