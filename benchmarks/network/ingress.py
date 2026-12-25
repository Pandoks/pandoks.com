import csv
import json
import os
import re
import subprocess
import time
from contextlib import contextmanager
from pathlib import Path

import probes
from cluster import TOOLS_IMAGE, require, run

HOST = "example.pandoks.com"
BODY = "Deployment: root-example"
BACKEND = "example_root-example_8080"
FRESH_REQUESTS = 40
TLS_CONNECT_ERROR = 35
# New and reused TLS sessions are disjoint; the relay health checks count as failed handshakes
SSL_COUNTERS = {
    "ingress_ssl_new_sessions": "ssl_sess",
    "ingress_ssl_reused_sessions": "ssl_reused_sess",
    "ingress_ssl_failed_handshakes": "ssl_failed_handshake",
}
BACKEND_COUNTERS = {
    "ingress_backend_new_connections": "connect",
    "ingress_backend_reused_connections": "reuse",
}
MANIFESTS = Path(__file__).parent
REPOSITORY = MANIFESTS.parents[1]
EXAMPLE = REPOSITORY / "apps/example/kube/example.yaml"
CHART = REPOSITORY / "k3s/bootstrap/core/haproxy-ingress.yaml"


def wait_until(description, check):
    deadline = time.monotonic() + 120

    while not check():
        require(time.monotonic() < deadline, f"timed out waiting for {description}")
        time.sleep(1)


def create_certificate(directory):
    certificate, key = directory / "origin.crt", directory / "origin.key"
    run(
        *("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2"),
        *("-subj", f"/CN={HOST}", "-addext", f"subjectAltName=DNS:{HOST}"),
        # rustls clients reject a CA certificate served as the leaf
        *("-addext", "basicConstraints=critical,CA:FALSE"),
        *("-addext", "extendedKeyUsage=serverAuth"),
        *("-keyout", str(key), "-out", str(certificate)),
    )
    run(
        *("kubectl", "create", "secret", "tls", "cloudflare-origin-tls", "-n", "example"),
        *(f"--cert={certificate}", f"--key={key}"),
    )
    key.unlink()

    return certificate


def render_example(directory, example=EXAMPLE):
    overlay = directory / "example"
    overlay.mkdir(exist_ok=True)
    (overlay / "kustomization.yaml").write_text(
        json.dumps(
            {
                "resources": [os.path.relpath(example, overlay)],
                "patches": [{"path": os.path.relpath(MANIFESTS / "ingress-example.yaml", overlay)}],
            }
        )
    )

    return run("kustomize", "build", str(overlay), "--load-restrictor", "LoadRestrictionsNone")


def deploy_example(directory, example=EXAMPLE):
    run("kubectl", "apply", "-f", "-", input=render_example(directory, example))


def override_chart(**config):
    controller = {
        "serviceMonitor": {"enabled": False},
        "config": {key.replace("_", "-"): value for key, value in config.items()},
    }
    override = {
        "apiVersion": "helm.cattle.io/v1",
        "kind": "HelmChartConfig",
        "metadata": {"name": "haproxy-ingress", "namespace": "kube-system"},
        "spec": {"values": {"controller": controller}},
    }
    run("kubectl", "apply", "-f", "-", input=json.dumps(override))


def wait_for_release(revision):
    # NOTE: K3s replaces its finished install Job late, so only Helm's record shows this revision
    run(
        *("kubectl", "wait", f"secret/sh.helm.release.v1.haproxy-ingress.v{revision}"),
        *("--namespace=ingress-controller", "--timeout=5m", "--for=create"),
        "--for=jsonpath={.metadata.labels.status}=deployed",
    )


def curl(scheme, address, port, *options):
    return (
        *("curl", *probes.CURL, "--cacert", "/origin.crt"),
        *("--connect-to", f"::{address}:{port}"),
        *options,
        f"{scheme}://{HOST}/",
    )


def request(relay, *arguments):
    result = subprocess.run(
        ("docker", "exec", relay, *curl(*arguments)), check=False, stdout=subprocess.PIPE, text=True
    )
    response = probes.parse_response(result.stdout)

    return {
        "curl_exit": response["exit_code"],
        "status": response["status"],
        "served": probes.succeeded(response, BODY),
    }


def execute(pod, *command):
    return run("kubectl", "exec", "-n", "ingress-controller", pod, "--", *command)


def admin(pod, command):
    script = 'echo "$1" | socat /var/run/haproxy/admin.sock -'
    return execute(pod, "sh", "-c", script, "sh", command)


def read_stats(pod):
    return list(csv.DictReader(admin(pod, "show stat").removeprefix("# ").splitlines()))


def count_connections(pods):
    totals = dict.fromkeys((*SSL_COUNTERS, *BACKEND_COUNTERS), 0)

    for pod in pods:
        rows = read_stats(pod)
        frontends = [row for row in rows if row["svname"] == "FRONTEND"]
        backend = next(
            row for row in rows if (row["pxname"], row["svname"]) == (BACKEND, "BACKEND")
        )

        for name, field in SSL_COUNTERS.items():
            totals[name] += sum(int(frontend[field]) for frontend in frontends)
        for name, field in BACKEND_COUNTERS.items():
            totals[name] += int(backend[field])

    return totals


def inspect_controller(pod):
    config = execute(pod, "cat", "/etc/haproxy/haproxy.cfg")
    process = dict(
        line.split(": ", 1) for line in admin(pod, "show info").splitlines() if ": " in line
    )
    servers = [line.split() for line in admin(pod, f"show servers conn {BACKEND}").splitlines()]
    reuse = re.search(r"^\s*http-reuse (\S+)", config, re.MULTILINE)

    return {
        "haproxy": process["Version"],
        "threads": int(process["Nbthread"]),
        "cpu_pinned": "cpu-map" in config,
        "proxy_binds": re.findall(r"^\s*bind (\S+).* accept-proxy", config, re.MULTILINE),
        "http_reuse": reuse[1] if reuse else "safe (HAProxy default)",
        # Unused dynamic-scaling slots point at 127.0.0.1:1023
        "endpoints": sorted(
            f"{server[2]}:{server[3]}"
            for server in servers
            if server[0].startswith(f"{BACKEND}/") and server[2] != "127.0.0.1"
        ),
    }


def get_pods(namespace, selector):
    pods = run("kubectl", "get", "pods", "-n", namespace, "-l", selector, "-o", "json")
    return json.loads(pods)["items"]


def verify_routing(relay, variant, scheme, port):
    controllers = [
        pod["metadata"]["name"]
        for pod in get_pods("ingress-controller", "app.kubernetes.io/name=haproxy-ingress")
    ]
    replicas = {
        f"{pod['status']['podIP']}:8080": pod["spec"]["nodeName"]
        for pod in get_pods("example", "app=root")
    }
    service = json.loads(
        run("kubectl", "get", "service", "root-example", "-n", "example", "-o", "json")
    )
    wait_until(
        "every controller to reload",
        lambda: all("Nbthread: 2" in admin(name, "show info") for name in controllers),
    )
    controller = {name: inspect_controller(name) for name in controllers}

    # One HTTP/1.1 request per client connection separates the two http-reuse modes tested here
    before = count_connections(controllers)
    script = f'for _ in $(seq {FRESH_REQUESTS}); do "$@" || exit; done'
    run(
        *("docker", "exec", relay, "sh", "-euc", script, "sh"),
        *curl(scheme, "127.0.0.1", port, "--http1.1", "--fail"),
    )
    after = count_connections(controllers)
    fresh = {name: after[name] - before[name] for name in BACKEND_COUNTERS}

    logs = run("kubectl", "logs", "-n", "example", "-l", "app=root", "-c", "app", "--tail=-1")
    # The relay is dialed on its loopback, an address only the PROXY header can carry to nginx
    client_address_preserved = '"127.0.0.1"' in logs

    reuse = variant == "reuse"
    checks = {
        "one replica per node": len(replicas) == len(set(replicas.values())) == 3,
        "HAProxy targets pod IPs": all(
            state["endpoints"] == sorted(replicas) for state in controller.values()
        ),
        "active config": all(
            state["threads"] == 2
            and not state["cpu_pinned"]
            and state["proxy_binds"]
            and (state["http_reuse"] == "always") == reuse
            for state in controller.values()
        ),
        "every request reached a backend": sum(fresh.values()) >= FRESH_REQUESTS,
        "backend reuse": (fresh["ingress_backend_reused_connections"] > 0) == reuse,
        "client address preserved": client_address_preserved,
    }
    evidence = {
        "controllers": controller,
        "replicas": replicas,
        "cluster_ip": service["spec"]["clusterIP"],
        "fresh_http1_clients": {"requests": FRESH_REQUESTS, "backend": fresh},
        "client_address_preserved": client_address_preserved,
    }

    failed = [name for name, passed in checks.items() if not passed]
    require(not failed, f"ingress checks failed: {failed}\n{json.dumps(evidence, indent=2)}")

    return evidence


@contextmanager
def deploy(variant, info, directory, example=EXAMPLE):
    scheme, port, node_port = ("http", 80, 30080) if variant == "http" else ("https", 443, 30443)
    workers = {name: info[f"{name}_ip"] for name in ("worker0", "worker1")}
    relay = f"{info['name']}-relay"

    run("kubectl", "create", "namespace", "example")
    certificate = create_certificate(directory)
    # NOTE: Applied before the chart, whose ServiceMonitor needs a CRD the lab doesn't install
    override_chart()
    run("kubectl", "apply", "-f", str(CHART))
    wait_for_release(1)
    deploy_example(directory, example)
    for namespace, workload in (
        ("ingress-controller", "daemonset/haproxy-ingress"),
        ("example", "deployment/root-example"),
        ("example", "deployment/slug-example"),
    ):
        run("kubectl", "rollout", "status", workload, "-n", namespace, "--timeout=5m")

    try:
        run(
            *("docker", "run", "--detach", "--name", relay, "--network", info["network"]),
            *("--env", f"WORKER0_IP={workers['worker0']}"),
            *("--env", f"WORKER1_IP={workers['worker1']}"),
            *("--volume", f"{MANIFESTS / 'ingress.cfg'}:/ingress.cfg:ro"),
            *("--volume", f"{certificate}:/origin.crt:ro"),
            *(TOOLS_IMAGE, "haproxy", "-db", "-f", "/ingress.cfg"),
        )

        def probe(scheme, relay_port, node_port):
            return {
                "relay_with_proxy": request(relay, scheme, "127.0.0.1", relay_port),
                **{
                    f"{name}_without_proxy": request(relay, scheme, address, node_port)
                    for name, address in workers.items()
                },
            }

        wait_until(
            "the repo ingress to serve without PROXY",
            lambda: all(
                request(relay, "https", address, 30443)["served"] for address in workers.values()
            ),
        )
        repo_receiver = probe("https", 443, 30443)
        require(
            repo_receiver["relay_with_proxy"]["curl_exit"] == TLS_CONNECT_ERROR
            and all(repo_receiver[f"{name}_without_proxy"]["served"] for name in workers),
            f"expected only PROXY to break the repo TLS receiver: {repo_receiver}",
        )

        # nbthread alone would pin every controller pod to the same two host CPUs
        config = {"use_proxy_protocol": "true", "nbthread": "2", "use_cpu_map": "false"}
        if variant == "http":
            config["ssl_redirect"] = "false"
        if variant == "reuse":
            config["config_defaults"] = "http-reuse always"
        override_chart(**config)
        wait_for_release(2)

        wait_until(
            "both workers to accept PROXY",
            lambda: all(
                request(relay, scheme, address, node_port, "--haproxy-protocol")["served"]
                for address in workers.values()
            ),
        )
        matched_receiver = probe(scheme, port, node_port)
        served = [name for name, result in matched_receiver.items() if result["served"]]
        require(
            served == ["relay_with_proxy"],
            f"expected only PROXY traffic to be served: {matched_receiver}",
        )

        yield {
            "container": relay,
            "ip": run(
                *("docker", "inspect", relay, "--format"),
                f'{{{{(index .NetworkSettings.Networks "{info["network"]}").IPAddress}}}}',
            ),
            "port": port,
            "scheme": scheme,
            "relay": run("docker", "exec", relay, "haproxy", "-v").splitlines()[0],
            "chart_overrides": config,
            "repo_receiver": repo_receiver,
            "matched_receiver": matched_receiver,
            **verify_routing(relay, variant, scheme, port),
        }
    finally:
        run("docker", "rm", "--force", relay)
