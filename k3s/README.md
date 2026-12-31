# K3s

This is the k8s cluster that hosts most of the applications in this monorepo. The applications that
are not hosted in this cluster are hosted either in AWS or Cloudflare usually for serverless
applications. For databases, it is better to use a managed database as it reduces the operational
overhead.

As it stands, the dev and prod clusters are hosted on Hetzner VPS's.

## Directory Structure

```
k3s/
  bootstrap/                 # Helm charts + CRD providers (deploy <env> --bootstrap)
    core/                    # MetalLB, cert-manager, kube-prometheus-stack, HAProxy ingress
    sandbox/                 # agent-sandbox controller (shared by local + dev)
    local/                   # core + sandbox
    dev/                     # core + system-upgrade-controller CRDs + sandbox
    prod/                    # core + ArgoCD + system-upgrade-controller CRDs
  base/                      # Shared resources for every environment
    core/                    # MetalLB pool, cert-manager issuers, shared ClusterRoles, Tailscale credentials
    apps/                    # References to apps/*/kube
    monitoring/              # HAProxy Grafana dashboards
  overlays/                  # deploy <env> (includes base + bootstrap/<env>)
    local/                   # k3d: MetalLB docker IPs, k3d etcd endpoints, sandbox (1 warm replica), apps/*/kube/dev-patch.yaml
    sandbox/                 # Shared by local + dev: gVisor RuntimeClass, namespace guardrails, gateway (4Gi local-path PVC), templates, job and workspace pools
    workspace-access/        # Workspace API and OpenSSH relay (local + dev)
    cluster/                 # Shared by dev + prod: Tailscale operator, system upgrades, Hetzner etcd endpoints
    dev/                     # cluster + bootstrap/dev + sandbox (2 warm replicas, CLIProxyAPI egress Service, GitHub App)
    prod/                    # cluster + bootstrap/prod + ArgoCD credentials, Pulumi plugin and Application
```

Pulumi stack outputs are substituted inline (`${Secret}`) by `pnpm cluster deploy`. See
[scripts/cluster/README.md](../scripts/cluster/README.md) for the template variables.

## Local Development

For local development, we use [k3d](https://k3d.io/) to create a local k3s cluster.

To setup the cluster, run the following command from the root of the project (`local` reads shared
cluster outputs from the `dev` Pulumi stack):

```sh
pnpm local:init
```

Or step by step:

```sh
# Start docker compose dependencies (creates pandoks-net network)
./scripts/cluster/main.sh k3d deps up

# Create k3d cluster
./scripts/cluster/main.sh k3d up

# Build and push images/helm charts to the local registry
pnpm local:build && pnpm local:push

# Install base infrastructure (helm charts + CRDs)
./scripts/cluster/main.sh deploy local --bootstrap

# Deploy local overlay (MetalLB IP patch + app dev patches; stack outputs substituted inline)
./scripts/cluster/main.sh deploy local
```

## Cloud Clusters

The dev and prod clusters are provisioned by Pulumi (`infra/vps`) with cloud-config that bootstraps
k3s + tailscale. The tailscale operator provides secure access to the cluster API without needing
SSH tunnels.

```sh
# Connect via tailscale (cluster appears as <stage>-cluster in your tailnet)
tailscale configure kubeconfig <stage>-cluster
kubectl --context <tailscale-context> get pods

# Install base infrastructure (helm charts + CRDs)
./scripts/cluster/main.sh deploy prod --bootstrap

# Deploy overlay (tailscale operator + system-upgrade controller; stack outputs substituted inline)
./scripts/cluster/main.sh deploy prod
```

For dev, use `deploy dev` in both commands, keeping `--bootstrap` on the first. Under
`ghcr.io/pandoks/`, make `sandbox`, `sandbox-gateway`, `sandbox-blender`, `sandbox-ardia`,
`sandbox-ml-gpu`, `workspace-coding`, `workspace-blender`, `workspace-video`, `workspace-web`,
`workspace-access`, and `workspace-ardia` public in GitHub Packages settings right after each
package’s first publish on `main`. Maintenance checks and dev deployments pull images anonymously.

`sandbox-gateway` runs as a single `Recreate` replica with a `4Gi` `ReadWriteOnce` `local-path` PVC
(`sandbox-gateway-data`) for tool runs and paired device records. Losing that disk loses both.
[Workspace snapshots](../scripts/cluster/README.md#workspace) cover home and project files only.

Before deploying to dev, prepare a `role=sandbox` gVisor node for both `web` workspaces and `ardia`
workers. Build the `seccomp` target of `packages/sandbox/ardia/Dockerfile` for the node
architecture, install `ardia.json` under the kubelet's `seccomp/` directory, then label the node
`sandbox.pandoks.com/ardia=true`. Without a matching node, both stay `Pending`.

`pnpm cluster k3d up` prepares the sandbox node on new clusters by default. It skips existing
clusters. If yours lacks Ardia support, prepare the node as above or save your data outside the
cluster before recreating it.

`sandbox-blender-gpu` and `sandbox-ml-gpu` each request `nvidia.com/gpu=1` under the `gvisor`
`RuntimeClass` and tolerate `nvidia.com/gpu:NoSchedule`. Neither provisions cloud VMs or falls back
to CPU. Without matching hardware, runs stay `Pending` (`Unschedulable`) until deleted or expired.

GPU workers require a `kubernetes.io/arch=amd64` node labeled `role=sandbox` with a CUDA-capable
NVIDIA GPU, a host NVIDIA driver supported by `runsc` `nvproxy`, containerd configured with `runsc`
`--nvproxy` and NVIDIA Container Toolkit (CDI or runtime hooks), and the NVIDIA Kubernetes device
plugin advertising `nvidia.com/gpu` (see the
[gVisor GPU guide](https://gvisor.dev/docs/user_guide/gpu/) and
[Kubernetes GPU scheduling](https://kubernetes.io/docs/tasks/manage-gpus/scheduling-gpus/)).

Only the `dev` stack requires `SandboxGithubAppId`, `SandboxGithubInstallationId` and the secret
`SandboxGithubPrivateKey` (PEM). Install a GitHub App with read-only Contents permission on the
chosen repositories, set the values, commit `Pulumi.dev.yaml`, and run `pulumi up --stack dev`
before `deploy dev`.

```sh
mise exec -- pulumi config set --stack dev SandboxGithubAppId '<app-id>'
mise exec -- pulumi config set --stack dev SandboxGithubInstallationId '<installation-id>'
mise exec -- pulumi config set --secret --raw --stack dev SandboxGithubPrivateKey < /path/to/private-key.pem
mise exec -- pulumi up --stack dev
```

### Workspace access

**Use a trusted tailnet only.** Before inviting untrusted users, restrict the wildcard grant and
review the `hubTailscaleServices` grants and Tailscale SSH rules in
[`infra/tailscale.ts`](../infra/tailscale.ts). The wildcard opens every port between all devices.
Hub grants separately expose services to all devices or members. SSH lets `autogroup:member` sign in
to `tag:ssh` devices as non-root users. Adding
[scoped grants](https://tailscale.com/docs/reference/syntax/grants) leaves existing access intact.

For [SSH workspaces](../packages/sandbox/README.md#ssh-access) on dev, list one exact Tailscale
login per line in `overlays/workspace-access/dev/users.txt` (at least one). Users need access to
`dev-workspaces:443` and `dev-workspace-ssh:22`. Call the API from a user-owned device.
[Tailscale Serve](https://github.com/tailscale/tailscale/blob/v1.104.4/ipn/ipnlocal/serve.go#L1154-L1180)
clears identity headers for tagged devices. Only the Tailscale Ingress proxy may supply
`Tailscale-User-Login`. Keep Funnel off. Local uses port forwarding instead.

New managed workspaces check SSH readiness every second. K3s loads the
[CoreDNS server block](overlays/sandbox/dns.yaml) in local and dev. It disables DNS caching for
`sandbox.svc.cluster.local` so the SSH relay can find a replacement pod as soon as its headless
Service publishes the new address. Other namespaces keep their usual DNS cache.

Deploying a changed list restarts the API and relay, **disconnecting everyone**. New SSH logins fail
while the lists differ. Removed users' workloads keep running. An admin must check the
`sandbox.pandoks.com/workspace-owner` annotation on each managed `Sandbox` in `sandbox` and suspend
it to stop processes or delete it to release its volumes. Saved Web sessions add a 1 GiB local claim
for [Ardia only](../packages/sandbox/README.md#browser-sessions). Before sharing with untrusted
tenants, use storage that enforces per-volume limits. A workspace can fill the node's `local-path`
disk.

The `workspace-access` Deployment offers
[workspace tools](../packages/sandbox/README.md#workspace-tools) with one `--tool` flag each for
`ardia`, `blender`, and `video-frame`. Enable these on `sandbox-gateway` too. **Automatic** grants
all offered cluster tools to new built-in workspaces. Custom images and personal devices require
explicit grants. Existing workspaces keep their grants.

The `sandbox-tool` PriorityClass gives workers a [separate quota](overlays/sandbox/quota.yaml) for
pods, CPU and memory. All pods in `sandbox` share the ephemeral storage quota. Worker claims belong
to the workspace Sandbox, so replacing its pod leaves jobs running. Suspending through the API
cancels unfinished work. [Saved results](../packages/sandbox/README.md#workspace-tools) survive
worker cleanup and count toward the owner's storage quota until deleted.

[Personal devices](../packages/sandbox/README.md#personal-devices) poll the portal over HTTPS from
an untagged device under the owner's invited login. Only `workspace-access` may reach the gateway's
device API on `:8083`. Owners can pin tools to one device or opt devices into a private pool and
assign tools to it. Even when all workers run on personal devices, the workspace stays on K3s and
the gateway stores inputs and outputs in plaintext. A gateway restart restores queued jobs and
running jobs with unexpired leases without replaying them. Stored outputs survive, including those
awaiting grant verification. Interrupted file transfers can fail a job. Device failure reports and
unaccepted uploads are lost. Device GPU access is independent of the cluster flag below.

After preparing the NVIDIA nodes described above, add `--gpu` to the `workspace-access` Deployment
in the target overlay to offer `hardware: gpu` and the `blender-gpu` and
[`ml-gpu`](../packages/sandbox/README.md#pytorch-gpu) workers. Standard workspaces can use both
workers. A `web` workspace with `hardware: gpu` needs both `ardia.json` and the
`sandbox.pandoks.com/ardia=true` label on the same `amd64` GPU node.

### ArgoCD (prod)

`bootstrap/prod` installs ArgoCD, and `overlays/prod/argocd.yaml` adds the `prod-cluster`
Application, its credentials, and a repo-server sidecar (`packages/argocd`) that renders kustomize
with Pulumi stack outputs. Once the first `deploy prod` creates it, ArgoCD syncs `k3s/overlays/prod`
from `main`. The `deploy-infra.yaml` workflow triggers a hard refresh when `k3s/**`,
`apps/*/kube/**`, or `scripts/cluster/**` changes, and fails unless prod becomes Synced and Healthy
at `main` within 10 minutes.

## k9s

### Local Development

`k3d` will automatically setup the kubeconfig and context for you. If the context changes, you can
run these commands to switch to the correct context:

```sh
kubectl config get-contexts
kubectl config use-context <context-name>
```

**NOTE:** `k3d` is setup to use port 6444 for the local k3s cluster api so that it doesn't conflict
with a remote k3s API forwarded to the default port 6443 (e.g. through SSH tunneling).

You'll also see in `scripts/cluster/k3d.sh` that we forward port 30080 in _docker_ to port 8080 on
the machine (`localhost`). This is because `k3d` runs k3s inside of docker and we need to expose the
ports that we're exposing from `NodePort` to the host machine. This also mimics the behavior of
production clusters because the cluster is inside a private networks and the only thing that is
exposed is through a load balancer that points into the private network at the forwarded port.

### Cloud Clusters

Cloud clusters are accessed via Tailscale. The tailscale operator exposes the API server to your
tailnet:

```sh
k9s --context <tailscale-context>
kubectl --context <tailscale-context> get pods
```

## Public Exposure

To expose the cluster's services to the public internet, you need to use ingress controllers. Load
balancers should only be used for external services that are in the same private network as the
cluster. Basically, services that are not in the cluster but they're in the same private network as
the VPS's.

### HAProxy Ingress Controller

`bootstrap/core/haproxy-ingress.yaml` is a helm chart that installs the HAProxy ingress controller
and also configures `NodePort` services to expose to the Hetzner load balancer. Ports `30000-32767`
are reserved ports just for `nodePort` services. The cluster is entirely in a private network so we
only expose services via the load balancer which is exposed to the public internet but is also
connected to the private network.

Example `Ingress` resource:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: <ingress-name>
  namespace: <namespace>
  annotations:
    haproxy-ingress.github.io/rewrite-target: <rewrite-target>
    haproxy-ingress.github.io/ssl-redirect: true | false
spec:
  ingressClassName: haproxy
  tls:
    - hosts:
        - <hostname>
      secretName: <secret-name>
  rules:
    - host: <hostname>
      http:
        paths:
          - path: /
            pathType: Prefix | Exact
            backend:
              service:
                name: <service-name>
                port:
                  number: <service-port>
          - path: /<path>
            pathType: Prefix | Exact
            backend:
              service:
                name: <service-name>
                port:
                  number: <service-port>
```

| Path Type | Description                                                |
| --------- | ---------------------------------------------------------- |
| Prefix    | The path prefix matches the beginning of the request path. |
| Exact     | The path must match the request path exactly.              |

**NOTE:** The `Prefix` path type use longest path wins. This means that if specify path `/` and
`/foo`, `/foo`, `/foo/bar`, etc will all match the path `/foo`. Everything else will match to `/`.
`/` is usually used as a catch-all path.

## Monitoring (Prometheus + Grafana)

The cluster uses kube-prometheus-stack for monitoring. The HelmChart is shared, and each environment
patches in its etcd endpoints with a `HelmChartConfig` because they're environment-specific.

### Structure

```
k3s/bootstrap/core/kube-prometheus-stack.yaml  → monitoring namespace, Grafana secret, HelmChart
k3s/overlays/local/prom-etcd-config.yaml       → HelmChartConfig with k3d control plane IPs (172.30.0.4-6)
k3s/overlays/cluster/prom-etcd-config.yaml     → HelmChartConfig with Hetzner IPs (10.0.1.10+)
k3s/base/core/monitoring.yaml                  → Grafana service exposed via Tailscale (<stage>-grafana)
k3s/base/monitoring/                           → HAProxy Grafana dashboards
```

### etcd Metrics

k3s embedded etcd requires `--etcd-expose-metrics` flag to expose metrics on port 2381:

- **k3d**: Set via `--k3s-arg "--etcd-expose-metrics@server:*"` in `scripts/cluster/k3d.sh`
- **Hetzner**: Set in `infra/vps/cloud-config.yaml`

The kube-prometheus-stack `kubeEtcd.endpoints` must list control plane IPs explicitly because k3s
doesn't create pods with `component=etcd` labels (embedded etcd).

### Grafana Datasource Provisioning

Grafana uses the default sidecar-based provisioning. Earlier versions had a race condition
(REQ_SKIP_INIT bug) but this was fixed in Grafana helm chart 10.5.8 (included in
kube-prometheus-stack 80.14.4+).

### Upgrading

Helm skips a chart's `crds/` on upgrade, so `crds.upgradeJob` applies the chart's Prometheus
Operator CRDs in a pre-upgrade Job before the new operator rolls out.

### Updating Helm Values

k3s HelmChart CRD sometimes doesn't trigger upgrades. To rerun one, delete its Job and
helm-controller recreates it (for dev, use its `<tailscale-context>`):

```bash
kubectl --context k3d-local-cluster -n kube-system delete job helm-install-kube-prometheus-stack
```

`failurePolicy: abort` (on the HelmChart and each overlay's HelmChartConfig, whose default overrides
it) stops a failed release from being reinstalled. Once the cause is fixed, roll it back to the
revision `helm history` still shows as `deployed`, then delete the Job as above:

```bash
helm --kube-context k3d-local-cluster -n monitoring history kube-prometheus-stack
helm --kube-context k3d-local-cluster -n monitoring rollback kube-prometheus-stack <revision>
```

Don't delete the HelmChart: helm-controller then uninstalls the release, which deletes Grafana's PVC
and its data. Prod only changes through `main`.
