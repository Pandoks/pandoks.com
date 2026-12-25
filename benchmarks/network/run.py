import argparse
import fcntl
import json
import os
import signal
import sys
import tempfile
from datetime import UTC, datetime
from pathlib import Path
from urllib.parse import urlparse

import cluster
import databases
import ingress
import measure
import probes
import verify

VARIANTS = ("baseline", "cilium", "host-gw", "http", "reuse", "pool")
# Williams design: each variant takes every position once and follows every other variant once
SCHEDULE = {
    trial: [VARIANTS[(index + trial - 1) % 6] for index in (0, 1, 5, 2, 4, 3)]
    for trial in range(1, 7)
}
MIN_CONNTRACK_HEADROOM = 65536


def read_conntrack():
    count, maximum = (
        int(Path(f"/proc/sys/net/netfilter/nf_conntrack_{name}").read_text())
        for name in ("count", "max")
    )
    return {"count": count, "max": maximum, "headroom": maximum - count}


def require_private_cluster(directory):
    kubeconfig = Path(os.environ["KUBECONFIG"])
    cluster.require(kubeconfig.parent == directory, f"not a private kubeconfig: {kubeconfig}")
    server = cluster.run(
        *("kubectl", "config", "view", "--minify"),
        *("-o", "jsonpath={.clusters[0].cluster.server}"),
    )
    cluster.require(urlparse(server).hostname == "127.0.0.1", f"not a loopback cluster: {server}")


def inspect_nodes(info):
    names = [info[role] for role in ("server", "worker0", "worker1")]
    nodes = {
        node["Name"].lstrip("/"): {
            "status": node["State"]["Status"],
            "restart_count": node["RestartCount"],
            "oom_killed": node["State"]["OOMKilled"],
        }
        for node in json.loads(cluster.run("docker", "inspect", *names))
    }
    healthy = {"status": "running", "restart_count": 0, "oom_killed": False}
    cluster.require(all(node == healthy for node in nodes.values()), f"unstable nodes: {nodes}")

    return nodes


def inspect_pods():
    restarted = []

    for pod in json.loads(cluster.run("kubectl", "get", "pods", "-A", "-o", "json"))["items"]:
        status = pod["status"]
        for container in status.get("initContainerStatuses", []) + status["containerStatuses"]:
            exits = [
                container[state]["terminated"]["reason"]
                for state in ("state", "lastState")
                if "terminated" in container[state]
            ]
            identity = {
                "namespace": pod["metadata"]["namespace"],
                "pod": pod["metadata"]["name"],
                "container": container["name"],
            }
            cluster.require("OOMKilled" not in exits, f"container ran out of memory: {identity}")
            if restarts := container["restartCount"]:
                restarted.append(identity | {"restarts": restarts, "reason": exits[-1]})

    return {
        "total_restarts": sum(container["restarts"] for container in restarted),
        "oom_kills": 0,
        "restarted_containers": restarted,
    }


def run_sample(variant, trial, directory):
    tools_image_id = cluster.run(
        "docker", "image", "inspect", "--format", "{{.Id}}", probes.TOOLS_IMAGE
    )
    conntrack_before = read_conntrack()
    cluster.require(
        conntrack_before["headroom"] >= MIN_CONNTRACK_HEADROOM,
        f"not enough free conntrack entries: {conntrack_before}",
    )
    started = datetime.now(UTC).isoformat().replace("+00:00", "Z")

    with cluster.create(variant, directory) as info:
        require_private_cluster(directory)
        cluster.run("kubectl", "create", "namespace", probes.NAMESPACE)
        database_evidence = databases.deploy(variant, info, directory)

        with ingress.deploy(variant, info, directory) as edge:
            targets = probes.deploy(info, edge, directory)
            services = verify.services(info, edge, targets)
            measurements = measure.run(info, edge, targets)
            pods = inspect_pods()
            failover = verify.failover(info, edge)

            return {
                "variant": variant,
                "trial": trial,
                "started": started,
                "cluster": info,
                "databases": database_evidence,
                "edge": edge,
                "targets": targets,
                "services": services,
                "measurements": measurements,
                "failover": failover,
                "controls": {
                    "tools_image_id": tools_image_id,
                    "conntrack_before": conntrack_before,
                    "conntrack_after": read_conntrack(),
                    "nodes": inspect_nodes(info),
                    "pods": pods,
                },
            }


def serialize(record):
    for workload, metrics in record["measurements"].items():
        numeric = all(type(value) in (int, float) for value in metrics.values())
        cluster.require(numeric, f"{workload} has a non-numeric metric: {metrics}")

    line = json.dumps(record, separators=(",", ":"), allow_nan=False)
    cluster.require(
        "PRIVATE KEY" not in line and "client-key-data" not in line, "record contains a private key"
    )
    return line + "\n"


def parse_arguments():
    parser = argparse.ArgumentParser(
        description="Benchmark six network variants on throwaway k3d clusters."
    )
    parser.add_argument("output", type=Path, help="directory for trial-*.jsonl and raw.jsonl")
    parser.add_argument("--round", type=int, choices=SCHEDULE, help="run only this round")
    parser.add_argument(
        "--variant", choices=VARIANTS, help="run only this variant (requires --round)"
    )
    arguments = parser.parse_args()
    if arguments.variant is not None and arguments.round is None:
        parser.error("--variant requires --round")
    return arguments


def main():
    arguments = parse_arguments()
    output = arguments.output.resolve()
    samples = {
        (trial, variant): output / f"trial-{trial}-{variant}.jsonl"
        for trial, variants in SCHEDULE.items()
        for variant in variants
    }
    planned = {
        sample: path
        for sample, path in samples.items()
        if arguments.round in (None, sample[0]) and arguments.variant in (None, sample[1])
    }
    raw = output / "raw.jsonl"

    if existing := [path.name for path in (raw, *planned.values()) if path.exists()]:
        sys.exit(f"Refusing to overwrite {', '.join(existing)} in {output}")

    # SIGTERM would otherwise skip the context managers that delete the cluster and relay
    signal.signal(signal.SIGTERM, signal.default_int_handler)

    with Path(tempfile.gettempdir(), f"pandoks-netbench-{os.getuid()}.lock").open("w") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            sys.exit(f"Another benchmark run holds {lock.name}")

        output.mkdir(parents=True, exist_ok=True)

        for (trial, variant), path in planned.items():
            print(f"[round {trial}/6] {variant}", file=sys.stderr, flush=True)
            with tempfile.TemporaryDirectory(prefix=f".{path.stem}-", dir=output) as directory:
                line = serialize(run_sample(variant, trial, Path(directory)))
            with path.open("x") as file:
                file.write(line)

        if all(path.exists() for path in samples.values()):
            with raw.open("x") as file:
                file.writelines(path.read_text() for path in samples.values())
            print(raw)


if __name__ == "__main__":
    main()
