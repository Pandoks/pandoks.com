import contextlib
import functools
import json
import os
import pathlib
import re
import secrets
import shutil
import subprocess
import urllib.parse
import urllib.request

CONFIGURATION = pathlib.Path(__file__).parent
WORKLOADS = (
    CONFIGURATION / "databases.yaml",
    CONFIGURATION.parents[1] / "apps/example/kube/example.yaml",
)
TOOLS_IMAGE = "pandoks-netbench-tools:local"
NODE_MTU = 1450
POD_CGROUPS = "/var/run/cilium/cgroupv2/kubepods"

FLANNEL_VXLAN = (1400, ["--flannel-backend=vxlan"])
NETWORKS = {
    "baseline": FLANNEL_VXLAN,
    "http": FLANNEL_VXLAN,
    "reuse": FLANNEL_VXLAN,
    "pool": FLANNEL_VXLAN,
    "host-gw": (1450, ["--flannel-backend=host-gw"]),
    "cilium": (
        1450,
        ["--flannel-backend=none", "--disable-network-policy", "--disable-kube-proxy"],
    ),
}


def run(*command, **options):
    return subprocess.run(
        command, check=True, stdout=subprocess.PIPE, text=True, **options
    ).stdout.strip()


def kube_system(*arguments, **options):
    return run("kubectl", "--namespace=kube-system", *arguments, **options)


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


@functools.cache
def system_images():
    version, revision = re.findall(
        r"image: rancher/k3s:(v[\d.]+)-(k3s\d+)@", (CONFIGURATION / "k3d.yaml").read_text()
    )[0]
    release = f"https://github.com/k3s-io/k3s/releases/download/{version}%2B{revision}"

    with urllib.request.urlopen(f"{release}/k3s-images.txt", timeout=30) as response:
        images = response.read().decode().split()

    return [image for image in images if not re.search("traefik|klipper-lb", image)]


def pinned_images(manifest):
    return sorted(set(re.findall(r'image: "?(\S+@sha256:\w+)', manifest)))


def render_cilium(directory):
    chart = directory / "cilium"
    chart.mkdir()
    shutil.copy(CONFIGURATION / "cilium" / "kustomization.yaml", chart)

    return run("kustomize", "build", "--enable-helm", str(chart))


def save_image(image, archives):
    archive = archives / (re.sub(r"\W", "-", image) + ".tar")
    if archive.exists():
        return archive

    inspection = ("docker", "image", "inspect", image)
    if subprocess.run(inspection, check=False, capture_output=True).returncode:
        run("docker", "pull", "--quiet", image)

    name, _, digest = image.partition("@")
    if digest:
        # NOTE: Docker saves an image without its name when given a digest, and K3s needs the name.
        name += "-netbench"
        run("docker", "tag", image, name)

    run("docker", "save", "--output", str(archive), name)

    return archive


def kernel_settings():
    return {
        name: pathlib.Path("/proc/sys/kernel", name).read_text().strip()
        for name in ("timer_migration", "unprivileged_bpf_disabled")
    }


def require_private_cluster(name):
    context, server = run(
        "kubectl",
        "config",
        "view",
        "--minify",
        "--output=jsonpath={.current-context} {.clusters[0].cluster.server}",
    ).split()
    require(context == f"k3d-{name}", f"kubectl points at another cluster: {context}")
    require(
        urllib.parse.urlsplit(server).hostname == "127.0.0.1", f"not a loopback cluster: {server}"
    )


def install_cilium(manifest, nodes):
    cgroup_namespaces = {os.readlink("/proc/self/ns/cgroup")}
    cgroup_namespaces.update(
        run("docker", "exec", node, "readlink", "/proc/1/ns/cgroup") for node in nodes
    )
    require(len(cgroup_namespaces) == 4, "nodes share a cgroup namespace")

    run("kubectl", "apply", "--server-side", "--filename=-", input=manifest)
    kube_system("rollout", "status", "daemonset/cilium", "--timeout=5m")


def cilium_evidence():
    agents = kube_system(
        "get", "pods", "--selector=k8s-app=cilium", "--output=jsonpath={.items[*].metadata.name}"
    ).split()
    require(len(agents) == 3, f"expected 3 Cilium agents, found {len(agents)}")
    evidence = []

    for agent in agents:
        execute = ("exec", agent, "--container=cilium-agent", "--")
        status = json.loads(kube_system(*execute, "cilium-dbg", "status", "--output=json"))
        replacement = status["kube-proxy-replacement"]
        socket_load_balancer = replacement["features"]["socketLB"]["enabled"]
        routing = status["routing"]
        mounts = kube_system(*execute, "cat", "/proc/self/mounts")
        attached = kube_system(*execute, "bpftool", "cgroup", "show", POD_CGROUPS, "effective")
        programs = sorted(set(re.findall(r"cil_sock4_\w+", attached)))

        require(replacement["mode"] == "True", "Cilium did not replace kube-proxy")
        require(socket_load_balancer, "Cilium socket LB is off")
        require("cil_sock4_connect" in programs, "Cilium socket LB does not cover pods")
        require(routing["inter-host-routing-mode"] == "Native", f"unexpected routing: {routing}")
        require(
            re.search(r" /host/proc/sys/kernel \S+ ro[, ]", mounts),
            "Cilium can write kernel settings on the host",
        )

        evidence.append(
            {
                "kube_proxy_replacement": replacement["mode"],
                "socket_load_balancer": socket_load_balancer,
                "pod_cgroup_programs": programs,
                "routing": routing,
                "masquerading": status["masquerading"]["mode"],
                "datapath": status["datapath-mode"],
            }
        )

    return evidence


def network_evidence(variant, nodes, image):
    _, worker0, worker1 = nodes
    pod_mtu, server_arguments = NETWORKS[variant]
    pods = {
        "apiVersion": "v1",
        "kind": "List",
        "items": [
            {
                "apiVersion": "v1",
                "kind": "Pod",
                "metadata": {"name": node},
                "spec": {
                    "nodeName": node,
                    "containers": [
                        {"name": "probe", "image": image, "command": ["sleep", "infinity"]}
                    ],
                },
            }
            for node in (worker0, worker1)
        ],
    }
    run("kubectl", "apply", "--filename=-", input=json.dumps(pods))
    run(
        "kubectl",
        "wait",
        "--for=condition=Ready",
        f"pod/{worker0}",
        f"pod/{worker1}",
        "--timeout=2m",
    )

    peer = run("kubectl", "get", "pod", worker1, "--output=jsonpath={.status.podIP}")
    mtus = {
        "node_mtu": int(run("docker", "exec", worker0, "cat", "/sys/class/net/eth0/mtu")),
        "pod_mtu": int(run("kubectl", "exec", worker0, "--", "cat", "/sys/class/net/eth0/mtu")),
    }
    require(mtus == {"node_mtu": NODE_MTU, "pod_mtu": pod_mtu}, f"unexpected MTU: {mtus}")

    run("kubectl", "exec", worker0, "--", "ping", "-c", "3", "-W", "5", peer)
    run("kubectl", "exec", worker0, "--", "nslookup", "kubernetes.default.svc.cluster.local")
    route = run("docker", "exec", worker0, "ip", "route", "get", peer).split(" src ")[0]
    rules = run("docker", "exec", worker0, "iptables-save")
    run("kubectl", "delete", "pod", worker0, worker1, "--now")

    evidence = {
        **mtus,
        "cross_node_route": route,
        "service_rules": rules.count("-A KUBE-SVC"),
        "network_policy_rules": rules.count("-A KUBE-ROUTER"),
    }
    device = "flannel.1" if pod_mtu == 1400 else "eth0"
    require(f"dev {device}" in route, f"unexpected route: {route}")

    if variant == "cilium":
        require(evidence["service_rules"] == 0, "kube-proxy rules exist beside Cilium")
        require(evidence["network_policy_rules"] == 0, "kube-router rules exist beside Cilium")

        return {"engine": "cilium", **evidence, "cilium": cilium_evidence()}

    proxy_mode = run("docker", "exec", worker0, "wget", "-qO-", "http://127.0.0.1:10249/proxyMode")
    require(proxy_mode == "iptables", f"unexpected kube-proxy mode: {proxy_mode}")
    require(evidence["service_rules"], "kube-proxy installed no service rules")
    require(evidence["network_policy_rules"], "kube-router installed no policy rules")
    backend = run(
        "kubectl",
        "get",
        "node",
        worker0,
        r"--output=jsonpath={.metadata.annotations.flannel\.alpha\.coreos\.com/backend-type}",
    )
    require(
        f"--flannel-backend={backend}" in server_arguments, f"unexpected Flannel backend: {backend}"
    )

    return {"engine": f"flannel {backend}", **evidence, "proxy_mode": proxy_mode}


@contextlib.contextmanager
def create(variant, directory, archives=None):
    _, server_arguments = NETWORKS[variant]
    name = f"netbench-{secrets.token_hex(4)}"
    nodes = [f"k3d-{name}-{role}" for role in ("server-0", "agent-0", "agent-1")]
    host_settings = kernel_settings()

    # NOTE: Stays set on exit so a stray kubectl fails instead of reaching another cluster.
    kubeconfig = directory / "kubeconfig"
    os.environ["KUBECONFIG"] = str(kubeconfig)
    os.environ["KUBECACHEDIR"] = str(directory / "cache")

    images = [image for path in WORKLOADS for image in pinned_images(path.read_text())]
    if variant == "cilium":
        manifest = render_cilium(directory)
        images += pinned_images(manifest)

    # TODO: `k3d image import` can load a cut-off image: https://github.com/k3d-io/k3d/issues/1756
    # NOTE: K3s starts pods while it imports the last archive, so keep the small pause image last.
    saved_images = [
        save_image(image, archives or directory)
        for image in (TOOLS_IMAGE, *images, *system_images())
    ]

    with contextlib.ExitStack() as cleanup:
        run("docker", "network", "create", f"--opt=com.docker.network.driver.mtu={NODE_MTU}", name)
        cleanup.callback(run, "docker", "network", "rm", name)

        cleanup.callback(kubeconfig.unlink, missing_ok=True)
        cleanup.callback(run, "k3d", "cluster", "delete", name)
        # NOTE: k3d leaves its config and hosts files in TMPDIR, so keep them in the sample directory.
        run(
            "k3d",
            "cluster",
            "create",
            name,
            f"--config={CONFIGURATION / 'k3d.yaml'}",
            f"--network={name}",
            *(
                f"--volume={archive}:/var/lib/rancher/k3s/agent/images/{index:02}.tar@all"
                for index, archive in enumerate(saved_images)
            ),
            *(f"--k3s-arg={argument}@server:0" for argument in server_arguments),
            env={**os.environ, "TMPDIR": str(directory)},
        )

        kubeconfig.touch(mode=0o600)
        kubeconfig.write_text(run("k3d", "kubeconfig", "get", name))
        require_private_cluster(name)

        if variant == "cilium":
            install_cilium(manifest, nodes)

        run(
            "kubectl",
            "wait",
            "--for=create",
            "--for=condition=Ready",
            "--timeout=3m",
            *(f"node/{node}" for node in nodes),
        )
        for deployment in ("coredns", "local-path-provisioner", "metrics-server"):
            kube_system("wait", "--for=create", "--timeout=3m", f"deployment/{deployment}")
            kube_system("rollout", "status", "--timeout=3m", f"deployment/{deployment}")

        addresses = [
            run(
                "kubectl",
                "get",
                "node",
                node,
                '--output=jsonpath={.status.addresses[?(@.type=="InternalIP")].address}',
            )
            for node in nodes
        ]
        busybox = next(image for image in system_images() if "busybox" in image)
        evidence = network_evidence(variant, nodes, busybox)
        require(
            kernel_settings() == host_settings, "the cluster changed kernel settings on the host"
        )

        yield {
            "name": name,
            "network": name,
            **dict(zip(("server", "worker0", "worker1"), nodes)),
            "worker0_ip": addresses[1],
            "worker1_ip": addresses[2],
            **evidence,
        }
