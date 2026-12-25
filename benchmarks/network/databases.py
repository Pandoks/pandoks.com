import csv
import json
import secrets
import string
from pathlib import Path

import probes
from cluster import require, run

NAMESPACE = "main"
PGDOG_HOST = f"pgdog.{NAMESPACE}.svc.cluster.local"
VALKEY_HOST = f"valkey.{NAMESPACE}.svc.cluster.local"
CLICKHOUSE_HOST = f"clickhouse.{NAMESPACE}.svc.cluster.local"
POOLER_SETTINGS = (
    "default_pool_size",
    "workers",
    "pooler_mode",
    "load_balancing_strategy",
    "read_write_split",
    "prepared_statements",
)
MANIFESTS = Path(__file__).parent
CLICKHOUSE_CONFIG = MANIFESTS.parents[1] / "packages/clickhouse/chart/files/config.yaml"


def execute(deployment, *command):
    return run("kubectl", "exec", "-n", NAMESPACE, f"deployment/{deployment}", "--", *command)


def apply(manifest, **variables):
    template = string.Template((MANIFESTS / manifest).read_text())
    run("kubectl", "apply", "-f", "-", input=template.substitute(variables))


def wait_for_rollout(deployment):
    run("kubectl", "rollout", "status", f"deployment/{deployment}", "-n", NAMESPACE, "--timeout=5m")


def create_credentials(pool_size):
    client_password, admin_password = secrets.token_hex(24), secrets.token_hex(24)
    users = f"""
[admin]
user = "admin"
password = "{admin_password}"

[[users]]
name = "client"
database = "main"
password = "{client_password}"
pool_size = {pool_size}
"""
    postgres = {
        "CLIENT_PASSWORD": client_password,
        "ADMIN_PASSWORD": admin_password,
        "users.toml": users,
    }

    for namespace, name, data in (
        (NAMESPACE, "postgres", postgres),
        (probes.NAMESPACE, "bench-postgres", {"PGPASSWORD": client_password}),
    ):
        secret = {
            "apiVersion": "v1",
            "kind": "Secret",
            "metadata": {"namespace": namespace, "name": name},
            "stringData": data,
        }
        run("kubectl", "create", "-f", "-", input=json.dumps(secret))


def query_pgdog(address, query):
    psql = f"psql -h {address} -p 6432 -U admin --csv -c '{query}' admin"
    output = execute("postgres", "sh", "-c", f'PGPASSWORD="$ADMIN_PASSWORD" {psql}')
    return list(csv.DictReader(output.splitlines()))


def verify_pool(address, pool_size):
    # Demand must outlast the connection ramp and exceed the limit, or the pool stops short of it
    pgbench = f"pgbench -h {address} -p 6432 -U client -n -c {pool_size + 8} -T 8 -f - main"
    script = f"echo 'SELECT pg_sleep(0.5);' | PGPASSWORD=\"$POSTGRES_PASSWORD\" {pgbench}"
    execute("postgres", "sh", "-c", script)
    (pool,) = query_pgdog(address, "SHOW POOLS")
    saturated = int(pool["sv_total"])
    require(saturated == pool_size, f"PgDog {address} saturated at {saturated}, not {pool_size}")

    settings = {row["name"]: row["value"] for row in query_pgdog(address, "SHOW CONFIG")}
    return {
        "saturated_server_connections": saturated,
        "role": pool["role"],
        **{name: settings[name] for name in POOLER_SETTINGS},
    }


def deploy(variant, info, directory):
    pool_size = 40 if variant == "pool" else 20
    node = info["worker1"]

    run("kubectl", "create", "namespace", NAMESPACE)
    create_credentials(pool_size)
    config = f"--from-file={CLICKHOUSE_CONFIG}"
    run("kubectl", "create", "configmap", "clickhouse", "-n", NAMESPACE, config)

    apply("databases.yaml", node=node)
    for deployment in ("postgres", "valkey", "clickhouse"):
        wait_for_rollout(deployment)

    # PgDog detects the primary when it connects, so Postgres has to be up first
    apply("databases-pgdog.yaml", node=node)
    job = ("job/helm-install-pgdog", "-n", "kube-system", "--timeout=5m")
    run("kubectl", "wait", "--for=create", *job)
    run("kubectl", "wait", "--for=condition=complete", *job)
    wait_for_rollout("pgdog")

    pods = json.loads(run("kubectl", "get", "pods", "-n", NAMESPACE, "-o", "json"))["items"]
    placement = {pod["metadata"]["name"]: pod["spec"]["nodeName"] for pod in pods}
    require(
        list(placement.values()) == [node] * 5,
        f"expected 5 database pods on {node}, found {placement}",
    )
    pgdog_addresses = [
        pod["status"]["podIP"]
        for pod in pods
        if pod["metadata"]["labels"].get("app.kubernetes.io/name") == "pgdog"
    ]
    require(len(pgdog_addresses) == 2, f"expected 2 PgDog pods, found {pgdog_addresses}")

    return {
        "client_pool_size": pool_size,
        "postgres_max_connections": int(
            execute("postgres", "psql", "-U", "client", "main", "-Atc", "SHOW max_connections")
        ),
        "pods": {
            pod["metadata"]["name"]: {
                "node": pod["spec"]["nodeName"],
                "image": pod["spec"]["containers"][0]["image"],
            }
            for pod in pods
        },
        "pgdog": [verify_pool(address, pool_size) for address in pgdog_addresses],
        "versions": {
            "pgdog": execute("pgdog", "pgdog", "--version"),
            "postgres": execute("postgres", "postgres", "--version"),
            "valkey": execute("valkey", "valkey-server", "--version"),
            "clickhouse": execute("clickhouse", "clickhouse-client", "-q", "SELECT version()"),
        },
    }
