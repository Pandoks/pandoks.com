import json
import os
import re
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from pathlib import Path

import probes
from cluster import require, run

IPV4_ICMP_HEADER_BYTES = 28
IPV4_TCP_HEADER_BYTES = 40
PING_COUNT = 3
FIXED_PAYLOADS = (1400, 1450, 1500)
SNMP_IP_FIELDS = (
    ("frag_oks", "FragOKs"),
    ("frag_creates", "FragCreates"),
    ("frag_fails", "FragFails"),
    ("reasm_reqds", "ReasmReqds"),
    ("reasm_oks", "ReasmOKs"),
    ("reasm_fails", "ReasmFails"),
)
PROC_ROOT = Path("/proc")
CGROUP_ROOT = Path("/sys/fs/cgroup")
CLOCK_TICKS_PER_SECOND = os.sysconf("SC_CLK_TCK")
_CGROUP_CACHE: dict[str, Path] = {}
_PING_STATS_RE = re.compile(
    r"(\d+)\s+packets transmitted,\s+(\d+)\s+received(?:,\s+\+(\d+)\s+errors)?"
)


def parse_net(text):
    devices: dict[str, tuple[int, int]] = {}
    snmp: dict[str, dict[str, int]] = {}
    header: tuple[str, list[str]] | None = None
    for raw_line in text.splitlines():
        line = raw_line.strip()
        if ":" not in line or line.startswith(("Inter-|", "face |")):
            header = None
            continue
        section, rest = line.split(":", 1)
        columns = rest.split()
        if header and header[0] == section and len(columns) == len(header[1]):
            snmp.setdefault(section, {}).update(
                zip(header[1], (int(value) for value in columns), strict=True)
            )
            header = None
        elif len(columns) == 16 and all(column.isdigit() for column in columns):
            # /proc/net/dev columns 3 and 11 are RX/TX dropped packet counts (not bytes).
            devices[section], header = (int(columns[3]), int(columns[11])), None
        else:
            header = (section, columns) if columns else None
    return devices, snmp


def parse_snmp(text):
    return parse_net(text)[1]


def snmp_delta(before, after, section, field):
    start, end = before[section][field], after[section][field]
    require(end >= start, f"{section}.{field} regressed: {start} -> {end}")
    return end - start


def _resolve_cgroups(container_names):
    missing = [
        name
        for name in container_names
        if not (_CGROUP_CACHE.get(name, Path()) / "cpu.stat").is_file()
    ]
    if missing:
        for entry in json.loads(run("docker", "inspect", *missing)):
            name, state = entry["Name"].lstrip("/"), entry.get("State") or {}
            pid = int(state.get("Pid", 0))
            require(state.get("Running") is True and pid > 0, f"Container {name} not running")
            cgroup_lines = (
                (PROC_ROOT / str(pid) / "cgroup").read_text(encoding="utf-8").splitlines()
            )
            relative_path = next(
                (line.split("::", 1)[1].strip() for line in cgroup_lines if line.startswith("0::")),
                None,
            )
            if relative_path is None:
                raise RuntimeError(f"PID {pid} has no cgroup v2 path")
            parts = [part for part in relative_path.split("/") if part]
            # Truncate at container ID scope so k3d nodes include kubepods.slice, not just /init.
            container_index = next(
                (index for index, part in enumerate(parts) if entry["Id"] in part), None
            )
            if container_index is None:
                raise RuntimeError(
                    f"Container ID {entry['Id']} missing in cgroup path {relative_path!r}"
                )
            cgroup_dir = CGROUP_ROOT.joinpath(*parts[: container_index + 1])
            require(
                cgroup_dir.resolve() != CGROUP_ROOT.resolve(), f"Refusing host root cgroup: {name}"
            )
            require((cgroup_dir / "cpu.stat").is_file(), f"Missing cpu.stat in {cgroup_dir}")
            _CGROUP_CACHE[name] = cgroup_dir
    resolved = {name: _CGROUP_CACHE[name] for name in container_names}
    resolved_dirs = [path.resolve() for path in resolved.values()]
    require(
        len(set(resolved_dirs)) == len(resolved_dirs),
        f"Duplicate container cgroups: {resolved_dirs}",
    )
    for index, left in enumerate(resolved_dirs):
        for right in resolved_dirs[index + 1 :]:
            require(
                not left.is_relative_to(right) and not right.is_relative_to(left),
                f"Overlapping cgroups: {left} vs {right}",
            )
    return resolved


def _parse_ping(text, count):
    match = _PING_STATS_RE.search(text)
    sent, received = (int(match.group(1)), int(match.group(2))) if match else (0, 0)
    errors = int(match.group(3)) if (match and match.group(3)) else 0
    too_big = len(re.findall(r"message too long|frag needed", text, re.IGNORECASE))
    sent = sent or (count if too_big else 0)
    other_errors = max(0, errors - too_big)
    silent_loss = max(0, sent - received - too_big - other_errors)
    outcome = (
        1
        if received == count and too_big == other_errors == silent_loss == 0
        else 0
        if received == 0 and too_big > 0 and other_errors == silent_loss == 0
        else -1
    )
    return {
        "received": received,
        "loss": max(0, count - received),
        "too_big": too_big,
        "silent_loss": silent_loss,
        "outcome": outcome,
    }


def _read_snmp(pod):
    return parse_snmp(probes.execute("cat", "/proc/net/snmp", pod=pod))


def _icmp_round_trips(address, payload_bytes):
    raw = probes.client("ping", address, "dont", PING_COUNT, 2, payload_bytes)
    return _parse_ping(raw["out"][str(payload_bytes)], PING_COUNT)["received"]


def _udp_round_trips(address, payload_bytes):
    # UDP and ICMP echo headers are both 8 bytes, so equal payloads make equal IPv4 packets.
    output = probes.execute(
        *("timeout", "10", "netperf", "-H", address, "-p", "12865", "-t", "UDP_RR"),
        *("-l", str(-PING_COUNT), "--", "-P", "0,12866", "-r", f"{payload_bytes},{payload_bytes}"),
        *("-k", "LOCAL_BYTES_RECVD"),
    )
    return int(output.rpartition("=")[2]) // payload_bytes


def _check_fragments(label, counters, fragmented):
    require(
        counters["frag_fails"] == 0 and counters["reasm_fails"] == 0,
        f"{label} failed: {counters}",
    )
    if fragmented:
        require(
            counters["frag_oks"] >= PING_COUNT
            and counters["frag_creates"] >= 2 * PING_COUNT
            and counters["reasm_oks"] >= PING_COUNT
            and counters["reasm_reqds"] >= 2 * PING_COUNT,
            f"{label} is missing fragments: {counters}",
        )
    else:
        require(
            counters["frag_creates"] == 0 and counters["reasm_reqds"] == 0,
            f"{label} fragmented unexpectedly: {counters}",
        )


def path(info: dict, targets: dict) -> dict[str, dict[str, int | float]]:
    mtu_command = (
        "for interface in /sys/class/net/*; do "
        '[ -r "$interface/mtu" ] && echo "${interface##*/} $(cat "$interface/mtu")"; '
        "done"
    )
    worker0_interfaces, worker1_interfaces = (
        dict(
            line.split()
            for line in run("docker", "exec", info[role], "sh", "-c", mtu_command).splitlines()
        )
        for role in ("worker0", "worker1")
    )
    worker0_mtu = int(worker0_interfaces["eth0"])
    worker1_mtu = int(worker1_interfaces["eth0"])
    require(
        worker0_mtu == worker1_mtu > 0,
        f"Worker node MTU mismatch: worker0={worker0_mtu}, worker1={worker1_mtu}",
    )
    dataplane_interfaces = ("flannel.1", "cni0", "cilium_host", "eth0")
    worker0_dataplane_mtu, worker1_dataplane_mtu = (
        int(next(interfaces[name] for name in dataplane_interfaces if name in interfaces))
        for interfaces in (worker0_interfaces, worker1_interfaces)
    )
    client_mtu = int(probes.execute("cat", "/sys/class/net/eth0/mtu", pod="client").strip())
    cross_mtu = int(probes.execute("cat", "/sys/class/net/eth0/mtu", pod="cross").strip())
    require(
        client_mtu == cross_mtu and 0 < client_mtu <= worker0_mtu,
        f"Pod MTU mismatch: client={client_mtu}, cross={cross_mtu}, node={worker0_mtu}",
    )
    pod_mtu, cross_ip = client_mtu, targets["cross"]["pod"]

    tcp = probes.client("tcp_mss", cross_ip, pod="client")
    derived_syn_mss = tcp["ip_mtu"] - IPV4_TCP_HEADER_BYTES
    require(tcp["ip_mtu"] == pod_mtu, f"TCP IP_MTU {tcp['ip_mtu']} != pod MTU {pod_mtu}")
    require(
        tcp["maxseg"] == derived_syn_mss - tcp["ts_bytes"],
        f"TCP_MAXSEG {tcp['maxseg']} != expected {derived_syn_mss - tcp['ts_bytes']}",
    )
    path_mtu = {
        "worker0_node_mtu_bytes": worker0_mtu,
        "worker1_node_mtu_bytes": worker1_mtu,
        "worker0_dataplane_mtu_bytes": worker0_dataplane_mtu,
        "worker1_dataplane_mtu_bytes": worker1_dataplane_mtu,
        "client_pod_mtu_bytes": client_mtu,
        "cross_pod_mtu_bytes": cross_mtu,
        "cross_tcp_maxseg_bytes": tcp["maxseg"],
        "cross_tcp_ip_mtu_bytes": tcp["ip_mtu"],
        "cross_tcp_derived_syn_mss_bytes": derived_syn_mss,
        "cross_tcp_timestamps_option_bytes": tcp["ts_bytes"],
    }

    boundary_fit = pod_mtu - IPV4_ICMP_HEADER_BYTES
    boundary_exceed = boundary_fit + 1
    df_sizes = sorted({boundary_fit, boundary_exceed, *FIXED_PAYLOADS})
    cross_df_before = _read_snmp("cross")
    df_raw = probes.client("ping", cross_ip, "do", PING_COUNT, 1, *df_sizes, pod="client")
    cross_df_after = _read_snmp("cross")
    client_df_frags = snmp_delta(
        parse_snmp(df_raw["before"]), parse_snmp(df_raw["after"]), "Ip", "FragCreates"
    )
    cross_df_frags = snmp_delta(cross_df_before, cross_df_after, "Ip", "FragCreates")
    require(
        client_df_frags == 0 and cross_df_frags == 0,
        f"DF fragmented: client={client_df_frags}, cross={cross_df_frags}",
    )
    path_ping_df = {
        "ipv4_icmp_header_bytes": IPV4_ICMP_HEADER_BYTES,
        "boundary_fit_payload_bytes": boundary_fit,
        "boundary_exceed_payload_bytes": boundary_exceed,
        "client_ip_frag_creates": client_df_frags,
        "cross_ip_frag_creates": cross_df_frags,
    }
    labels = (
        ("boundary_fit", boundary_fit),
        ("boundary_exceed", boundary_exceed),
        *((str(payload_bytes), payload_bytes) for payload_bytes in FIXED_PAYLOADS),
    )
    df_mtus = probes.client("df_mtu", cross_ip, *df_sizes)
    df_parsed = {
        size: _parse_ping(df_raw["out"][str(size)], PING_COUNT)
        | {"reported_mtu": df_mtus[str(size)]}
        for size in df_sizes
    }
    for label, size in labels:
        result = df_parsed[size]
        if size + IPV4_ICMP_HEADER_BYTES <= pod_mtu:
            require(result["outcome"] == 1, f"DF -s {size} should pass at MTU {pod_mtu}: {result}")
        else:
            require(
                result["outcome"] == 0
                and result["silent_loss"] == 0
                and result["reported_mtu"] == pod_mtu,
                f"DF -s {size} expected explicit too-big mtu={pod_mtu}, got {result}",
            )
        for suffix, key in (
            ("outcome", "outcome"),
            ("received_packets", "received"),
            ("too_big_errors", "too_big"),
            ("silent_loss_packets", "silent_loss"),
            ("reported_mtu_bytes", "reported_mtu"),
        ):
            path_ping_df[f"df_{label}_{suffix}"] = result[key]

    path_ping_frag = {"ipv4_icmp_header_bytes": IPV4_ICMP_HEADER_BYTES}
    for payload_bytes in FIXED_PAYLOADS:
        fragmented = payload_bytes + IPV4_ICMP_HEADER_BYTES > pod_mtu
        for label, round_trips in (
            (f"frag_{payload_bytes}", _icmp_round_trips),
            (f"frag_{payload_bytes}_udp", _udp_round_trips),
        ):
            before = {pod: _read_snmp(pod) for pod in ("client", "cross")}
            received = round_trips(cross_ip, payload_bytes)
            deltas = {
                pod: {
                    metric_name: snmp_delta(before[pod], after, "Ip", snmp_field)
                    for metric_name, snmp_field in SNMP_IP_FIELDS
                }
                for pod in before
                for after in (_read_snmp(pod),)
            }

            # Cilium drops fragmented pings by design (bpf/lib/conntrack.h), so UDP proves its path.
            if not (fragmented and info["engine"] == "cilium" and round_trips is _icmp_round_trips):
                require(received == PING_COUNT, f"{label} loss: {received} of {PING_COUNT}")
                for pod, counters in deltas.items():
                    _check_fragments(f"{label} {pod}", counters, fragmented)

            for pod, counters in deltas.items():
                for name, value in counters.items():
                    path_ping_frag[f"{label}_{pod}_ip_{name}"] = value
            path_ping_frag[f"{label}_received_packets"] = received
            path_ping_frag[f"{label}_loss_packets"] = PING_COUNT - received

    return {"path_mtu": path_mtu, "path_ping_df": path_ping_df, "path_ping_frag": path_ping_frag}


@contextmanager
def sample(info: dict, edge: dict, metrics: dict):
    containers = {role: info[role] for role in ("server", "worker0", "worker1")} | {
        "relay": edge["container"]
    }
    cgroups = _resolve_cgroups(tuple(containers.values()))
    pods = ("client", "same", "cross")
    proc_files = ("/proc/net/dev", "/proc/net/snmp", "/proc/net/netstat")

    def read_network():
        with ThreadPoolExecutor(max_workers=7) as pool:
            jobs = {
                role: pool.submit(run, "docker", "exec", container_name, "cat", *proc_files)
                for role, container_name in containers.items()
            }
            jobs |= {pod: pool.submit(probes.execute, "cat", *proc_files, pod=pod) for pod in pods}
            return {target: parse_net(future.result()) for target, future in jobs.items()}

    def read_cpu():
        usage_by_role = {}
        for role, container_name in containers.items():
            stat_lines = (
                (cgroups[container_name] / "cpu.stat").read_text(encoding="utf-8").splitlines()
            )
            usage_by_role[role] = int(
                next(line.split()[1] for line in stat_lines if line.startswith("usage_usec "))
            )
        return usage_by_role

    def read_host_cpu():
        # Linux includes guest/guest_nice in user/nice; read the first 8 columns only.
        stat_lines = (PROC_ROOT / "stat").read_text(encoding="utf-8").splitlines()
        cpu_line = next(line for line in stat_lines if line.startswith("cpu "))
        return tuple(int(value) for value in cpu_line.split()[1:9])

    # Interface scrapes stay outside the window; workload kubectl exec and tool setup run inside.
    net_before = read_network()
    cpu_before, host_before, start_ns = read_cpu(), read_host_cpu(), time.monotonic_ns()
    yield
    end_ns = time.monotonic_ns()
    cpu_after, host_after = read_cpu(), read_host_cpu()
    host_load1 = float((PROC_ROOT / "loadavg").read_text(encoding="utf-8").split()[0])
    net_after = read_network()

    elapsed_s = (end_ns - start_ns) / 1e9
    require(elapsed_s > 0.0, f"Non-positive elapsed duration: {elapsed_s}")
    cpu_usec = {role: cpu_after[role] - cpu_before[role] for role in containers}
    require(
        all(value >= 0 for value in cpu_usec.values()), f"Negative cgroup CPU delta: {cpu_usec}"
    )
    cluster_cpu_usec = sum(cpu_usec.values())

    def sum_network(roles, snmp_fields):
        rx_drops = tx_drops = 0
        totals = {field: 0 for _, field in snmp_fields}
        for role in roles:
            devices_before, snmp_before = net_before[role]
            devices_after, snmp_after = net_after[role]
            for interface, (current_rx, current_tx) in devices_after.items():
                if interface != "lo":
                    previous_rx, previous_tx = devices_before.get(interface, (0, 0))
                    rx_drops += max(0, current_rx - previous_rx)
                    tx_drops += max(0, current_tx - previous_tx)
            for section, field in snmp_fields:
                totals[field] += snmp_delta(snmp_before, snmp_after, section, field)
        return rx_drops, tx_drops, totals

    node_snmp_fields = (("Tcp", "RetransSegs"), ("Ip", "FragCreates"), ("Ip", "FragFails"))
    pod_snmp_fields = (
        *node_snmp_fields,
        ("TcpExt", "ListenDrops"),
        ("Ip", "ReasmReqds"),
        ("Ip", "ReasmFails"),
    )
    node_rx_drops, node_tx_drops, node_snmp = sum_network(
        ("server", "worker0", "worker1"), node_snmp_fields
    )
    relay_rx_drops, relay_tx_drops, relay_snmp = sum_network(("relay",), (("Tcp", "RetransSegs"),))
    pod_rx_drops, pod_tx_drops, pod_snmp = sum_network(pods, pod_snmp_fields)

    host_deltas = [after - before for before, after in zip(host_before, host_after, strict=True)]
    require(all(delta >= 0 for delta in host_deltas), f"Negative /proc/stat delta: {host_deltas}")
    user, nice, system, _idle, _iowait, irq, softirq, steal = host_deltas
    total_jiffies = sum(host_deltas)
    require(total_jiffies > 0, f"Non-positive /proc/stat total delta: {host_deltas}")
    jiffy_usec = 1_000_000.0 / CLOCK_TICKS_PER_SECOND
    host_total_usec = total_jiffies * jiffy_usec
    host_non_steal_usec = (user + nice + system + irq + softirq) * jiffy_usec
    host_steal_usec = steal * jiffy_usec
    added = {
        "elapsed_s": round(elapsed_s, 6),
        **{f"{role}_cpu_usec": cpu_usec[role] for role in containers},
        "cluster_cpu_usec": cluster_cpu_usec,
        "node_rx_drop_packets": node_rx_drops,
        "node_tx_drop_packets": node_tx_drops,
        "relay_rx_drop_packets": relay_rx_drops,
        "relay_tx_drop_packets": relay_tx_drops,
        "pod_rx_drop_packets": pod_rx_drops,
        "pod_tx_drop_packets": pod_tx_drops,
        "pod_tcp_retrans_segs": pod_snmp["RetransSegs"],
        "pod_tcp_listen_drops": pod_snmp["ListenDrops"],
        "relay_tcp_retrans_segs": relay_snmp["RetransSegs"],
        "node_tcp_retrans_segs": node_snmp["RetransSegs"],
        "pod_ip_frag_creates": pod_snmp["FragCreates"],
        "pod_ip_frag_fails": pod_snmp["FragFails"],
        "pod_ip_reasm_reqds": pod_snmp["ReasmReqds"],
        "pod_ip_reasm_fails": pod_snmp["ReasmFails"],
        "node_ip_frag_creates": node_snmp["FragCreates"],
        "node_ip_frag_fails": node_snmp["FragFails"],
        "host_cpu_busy_pct": round(
            100.0 * (host_non_steal_usec + host_steal_usec) / host_total_usec, 3
        ),
        "host_cpu_other_busy_pct": round(
            100.0 * max(0.0, host_non_steal_usec - cluster_cpu_usec) / host_total_usec, 3
        ),
        "host_cpu_nice_pct": round(100.0 * (nice * jiffy_usec) / host_total_usec, 3),
        "host_cpu_steal_pct": round(100.0 * host_steal_usec / host_total_usec, 3),
        "host_load1": host_load1,
    }
    if "operations" in metrics:
        # 1 CPU usec per completed operation == 1 mCPU per 1k ops/s.
        added["cpu_per_op_usec"] = round(cluster_cpu_usec / metrics["operations"], 6)

    metrics.update(added)
