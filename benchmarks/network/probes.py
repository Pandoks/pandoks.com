import ipaddress
import json
import string
import subprocess
from pathlib import Path

from cluster import TOOLS_IMAGE, require, run

NAMESPACE = "bench"
ORIGIN_CA = "/tmp/origin.crt"
MANIFEST = Path(__file__).with_name("probes.yaml")
CLIENT_SCRIPT = Path(__file__).with_name("client.py").read_text(encoding="utf-8")
CURL = (
    "--silent",
    "--connect-timeout",
    "3",
    "--max-time",
    "5",
    "--write-out",
    r"\n%{exitcode} %{http_code} %{time_connect} %{time_total}",
)


def require_private_ip(address, label):
    parsed = ipaddress.ip_address(address)
    if not parsed.is_private or parsed.is_loopback or parsed.is_unspecified or parsed.is_link_local:
        raise ValueError(f"{label} must be a private lab IP, got {address!r}")
    return str(parsed)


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


def succeeded(response, marker):
    return response["exit_code"] == 0 and response["status"] == 200 and marker in response["body"]


def execute(*command, pod="client"):
    # Not cluster.run, which strips the whitespace and separators callers parse
    return subprocess.run(
        ("kubectl", "exec", "-n", NAMESPACE, pod, "-c", "tools", "--", *command),
        stdout=subprocess.PIPE,
        text=True,
        check=True,
    ).stdout


def client(command, *arguments, pod="client"):
    return json.loads(
        execute(
            "python3",
            "-c",
            CLIENT_SCRIPT,
            command,
            *(str(argument) for argument in arguments),
            pod=pod,
        )
    )


def load(stop, limit, interval, *command, pod="client"):
    return execute(
        "python3",
        "-c",
        CLIENT_SCRIPT,
        "load",
        str(stop),
        str(limit),
        str(interval),
        *(str(argument) for argument in command),
        pod=pod,
    )


def ready_endpoints(namespace, service):
    selector = f"kubernetes.io/service-name={service}"
    slices = run("kubectl", "get", "endpointslices", "-n", namespace, "-l", selector, "-o", "json")

    return {
        endpoint["targetRef"]["uid"]: {
            "name": endpoint["targetRef"]["name"],
            "node": endpoint["nodeName"],
            "ip": endpoint["addresses"][0],
        }
        for endpoint_slice in json.loads(slices)["items"]
        for endpoint in endpoint_slice["endpoints"] or []
        if endpoint["conditions"]["ready"]
    }


def deploy(info, edge, directory):
    edge_ip = require_private_ip(edge["ip"], "edge['ip']")
    manifest = string.Template(MANIFEST.read_text()).substitute(
        worker0=info["worker0"],
        worker1=info["worker1"],
        edge_ip=edge_ip,
        tools_image=TOOLS_IMAGE,
    )

    certificate = f"--from-file={directory / 'origin.crt'}"
    run("kubectl", "create", "configmap", "bench-origin-ca", "-n", NAMESPACE, certificate)
    run("kubectl", "apply", "-f", "-", input=manifest)

    wait = ("kubectl", "wait", "-n", NAMESPACE, "--timeout=3m")
    run(*wait, "--for=condition=Ready", "pod/client", "pod/denied", "pod/same", "pod/cross")
    endpoint_ready = "--for=jsonpath={.endpoints[0].conditions.ready}=true"
    services = "kubernetes.io/service-name in (same, cross)"
    run(*wait, endpoint_ready, "endpointslices", "-l", services)

    pods = json.loads(run("kubectl", "get", "pods", "-n", NAMESPACE, "-o", "json"))["items"]
    statuses = {pod["metadata"]["name"]: pod["status"] for pod in pods}
    observed = {name: status["hostIP"] for name, status in statuses.items()}
    expected = dict.fromkeys(("client", "denied", "same"), info["worker0_ip"])
    expected["cross"] = info["worker1_ip"]
    require(observed == expected, f"probes run on {observed}, expected {expected}")

    targets = {}
    for name in ("same", "cross"):
        address = require_private_ip(statuses[name]["podIP"], f"targets[{name!r}]['pod']")
        endpoints = [endpoint["ip"] for endpoint in ready_endpoints(NAMESPACE, name).values()]
        require(endpoints == [address], f"service {name} targets {endpoints}, expected {address}")
        service = run("kubectl", "get", "service", name, "-n", NAMESPACE, "-o", "json")
        cluster_ip = require_private_ip(
            json.loads(service)["spec"]["clusterIP"], f"targets[{name!r}]['service']"
        )
        targets[name] = {"pod": address, "service": cluster_ip}

    return targets
