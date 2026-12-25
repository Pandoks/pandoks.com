import argparse
import json
import statistics
import sys
import tempfile
import time
import uuid
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from datetime import UTC, datetime
from itertools import pairwise
from pathlib import Path
from threading import Event

import cluster
import databases
import health
import ingress
import measure
import probes
import run
import verify

PAIRS = range(1, 7)
FIXED_LEAD_SECONDS = 60
ROUTES = {"root": "", "slug": "slug"}
PRESTOP = {"preStop": {"sleep": {"seconds": 5}}}
LOAD_LIMIT = 20000
STEADY_SECONDS = 5
STALL_MS = 1000


def utc_now():
    return datetime.now(UTC).isoformat().replace("+00:00", "Z")


def kubectl_example(*arguments, **options):
    return cluster.run("kubectl", "-n", "example", *arguments, **options)


def example_pods(apps=tuple(ROUTES)):
    pods = ingress.get_pods("example", f"app in ({','.join(apps)})")
    return {pod["metadata"]["uid"]: pod for pod in pods}


def nginx_restarts(pods):
    return sum(
        container["restartCount"]
        for pod in pods
        for container in pod["status"]["containerStatuses"]
        if container["name"] == "app"
    )


def wait_for_rollouts(apps=tuple(ROUTES)):
    for app in apps:
        kubectl_example("rollout", "status", f"deployment/{app}-example", "--timeout=5m")


def route_arguments(edge, app):
    *options, url = verify.ingress_arguments(edge)
    return (*options, url + ROUTES[app])


def route_marker(app):
    return ingress.BODY.replace("root", app)


def verify_routes(edge):
    for app in ROUTES:
        response = verify.fetch(*route_arguments(edge, app))
        cluster.require(probes.succeeded(response, route_marker(app)), f"{app} failed: {response}")


def verify_untrusted(edge):
    trust = ("--cacert", probes.ORIGIN_CA)
    response = verify.fetch(
        *(argument for argument in verify.ingress_arguments(edge) if argument not in trust)
    )
    cluster.require(
        response["exit_code"] == 60 and response["status"] == 0,
        f"expected curl exit 60 without the origin CA: {response}",
    )


@contextmanager
def baseline_lab(directory, *, archives=None, with_databases=False, example=ingress.EXAMPLE):
    tools_image_id = cluster.run(
        "docker", "image", "inspect", "--format", "{{.Id}}", probes.TOOLS_IMAGE
    )
    conntrack_before = run.read_conntrack()
    cluster.require(
        conntrack_before["headroom"] >= run.MIN_CONNTRACK_HEADROOM,
        f"not enough free conntrack entries: {conntrack_before}",
    )
    record = {"variant": "baseline", "started": utc_now()}

    with cluster.create("baseline", directory, archives) as info:
        record["cluster"] = info
        cluster.run("kubectl", "create", "namespace", probes.NAMESPACE)
        if with_databases:
            record["databases"] = databases.deploy("baseline", info, directory)
        else:
            # The probe pods need this secret to start, even without databases
            cluster.run(
                *("kubectl", "create", "secret", "generic", "bench-postgres"),
                *("-n", probes.NAMESPACE, "--from-literal=PGPASSWORD=unused"),
            )

        with ingress.deploy("baseline", info, directory, example=example) as edge:
            record["edge"] = edge
            record["targets"] = probes.deploy(info, edge, directory)
            verify_routes(edge)
            verify_untrusted(edge)

            yield record

            record["finished"] = utc_now()
            record["controls"] = {
                "tools_image_id": tools_image_id,
                "conntrack_before": conntrack_before,
                "conntrack_after": run.read_conntrack(),
                "nodes": run.inspect_nodes(info),
                "pods": run.inspect_pods(),
            }


def snapshot_fixed(edge):
    state = "{{.Id}} {{.State.Status}} {{.RestartCount}}"
    controllers = ingress.get_pods("ingress-controller", "app.kubernetes.io/name=haproxy-ingress")
    return {
        "relay": cluster.run("docker", "inspect", "--format", state, edge["container"]),
        "controllers": {
            pod["metadata"]["uid"]: [
                container["containerID"] for container in pod["status"]["containerStatuses"]
            ]
            for pod in controllers
        },
        "tls": kubectl_example(
            *("get", "secret", "cloudflare-origin-tls", "-o"),
            "jsonpath={.metadata.uid} {.metadata.resourceVersion}",
        ),
        "kernel": cluster.kernel_settings(),
    }


def ready_targets():
    return {
        app: sorted(
            f"{endpoint['ip']}:8080"
            for endpoint in probes.ready_endpoints("example", f"{app}-example").values()
        )
        for app in ROUTES
    }


def haproxy_targets(controller):
    targets = {}
    for app in ROUTES:
        backend = ingress.BACKEND.replace("root", app)
        servers = ingress.admin(controller, f"show servers conn {backend}").splitlines()
        targets[app] = sorted(
            f"{server[2]}:{server[3]}"
            for server in map(str.split, servers)
            if server[0].startswith(f"{backend}/") and server[2] != "127.0.0.1"
        )
    return targets


def clear_example(edge):
    kubectl_example("delete", "deployment", "root-example", "slug-example", "--timeout=2m")

    def cleared():
        resources = "deployments,replicasets,pods,endpointslices"
        items = json.loads(kubectl_example("get", resources, "-o", "json"))["items"]
        if any(item["kind"] != "EndpointSlice" or item["endpoints"] for item in items):
            return False
        return not any(
            addresses
            for controller in edge["controllers"]
            for addresses in haproxy_targets(controller).values()
        )

    ingress.wait_until("the example pods, endpoints and HAProxy targets to clear", cleared)


def run_fixed_period(period, arm, example, record, directory, fixed):
    print(f"[period {period}/4] {arm}", file=sys.stderr, flush=True)
    info, edge = record["cluster"], record["edge"]

    started = time.monotonic()
    clear_example(edge)
    teardown_elapsed_s = round(time.monotonic() - started, 3)

    applied = time.monotonic()
    ingress.deploy_example(directory, example=example)
    wait_for_rollouts()

    def targets_ready():
        targets = ready_targets()
        return all(len(addresses) == 3 for addresses in targets.values()) and all(
            haproxy_targets(controller) == targets for controller in edge["controllers"]
        )

    ingress.wait_until("three ready pods per app behind every controller", targets_ready)
    ready_elapsed_s = round(time.monotonic() - applied, 3)

    startup_restarts = nginx_restarts(example_pods().values())
    cluster.require(
        arm == "original" or startup_restarts == 0, f"{arm} pods restarted: {startup_restarts}"
    )
    ingress.verify_routing(edge["container"], "baseline", edge["scheme"], edge["port"])
    verify_routes(edge)

    before = run.inspect_pods(), ready_targets()
    remaining = FIXED_LEAD_SECONDS - (time.monotonic() - applied)
    cluster.require(remaining > 0, f"period {period} took over {FIXED_LEAD_SECONDS} s to start")
    time.sleep(remaining)
    measure_start_elapsed_s = round(time.monotonic() - applied, 3)
    repetitions = [
        {"repetition": repetition, "measurements": measure.run_ingress(info, edge)}
        for repetition in range(1, 4)
    ]
    after = run.inspect_pods(), ready_targets()
    cluster.require(after == before, f"example changed in period {period}: {before} to {after}")
    cluster.require(snapshot_fixed(edge) == fixed, f"fixed state drifted in period {period}")

    return {
        "period": period,
        "arm": arm,
        "teardown_elapsed_s": teardown_elapsed_s,
        "ready_elapsed_s": ready_elapsed_s,
        "measure_start_elapsed_s": measure_start_elapsed_s,
        "startup_restarts": startup_restarts,
        "repetitions": repetitions,
    }


def run_fixed_pair(pair, original, directory, archives):
    examples = {"original": original, "initialized": ingress.EXAMPLE}
    first, second = examples if pair % 2 else reversed(examples)
    sequence = [first, second, second, first]
    cluster.require(
        ingress.render_example(directory, original) != ingress.render_example(directory),
        "--original matches the current example manifest",
    )

    with baseline_lab(directory, archives=archives, with_databases=True) as record:
        info, edge, targets = record["cluster"], record["edge"], record["targets"]
        record["pair"] = pair
        record["sequence"] = sequence
        record["services"] = verify.services(info, edge, targets)
        record["path_health"] = health.path(info, targets)
        fixed = snapshot_fixed(edge)
        record["periods"] = [
            run_fixed_period(period, arm, examples[arm], record, directory, fixed)
            for period, arm in enumerate(sequence, start=1)
        ]

    return record


@contextmanager
def active_traffic(edge, limit_seconds=5):
    stop = f"/tmp/controls-{uuid.uuid4().hex}"
    traffic: dict[str, list[dict]] = {}

    with ThreadPoolExecutor() as executor:
        loads = {
            app: executor.submit(
                probes.load,
                stop,
                LOAD_LIMIT,
                verify.LOAD_INTERVAL_SECONDS,
                *("curl", *probes.CURL, "--max-time", limit_seconds),
                *route_arguments(edge, app),
            )
            for app in ROUTES
        }
        try:
            time.sleep(STEADY_SECONDS)
            started_ms = time.time_ns() / 1e6
            yield traffic
            finished_ms = time.time_ns() / 1e6
            time.sleep(STEADY_SECONDS)
        finally:
            probes.execute("touch", stop)

        for app, load in loads.items():
            requests = verify.parse_load(load.result(), marker=route_marker(app))
            cluster.require(
                requests[0]["started_ms"] <= started_ms
                and requests[-1]["started_ms"] >= finished_ms,
                f"{app} traffic did not span the operation",
            )
            traffic[app] = requests


def count_stalls(requests):
    return sum(request["total_ms"] >= STALL_MS for request in requests)


def summarize_traffic(requests):
    latencies = [request["total_ms"] for request in requests]
    errors = Counter(
        f"exit={request['exit_code']} status={request['status']}"
        for request in requests
        if not request["succeeded"]
    )
    completions = sorted(
        request["started_ms"] + request["total_ms"] for request in requests if request["succeeded"]
    )
    gaps = [following - completion for completion, following in pairwise(completions)]

    return {
        "requests": len(requests),
        "succeeded": len(completions),
        "errors": errors.total(),
        "error_kinds": dict(errors),
        "stalled_1s": count_stalls(requests),
        "p50_ms": round(statistics.median(latencies), 1),
        "p99_ms": round(statistics.quantiles(latencies, n=100, method="inclusive")[98], 1),
        "max_ms": round(max(latencies), 1),
        "longest_success_gap_ms": round(max(gaps), 1),
    }


def watch_old_pods(apps, old_uids, finished):
    terminating: dict[str, float] = {}
    gone: dict[str, float] = {}
    last_poll = False

    while len(gone) < len(old_uids) and not last_poll:
        last_poll = finished.is_set()
        pods = example_pods(apps)
        observed_ms = time.monotonic() * 1000
        for uid in old_uids:
            if uid not in pods:
                gone.setdefault(uid, observed_ms)
            elif "deletionTimestamp" in pods[uid]["metadata"]:
                terminating.setdefault(uid, observed_ms)
        time.sleep(0.1)

    return sorted(round(gone[uid] - terminating[uid], 1) for uid in gone if uid in terminating)


def measure_roll(edge, change, apps=tuple(ROUTES), limit_seconds=5):
    print(f"[rollouts] rolling {' and '.join(apps)}", file=sys.stderr, flush=True)
    old_uids = example_pods(apps).keys()
    finished = Event()

    with active_traffic(edge, limit_seconds) as traffic, ThreadPoolExecutor() as executor:
        watcher = executor.submit(watch_old_pods, apps, old_uids, finished)
        try:
            started = time.monotonic()
            change()
            wait_for_rollouts(apps)
            rollout_seconds = round(time.monotonic() - started, 1)
            ingress.wait_until("old pods to go", lambda: old_uids.isdisjoint(example_pods(apps)))
            old_pods_gone_seconds = round(time.monotonic() - started, 1)
        finally:
            finished.set()

    new_pods = example_pods(apps).values()

    return {
        "client_limit_seconds": limit_seconds,
        "rollout_seconds": rollout_seconds,
        "until_old_pods_gone_seconds": old_pods_gone_seconds,
        "old_pod_gone_after_terminating_ms": watcher.result(),
        "new_pods": len(new_pods),
        "new_pod_nginx_restarts": nginx_restarts(new_pods),
        "routes": {app: summarize_traffic(requests) for app, requests in traffic.items()},
    }


def delete_oldest_pod(app, window_seconds):
    pods = example_pods([app])
    victim = min(pods, key=lambda uid: pods[uid]["metadata"]["creationTimestamp"])
    deleted_ms, started = time.time_ns() / 1e6, time.monotonic()
    kubectl_example("delete", "pod", pods[victim]["metadata"]["name"], "--wait=false")

    def elapsed_ms():
        return round((time.monotonic() - started) * 1000, 1)

    observed: dict[str, float] = {}
    while len(observed) < 3:
        cluster.require(elapsed_ms() < 120_000, f"{app} pod was not replaced: {observed}")
        ready = probes.ready_endpoints("example", f"{app}-example")
        observed_ms = elapsed_ms()
        if victim not in ready:
            observed.setdefault("endpoint_removed_ms", observed_ms)
            if len(ready) == 3:
                observed.setdefault("endpoint_replaced_ms", observed_ms)
        if victim not in example_pods([app]):
            observed.setdefault("pod_gone_ms", elapsed_ms())
        time.sleep(0.1)

    time.sleep(max(0, window_seconds - (time.monotonic() - started)))
    [replacement] = [pod for uid, pod in example_pods([app]).items() if uid not in pods]
    return deleted_ms, {
        "app": app,
        **observed,
        "replacement_nginx_restarts": nginx_restarts([replacement]),
    }


def measure_deletions(edge, cycles, window_seconds):
    print(f"[rollouts] deleting {cycles} pods per app", file=sys.stderr, flush=True)
    with active_traffic(edge) as traffic:
        deletions = [
            delete_oldest_pod(app, window_seconds) for _ in range(cycles) for app in ROUTES
        ]

    for deleted_ms, deletion in deletions:
        window = [
            request
            for request in traffic[deletion["app"]]
            if deleted_ms <= request["started_ms"] < deleted_ms + window_seconds * 1000
        ]
        deletion["window_requests"] = len(window)
        deletion["window_errors"] = verify.count_errors(window)
        deletion["window_stalled_1s"] = count_stalls(window)

    return {
        "cycles": cycles,
        "window_seconds": window_seconds,
        "deletions": [deletion for _, deletion in deletions],
        "routes": {app: summarize_traffic(requests) for app, requests in traffic.items()},
    }


def render_init_only(directory, candidate):
    overlay = directory / "init-only"
    overlay.mkdir()
    (overlay / "candidate.yaml").write_text(candidate)
    patch = '[{"op": "remove", "path": "/spec/template/spec/containers/0/lifecycle"}]'
    kustomization = {
        "resources": ["candidate.yaml"],
        "patches": [{"target": {"kind": "Deployment"}, "patch": patch}],
    }
    (overlay / "kustomization.yaml").write_text(json.dumps(kustomization))
    return cluster.run("kustomize", "build", str(overlay))


def run_rollouts(original_example, directory):
    original = ingress.render_example(directory, example=original_example)
    candidate = ingress.render_example(directory)
    init_only = render_init_only(directory, candidate)
    cluster.require(original != candidate, "--original matches the current example manifest")

    def apply(manifest):
        # Match how scripts/cluster/deploy.sh applies manifests
        kubectl_example("apply", "--server-side", "--force-conflicts", "-f", "-", input=manifest)

    with baseline_lab(directory, example=original_example) as record:
        edge = record["edge"]

        def roll(manifest, limit_seconds=5):
            result = measure_roll(edge, lambda: apply(manifest), limit_seconds=limit_seconds)
            deployments = json.loads(kubectl_example("get", "deployments", "-o", "json"))["items"]
            lifecycles = [
                deployment["spec"]["template"]["spec"]["containers"][0].get("lifecycle")
                for deployment in deployments
            ]
            expected = PRESTOP if manifest == candidate else None
            cluster.require(lifecycles == [expected] * 2, f"unexpected lifecycles: {lifecycles}")
            return result

        def restart(app):
            deployment = f"deployment/{app}-example"
            return measure_roll(
                edge, lambda: kubectl_example("rollout", "restart", deployment), apps=(app,)
            )

        initial_pods = example_pods().values()
        record["original_initial"] = {
            "pods": len(initial_pods),
            "nginx_restarts": nginx_restarts(initial_pods),
        }
        apply(original)
        wait_for_rollouts()
        record["original_deletions"] = measure_deletions(edge, cycles=1, window_seconds=45)

        upgrades, rollbacks = [roll(candidate)], []
        for _ in range(5):
            rollbacks.append(roll(original))
            upgrades.append(roll(candidate))
        record["rolls_original_to_candidate"] = upgrades
        record["rollbacks_candidate_to_original"] = rollbacks

        record["restarts_candidate"] = [
            {"app": app, **restart(app)} for _ in range(6) for app in ROUTES
        ]
        record["candidate_deletions"] = measure_deletions(edge, cycles=12, window_seconds=12)
        record["roll_candidate_to_init_only"] = roll(init_only)
        record["init_only_deletions"] = measure_deletions(edge, cycles=6, window_seconds=12)

        terminating_init_only, terminating_candidate = [], []
        for _ in range(3):
            terminating_init_only.append(roll(candidate))
            terminating_candidate.append(roll(init_only))
        record["matched_ab"] = {
            "terminating_init_only": terminating_init_only,
            "terminating_candidate": terminating_candidate,
            "terminating_init_only_20s": roll(candidate, limit_seconds=20),
        }

    return record


def serialize(record, **options):
    text = json.dumps(record, allow_nan=False, **options)
    cluster.require(
        "PRIVATE KEY" not in text and "client-key-data" not in text, "record contains a private key"
    )
    return text + "\n"


def parse_arguments():
    common = argparse.ArgumentParser(add_help=False)
    common.add_argument("output", type=Path, help="output directory")
    common.add_argument(
        "--original", type=Path, required=True, help="path to original example.yaml manifest"
    )
    parser = argparse.ArgumentParser(
        description="Run supplementary baseline controls for the example app."
    )
    controls = parser.add_subparsers(dest="control", required=True)
    fixed = controls.add_parser(
        "fixed", parents=[common], help="within-cluster ABBA/BAAB steady-state ingress control"
    )
    fixed.add_argument("--pair", type=int, choices=PAIRS, help="run only this pair (1..6)")
    controls.add_parser(
        "rollouts",
        parents=[common],
        help="two-route active-traffic rolling update, restart, and deletion control",
    )
    return parser.parse_args()


def main():
    arguments = parse_arguments()
    original, output = arguments.original.resolve(), arguments.output.resolve()
    if not original.is_file():
        sys.exit(f"Original example manifest not found: {arguments.original}")

    pairs = {pair: output / f"pair-{pair}.jsonl" for pair in PAIRS}
    if arguments.control == "fixed":
        result, scratch_prefix = output / "fixed.jsonl", ".images-"
        planned = {pair: path for pair, path in pairs.items() if arguments.pair in (None, pair)}
    else:
        result, scratch_prefix = output / "rollouts.json", ".rollouts-"
        planned = {}
    if existing := [path.name for path in (result, *planned.values()) if path.exists()]:
        sys.exit(f"Refusing to overwrite {', '.join(existing)} in {output}")

    with run.exclusive():
        output.mkdir(parents=True, exist_ok=True)

        with tempfile.TemporaryDirectory(prefix=scratch_prefix, dir=output) as scratch:
            for pair, path in planned.items():
                print(f"[pair {pair}/6]", file=sys.stderr, flush=True)
                with tempfile.TemporaryDirectory(prefix=f".{path.stem}-", dir=output) as directory:
                    record = run_fixed_pair(pair, original, Path(directory), Path(scratch))
                line = serialize(record, separators=(",", ":"))
                with path.open("x") as file:
                    file.write(line)

            if arguments.control == "rollouts":
                content = serialize(run_rollouts(original, Path(scratch)), indent=2)
            elif all(path.exists() for path in pairs.values()):
                content = "".join(path.read_text() for path in pairs.values())
            else:
                return

        with result.open("x") as file:
            file.write(content)
        print(result)


if __name__ == "__main__":
    main()
