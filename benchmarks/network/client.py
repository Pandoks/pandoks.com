import json
import os
import re
import socket
import ssl
import statistics
import subprocess
import sys
import tempfile
import time
from collections.abc import Callable
from pathlib import Path


def summarize_us(values_us, prefix=""):
    if len(values_us) < 2:
        raise RuntimeError(f"need at least 2 latency samples, got {len(values_us)}")
    quantiles = statistics.quantiles(values_us, n=100, method="inclusive")
    return {
        f"{prefix}mean_us": statistics.fmean(values_us),
        f"{prefix}p50_us": quantiles[49],
        f"{prefix}p99_us": quantiles[98],
    }


def cmd_handshake(scheme, address, port_text, host, ca_path, samples_text):
    if scheme not in ("http", "https"):
        raise ValueError(f"invalid scheme: {scheme}")
    port, samples = int(port_text), int(samples_text)
    ssl_context = None
    if scheme == "https":
        ssl_context = ssl.create_default_context(cafile=ca_path)
        ssl_context.options |= ssl.OP_NO_TICKET

    tcp_us, tls_us = [], []
    started = time.perf_counter_ns()
    for _ in range(samples):
        tcp_socket = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        tcp_socket.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        tcp_socket.settimeout(5.0)
        tls_socket = None
        try:
            connect_start = time.perf_counter_ns()
            tcp_socket.connect((address, port))
            connect_end = time.perf_counter_ns()
            tcp_us.append((connect_end - connect_start) / 1000.0)
            if ssl_context is not None:
                tls_socket = ssl_context.wrap_socket(
                    tcp_socket, server_hostname=host, do_handshake_on_connect=False
                )
                handshake_start = time.perf_counter_ns()
                tls_socket.do_handshake()
                handshake_end = time.perf_counter_ns()
                if not tls_socket.getpeercert():
                    raise RuntimeError("TLS peer certificate missing after handshake")
                if tls_socket.session_reused:
                    raise RuntimeError("TLS session unexpectedly resumed")
                tls_us.append((handshake_end - handshake_start) / 1000.0)
        finally:
            (tls_socket or tcp_socket).close()
    elapsed_s = (time.perf_counter_ns() - started) / 1e9

    result = {
        "operations": samples,
        "rate": samples / elapsed_s,
        "tool_elapsed_s": elapsed_s,
        "errors": 0,
        **summarize_us(tcp_us, "tcp_connect_"),
    }
    if tls_us:
        result.update(summarize_us(tls_us, "tls_handshake_"))
    return result


def parse_pgbench_output(output):
    processed = re.search(r"number of transactions actually processed:\s*(\d+)", output)
    failed = re.search(r"number of failed transactions:\s*(\d+)", output)
    average_ms = re.search(r"latency average\s*=\s*([0-9.]+)\s*ms", output)
    tps = re.search(r"tps\s*=\s*([0-9.]+)", output)
    if not (processed and failed and average_ms and tps):
        raise RuntimeError(f"unexpected pgbench output:\n{output}")
    failed_count, processed_count, rate = (
        int(failed[1]),
        int(processed[1]),
        float(tps[1]),
    )
    if failed_count != 0 or processed_count <= 0 or rate <= 0:
        raise RuntimeError(
            f"pgbench failed={failed_count} processed={processed_count} tps={rate}\n{output}"
        )
    return processed_count, rate, float(average_ms[1]) * 1000.0


def parse_pgbench_logs(log_paths):
    latencies = []
    for path in sorted(log_paths):
        for line in path.read_text(encoding="utf-8").splitlines():
            parts = line.split()
            if not parts:
                continue
            if len(parts) < 6 or parts[2] == "skipped":
                raise RuntimeError(f"invalid pgbench log row in {path.name}: {line!r}")
            value = int(parts[2])
            if value < 0:
                raise RuntimeError(f"negative pgbench latency in {path.name}: {value}")
            latencies.append(value)
    return latencies


def cmd_pgbench(
    host,
    port_text,
    user,
    database,
    clients_text,
    threads_text,
    duration_seconds,
    log_flag,
):
    log_enabled = log_flag == "1"
    with tempfile.TemporaryDirectory(prefix="pgbench-", dir="/tmp") as temp_dir:
        sql_path = Path(temp_dir) / "select1.sql"
        sql_path.write_text("SELECT 1;\n", encoding="utf-8")
        command = [
            "pgbench",
            "-h",
            host,
            "-p",
            port_text,
            "-U",
            user,
            "-n",
            "-M",
            "simple",
            "-f",
            str(sql_path),
            "-c",
            clients_text,
            "-j",
            threads_text,
            "-T",
            duration_seconds,
            *(["-l", f"--log-prefix={temp_dir}/tx"] if log_enabled else []),
            database,
        ]
        process = subprocess.run(
            command,
            check=False,
            env={**os.environ, "PGSSLMODE": "disable"},
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        if process.returncode != 0:
            raise RuntimeError(f"pgbench exited {process.returncode}:\n{process.stdout}")

        processed, rate, pgbench_avg_us = parse_pgbench_output(process.stdout)
        if not log_enabled:
            return {"operations": processed, "rate": rate}

        latencies = parse_pgbench_logs(Path(temp_dir).glob("tx*"))
        if len(latencies) != processed:
            raise RuntimeError(f"pgbench log rows ({len(latencies)}) != processed ({processed})")
        return {
            "operations": processed,
            "rate": rate,
            **summarize_us(latencies),
            "pgbench_avg_us": pgbench_avg_us,
            "tool_elapsed_s": processed / rate,
            "errors": 0,
        }


def parse_clickhouse_output(output):
    if "Exception" in output:
        raise RuntimeError(f"clickhouse benchmark error:\n{output}")
    executed = re.search(r"Queries executed:\s*(\d+)", output)
    summary = re.search(r"queries:\s*(\d+),\s*QPS:\s*([0-9.]+)", output)
    if not (executed and summary):
        raise RuntimeError(f"unexpected clickhouse benchmark output:\n{output}")
    executed_count, queries, qps = int(executed[1]), int(summary[1]), float(summary[2])
    if executed_count != queries or queries <= 0 or qps <= 0:
        raise RuntimeError(
            f"invalid clickhouse counts: executed={executed_count} queries={queries} qps={qps}"
        )

    percentiles = {
        label: float(seconds) * 1e6
        for label, seconds in re.findall(
            r"^\s*(50|99)(?:\.0+)?%\s+([0-9.]+)\s+sec\.", output, re.MULTILINE
        )
    }
    if (
        "50" not in percentiles
        or "99" not in percentiles
        or percentiles["50"] < 0
        or percentiles["50"] > percentiles["99"]
    ):
        raise RuntimeError(f"invalid clickhouse percentiles ({percentiles}):\n{output}")
    return {
        "operations": queries,
        "rate": qps,
        "p50_us": percentiles["50"],
        "p99_us": percentiles["99"],
        "tool_elapsed_s": queries / qps,
        "errors": 0,
    }


def cmd_clickhouse(host, port_text, concurrency_text, duration_seconds):
    process = subprocess.run(
        [
            "clickhouse",
            "benchmark",
            "--host",
            host,
            "--port",
            port_text,
            "-c",
            concurrency_text,
            "-t",
            duration_seconds,
            "--delay",
            "0",
            "--client-side-time",
            "--query",
            "SELECT 1",
        ],
        check=False,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )
    if process.returncode != 0:
        raise RuntimeError(f"clickhouse benchmark exited {process.returncode}:\n{process.stdout}")
    return parse_clickhouse_output(process.stdout)


COMMANDS: dict[str, Callable[..., dict[str, int | float]]] = {
    "handshake": cmd_handshake,
    "pgbench": cmd_pgbench,
    "clickhouse": cmd_clickhouse,
}

if __name__ == "__main__":
    if len(sys.argv) < 2 or sys.argv[1] not in COMMANDS:
        raise SystemExit(f"usage: client.py <{'|'.join(COMMANDS)}> [args...]")
    print(json.dumps(COMMANDS[sys.argv[1]](*sys.argv[2:]), allow_nan=False))
