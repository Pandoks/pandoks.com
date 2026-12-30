# K3s

This is the k8s cluster that hosts most of the applications in this monorepo. The applications that
are not hosted in this cluster are hosted either in AWS or Cloudflare usually for serverless
applications. For databases, it is better to use a managed database as it reduces the operational
overhead.

## Directory Structure

Keep app resources in `apps/<app>/kube/` and cluster resources in `k3s/`. On a fresh cluster,
`--bootstrap` installs the controllers and custom resource definitions (CRDs) first. The full
overlay includes that bootstrap configuration again, plus the resources that use it.

`k3s/base/` holds resources common to all environments. Under `k3s/overlays/`, local imports the
base directly. Dev and prod inherit it through `k3s/overlays/shared/`.

| Path from the repo root | What goes here                                                                                                                                     |
| ----------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `k3s/bootstrap/core/`   | Install controllers every cluster needs, including MetalLB, cert-manager, External Secrets Operator, kube-prometheus-stack and HAProxy ingress.    |
| `k3s/bootstrap/local/`  | Add k3d prerequisites and set HAProxy ingress to `LoadBalancer` for MetalLB.                                                                       |
| `k3s/bootstrap/dev/`    | Add dev prerequisites, including the system upgrade CRDs.                                                                                          |
| `k3s/bootstrap/prod/`   | Install Argo CD and the system upgrade CRDs alongside the shared controllers.                                                                      |
| `k3s/base/core/`        | Configure shared resources such as the MetalLB address pool, certificate issuers, cluster roles and Grafana ExternalSecret.                        |
| `k3s/base/apps/`        | Register apps that run in local, dev and prod.                                                                                                     |
| `k3s/base/monitoring/`  | Package Grafana dashboards into a ConfigMap. Put the JSON in `k3s/base/monitoring/dashboards/`.                                                    |
| `k3s/overlays/local/`   | Add k3d settings to the base, including the fake secret store, Docker address range and local etcd endpoints.                                      |
| `k3s/overlays/shared/`  | Extend the base with resources shared by dev and prod, including the AWS secret store, Tailscale operator, node upgrades and cloud etcd endpoints. |
| `k3s/overlays/dev/`     | Set the shared dev cluster's SSM prefix, Tailscale hostnames and tags.                                                                             |
| `k3s/overlays/prod/`    | Set production's SSM prefix, Tailscale hostnames and tags. Configure Argo CD to sync from `main`.                                                  |
| `apps/<app>/kube/`      | Define the app's workloads, services, ingress, databases, ExternalSecrets and optional patches.                                                    |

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

Only the bootstrap control-plane server writes `external-secrets/external-secrets-aws` on first
boot, and VMs ignore user-data changes in every stage. In **dev**, updating the key does not replace
servers, so update `external-secrets/external-secrets-aws` in the running cluster after
`pulumi up --stack dev`.

In **prod**, renaming `ExternalSecretsAccessKey` fails because
[`protect`](https://www.pulumi.com/docs/iac/concepts/resources/options/protect/) blocks deletion,
and [`retainOnDelete`](https://www.pulumi.com/docs/iac/concepts/resources/options/retainondelete/)
would also leave the old key active in AWS.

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

Pulumi provisions dev and prod nodes on OVHcloud from `CLUSTERS` in `infra/vps/vps.ts`, and
`infra/vps/cloud-config.yaml` installs k3s and Tailscale. A cluster with no nodes creates no
resources, and `CLUSTERS` ships with `count: 0` everywhere. On `dev`, slot `2` in the
`control-plane` pool of `cluster` is `dev-cluster-control-plane-2` (hostname, Kubernetes node,
Tailscale device) at `10.0.1.2`. Shared etcd scrape targets assume the first three control-plane
slots (`10.0.1.2-4`) at the default `10.0.0.0/16` CIDR, so create the first three control-plane
servers before adding any worker.

Count `control-plane` machines across all pools and rows. One server is enough for dev if downtime
is acceptable. For [high availability](https://docs.k3s.io/datastore/ha-embedded), start with 3
servers in one location on a low-latency private network. Writes need a majority, so 2 servers
tolerate no failures and 3 or 4 tolerate 1. Use 5 if you need to survive a second failure during
maintenance. A leader election can briefly pause writes. Choose separate hosts where possible.
`CLUSTERS` sets no placement groups or anti-affinity, so VMs may share a physical host.

K3s servers can also run applications by default. With 3 machines, use all 3 as servers if the apps
fit on 2 after reserving
[CPU and memory for K3s](https://docs.k3s.io/installation/requirements#server-sizing-guide). Add
workers for capacity and leave room for a node failure. For example, 10 machines could run as 3
servers and 7 workers, and 30 as 3 servers and 27 workers.

- **Add or start nodes** — set `{ machine, count }` rows under `pools` (`count: 0` disables a row).
  Pulumi reads existing slots from `pulumi stack export` (secret values stay encrypted) and assigns
  the lowest confirmed-free slot from 2 to 99 (98-slot capacity), setting the last octet of the
  vRack private IP while MetalLB owns `.100-.200`. Stored node identities stay tied to their slot
  independent of row order, and duplicate machine rows in a pool are rejected. On a brand-new
  cluster, Pulumi picks the lowest control-plane slot to bootstrap automatically, even when starting
  with more than one server or multiple pools in one deploy, and never auto-bootstraps once a
  provisioned control-plane server exists.
- **Change hardware** — add a new `{ machine, count }` row in the pool instead of editing an active
  row, and never change a cluster's `network` in place.
- **Add a pool** — add a key under `pools` with its `role`, `machines` (rows of
  `{ machine, count }`), and optional `labels` and `taints` applied when a node first registers.
- **Add a cluster** — add a one-word key in `CLUSTERS` with
  `network: ovh.vrack({ cidr, vlan, region })`. A cluster's nodes share one region, and each cluster
  needs its own VLAN and private `/16` outside `10.42` and `10.43`. Each cluster gets its own join
  token, etcd snapshots (`kubernetes/<cluster>/etcd`), and API proxy (`<stage>-<cluster>`).
- **Add a provider** — follow `infra/vps/ovh.ts` for the machine and network constructors,
  `createNetwork`, and `createMachine`. In `infra/vps/vps.ts`, add its type to the `Provider` union
  and its module to `PROVIDERS`. Register the explicit Pulumi provider in `infra/providers.ts`, add
  its credentials to `infra/secrets.ts`, and list it under `pulumi:disable-default-providers` in
  `Pulumi.yaml`. Add `tag:<provider>` to `tagOwners` and the SSH rule in `infra/tailscale.ts` for
  the node keys.

Pulumi protects active nodes and rejects count reductions, removals, reassignments, and network
changes. A failed create can reserve a slot that cannot yet be removed. Fix the cause and retry with
unchanged counts. Use `pulumi up --refresh --run-program --stack dev` in dev or a fresh
`deploy-infra.yaml` run on the current `main` in production. If only the key is in state, the retry
can replace an invalid 30-minute Tailscale key. The machine stays protected. The next update that
sees the machine in state protects the key again. Without refresh, an expired key can be reused.

Before a stack's first node, attach its Public Cloud project to a vRack, set the project ID, and
grant OVHcloud VM credentials `securityGroup` IAM permission. For production, only the owner sets
`OvhCloudProjectId` on the `production` stack before merging a node change to `main`.

```sh
pulumi config set --stack dev OvhCloudProjectId <project-id>
```

OVHcloud VMs use an explicit security group allowing IPv4 and IPv6 UDP `41641` and the vRack private
CIDR, and host nftables accepts nothing new on the public interface except Tailscale's UDP port and
ICMPv6, NodePorts included. The API stays reachable on the private network and the tailnet, and the
Tailscale operator (`<stage>-cluster`) is the supported login path. Workers receive only the K3s
agent token, with no server join token, S3 backup keys, Tailscale operator OAuth secret, or External
Secrets AWS key. Control-plane servers add the server join token and R2 backup keys, and only the
bootstrap control-plane server receives the `external-secrets-aws` and Tailscale operator OAuth
keys. Host nftables drops forwarded pod and non-root IPv4 and IPv6 access to cloud instance
metadata, while root on `hostNetwork` keeps access because cloud-init runs as root and host-network
root is trusted. Root `hostNetwork` pods (such as the MetalLB speaker on every node) can read that
node's VM user data, including the role-scoped secrets above.

```sh
# Connect via tailscale (cluster appears as <stage>-cluster in your tailnet)
tailscale configure kubeconfig <stage>-cluster
kubectl --context <tailscale-context> get pods

# Install base infrastructure (helm charts + CRDs)
./scripts/cluster/main.sh deploy prod --bootstrap

# Deploy overlay (AWS secret store, tailscale operator, system-upgrade controller)
./scripts/cluster/main.sh deploy prod
```

For dev, use `deploy dev` in both commands, keeping `--bootstrap` on the first.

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
the machine (`localhost`). This exposes the ingress controller's HTTP `NodePort` to the host.

### Cloud Clusters

Cloud clusters are accessed via Tailscale. The tailscale operator exposes the API server to your
tailnet:

```sh
k9s --context <tailscale-context>
kubectl --context <tailscale-context> get pods
```

## Public Exposure

### HAProxy Ingress Controller

HAProxy exposes HTTP and HTTPS on node ports `30080` and `30443`. Dev and prod use `NodePort`
because [OpenStack port security](https://metallb.io/installation/clouds/#metallb-on-openstack) can
block MetalLB's Layer 2 announcements on OVHcloud VMs. Use the private network or Tailscale to reach
those ports. Local k3d keeps `LoadBalancer` with MetalLB.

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
k3s/overlays/shared/prom-etcd-config.yaml      → HelmChartConfig with control plane IPs (10.0.1.2-4)
k3s/base/core/monitoring.yaml                  → Grafana Service and ExternalSecret
k3s/overlays/<stage>/<stage>-patch.yaml        → Tailscale access to <stage>-grafana (dev and prod)
k3s/base/monitoring/                           → HAProxy Grafana dashboards
```

### etcd Metrics

k3s embedded etcd requires `--etcd-expose-metrics` flag to expose metrics on port 2381:

- **k3d**: Set via `--k3s-arg "--etcd-expose-metrics@server:*"` in `scripts/cluster/k3d.sh`, with
  `--cluster-init@server:0` so the single server runs etcd instead of SQLite
- **Cloud-init**: Set in `infra/vps/cloud-config.yaml`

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
