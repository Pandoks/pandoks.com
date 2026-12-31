# K3s

This is the k8s cluster that hosts most of the applications in this monorepo. The applications that
are not hosted in this cluster are hosted either in AWS or Cloudflare usually for serverless
applications. For databases, it is better to use a managed database as it reduces the operational
overhead.

As it stands, the dev and prod clusters are hosted on Hetzner VPS's.

## Directory Structure

Keep app resources in `apps/<app>/kube/` and cluster resources in `k3s/`. On a fresh cluster,
`--bootstrap` installs the controllers and custom resource definitions (CRDs) first. The full
overlay includes that bootstrap configuration again, plus the resources that use it.

`k3s/base/` holds resources common to all environments. Under `k3s/overlays/`, local imports the
base directly. Dev and prod inherit it through `k3s/overlays/shared/`.

| Path from the repo root          | What goes here                                                                                                                                     |
| -------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `k3s/bootstrap/core/`            | Install controllers every cluster needs, including MetalLB, cert-manager, External Secrets Operator, kube-prometheus-stack and HAProxy ingress.    |
| `k3s/bootstrap/local/`           | Add k3d prerequisites: the shared controllers and `k3s/bootstrap/sandbox/`.                                                                        |
| `k3s/bootstrap/dev/`             | Add dev prerequisites, including the system upgrade CRDs and `k3s/bootstrap/sandbox/`.                                                             |
| `k3s/bootstrap/sandbox/`         | Install the agent-sandbox controller for local and dev.                                                                                            |
| `k3s/bootstrap/prod/`            | Install Argo CD and the system upgrade CRDs alongside the shared controllers.                                                                      |
| `k3s/base/core/`                 | Configure shared resources such as the MetalLB address pool, certificate issuers, cluster roles and Grafana ExternalSecret.                        |
| `k3s/base/apps/`                 | Register apps that run in local, dev and prod.                                                                                                     |
| `k3s/base/monitoring/`           | Package Grafana dashboards into a ConfigMap. Put the JSON in `k3s/base/monitoring/dashboards/`.                                                    |
| `k3s/overlays/local/`            | Add k3d settings to the base, including the fake secret store, Docker address range, local etcd endpoints and one warm sandbox (`sandbox/`).       |
| `k3s/overlays/sandbox/`          | Add the sandbox platform that local and dev share: gVisor RuntimeClass, guardrails, gateway and its volume, templates, job and workspace pools.    |
| `k3s/overlays/workspace-access/` | Run the workspace API and OpenSSH relay on local and dev.                                                                                          |
| `k3s/overlays/shared/`           | Extend the base with resources shared by dev and prod, including the AWS secret store, Tailscale operator, node upgrades and cloud etcd endpoints. |
| `k3s/overlays/dev/`              | Set the shared dev cluster's SSM prefix, Tailscale hostnames and tags, and the sandbox gateway's LLM upstream.                                     |
| `k3s/overlays/prod/`             | Set production's SSM prefix, Tailscale hostnames and tags. Configure Argo CD to sync from `main`.                                                  |
| `apps/<app>/kube/`               | Define the app's workloads, services, ingress, databases, ExternalSecrets and optional patches.                                                    |

To add an app, list its manifests in `apps/<app>/kube/kustomization.yaml` and register the directory
once in [k3s/base/apps/kustomization.yaml](base/apps/kustomization.yaml).

Only add a patch when an app setting differs. Keep `local-patch.yaml`, `dev-patch.yaml` or
`prod-patch.yaml` with the app and list it under `patches` in the matching overlay. For example,
[k3s/overlays/prod/kustomization.yaml](overlays/prod/kustomization.yaml) includes
[apps/example/kube/prod-patch.yaml](../apps/example/kube/prod-patch.yaml) to set the ClickHouse
backup bucket to `prod-backups`.

[`pnpm cluster deploy`](../scripts/cluster/README.md) substitutes only the image variables.

## Secrets

Every credential in the cluster is an `ExternalSecret` that
[External Secrets Operator](https://external-secrets.io) syncs from the `cluster-secrets`
`ClusterSecretStore`, keeping the `Secret` names and keys the apps read:

```mermaid
flowchart LR
  human["Pulumi.{stack}.yaml secrets<br/>(human inputs)"] --> pulumi[Pulumi]
  generated["Tailscale OAuth client,<br/>origin certificate"] --> pulumi
  pulumi -->|createClusterSecret| ssm["SSM /kubernetes/{prod or dev}/{Name}"]
  pulumi -->|"access key: bootstrap cloud-config,<br/>then deploy-infra.yaml in prod"| aws["Secret external-secrets/external-secrets-aws"]
  ssm --> store[ClusterSecretStore cluster-secrets]
  aws --> store
  store --> eso[ExternalSecret] --> secret[Secret]
```

- **dev and prod** (`overlays/shared/cluster-secrets.yaml`): the AWS Parameter Store provider reads
  `/kubernetes/dev/<Name>` (`/kubernetes/prod/` in prod) as the stack's `external-secrets-<stack>`
  IAM user, which can only read and decrypt that path.
- **local** (`overlays/local/cluster-secrets.yaml`): the `fake` provider serves committed
  placeholders, so k3d needs no AWS login or Pulumi stack.

To add one, write an `ExternalSecret` whose `remoteRef.key` is the name, publish it with
`createClusterSecret` in `infra/kubernetes.ts`, and add a placeholder to the local store if the
`local` overlay renders it. A missing key leaves the `ExternalSecret` not Ready and keeps the last
synced `Secret`.

ExternalSecrets refresh hourly; to sync a changed value now:

```sh
kubectl --context <context> -n <namespace> annotate externalsecret <name> \
  force-sync="$(date +%s)" --overwrite
```

Grafana reads its admin password only when it first creates its database, so change it in Grafana
too.

### Rotating the External Secrets access key

The bootstrap node writes `external-secrets/external-secrets-aws` on first boot. Changing the key in
**dev** replaces every server on the next `pulumi up --stack dev`, wiping cluster data.

**Prod** ignores user-data changes. Renaming `ExternalSecretsAccessKey` fails because
[`protect`](https://www.pulumi.com/docs/iac/concepts/resources/options/protect/) blocks deletion.
[`retainOnDelete`](https://www.pulumi.com/docs/iac/concepts/resources/options/retainondelete/) would
also leave the old key active in AWS.

1. In `infra/kubernetes.ts`, keep the existing key. For prod only, create a second key for the same
   IAM user and export it as `externalSecretsAccessKey`. Merge to `main`. After Pulumi runs,
   `deploy-infra.yaml` uses `tag:ci-production` to update the Secret.
2. If the workflow logged `No cluster found — skipping key sync`, keep the old key active until a
   later deploy from `main` applies the Secret. Confirm the apply in the workflow log, then verify
   ESO synced with the new key before revoking the old one.
3. Merge `status: 'Inactive'` on the old prod key to revoke it. Verify another sync. The inactive
   key still counts toward
   [IAM's two-key limit](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_credentials_access-keys.html).
   Deleting it before the next rotation requires separate approval to change its protections.

## Local Development

For local development, we use [k3d](https://k3d.io/) to create a local k3s cluster.

To setup the cluster, run the following command from the root of the project:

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

# Deploy local overlay (placeholder secret store, MetalLB IP patch, local app patches)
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

# Deploy overlay (AWS secret store, tailscale operator, system-upgrade controller)
./scripts/cluster/main.sh deploy prod
```

For dev, use `deploy dev` in both commands, keeping `--bootstrap` on the first. Under
`ghcr.io/pandoks/`, make `sandbox`, `sandbox-gateway`, `sandbox-blender`, `sandbox-ardia`,
`sandbox-ml-gpu`, `workspace-coding`, `workspace-blender`, `workspace-video`, `workspace-web`,
`workspace-access`, and `workspace-ardia` public in GitHub Packages settings right after each
package’s first publish on `main`. Maintenance checks and dev deployments pull images anonymously.

`sandbox-gateway` runs as a single `Recreate` replica with a `4Gi` `ReadWriteOnce` `local-path` PVC
(`sandbox-gateway-data`) for [owner jobs](../packages/sandbox/README.md#owner-jobs), workspace tool
runs and paired devices. A restart preserves accepted jobs on the same disk. Losing the disk loses
the data. Inputs, logs and outputs are plaintext, including work sent to personal devices.
[Workspace snapshots](../scripts/cluster/README.md#workspace) cover home and project files only.

On dev, sandbox pods stay `Pending` until a node is labeled and tainted `role=sandbox`. That host
also needs the `runsc` containerd runtime and a firewall equivalent to the k3d hook in
[scripts/cluster/k3d.sh](../scripts/cluster/k3d.sh), which drops IPv6 and ICMP from `cni0`.
`infra/vps` doesn't provision one yet; [#359](https://github.com/Pandoks/pandoks.com/pull/359) adds
that hardware separately.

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

### Workspace access

**Use a trusted tailnet only.** Before inviting untrusted users, restrict the wildcard grant and
review the `hubTailscaleServices` grants and Tailscale SSH rules in
[`infra/tailscale.ts`](../infra/tailscale.ts). The wildcard opens every port between all devices.
Hub grants separately expose services to all devices or members. SSH lets `autogroup:member` sign in
to `tag:ssh` devices as non-root users. Adding
[scoped grants](https://tailscale.com/docs/reference/syntax/grants) leaves existing access intact.

This private service is for one trusted owner on local and dev. There is no production deployment,
public signup, billing or third-party compute. Cluster operators and worker hosts can read job data.
Use trusted hosts only.

For [owner jobs](../packages/sandbox/README.md#owner-jobs) and
[SSH workspaces](../packages/sandbox/README.md#ssh-access) on dev, invite the owner's exact
Tailscale login in `overlays/workspace-access/dev/users.txt`. Allow `dev-workspaces:443` and, for
SSH, `dev-workspace-ssh:22`. Call the API from an untagged device.
[Tailscale Serve](https://github.com/tailscale/tailscale/blob/v1.104.4/ipn/ipnlocal/serve.go#L1154-L1180)
clears identity headers for tagged devices. Keep Funnel off.

Dev Ingress connects to `workspace-access` over HTTPS on `:8443`. The Tailscale operator does not
verify the backend certificate. Keep the NetworkPolicy that allows only the Ingress proxy to supply
`Tailscale-User-Login`. Local k3d uses an HTTP port forward to `:8080` on loopback only. Anyone who
can reach that port can impersonate an invited user.

The SSH relay looks up keys over HTTPS. The [gateway](../packages/sandbox/README.md#gateway) uses
`internal-ca-issuer` for HTTPS on `:8080`–`:8083` and requires the `workspace-access` client
certificate on `:8083`. Before switching to TLS, drain existing runs. Update existing workspace
templates to mount the public CA at `/etc/workspace/ca.crt` and rebuild custom images with the HTTPS
client before calling tools again.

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
pods, CPU and memory. All pods in `sandbox` share the ephemeral storage quota. Workspace worker
claims belong to their Sandbox, so replacing its pod leaves runs active. Suspending through the API
cancels its unfinished runs. Independent owner jobs have no parent workspace.
[Saved results](../packages/sandbox/README.md#workspace-tools) survive worker cleanup and count
toward the owner's storage quota until deleted.

When adding a worker, start from `overlays/sandbox/worker` and check the container names, commands
and allowed mounts against [worker admission](overlays/sandbox/admission-policy.yaml). Enable its
`--tool` on `sandbox-gateway` for owner jobs. The gateway already offers all five cluster tools plus
the owner-only `command` worker. The workspace API's tool list and `--gpu` govern workspace grants.

[Personal devices](../packages/sandbox/README.md#personal-devices) poll the portal over HTTPS from
an untagged device under the owner's invited login. Restarting the gateway preserves queued jobs and
running jobs with unexpired leases without replaying them. Stored outputs survive, including those
awaiting grant verification. Interrupted transfers can fail. Workspace device failures expire after
five minutes or on restart. Owner job records survive worker cleanup and device removal until the
owner deletes them. Device GPU access is independent of the cluster flag below.

After preparing the NVIDIA nodes described above, add `--gpu` to the `workspace-access` Deployment
in the target overlay to offer `hardware: gpu` and the `blender-gpu` and
[`ml-gpu`](../packages/sandbox/README.md#pytorch-gpu) workers. Standard workspaces can use both
workers. A `web` workspace with `hardware: gpu` needs both `ardia.json` and the
`sandbox.pandoks.com/ardia=true` label on the same `amd64` GPU node.

### ArgoCD (prod)

`bootstrap/prod` installs ArgoCD, and `overlays/prod/argocd.yaml` adds the `prod-cluster`
Application and a repo-server sidecar (`packages/argocd`) that renders kustomize with the image
variables. ArgoCD reads the public repo anonymously and never sees a secret. Once the first
`deploy prod` creates it, ArgoCD syncs `k3s/overlays/prod` from `main`. The `deploy-infra.yaml`
workflow triggers a hard refresh when `k3s/**`, `apps/*/kube/**`, or `scripts/cluster/**` changes,
and fails unless prod becomes Synced and Healthy at `main` within 10 minutes.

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
k3s/bootstrap/core/kube-prometheus-stack.yaml  → monitoring namespace, HelmChart
k3s/overlays/local/prom-etcd-config.yaml       → HelmChartConfig that finds the k3d control plane by label
k3s/overlays/shared/prom-etcd-config.yaml      → HelmChartConfig with Hetzner IPs (10.0.1.10+)
k3s/base/core/monitoring.yaml                  → Grafana Service and ExternalSecret
k3s/overlays/<stage>/<stage>-patch.yaml        → Tailscale access to <stage>-grafana (dev and prod)
k3s/base/monitoring/                           → HAProxy Grafana dashboards
```

### etcd Metrics

k3s embedded etcd requires `--etcd-expose-metrics` flag to expose metrics on port 2381:

- **k3d**: Set via `--k3s-arg "--etcd-expose-metrics@server:*"` in `scripts/cluster/k3d.sh`, with
  `--cluster-init@server:0` so the single server runs etcd instead of SQLite
- **Hetzner**: Set in `infra/vps/cloud-config.yaml`

K3s doesn't create pods with `component=etcd` labels (embedded etcd), so the cloud overlays list
control plane IPs in `kubeEtcd.endpoints`. k3d's IPs change, so the local overlay scrapes nodes
labeled `node-role.kubernetes.io/etcd`.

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
