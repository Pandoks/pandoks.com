import json
import statistics
import time
import uuid
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from itertools import pairwise
from pathlib import Path

import probes
from cluster import require, run

POLICY = Path(__file__).with_name("policy.yaml")
CURL = (
    *("--silent", "--connect-timeout", "3", "--max-time", "5", "--write-out"),
    r"\n%{exitcode} %{http_code} %{time_connect} %{time_total}",
)
PROBE = r"""
cat /proc/net/snmp
printf '\036'
curl "$@"
printf '\036'
cat /proc/net/snmp
"""
LOAD = """
import concurrent.futures, json, pathlib, subprocess, sys, time

stop, limit, interval, *command = sys.argv[1:]

def request():
    started_ns = time.time_ns()
    return started_ns, subprocess.run(command, stdout=subprocess.PIPE, text=True).stdout

with concurrent.futures.ThreadPoolExecutor(max_workers=128) as executor:
    futures = []
    started = time.monotonic()
    while len(futures) < int(limit) and not pathlib.Path(stop).exists():
        futures.append(executor.submit(request))
        time.sleep(max(0, started + len(futures) * float(interval) - time.monotonic()))
    print(json.dumps([future.result() for future in futures]))
"""
LOAD_LIMIT = 2400
LOAD_INTERVAL_SECONDS = 0.05
STEADY_SECONDS = 10
POLICY_TIMEOUT_SECONDS = 60


def parse_response(output):
    body, _, timing = output.rpartition("\n")
    exit_code, status, connect_seconds, total_seconds = timing.split()

    return {
        "body": body,
        "exit_code": int(exit_code),
        "status": int(status),
        "connect_ms": float(connect_seconds) * 1000,
        "total_ms": float(total_seconds) * 1000,
    }


def icmp_unreachable_count(snmp):
    names, values = (line.split() for line in snmp.splitlines() if line.startswith("Icmp:"))
    return int(dict(zip(names, values, strict=True))["InDestUnreachs"])


def fetch(*arguments, pod="client"):
    before, output, after = probes.execute(
        "sh", "-c", PROBE, "probe", *CURL, *arguments, pod=pod
    ).split("\036")

    return parse_response(output) | {
        "icmp_unreachable": icmp_unreachable_count(after) - icmp_unreachable_count(before)
    }


def succeeded(response, marker):
    return response["exit_code"] == 0 and response["status"] == 200 and marker in response["body"]


def denial(response):
    if response["exit_code"] == 7 and response["icmp_unreachable"] > 0:
        return "icmp-reject"
    if response["exit_code"] == 28 and response["connect_ms"] == 0:
        return "connect-timeout"
    raise RuntimeError(f"not a policy denial: {response}")


def ingress_arguments(edge):
    origin = f"example.pandoks.com:{edge['port']}"
    arguments = ("--resolve", f"{origin}:{edge['ip']}", f"{edge['scheme']}://{origin}/")
    return arguments if edge["scheme"] == "http" else ("--cacert", "/tmp/origin.crt", *arguments)


def check_application(edge):
    response = fetch(*ingress_arguments(edge))
    require(succeeded(response, "Deployment: root-example"), f"ingress failed: {response}")

    return {
        "scheme": edge["scheme"],
        "status": response["status"],
        "certificate_verified": edge["scheme"] == "https",
        "total_ms": response["total_ms"],
    }


def check_postgres():
    connection = "host=pgdog.main.svc.cluster.local port=6432 user=client dbname=main"
    query = "SELECT 6 * 7, host(inet_client_addr())"
    row = probes.execute("psql", f"{connection} sslmode=disable", "-XAtc", query).strip()
    pooler_rows = [
        f"42|{endpoint['ip']}" for endpoint in probes.ready_endpoints("main", "pgdog").values()
    ]
    require(len(pooler_rows) == 2, f"expected 2 ready PgDog endpoints: {pooler_rows}")
    require(row in pooler_rows, f"Postgres returned {row}, expected one of {pooler_rows}")

    return {"query": True, "through_pgdog": True}


def check_valkey():
    key = f"network-verify:{uuid.uuid4().hex}"
    token = uuid.uuid4().hex

    def command(*arguments):
        return probes.execute(
            "redis-cli", "-h", "valkey.main.svc.cluster.local", *arguments
        ).strip()

    require(command("SET", key, token) == "OK", "Valkey rejected SET")
    require(command("GET", key) == token, "Valkey returned wrong data")
    require(command("DEL", key) == "1", "Valkey did not delete the key")

    return {"write_read": True}


def check_clickhouse():
    host = "clickhouse.main.svc.cluster.local"
    query = "SELECT 6 * 7"
    http = ("curl", "-sS", "--fail-with-body", "--max-time", "30", "--data-binary", query)
    native = ("clickhouse", "client", "--host", host, "--port", "9000", "--query", query)
    answers = {
        "http": probes.execute(*http, f"http://{host}:8123/").strip(),
        "native": probes.execute(*native).strip(),
    }
    require(answers == {"http": "42", "native": "42"}, f"ClickHouse returned {answers}")

    return {"http_query": True, "native_query": True}


def policy_target():
    pod = json.loads(run("kubectl", "get", "pod", "cross", "-n", "bench", "-o", "json"))

    return {
        "uid": pod["metadata"]["uid"],
        "ip": pod["status"]["podIP"],
        "restarts": sum(status["restartCount"] for status in pod["status"]["containerStatuses"]),
    }


def policy_engine(info, target_ip):
    node = info["worker1"]

    if info["engine"] != "cilium":
        rules = run("docker", "exec", node, "iptables-save", "--table", "filter")
        require("policy name network-verify namespace bench" in rules, "kube-router has no rule")
        return "kube-router"

    kubectl = ("kubectl", "-n", "kube-system")
    on_node = f"--field-selector=spec.nodeName={node}"
    agent = run(*kubectl, "get", "pods", "-l", "k8s-app=cilium", on_node, "-o", "name")
    list_endpoints = ("cilium-dbg", "endpoint", "list", "-o", "json")
    endpoints = json.loads(
        run(*kubectl, "exec", agent, "-c", "cilium-agent", "--", *list_endpoints)
    )
    enforcement = [
        endpoint["status"]["policy"]["realized"]["policy-enabled"]
        for endpoint in endpoints
        for address in endpoint["status"]["networking"]["addressing"]
        if address.get("ipv4") == target_ip
    ]
    require(enforcement == ["ingress"], f"Cilium enforcement is {enforcement}")

    return "cilium"


def check_network_policy(info, targets):
    target = policy_target()
    require(target["ip"] == targets["cross"]["pod"], f"target moved: {target}")
    url = f"http://{target['ip']}:8080/"

    before = {pod: fetch(url, pod=pod) for pod in ("client", "denied")}
    marker = before["client"]["body"]
    require(marker.strip(), "target returned an empty body")

    for pod, response in before.items():
        require(succeeded(response, marker), f"{pod} cannot reach the target: {response}")

    def wait_for_denied_pod(reachable):
        started = time.monotonic()

        while time.monotonic() - started < POLICY_TIMEOUT_SECONDS:
            elapsed_ms = (time.monotonic() - started) * 1000
            response = fetch(url, pod="denied")

            if succeeded(response, marker) == reachable:
                return elapsed_ms, response
            if not reachable:
                time.sleep(0.2)

        raise RuntimeError(f"denied pod did not become reachable={reachable}: {response}")

    def require_client():
        response = fetch(url)
        require(succeeded(response, marker), f"allowed client failed: {response}")
        return response["connect_ms"]

    run("kubectl", "apply", "-f", str(POLICY))
    enforced_ms, response = wait_for_denied_pod(reachable=False)
    denials = [denial(response)]
    engine = policy_engine(info, target["ip"])
    allowed_connect_ms = []

    for _ in range(3):
        allowed_connect_ms.append(require_client())
        denials.append(denial(fetch(url, pod="denied")))
        allowed_connect_ms.append(require_client())

    run("kubectl", "delete", "-f", str(POLICY))
    restored_ms, _ = wait_for_denied_pod(reachable=True)
    require_client()
    require(policy_target() == target, "target restarted during the policy test")

    return {
        "engine": engine,
        "before_connect_ms": {pod: response["connect_ms"] for pod, response in before.items()},
        "denials": denials,
        "allowed_connect_ms": allowed_connect_ms,
        "enforced_ms": enforced_ms,
        "restored_ms": restored_ms,
    }


def services(info, edge, targets):
    return {
        "application": check_application(edge),
        "postgres": check_postgres(),
        "valkey": check_valkey(),
        "clickhouse": check_clickhouse(),
        "network_policy": check_network_policy(info, targets),
    }


def received_requests(pod, user_agent):
    logs = run("kubectl", "logs", pod, "-n", "example", "-c", "app", "--since=30s")
    return logs.count(user_agent)


def parse_load(output):
    requests = []

    for started_ns, response in json.loads(output):
        request = parse_response(response)
        request["started_ms"] = started_ns / 1e6
        request["succeeded"] = succeeded(request, "Deployment: root-example")
        requests.append(request)

    return sorted(requests, key=lambda request: request["started_ms"])


def count_errors(requests):
    return sum(not request["succeeded"] for request in requests)


def summarize_phase(requests):
    latencies = [request["total_ms"] for request in requests]
    return {
        "requests": len(requests),
        "errors": count_errors(requests),
        "p50_ms": statistics.median(latencies),
        "max_ms": max(latencies),
    }


def summarize_interruption(requests, deleted_ms):
    failures = [index for index, request in enumerate(requests) if not request["succeeded"]]

    if not failures:
        return None

    first, last = failures[0], failures[-1]
    kinds = Counter(
        f"exit={requests[index]['exit_code']} status={requests[index]['status']}"
        for index in failures
    )

    return {
        "kinds": dict(kinds),
        "first_error_after_delete_ms": requests[first]["started_ms"] - deleted_ms,
        "last_error_after_delete_ms": requests[last]["started_ms"] - deleted_ms,
        "surrounding_success_gap_ms": requests[last + 1]["started_ms"]
        - requests[first - 1]["started_ms"],
        "successes_between_errors": last - first + 1 - len(failures),
    }


def replace_pod(victim_uid, victim_name, load):
    deleted_ms = time.time_ns() / 1e6
    run("kubectl", "delete", "pod", victim_name, "-n", "example", "--wait=false")
    removed_ms = None

    while True:
        require(not load.done(), "load ended before the endpoint was replaced")
        current = probes.ready_endpoints("example", "root-example")
        observed_ms = time.time_ns() / 1e6

        if victim_uid not in current:
            removed_ms = removed_ms or observed_ms
            if len(current) == 3:
                return current, deleted_ms, removed_ms, observed_ms

        time.sleep(0.1)


def failover(info, edge):
    original = probes.ready_endpoints("example", "root-example")
    require(len(original) == 3, f"expected 3 ready endpoints: {original}")
    victim_uid, victim = next(
        (uid, endpoint) for uid, endpoint in original.items() if endpoint["node"] == info["worker1"]
    )
    user_agent = f"network-failover-{uuid.uuid4().hex}"
    stop = f"/tmp/{user_agent}"

    with ThreadPoolExecutor(max_workers=1) as executor:
        load = executor.submit(
            probes.execute,
            *("python3", "-c", LOAD, stop, str(LOAD_LIMIT), str(LOAD_INTERVAL_SECONDS)),
            *("curl", *CURL, "--user-agent", user_agent, *ingress_arguments(edge)),
        )
        try:
            time.sleep(STEADY_SECONDS)
            victim_requests = received_requests(victim["name"], user_agent)
            require(victim_requests > 0, f"{victim['name']} served no load before deletion")

            current, deleted_ms, removed_ms, replaced_ms = replace_pod(
                victim_uid, victim["name"], load
            )
            time.sleep(STEADY_SECONDS)
            require(not load.done(), "load ended before the replacement was stable")
        finally:
            probes.execute("touch", stop)

        requests = parse_load(load.result())

    replacement = next(current[uid] for uid in current if uid not in original)
    require(replacement["node"] == info["worker1"], f"replacement moved: {replacement}")
    replacement_requests = received_requests(replacement["name"], user_agent)
    require(replacement_requests > 0, f"{replacement['name']} served no load")
    replacement_restarts = run(
        *("kubectl", "get", "pod", replacement["name"], "-n", "example", "-o"),
        'jsonpath={.status.containerStatuses[?(@.name=="app")].restartCount}',
    )

    phases: dict[str, list] = {"before": [], "during": [], "after": []}
    for request in requests:
        if request["started_ms"] + request["total_ms"] < deleted_ms:
            phases["before"].append(request)
        elif request["started_ms"] < replaced_ms:
            phases["during"].append(request)
        else:
            phases["after"].append(request)

    require(all(phases.values()), "a failover phase has no requests")
    require(count_errors(phases["before"]) == 0, "load failed before deletion")

    stable_ms = replaced_ms + STEADY_SECONDS * 1000 / 2
    stable = [request for request in requests if request["started_ms"] >= stable_ms]
    require(stable and count_errors(stable) == 0, "requests still failed after the replacement")

    gaps = [
        following["started_ms"] - request["started_ms"] for request, following in pairwise(requests)
    ]

    return {
        "deleted": victim | {"requests_before_deletion": victim_requests},
        # nginx races its config sidecar at startup, so a restart alone does not implicate the network
        "replacement": replacement
        | {"requests": replacement_requests, "nginx_restarts": int(replacement_restarts)},
        "endpoint_removed_ms": removed_ms - deleted_ms,
        "endpoint_replaced_ms": replaced_ms - deleted_ms,
        "errors": count_errors(requests),
        "interruption": summarize_interruption(requests, deleted_ms),
        "phases": {name: summarize_phase(phase) for name, phase in phases.items()},
        "sampling_gap_p50_ms": statistics.median(gaps),
        "sampling_gap_max_ms": max(gaps),
    }
