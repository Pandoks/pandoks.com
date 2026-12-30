FROM golang:1.27.5-trixie@sha256:523e75d7317f946a01ec5c2be132f9b54a7440a23c82cc1c05410652921e8001 AS builder

WORKDIR /src
COPY packages/sandbox/gateway .

RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w" -o /out/sandbox-gateway .

FROM scratch

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/sandbox-gateway /usr/local/bin/sandbox-gateway

USER 65532:65532

ENTRYPOINT ["/usr/local/bin/sandbox-gateway"]
