FROM postgres:18-trixie@sha256:e3d24f6906d0760bf4da0dae872415391ededefad23fd471c47dc53b0ddf3c42 AS postgres

FROM clickhouse/clickhouse-server:25.12-alpine@sha256:7d93fb39bb2bfc8509bd621241db974e41041ac0ae626a5b06e172431fc709f7 AS clickhouse

FROM ghcr.io/hatoo/oha:1.17.0@sha256:9e8cd7468794d692acda410de42738aa1d2fa0268a5c56d1d58581874ee2b0eb AS oha

FROM debian:trixie-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2

RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    haproxy \
    iperf3 \
    iputils-ping \
    libpq5 \
    libreadline8t64 \
    netperf \
    nginx-light \
    python3 \
    qperf \
    redis-tools \
    && rm -rf /var/lib/apt/lists/*

COPY --from=postgres /usr/lib/postgresql/*/bin/psql /usr/lib/postgresql/*/bin/pgbench /usr/local/bin/
COPY --from=postgres /usr/lib/*/libpq.so.5* /usr/local/lib/
COPY --from=clickhouse /usr/bin/clickhouse /usr/local/bin/clickhouse
COPY --from=oha /bin/oha /usr/local/bin/oha

RUN echo /usr/local/lib > /etc/ld.so.conf.d/00-local.conf \
    && ldconfig \
    && groupadd -g 10001 bench \
    && useradd -u 10001 -g 10001 -m bench

USER 10001:10001
WORKDIR /home/bench

CMD ["sleep", "infinity"]
