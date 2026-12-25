import csv
import ipaddress
import json
import re
import time
from collections.abc import Sequence
from pathlib import Path

import databases
import health
import ingress
import probes

INGRESS_HOST = "example.pandoks.com"
ORIGIN_CA = "/tmp/origin.crt"
PGDOG_HOST = "pgdog.main.svc.cluster.local"
VALKEY_HOST = "valkey.main.svc.cluster.local"
CLICKHOUSE_HOST = "clickhouse.main.svc.cluster.local"

SETTLE_SECONDS = 0.5
WARMUP_SECONDS = 1
# PgDog drops idle connections after 60 s and needs several seconds to open them again
POOL_WARMUP_SECONDS = 8
MEASURE_SECONDS = 5
HTTP_CONCURRENCY = 16
TCP_CRR_WARMUP = 200
TCP_CRR_OPERATIONS = 10000
INGRESS_FRESH_WARMUP = 200
INGRESS_FRESH_OPERATIONS = 5000
HANDSHAKE_WARMUP = 50
HANDSHAKE_SAMPLES = 500
VALKEY_WARMUP = 5000
VALKEY_OPERATIONS = 40000

CLIENT_SCRIPT = Path(__file__).with_name("client.py").read_text(encoding="utf-8")
NETPERF_KEYS = (
    "THROUGHPUT,MEAN_LATENCY,P50_LATENCY,P99_LATENCY,ELAPSED_TIME,LOCAL_BYTES_RECVD,DEST_PORT"
)
REDIS_COLUMNS = [
    "test",
    "rps",
    "avg_latency_ms",
    "min_latency_ms",
    "p50_latency_ms",
    "p95_latency_ms",
    "p99_latency_ms",
    "max_latency_ms",
]


def _require_private_ip(address: str, label: str) -> str:
    parsed = ipaddress.ip_address(address)
    if not parsed.is_private or parsed.is_loopback or parsed.is_unspecified or parsed.is_link_local:
        raise ValueError(f"{label} must be a private lab IP, got {address!r}")
    return str(parsed)


def _client(*args: object) -> dict:
    return json.loads(probes.execute("python3", "-c", CLIENT_SCRIPT, *(str(arg) for arg in args)))


def _record(info: dict, edge: dict, run_measured) -> dict:
    time.sleep(SETTLE_SECONDS)
    metrics: dict[str, int | float] = {}
    with health.sample(info, edge, metrics):
        metrics.update(run_measured())
    return metrics


def _record_ingress(info: dict, edge: dict, run_measured) -> dict:
    before = ingress.count_connections(edge["controllers"])
    metrics = _record(info, edge, run_measured)
    after = ingress.count_connections(edge["controllers"])
    return metrics | {name: after[name] - before[name] for name in after}


def _count_pgdog_connections(moment: str) -> dict[str, int]:
    addresses = sorted(
        endpoint["ip"] for endpoint in probes.ready_endpoints("main", "pgdog").values()
    )
    if len(addresses) != 2:
        raise RuntimeError(f"expected 2 ready PgDog endpoints, found {addresses}")
    return {
        f"pgdog{index}_server_connections_{moment}": int(
            databases.query_pgdog(address, "SHOW POOLS")[0]["sv_total"]
        )
        for index, address in enumerate(addresses)
    }


def parse_netperf(
    output: str, *, expected_port: int, expected_operations: int | None = None
) -> dict[str, int | float]:
    values = {
        key.strip(): raw.strip()
        for line in output.splitlines()
        if "=" in line
        for key, _, raw in (line.partition("="),)
    }
    required = NETPERF_KEYS.split(",")
    if any(key not in values for key in required):
        raise RuntimeError(f"missing netperf metrics ({sorted(values)}):\n{output}")

    dest_port = int(float(values["DEST_PORT"]))
    operations = int(float(values["LOCAL_BYTES_RECVD"]))
    rate = float(values["THROUGHPUT"])
    mean_us = float(values["MEAN_LATENCY"])
    p50_us = float(values["P50_LATENCY"])
    p99_us = float(values["P99_LATENCY"])
    elapsed_s = float(values["ELAPSED_TIME"])
    if (
        dest_port != expected_port
        or operations <= 0
        or (expected_operations is not None and operations != expected_operations)
        or rate <= 0
        or elapsed_s <= 0
        or mean_us <= 0
        or p50_us <= 0
        or p50_us > p99_us
    ):
        raise RuntimeError(f"invalid netperf values (expected port {expected_port}): {values}")
    return {
        "operations": operations,
        "rate": rate,
        "mean_us": mean_us,
        "p50_us": p50_us,
        "p99_us": p99_us,
        "tool_elapsed_s": elapsed_s,
    }


def parse_iperf3(output: str) -> dict[str, int | float]:
    data = json.loads(output)
    if "error" in data:
        raise RuntimeError(f"iperf3 error: {data['error']}")
    sent, received = data["end"]["sum_sent"], data["end"]["sum_received"]
    gbps = float(sent["bits_per_second"]) / 1e9
    received_gbps = float(received["bits_per_second"]) / 1e9
    retransmits, bytes_sent, elapsed_s = (
        int(sent["retransmits"]),
        int(sent["bytes"]),
        float(sent["seconds"]),
    )
    if gbps <= 0 or received_gbps <= 0 or bytes_sent <= 0 or retransmits < 0 or elapsed_s <= 0:
        raise RuntimeError(f"invalid iperf3 summary: sent={sent} received={received}")
    return {
        "gbps": gbps,
        "received_gbps": received_gbps,
        "retransmits": retransmits,
        "bytes_sent": bytes_sent,
        "tool_elapsed_s": elapsed_s,
    }


def parse_qperf(output: str, test: str) -> dict[str, int | float]:
    if test == "tcp_lat":
        match = re.search(r"latency\s*=\s*([0-9.]+)\s*ns\b", output)
        if not match or float(match[1]) <= 0:
            raise RuntimeError(f"invalid qperf tcp_lat output:\n{output}")
        return {"mean_us": float(match[1]) / 1e3}
    if test == "tcp_bw":
        match = re.search(r"bw\s*=\s*([0-9.]+)\s*bits/sec\b", output)
        if not match or float(match[1]) <= 0:
            raise RuntimeError(f"invalid qperf tcp_bw output:\n{output}")
        return {"gbps": float(match[1]) / 1e9}
    raise ValueError(f"unsupported qperf test: {test}")


def parse_oha(
    output: str, *, expected_body_bytes: int, expected_operations: int | None = None
) -> dict[str, int | float]:
    data = json.loads(output)
    summary, percentiles = data["summary"], data["latencyPercentiles"]
    statuses, errors = data["statusCodeDistribution"], data["errorDistribution"]
    if summary.get("successRate") != 1.0 or errors or set(statuses) != {"200"}:
        raise RuntimeError(
            f"oha failed: successRate={summary.get('successRate')} statuses={statuses} errors={errors}"
        )

    operations = int(statuses["200"])
    size_per_request, total_data = summary["sizePerRequest"], int(summary["totalData"])
    if (
        operations <= 0
        or (expected_operations is not None and operations != expected_operations)
        or size_per_request != expected_body_bytes
        or total_data != operations * expected_body_bytes
    ):
        raise RuntimeError(
            f"oha count/size mismatch: ops={operations} expected_ops={expected_operations} "
            f"size={size_per_request} total={total_data} expected_size={expected_body_bytes}"
        )

    rate = float(summary["requestsPerSec"])
    mean_us = float(summary["average"]) * 1e6
    p50_us = float(percentiles["p50"]) * 1e6
    p99_us = float(percentiles["p99"]) * 1e6
    elapsed_s = float(summary["total"])
    if rate <= 0 or elapsed_s <= 0 or mean_us <= 0 or p50_us <= 0 or p50_us > p99_us:
        raise RuntimeError(f"invalid oha metrics: summary={summary} percentiles={percentiles}")
    return {
        "operations": operations,
        "rate": rate,
        "mean_us": mean_us,
        "p50_us": p50_us,
        "p99_us": p99_us,
        "bytes_total": total_data,
        "size_per_request_bytes": expected_body_bytes,
        "tool_elapsed_s": elapsed_s,
        "errors": 0,
    }


def parse_redis_benchmark(
    output: str, expected_test: str, expected_operations: int
) -> dict[str, int | float]:
    reader = csv.DictReader(line for line in output.splitlines() if line.strip())
    rows = list(reader)
    if reader.fieldnames != REDIS_COLUMNS or len(rows) != 1 or rows[0]["test"] != expected_test:
        raise RuntimeError(f"unexpected redis-benchmark CSV for {expected_test}:\n{output}")
    row = rows[0]
    rate = float(row["rps"])
    mean_us = float(row["avg_latency_ms"]) * 1000.0
    p50_us = float(row["p50_latency_ms"]) * 1000.0
    p99_us = float(row["p99_latency_ms"]) * 1000.0
    if rate <= 0 or mean_us <= 0 or p50_us <= 0 or p50_us > p99_us:
        raise RuntimeError(f"invalid redis-benchmark row: {row}")
    return {
        "operations": expected_operations,
        "rate": rate,
        "mean_us": mean_us,
        "p50_us": p50_us,
        "p99_us": p99_us,
        "tool_elapsed_s": expected_operations / rate,
        "errors": 0,
    }


def _run_netperf(target: str, test: str, length: int, data_port: int) -> dict[str, int | float]:
    output = probes.execute(
        "netperf",
        "-H",
        target,
        "-p",
        "12865",
        "-l",
        str(length),
        "-t",
        test,
        "-j",
        "--",
        "-P",
        f"0,{data_port}",
        "-k",
        NETPERF_KEYS,
    )
    return parse_netperf(
        output,
        expected_port=data_port,
        expected_operations=-length if length < 0 else None,
    )


def _run_iperf3(target: str, seconds: int) -> dict[str, int | float]:
    return parse_iperf3(
        probes.execute("iperf3", "-c", target, "-p", "5201", "-t", str(seconds), "-J")
    )


def _run_qperf(target: str, test: str, seconds: int) -> dict[str, int | float]:
    return parse_qperf(
        probes.execute(
            "qperf",
            "-lp",
            "19765",
            "-uu",
            "--use_bits_per_sec",
            target,
            "-t",
            str(seconds),
            test,
        ),
        test,
    )


def _verify_http_body(
    url: str,
    *,
    exact: str | None = None,
    contains: str | None = None,
    extra: Sequence[str] = (),
) -> int:
    output = probes.execute(
        "curl",
        "-sS",
        "--http1.1",
        "--max-redirs",
        "0",
        "--max-time",
        "5",
        "--write-out",
        "\n%{http_code}",
        *extra,
        url,
    )
    body, _, status = output.rpartition("\n")
    if (
        status != "200"
        or (exact is not None and body != exact)
        or (contains is not None and contains not in body)
    ):
        raise RuntimeError(f"HTTP check failed for {url}: status={status!r} body={body!r}")
    return len(body.encode("utf-8"))


def _run_oha(
    url: str,
    body_bytes: int,
    *,
    duration_s: int | None = None,
    count: int | None = None,
    extra: Sequence[str] = (),
) -> dict[str, int | float]:
    mode = (
        ["-z", f"{duration_s}s", "--wait-ongoing-requests-after-deadline"]
        if duration_s is not None
        else ["-n", str(count), "--disable-keepalive"]
    )
    output = probes.execute(
        "oha",
        "--no-tui",
        "--http-version",
        "1.1",
        "--redirect",
        "0",
        "-H",
        "accept-encoding: identity",
        "-c",
        str(HTTP_CONCURRENCY),
        *mode,
        *extra,
        "--output-format",
        "json",
        url,
    )
    return parse_oha(output, expected_body_bytes=body_bytes, expected_operations=count)


def _run_valkey(operation: str, label: str, count: int) -> dict[str, int | float]:
    output = probes.execute(
        "redis-benchmark",
        "-h",
        VALKEY_HOST,
        "-p",
        "6379",
        "-t",
        operation,
        "-n",
        str(count),
        "-r",
        "1000",
        "-d",
        "64",
        "-c",
        "16",
        "-P",
        "1",
        "-q",
        "--csv",
    )
    return parse_redis_benchmark(output, label, count)


def run(info: dict, edge: dict, targets: dict) -> dict[str, dict[str, int | float]]:
    edge_ip = _require_private_ip(edge["ip"], "edge['ip']")
    edge_port, edge_scheme = int(edge["port"]), edge["scheme"]
    if edge_scheme not in ("http", "https"):
        raise ValueError(f"unsupported edge scheme: {edge_scheme!r}")
    endpoints = {
        placement: {
            kind: _require_private_ip(targets[placement][kind], f"targets[{placement!r}][{kind!r}]")
            for kind in ("pod", "service")
        }
        for placement in ("same", "cross")
    }

    results = health.path(info, targets)

    for placement in ("same", "cross"):
        for kind in ("pod", "service"):
            target_ip = endpoints[placement][kind]
            _run_netperf(target_ip, "TCP_RR", WARMUP_SECONDS, 12866)
            results[f"netperf_tcp_rr_{placement}_{kind}"] = _record(
                info,
                edge,
                lambda target=target_ip: _run_netperf(target, "TCP_RR", MEASURE_SECONDS, 12866),
            )

    for placement in ("same", "cross"):
        target_ip = endpoints[placement]["pod"]
        # Warmup uses port 12868 so measured port 12867 starts with zero TIME_WAIT sockets.
        _run_netperf(target_ip, "TCP_CRR", -TCP_CRR_WARMUP, 12868)
        results[f"netperf_tcp_crr_{placement}_pod"] = _record(
            info,
            edge,
            lambda target=target_ip: _run_netperf(target, "TCP_CRR", -TCP_CRR_OPERATIONS, 12867),
        )

    for placement in ("same", "cross"):
        target_ip = endpoints[placement]["pod"]
        _run_iperf3(target_ip, WARMUP_SECONDS)
        results[f"iperf3_{placement}_pod"] = _record(
            info, edge, lambda target=target_ip: _run_iperf3(target, MEASURE_SECONDS)
        )

    for placement in ("same", "cross"):
        target_ip = endpoints[placement]["pod"]
        for test in ("tcp_lat", "tcp_bw"):
            _run_qperf(target_ip, test, WARMUP_SECONDS)
            results[f"qperf_{test}_{placement}_pod"] = _record(
                info,
                edge,
                lambda target=target_ip, test_name=test: _run_qperf(
                    target, test_name, MEASURE_SECONDS
                ),
            )

    for placement in ("same", "cross"):
        for kind in ("pod", "service"):
            url = f"http://{endpoints[placement][kind]}:8080/"
            body_bytes = _verify_http_body(url, exact="ok\n")
            _run_oha(url, body_bytes, duration_s=WARMUP_SECONDS)
            results[f"http_{placement}_{kind}"] = _record(
                info,
                edge,
                lambda target_url=url, expected_bytes=body_bytes: _run_oha(
                    target_url, expected_bytes, duration_s=MEASURE_SECONDS
                ),
            )

    default_port = 443 if edge_scheme == "https" else 80
    ingress_url = (
        f"{edge_scheme}://{INGRESS_HOST}/"
        if edge_port == default_port
        else f"{edge_scheme}://{INGRESS_HOST}:{edge_port}/"
    )
    tls_args = ["--cacert", ORIGIN_CA] if edge_scheme == "https" else []
    ingress_body_bytes = _verify_http_body(
        ingress_url,
        contains="Deployment: root-example",
        extra=["--resolve", f"{INGRESS_HOST}:{edge_port}:{edge_ip}", *tls_args],
    )
    oha_ingress_args = [
        "--connect-to",
        f"{INGRESS_HOST}:{edge_port}:{edge_ip}:{edge_port}",
        *tls_args,
    ]

    _run_oha(
        ingress_url,
        ingress_body_bytes,
        duration_s=WARMUP_SECONDS,
        extra=oha_ingress_args,
    )
    results["ingress_keepalive"] = _record_ingress(
        info,
        edge,
        lambda: _run_oha(
            ingress_url,
            ingress_body_bytes,
            duration_s=MEASURE_SECONDS,
            extra=oha_ingress_args,
        ),
    )

    _run_oha(
        ingress_url,
        ingress_body_bytes,
        count=INGRESS_FRESH_WARMUP,
        extra=oha_ingress_args,
    )
    results["ingress_fresh"] = _record_ingress(
        info,
        edge,
        lambda: _run_oha(
            ingress_url,
            ingress_body_bytes,
            count=INGRESS_FRESH_OPERATIONS,
            extra=oha_ingress_args,
        ),
    )

    _client(
        "handshake",
        edge_scheme,
        edge_ip,
        edge_port,
        INGRESS_HOST,
        ORIGIN_CA,
        HANDSHAKE_WARMUP,
    )
    results["ingress_handshake"] = _record_ingress(
        info,
        edge,
        lambda: _client(
            "handshake",
            edge_scheme,
            edge_ip,
            edge_port,
            INGRESS_HOST,
            ORIGIN_CA,
            HANDSHAKE_SAMPLES,
        ),
    )

    for clients, threads, warmup_seconds, name in (
        (1, 1, WARMUP_SECONDS, "postgres_pgbench_c1"),
        (96, 4, POOL_WARMUP_SECONDS, "postgres_pgbench_c96"),
    ):
        _client(
            "pgbench",
            PGDOG_HOST,
            6432,
            "client",
            "main",
            clients,
            threads,
            warmup_seconds,
            0,
        )
        connections = _count_pgdog_connections("before")
        results[name] = _record(
            info,
            edge,
            lambda client_count=clients, thread_count=threads: _client(
                "pgbench",
                PGDOG_HOST,
                6432,
                "client",
                "main",
                client_count,
                thread_count,
                MEASURE_SECONDS,
                1,
            ),
        )
        results[name] |= connections | _count_pgdog_connections("after")

    for operation, label, name in (
        ("set", "SET", "valkey_set"),
        ("get", "GET", "valkey_get"),
    ):
        _run_valkey(operation, label, VALKEY_WARMUP)
        results[name] = _record(
            info,
            edge,
            lambda command=operation, expected_label=label: _run_valkey(
                command, expected_label, VALKEY_OPERATIONS
            ),
        )

    clickhouse_url = f"http://{CLICKHOUSE_HOST}:8123/?query=SELECT%201"
    clickhouse_body_bytes = _verify_http_body(clickhouse_url, exact="1\n")
    _run_oha(clickhouse_url, clickhouse_body_bytes, duration_s=WARMUP_SECONDS)
    results["clickhouse_http"] = _record(
        info,
        edge,
        lambda: _run_oha(clickhouse_url, clickhouse_body_bytes, duration_s=MEASURE_SECONDS),
    )

    _client("clickhouse", CLICKHOUSE_HOST, 9000, 16, WARMUP_SECONDS)
    results["clickhouse_native"] = _record(
        info,
        edge,
        lambda: _client("clickhouse", CLICKHOUSE_HOST, 9000, 16, MEASURE_SECONDS),
    )

    return results
