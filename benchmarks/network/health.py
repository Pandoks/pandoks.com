import json
import math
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
PROC_ROOT, CGROUP_ROOT, CLK_TCK = Path("/proc"), Path("/sys/fs/cgroup"), os.sysconf("SC_CLK_TCK")
_CGROUP_CACHE: dict[str, Path] = {}
_PING_STATS_RE = re.compile(
    r"(\d+)\s+packets transmitted,\s+(\d+)\s+received(?:,\s+\+(\d+)\s+errors)?"
)
_TCP_MSS_SCRIPT = (
    "import json, pathlib, socket, sys\n"
    "with socket.create_connection((sys.argv[1], 8080), timeout=5) as s:\n"
    "    maxseg = s.getsockopt(socket.IPPROTO_TCP, socket.TCP_MAXSEG)\n"
    "    ip_mtu = s.getsockopt(socket.IPPROTO_IP, 14)\n"
    "ts = 12 if int(pathlib.Path('/proc/sys/net/ipv4/tcp_timestamps').read_text()) else 0\n"
    "print(json.dumps({'maxseg': maxseg, 'ip_mtu': ip_mtu, 'ts_bytes': ts}))\n"
)
# Unprivileged ping prints no MTU, so read the one the kernel attaches to EMSGSIZE.
_DF_MTU_SCRIPT = (
    "import json, socket, struct, sys\n"
    "IP_MTU_DISCOVER, IP_PMTUDISC_DO, IP_RECVERR = 10, 2, 11\n"
    "def reported_mtu(size):\n"
    "    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM, socket.IPPROTO_ICMP) as s:\n"
    "        s.setsockopt(socket.IPPROTO_IP, IP_MTU_DISCOVER, IP_PMTUDISC_DO)\n"
    "        s.setsockopt(socket.IPPROTO_IP, IP_RECVERR, 1)\n"
    "        s.connect((sys.argv[1], 0))\n"
    "        try:\n"
    "            s.send(b'\\x08' + bytes(7 + size))\n"
    "        except OSError:\n"
    "            control = s.recvmsg(1, 512, socket.MSG_ERRQUEUE)[1]\n"
    "            return struct.unpack_from('I', control[0][2], 8)[0]\n"
    "        return 0\n"
    "print(json.dumps({size: reported_mtu(int(size)) for size in sys.argv[2:]}))\n"
)
_PING_SCRIPT = (
    "import json, pathlib, subprocess, sys\n"
    "dest, mode, count, timeout = sys.argv[1:5]\n"
    "before = pathlib.Path('/proc/net/snmp').read_text()\n"
    "cmd = ['ping', '-4', '-n', '-c', count, '-i', '0.1', '-W', timeout, '-M', mode, '-s']\n"
    "out = {s: subprocess.run([*cmd, s, dest], stdout=subprocess.PIPE,"
    " stderr=subprocess.STDOUT, text=True, check=False).stdout for s in sys.argv[5:]}\n"
    "after = pathlib.Path('/proc/net/snmp').read_text()\n"
    "print(json.dumps({'before': before, 'after': after, 'out': out}))\n"
)


def _parse_net(text):
    devs: dict[str, tuple[int, int]] = {}
    snmp: dict[str, dict[str, int]] = {}
    header: tuple[str, list[str]] | None = None
    for raw in text.splitlines():
        line = raw.strip()
        if ":" not in line or line.startswith(("Inter-|", "face |")):
            header = None
            continue
        key, rest = line.split(":", 1)
        cols = rest.split()
        if header and header[0] == key and len(cols) == len(header[1]):
            snmp.setdefault(key, {}).update(zip(header[1], (int(c) for c in cols), strict=True))
            header = None
        elif len(cols) == 16 and all(c.isdigit() for c in cols):
            # /proc/net/dev columns 3 and 11 are RX/TX dropped packet counts (not bytes).
            devs[key], header = (int(cols[3]), int(cols[11])), None
        else:
            header = (key, cols) if cols else None
    return devs, snmp


def _snmp_delta(before, after, section, field):
    start, end = before[section][field], after[section][field]
    require(end >= start, f"{section}.{field} regressed: {start} -> {end}")
    return end - start


def _resolve_cgroups(names):
    missing = [n for n in names if not (_CGROUP_CACHE.get(n, Path()) / "cpu.stat").is_file()]
    if missing:
        for entry in json.loads(run("docker", "inspect", *missing)):
            name, state = entry["Name"].lstrip("/"), entry.get("State") or {}
            pid = int(state.get("Pid", 0))
            require(state.get("Running") is True and pid > 0, f"Container {name} not running")
            lines = (PROC_ROOT / str(pid) / "cgroup").read_text(encoding="utf-8").splitlines()
            rel = next((ln.split("::", 1)[1].strip() for ln in lines if ln.startswith("0::")), None)
            if rel is None:
                raise RuntimeError(f"PID {pid} has no cgroup v2 path")
            parts = [p for p in rel.split("/") if p]
            # Truncate at container ID scope so k3d nodes include kubepods.slice, not just /init.
            idx = next((i for i, p in enumerate(parts) if entry["Id"] in p), None)
            if idx is None:
                raise RuntimeError(f"Container ID {entry['Id']} missing in cgroup path {rel!r}")
            cg = CGROUP_ROOT.joinpath(*parts[: idx + 1])
            require(cg.resolve() != CGROUP_ROOT.resolve(), f"Refusing host root cgroup: {name}")
            require((cg / "cpu.stat").is_file(), f"Missing cpu.stat in {cg}")
            _CGROUP_CACHE[name] = cg
    resolved = {name: _CGROUP_CACHE[name] for name in names}
    dirs = [p.resolve() for p in resolved.values()]
    require(len(set(dirs)) == len(dirs), f"Duplicate container cgroups: {dirs}")
    for i, left in enumerate(dirs):
        for right in dirs[i + 1 :]:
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
    other = max(0, errors - too_big)
    silent = max(0, sent - received - too_big - other)
    outcome = (
        1
        if received == count and too_big == other == silent == 0
        else 0
        if received == 0 and too_big > 0 and other == silent == 0
        else -1
    )
    return {
        "received": received,
        "loss": max(0, count - received),
        "too_big": too_big,
        "silent_loss": silent,
        "outcome": outcome,
    }


def _read_snmp(pod):
    return _parse_net(probes.execute("cat", "/proc/net/snmp", pod=pod))[1]


def _icmp_round_trips(address, size):
    arguments = (address, "dont", str(PING_COUNT), "2", str(size))
    raw = json.loads(probes.execute("python3", "-c", _PING_SCRIPT, *arguments))
    return _parse_ping(raw["out"][str(size)], PING_COUNT)["received"]


def _udp_round_trips(address, size):
    # UDP and ICMP echo headers are both 8 bytes, so equal payloads make equal IPv4 packets.
    output = probes.execute(
        *("timeout", "10", "netperf", "-H", address, "-p", "12865", "-t", "UDP_RR"),
        *("-l", str(-PING_COUNT), "--", "-P", "0,12866", "-r", f"{size},{size}"),
        *("-k", "LOCAL_BYTES_RECVD"),
    )
    return int(output.rpartition("=")[2]) // size


def _check_fragments(label, count, fragmented):
    require(count["frag_fails"] == 0 and count["reasm_fails"] == 0, f"{label} failed: {count}")
    if fragmented:
        require(
            count["frag_oks"] >= PING_COUNT
            and count["frag_creates"] >= 2 * PING_COUNT
            and count["reasm_oks"] >= PING_COUNT
            and count["reasm_reqds"] >= 2 * PING_COUNT,
            f"{label} is missing fragments: {count}",
        )
    else:
        require(
            count["frag_creates"] == 0 and count["reasm_reqds"] == 0,
            f"{label} fragmented unexpectedly: {count}",
        )


def path(info: dict, targets: dict) -> dict[str, dict[str, int | float]]:
    sh = 'for d in /sys/class/net/*; do [ -r "$d/mtu" ] && echo "${d##*/} $(cat "$d/mtu")"; done'
    w0, w1 = (
        dict(ln.split() for ln in run("docker", "exec", info[r], "sh", "-c", sh).splitlines())
        for r in ("worker0", "worker1")
    )
    w0_mtu, w1_mtu = int(w0["eth0"]), int(w1["eth0"])
    require(w0_mtu == w1_mtu > 0, f"Worker node MTU mismatch: w0={w0_mtu}, w1={w1_mtu}")
    w0_dp = int(next(w0[k] for k in ("flannel.1", "cni0", "cilium_host", "eth0") if k in w0))
    w1_dp = int(next(w1[k] for k in ("flannel.1", "cni0", "cilium_host", "eth0") if k in w1))
    client_mtu = int(probes.execute("cat", "/sys/class/net/eth0/mtu", pod="client").strip())
    cross_mtu = int(probes.execute("cat", "/sys/class/net/eth0/mtu", pod="cross").strip())
    require(
        client_mtu == cross_mtu and 0 < client_mtu <= w0_mtu,
        f"Pod MTU mismatch: client={client_mtu}, cross={cross_mtu}, node={w0_mtu}",
    )
    pod_mtu, cross_ip = client_mtu, targets["cross"]["pod"]

    tcp = json.loads(probes.execute("python3", "-c", _TCP_MSS_SCRIPT, cross_ip, pod="client"))
    derived_syn_mss = tcp["ip_mtu"] - IPV4_TCP_HEADER_BYTES
    require(tcp["ip_mtu"] == pod_mtu, f"TCP IP_MTU {tcp['ip_mtu']} != pod MTU {pod_mtu}")
    require(
        tcp["maxseg"] == derived_syn_mss - tcp["ts_bytes"],
        f"TCP_MAXSEG {tcp['maxseg']} != expected {derived_syn_mss - tcp['ts_bytes']}",
    )
    path_mtu = {
        "worker0_node_mtu_bytes": w0_mtu,
        "worker1_node_mtu_bytes": w1_mtu,
        "worker0_dataplane_mtu_bytes": w0_dp,
        "worker1_dataplane_mtu_bytes": w1_dp,
        "client_pod_mtu_bytes": client_mtu,
        "cross_pod_mtu_bytes": cross_mtu,
        "cross_tcp_maxseg_bytes": tcp["maxseg"],
        "cross_tcp_ip_mtu_bytes": tcp["ip_mtu"],
        "cross_tcp_derived_syn_mss_bytes": derived_syn_mss,
        "cross_tcp_timestamps_option_bytes": tcp["ts_bytes"],
    }

    fit, exceed = pod_mtu - IPV4_ICMP_HEADER_BYTES, pod_mtu - IPV4_ICMP_HEADER_BYTES + 1
    df_sizes = sorted({fit, exceed, *FIXED_PAYLOADS})
    _, x_df_b = _parse_net(probes.execute("cat", "/proc/net/snmp", pod="cross"))
    df_args = (cross_ip, "do", str(PING_COUNT), "1", *(str(s) for s in df_sizes))
    df_raw = json.loads(probes.execute("python3", "-c", _PING_SCRIPT, *df_args, pod="client"))
    _, x_df_a = _parse_net(probes.execute("cat", "/proc/net/snmp", pod="cross"))
    c_frags = _snmp_delta(
        _parse_net(df_raw["before"])[1], _parse_net(df_raw["after"])[1], "Ip", "FragCreates"
    )
    x_frags = _snmp_delta(x_df_b, x_df_a, "Ip", "FragCreates")
    require(c_frags == 0 and x_frags == 0, f"DF fragmented: client={c_frags}, cross={x_frags}")
    path_ping_df = {
        "ipv4_icmp_header_bytes": IPV4_ICMP_HEADER_BYTES,
        "boundary_fit_payload_bytes": fit,
        "boundary_exceed_payload_bytes": exceed,
        "client_ip_frag_creates": c_frags,
        "cross_ip_frag_creates": x_frags,
    }
    labels = (
        ("boundary_fit", fit),
        ("boundary_exceed", exceed),
        *((str(v), v) for v in FIXED_PAYLOADS),
    )
    df_mtus = json.loads(
        probes.execute("python3", "-c", _DF_MTU_SCRIPT, cross_ip, *(str(s) for s in df_sizes))
    )
    df_parsed = {
        s: _parse_ping(df_raw["out"][str(s)], PING_COUNT) | {"reported_mtu": df_mtus[str(s)]}
        for s in df_sizes
    }
    for label, s in labels:
        r = df_parsed[s]
        if s + IPV4_ICMP_HEADER_BYTES <= pod_mtu:
            require(r["outcome"] == 1, f"DF -s {s} should pass at MTU {pod_mtu}: {r}")
        else:
            require(
                r["outcome"] == 0 and r["silent_loss"] == 0 and r["reported_mtu"] == pod_mtu,
                f"DF -s {s} expected explicit too-big mtu={pod_mtu}, got {r}",
            )
        for suffix, key in (
            ("outcome", "outcome"),
            ("received_packets", "received"),
            ("too_big_errors", "too_big"),
            ("silent_loss_packets", "silent_loss"),
            ("reported_mtu_bytes", "reported_mtu"),
        ):
            path_ping_df[f"df_{label}_{suffix}"] = r[key]

    path_ping_frag = {"ipv4_icmp_header_bytes": IPV4_ICMP_HEADER_BYTES}
    for s in FIXED_PAYLOADS:
        fragmented = s + IPV4_ICMP_HEADER_BYTES > pod_mtu
        for label, round_trips in (
            (f"frag_{s}", _icmp_round_trips),
            (f"frag_{s}_udp", _udp_round_trips),
        ):
            before = {pod: _read_snmp(pod) for pod in ("client", "cross")}
            received = round_trips(cross_ip, s)
            deltas = {
                pod: {k: _snmp_delta(before[pod], after, "Ip", f) for k, f in SNMP_IP_FIELDS}
                for pod in before
                for after in (_read_snmp(pod),)
            }

            # Cilium drops fragmented pings by design (bpf/lib/conntrack.h), so UDP proves its path.
            if not (fragmented and info["engine"] == "cilium" and round_trips is _icmp_round_trips):
                require(received == PING_COUNT, f"{label} loss: {received} of {PING_COUNT}")
                for pod, count in deltas.items():
                    _check_fragments(f"{label} {pod}", count, fragmented)

            for pod, count in deltas.items():
                for name, value in count.items():
                    path_ping_frag[f"{label}_{pod}_ip_{name}"] = value
            path_ping_frag[f"{label}_received_packets"] = received
            path_ping_frag[f"{label}_loss_packets"] = PING_COUNT - received

    return {"path_mtu": path_mtu, "path_ping_df": path_ping_df, "path_ping_frag": path_ping_frag}


@contextmanager
def sample(info: dict, edge: dict, metrics: dict):
    require(isinstance(metrics, dict), f"metrics must be a dict, got {type(metrics).__name__}")
    containers = {r: info[r] for r in ("server", "worker0", "worker1")} | {
        "relay": edge["container"]
    }
    cgroups = _resolve_cgroups(tuple(containers.values()))
    pods = ("client", "same", "cross")
    files = ("/proc/net/dev", "/proc/net/snmp", "/proc/net/netstat")

    def read_net():
        with ThreadPoolExecutor(max_workers=7) as pool:
            jobs = {
                r: pool.submit(run, "docker", "exec", n, "cat", *files)
                for r, n in containers.items()
            }
            jobs |= {p: pool.submit(probes.execute, "cat", *files, pod=p) for p in pods}
            return {k: _parse_net(f.result()) for k, f in jobs.items()}

    def read_cpu():
        out = {}
        for role, name in containers.items():
            lines = (cgroups[name] / "cpu.stat").read_text(encoding="utf-8").splitlines()
            out[role] = int(next(ln.split()[1] for ln in lines if ln.startswith("usage_usec ")))
        return out

    def read_host():
        # Linux includes guest/guest_nice in user/nice; read the first 8 columns only.
        lines = (PROC_ROOT / "stat").read_text(encoding="utf-8").splitlines()
        return tuple(int(v) for v in next(ln for ln in lines if ln.startswith("cpu ")).split()[1:9])

    # Interface scrapes stay outside the window; workload kubectl exec and tool setup run inside.
    net_b = read_net()
    cpu_b, host_b, start_ns = read_cpu(), read_host(), time.monotonic_ns()
    yield
    end_ns = time.monotonic_ns()
    cpu_a, host_a = read_cpu(), read_host()
    host_load1 = float((PROC_ROOT / "loadavg").read_text(encoding="utf-8").split()[0])
    net_a = read_net()

    elapsed_s = (end_ns - start_ns) / 1e9
    require(elapsed_s > 0.0, f"Non-positive elapsed duration: {elapsed_s}")
    cpu = {r: cpu_a[r] - cpu_b[r] for r in containers}
    require(all(v >= 0 for v in cpu.values()), f"Negative cgroup CPU delta: {cpu}")
    cluster_cpu = sum(cpu.values())

    def sum_net(roles, fields):
        rx = tx = 0
        totals = {field: 0 for _, field in fields}
        for role in roles:
            db, sb = net_b[role]
            da, sa = net_a[role]
            for iface, (crx, ctx) in da.items():
                if iface != "lo":
                    prx, ptx = db.get(iface, (0, 0))
                    rx, tx = rx + max(0, crx - prx), tx + max(0, ctx - ptx)
            for section, field in fields:
                totals[field] += _snmp_delta(sb, sa, section, field)
        return rx, tx, totals

    nf = (("Tcp", "RetransSegs"), ("Ip", "FragCreates"), ("Ip", "FragFails"))
    pf = (*nf, ("TcpExt", "ListenDrops"), ("Ip", "ReasmReqds"), ("Ip", "ReasmFails"))
    node_rx, node_tx, node_s = sum_net(("server", "worker0", "worker1"), nf)
    relay_rx, relay_tx, relay_s = sum_net(("relay",), (("Tcp", "RetransSegs"),))
    pod_rx, pod_tx, pod_s = sum_net(pods, pf)

    d = [a - b for b, a in zip(host_b, host_a, strict=True)]
    require(all(v >= 0 for v in d), f"Negative /proc/stat delta: {d}")
    jiffy_us, total_j = 1_000_000.0 / CLK_TCK, sum(d)
    host_total = total_j * jiffy_us if total_j > 0 else elapsed_s * 1e6 * (os.cpu_count() or 1)
    host_non_steal = (d[0] + d[1] + d[2] + d[5] + d[6]) * jiffy_us
    added = {
        "elapsed_s": round(elapsed_s, 6),
        **{f"{r}_cpu_usec": cpu[r] for r in containers},
        "cluster_cpu_usec": cluster_cpu,
        "node_rx_drop_packets": node_rx,
        "node_tx_drop_packets": node_tx,
        "relay_rx_drop_packets": relay_rx,
        "relay_tx_drop_packets": relay_tx,
        "pod_rx_drop_packets": pod_rx,
        "pod_tx_drop_packets": pod_tx,
        "pod_tcp_retrans_segs": pod_s["RetransSegs"],
        "pod_tcp_listen_drops": pod_s["ListenDrops"],
        "relay_tcp_retrans_segs": relay_s["RetransSegs"],
        "node_tcp_retrans_segs": node_s["RetransSegs"],
        "pod_ip_frag_creates": pod_s["FragCreates"],
        "pod_ip_frag_fails": pod_s["FragFails"],
        "pod_ip_reasm_reqds": pod_s["ReasmReqds"],
        "pod_ip_reasm_fails": pod_s["ReasmFails"],
        "node_ip_frag_creates": node_s["FragCreates"],
        "node_ip_frag_fails": node_s["FragFails"],
        "host_cpu_busy_pct": round(100.0 * (host_non_steal + d[7] * jiffy_us) / host_total, 3),
        "host_cpu_other_busy_pct": round(
            100.0 * max(0.0, host_non_steal - cluster_cpu) / host_total, 3
        ),
        "host_cpu_nice_pct": round(100.0 * (d[1] * jiffy_us) / host_total, 3),
        "host_cpu_steal_pct": round(100.0 * (d[7] * jiffy_us) / host_total, 3),
        "host_load1": host_load1,
    }
    if "operations" in metrics:
        ops = metrics["operations"]
        require(
            isinstance(ops, (int, float))
            and not isinstance(ops, bool)
            and math.isfinite(ops)
            and ops > 0,
            f"Invalid operations: {ops!r}",
        )
        # 1 CPU usec per completed operation == 1 mCPU per 1k ops/s.
        added["cpu_per_op_usec"] = round(cluster_cpu / ops, 6)

    for key, val in added.items():
        require(key not in metrics, f"Metric key collision with caller: {key!r}")
        require(
            isinstance(val, (int, float)) and not isinstance(val, bool) and math.isfinite(val),
            f"Non-finite health metric {key}={val!r}",
        )
        metrics[key] = val
