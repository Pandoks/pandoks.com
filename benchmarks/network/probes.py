import json
import string
import subprocess
from pathlib import Path

from cluster import require, run

NAMESPACE = "bench"
TOOLS_IMAGE = "pandoks-netbench-tools:local"
MANIFEST = Path(__file__).with_name("probes.yaml")


def execute(*command, pod="client"):
    # Not cluster.run, which strips the whitespace and separators callers parse
    return subprocess.run(
        ("kubectl", "exec", "-n", NAMESPACE, pod, "-c", "tools", "--", *command),
        stdout=subprocess.PIPE,
        text=True,
        check=True,
    ).stdout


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
    manifest = string.Template(MANIFEST.read_text()).substitute(
        worker0=info["worker0"],
        worker1=info["worker1"],
        edge_ip=edge["ip"],
        tools_image=TOOLS_IMAGE,
    )

    run("k3d", "image", "import", TOOLS_IMAGE, "--cluster", info["name"])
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
        address = statuses[name]["podIP"]
        endpoints = [endpoint["ip"] for endpoint in ready_endpoints(NAMESPACE, name).values()]
        require(endpoints == [address], f"service {name} targets {endpoints}, expected {address}")
        service = run("kubectl", "get", "service", name, "-n", NAMESPACE, "-o", "json")
        targets[name] = {"pod": address, "service": json.loads(service)["spec"]["clusterIP"]}

    return targets
