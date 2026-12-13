FROM golang:1.27.4-trixie@sha256:b54b2639de8c1bfe538ec5ffc45f29b1932235ac5f6d63c059853646677112d9 AS builder

WORKDIR /src
COPY packages/sandbox/gateway/go.mod ./
COPY packages/sandbox/gateway/*.go ./

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ENV GOOS=${TARGETOS} GOARCH=${TARGETARCH} CGO_ENABLED=0

RUN go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/sandbox-gateway .

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/sandbox-gateway /usr/local/bin/sandbox-gateway

USER 65532:65532

ENTRYPOINT ["/usr/local/bin/sandbox-gateway"]
