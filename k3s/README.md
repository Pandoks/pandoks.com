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

| Path from the repo root | What goes here                                                                                                                                  |
| ----------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| `k3s/bootstrap/core/`   | Install controllers every cluster needs, including MetalLB, cert-manager, External Secrets Operator, kube-prometheus-stack and HAProxy ingress. |
| `k3s/bootstrap/local/`  | Add k3d prerequisites and set HAProxy ingress to `LoadBalancer` for MetalLB.                                                                    |
| `k3s/bootstrap/dev/`    | Add dev prerequisites, including the system upgrade CRDs.                                                                                       |
| `k3s/bootstrap/prod/`   | Install Argo CD and the system upgrade CRDs alongside the shared controllers.                                                                   |
| `k3s/base/core/`        | Configure shared resources such as the MetalLB address pool, certificate issuers, cluster roles and Grafana ExternalSecret.                     |
| `k3s/base/apps/`        | Register apps that run in local, dev and prod.                                                                                                  |
| `k3s/base/monitoring/`  | Package Grafana dashboards into a ConfigMap. Put the JSON in `k3s/base/monitoring/dashboards/`.                                                 |
| `k3s/overlays/local/`   | Add k3d settings to the base, including the fake secret store and Docker address range.                                                         |
| `k3s/overlays/shared/`  | Extend the base with resources shared by dev and prod, including the AWS secret store, Tailscale operator and node upgrades.                    |
| `k3s/overlays/dev/`     | Set the shared dev cluster's SSM prefix, Tailscale hostnames and tags.                                                                          |
| `k3s/overlays/prod/`    | Set production's SSM prefix, Tailscale hostnames and tags. Configure Argo CD to sync from `main` and add `node-drainer` RBAC.                   |
| `apps/<app>/kube/`      | Define the app's workloads, services, ingress, databases, ExternalSecrets and optional patches.                                                 |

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

Only the `initialize` server writes `external-secrets/external-secrets-aws` on first boot, and nodes
ignore user-data changes in every stage. In **dev**, updating the key does not replace servers, so
update `external-secrets/external-secrets-aws` in the running cluster after `pulumi up --stack dev`.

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

Pulumi provisions dev and prod nodes from `CLUSTERS` in `infra/vps/vps.ts` over OVHcloud vRack or
`network: 'tailnet'` (OVHcloud, Hetzner Cloud, AWS EC2, and DigitalOcean), and
`infra/vps/cloud-config.yaml` installs k3s and Tailscale. A cluster with no nodes creates no
resources. On `dev`, node `12` in the `control-plane` pool of `cluster` is
`dev-cluster-control-plane-12` (hostname, Kubernetes node, Tailscale device), using `10.0.1.12` on a
`10.0.0.0/16` vRack or its `tailscale ip -4` address on `tailnet`.

- **Add a node:** add a number from 2 to 99 to a row's `octetIds` (on vRack, MetalLB owns
  `.100-.200`). Each number must be unique in the cluster and denotes one node. On vRack it sets the
  last octet of the private IP, so `[20, 21]` on `10.0.0.0/16` gets `10.0.1.20` and `10.0.1.21`. On
  `tailnet`, those numbers act as stable node IDs and Tailscale assigns IPs independently. Normal
  grow and add-first changes leave existing nodes untouched.
- **Start a cluster:** set `initialize` to its only control-plane number and deploy, then remove
  `initialize` in the change that adds more servers. Every other node waits for a server to answer.
- **Change hardware or mix providers:** keep each active node's pool, role, network, and `machine`
  (including any dedicated `serviceName`) unchanged, and replace nodes by adding new numbers before
  retiring the old ones below. `ovh.vrack` runs OVHcloud nodes (`ovh.vm({ flavor })` or
  `ovh.metal({ serviceName })`) with `vxlan` Flannel over the private interface.
  `network: 'tailnet'` runs VMs or bare metal over `tailscale0` using each node's `tailscale ip -4`
  address and `wireguard-native` Flannel (requires kernel WireGuard support on every node), and
  checks `tailscale whois` so joining nodes only connect to the expected server name carrying both
  `tag:control-plane` and `tag:<stage>`.

  - `ovh.vm({ flavor, region })` (`region` is required on `tailnet` and rejected on `ovh.vrack`,
    where the vRack sets the region)
  - `ovh.metal({ serviceName })`
  - `hetzner.vm({ serverType, location })`
  - `ec2.vm({ instanceType, ami, subnetId, securityGroupIds })` (Ubuntu AMI, existing subnet, and
    non-empty `securityGroupIds` in the stack's AWS region with outbound internet egress)
  - `digitalocean.vm({ size, region })` (plain Ubuntu 24.04 cloud-init Droplet on `tailnet`)

  ```ts
  cluster: {
    network: 'tailnet',
    pools: {
      'control-plane': {
        role: 'control-plane',
        machines: [
          { machine: ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' }), octetIds: [10, 11, 12] }
        ]
      },
      worker: {
        role: 'worker',
        machines: [
          { machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }), octetIds: [20] },
          { machine: ovh.metal({ serviceName: 'ns1.example.com' }), octetIds: [21] },
          {
            machine: ec2.vm({
              instanceType: 't3.medium',
              ami: 'ami-0123456789abcdef0',
              subnetId: 'subnet-123',
              securityGroupIds: ['sg-123']
            }),
            octetIds: [22]
          },
          { machine: digitalocean.vm({ size: 's-2vcpu-4gb', region: 'nyc3' }), octetIds: [23] }
        ]
      }
    }
  }
  ```

  Existing clusters cannot switch between `ovh.vrack` and `'tailnet'` in place, so retire and
  replace the cluster or start a new one. Keep control-plane (etcd) nodes colocated in one
  low-latency region and provider as k3s advises. `network: 'tailnet'` has no shared L2 network
  (MetalLB L2 in `k3s/base/core/metallb.yaml` does not span Tailscale), and the tailnet is flat
  because `infra/tailscale.ts` grants allow cross-stage host traffic, so `tailnet` does not isolate
  stages at the network layer.

- **Add bare metal:** order a server in the OVHcloud console with Bring Your Own Image support. On
  `ovh.vrack`, use Vint Hill (`vin`) for `US-EAST-VA-1` or Hillsboro (`hil`) for `US-WEST-OR-1` and
  one enabled single-NIC vRack interface. Put the server's service name and one node number in a row
  such as `{ machine: ovh.metal({ serviceName: 'ns1.example.com' }), octetIds: [40] }`. Duplicate
  `serviceName` assignments across pools or clusters are rejected, and reassigning a server requires
  completing its retirement deploy first.

  Pulumi attaches the vRack interface (on `ovh.vrack`) and installs Canonical's Ubuntu 24.04 cloud
  image on one disk without software RAID. Check the server's NICs before ordering (both NICs on
  `ovh.vrack`). The image includes `igb`, `ixgbe`, `i40e`, `e1000e`, `tg3`, `bnx2x`, `mlx4` and
  `mlx5`. NICs requiring `bnxt_en`, `ice`, `igc` or `r8169` have no network after install.

  On `ovh.vrack`, use a tagged VLAN from 1 to 4000. Pulumi derives the vRack ID from the stack's
  `OvhCloudProjectId` on the first bare metal attachment, reuses it across that network, and fails
  if the project has no linked vRack. The consumer key needs these permissions.

  - Under `/dedicated/server/<serviceName>`, GET the server, `/ips`, `/task/*`, and POST
    `/reinstall` (plus GET `/virtualNetworkInterface` and `/virtualNetworkInterface/*` on
    `ovh.vrack`).
  - On `ovh.vrack`, GET `/cloud/project/<project>/vrack` (`publicCloudProject:apiovh:vrack/get`).
  - On `ovh.vrack`, under the linked vRack `/vrack/<serviceName>`, POST `/dedicatedServerInterface`,
    GET and DELETE `/dedicatedServerInterface/*`, and GET `/task/*`.

  If an install fails or times out, the unprotected state records, protected Tailscale key, and any
  protected vRack attachment remain in state without the install resource. Check the OVHcloud task
  first, because retrying while active can reinstall after a late success and reuses the single-use
  90-minute Tailscale key (a spent or expired key stops cloud-init before k3s). To clean up without
  reinstalling, mark the node `retiring` with its original settings and deploy (through `main` in
  production). That first deploy is expected to fail at `beforeCreate` after unprotecting the
  Tailscale key and any vRack attachment, blocking creation of the missing install. Confirm those
  resources are unprotected in state, then remove the node from `octetIds` and `retiring` on the
  next deploy. Because delete hooks and Tailscale cleanup skip a missing install, check the host,
  storage, and any stale Tailscale or Kubernetes `Node` entries before reuse, wiping or reinstalling
  the server if a late install succeeded before reusing or terminating it.

- **Add a pool:** add a key under `pools` with its `role`, `machines`, and optional `labels` and
  `taints` (applied when a node first registers). Dedicated database pools pair pool `labels`
  (`role=db`) and `taints` (`role=db:NoSchedule`) with matching `nodeSelector` and `tolerations` on
  the Postgres, ClickHouse, and Valkey charts.
- **Add a cluster:** add a one-word key in `CLUSTERS` with
  `network: ovh.vrack({ cidr, vlan, region })` (one region, unique VLAN, and a private `/16` outside
  `10.42` and `10.43`) or `network: 'tailnet'`. Each cluster gets its own join token, etcd snapshots
  (`kubernetes/<cluster>/etcd`), and API proxy (`<stage>-<cluster>`).
- **Add a provider:** follow `infra/vps/hetzner.ts` for a `tailnet`-only provider or
  `infra/vps/ovh.ts` if it also implements `createNetwork`. Add the new type to `Provider` and its
  module to `PROVIDERS` in `infra/vps/vps.ts`. For non-AWS providers, register the explicit Pulumi
  provider in `infra/providers.ts`, add its credentials to `infra/secrets.ts`, and list it under
  `pulumi:disable-default-providers` in `Pulumi.yaml`. Add `tag:<provider>` to `tagOwners` and the
  SSH rule in `infra/tailscale.ts`.

Before a stack's first OVHcloud vRack or VM node, set its Public Cloud project ID, grant OVHcloud VM
credentials `securityGroup` IAM permission, and attach the project to a vRack when using `ovh.vrack`
(other `tailnet` nodes, including `ovh.metal`, need neither `OvhCloudProjectId` nor a vRack). For
production, only the owner sets `OvhCloudProjectId` on the `production` stack before merging a node
change to `main`.

```sh
pulumi config set --stack dev OvhCloudProjectId <project-id>
```

Before a stack's first DigitalOcean node, ensure `main` has deployed `tag:digitalocean` in the
Tailscale ACL and set `DigitalOceanApiKey` (for production, only the owner sets it on `production`
before merging a node change to `main`). `Pulumi.yaml` disables the default `digitalocean` provider,
so stacks without DigitalOcean nodes need no token and nodes without the key fail instead of using
ambient credentials. Keep `DigitalOceanApiKey` set until the last DigitalOcean resource is deleted.

```sh
pulumi config set --secret --stack dev DigitalOceanApiKey
```

Active machines, Tailscale keys, and vRack attachments stay protected in Pulumi, so removing a node
or changing its hardware in place fails the deploy. Two internal, unprotected `pulumi.Stash` records
also pin existing assignments and reject `beforeUpdate` even in preview. One per cluster and node
number pins the node's name, pool, machine, role, and network, and one per dedicated server
(`provider` and `physicalId`) pins its node name. Leaving those records unprotected allows cleanup
after a partial deployment while blocking in-place edits or reassignments.

To replace a node, add the replacement under a new node number first and verify actual cross-node
traffic (WireGuard can lag `Ready`), then retire the old number across two deploys (through `main`
in production). Complete the retirement deploy before reusing an old number or dedicated
`serviceName`.

1. Add the number to the cluster's `retiring` list (e.g. `retiring: [21]`) and deploy with its
   original pool, role, network, and `machine` unchanged. The machine, Tailscale key, and any vRack
   attachment lose `protect` and `retainOnDelete`, and `beforeCreate` blocks creating or replacing
   retiring resources (including a missing install) while the machine gains its `beforeDelete` hook.
   A shared firewall or security group loses `protect` and `retainOnDelete` only when all VMs using
   it are retiring.
2. Remove the number from `octetIds` and `retiring`, then deploy (through `main` in production). The
   machine's `beforeDelete` hook checks the cluster API for K3s `local-path` PVs
   (`local.path.provisioner/selected-node`) and refuses retirement if any exist, even when the node
   is `NotReady` or missing. On a `Ready` node only, it cordons with a merge patch
   (`spec.unschedulable=true`), re-checks `local-path` PVs, drains (up to 15 minutes for
   PodDisruptionBudgets), and checks `local-path` PVs once more, narrowing the scheduling window
   without removing every concurrent-provisioning race. It then runs Kubernetes `Node` deletion
   (tolerating a missing `Node`, and removing its etcd member when present) and deletes the
   Tailscale device. Only then does Pulumi run the provider delete, deleting a VM and its disk or
   treating the bare metal install delete as a no-op before detaching any vRack interface while the
   dedicated server stays installed and billed with cluster secrets on disk. After this deploy
   succeeds, wipe or reinstall the bare metal server to clear secrets on disk, and terminate it in
   the OVHcloud console if you want to stop billing.

The second deploy needs `kubectl` and drain permission, meaning a cluster admin on `dev` or the
production `main` deploy job. In production, `deploy-infra.yaml` joins the tailnet once as
`tag:ci-production` before `pulumi up` so the retirement hook (with the `node-drainer` ClusterRole
in `overlays/prod/argocd.yaml`) and the post-deploy External Secrets key sync share that session.

- **Pre-deletion failure:** a refused PV check, failed cordon patch, failed drain, or unreachable
  API stops before `Node` and provider deletion with the old state records intact, though a
  post-cordon failure can leave the node cordoned. To finish removal, remedy the cause, undo any
  attempted reuse of the number or server (leaving the node out of `octetIds` and `retiring`),
  redeploy, and verify the node is gone before reusing the number or hardware.
- **Abandoning retirement:** only if the Kubernetes `Node` still exists, restore the original
  `octetIds` entry with its unchanged settings, remove the number from `retiring`, and deploy to
  restore protection. Once the node is healthy and safe for workloads, uncordon it (in production,
  as an owner-approved manual fix with exact command, target, and effect because `main` deploys do
  not uncordon nodes) and confirm `spec.unschedulable` is cleared because `kubectl uncordon` can
  exit `0` on failure.
- **Tailscale operator moved during drain:** if draining moves the operator and drops the hook
  connection, redeploy once it is back.
- **Tailscale failure inside `beforeDelete`:** this happens after Kubernetes `Node` deletion (and
  etcd member removal) and stops before provider deletion. Finish removal rather than abandoning or
  uncordoning by resolving the Tailscale error or deleting the stale device in the Tailscale admin
  console and redeploying.
- **Provider deletion refused after `beforeDelete`:** the Kubernetes `Node` and Tailscale access are
  already gone while Pulumi still tracks the machine, key, and any vRack attachment. Resolve the
  refusal and redeploy to finish removal.
- **Local-path storage:** K3s `local-path` PVs stay on node-local disk with no automatic transfer
  when pods reschedule. Before moving a `local-path` StatefulSet off a healthy node, verify a backup
  first, check remaining capacity and healthy replicas or failover, and never delete a sole copy
  without a verified backup or replacement. Cordon the retiring node before deleting anything and
  confirm `spec.unschedulable=true`. Move one replica at a time by requesting deletion of the
  obsolete PVC with `--wait=false` and then deleting its Pod, waiting for the old PV to disappear,
  and restoring or reseeding and verifying data on the other node before moving the next replica.
  Confirm no `local-path` PVs (including `Released` PVs) still reference the node before retiring
  it. On a dead node (worker or control-plane), confirm the host is powered off or fenced and verify
  backups and healthy replacement data before forced cleanup. The Kubernetes
  [non-graceful node shutdown](https://kubernetes.io/docs/concepts/cluster-administration/node-shutdown/#non-graceful-node-shutdown)
  `out-of-service` taint force-deletes stuck Pods, while PVCs must be deleted separately. After PVC
  deletion, `Released` `local-path` PVs remain because the helper cannot clean an offline node, so
  delete those obsolete PV objects only after verified recovery, then retire the node.
- **Control-plane nodes:** change one per deploy, adding a replacement before retiring the old
  server so etcd keeps quorum.
- **A dead node:** retire it normally after any `local-path` recovery above. A `NotReady` or missing
  node skips cordon and drain, and `Node` deletion tolerates a missing `Node` (removing its etcd
  member when present while etcd keeps quorum). Retire bare metal before the server expires or is
  terminated, because vRack deploys and refreshes look up each configured server and `protect`
  blocks removing a missing one.
- **A whole cluster or stage:** add every node to `retiring` on deploy 1, then clear `octetIds`,
  `retiring`, and `initialize` on deploy 2, deploying normally both times. Never run
  `pulumi destroy` for this because it still sees the configured servers and the last server cannot
  leave its own etcd cluster. Empty a cluster this way before replacing its only server with a new
  initializer. With no servers left in a cluster, hooks skip its API (skipping `local-path` PV
  checks, cordon, drain, and `Node` deletion) and remove `<stage>-<cluster>`. When no cluster in the
  stage has a server, hooks also remove devices tagged both `tag:k8s` and `tag:<stage>` (such as
  Grafana and ArgoCD).
- **After quorum loss:** the API is down so drain cannot run. Stop `k3s` and `k3s-agent` on all
  surviving nodes first. On one surviving server, load both `K3S_TOKEN` and `K3S_AGENT_TOKEN` from
  `k3s.service.env` (required even without a snapshot so the normal restart does not fail on newer
  credentials) and run a one-off `k3s server --cluster-reset` with the flags from `k3s.service`
  (`--node-ip`, `--advertise-address`, `--tls-san`, plus S3 flags if restoring a snapshot), omitting
  `--server` because `--cluster-reset` exits `1` when it is set (`cloud-config.yaml` writes flags to
  the unit rather than `config.yaml`), then start `k3s` normally
  ([k3s etcd-snapshot docs](https://docs.k3s.io/cli/etcd-snapshot)). On each other surviving server,
  back up then move aside or remove `/var/lib/rancher/k3s/server/db/`, set
  `--server=https://<reset-server-ip>:6443` in `k3s.service` (replacing `--cluster-init` or a dead
  server), reload systemd, and start `k3s`. Point stopped workers' `k3s-agent.service` at a
  reachable server if needed, reload systemd, start `k3s-agent`, verify recovery, then retire the
  dead servers. In production, treat host recovery as an owner-approved manual exception (exact
  command, target, and effect).

OVHcloud VMs use an explicit security group allowing IPv4 and IPv6 UDP `41641` (plus the private
CIDR on `ovh.vrack`), Hetzner Cloud VMs attach a per-cluster cloud firewall allowing IPv4 and IPv6
UDP `41641`, DigitalOcean Droplets use a per-cluster cloud firewall targeted by a DigitalOcean tag
(inbound IPv4 and IPv6 UDP `41641` with TCP, UDP, and ICMP egress), and AWS EC2 VMs require explicit
`securityGroupIds` and use encrypted root disks with IMDSv2. Host nftables accepts nothing new on
the public interface except Tailscale's UDP port and ICMPv6, NodePorts included. The cluster API
stays reachable on the private network (on `ovh.vrack`) and the shared tailnet, and the Tailscale
operator (`<stage>-cluster`) is the supported login path. Workers receive only the K3s agent token,
with no server join token, S3 backup keys, Tailscale operator OAuth secret, or External Secrets AWS
key. Control-plane servers add the server join token and R2 backup keys, and only the `initialize`
server receives the `external-secrets-aws` and Tailscale operator OAuth keys. Host nftables drops
forwarded pod and non-root IPv4 and IPv6 access to cloud instance metadata, while root on
`hostNetwork` keeps access because cloud-init runs as root and host-network root is trusted. Root
`hostNetwork` pods (such as the MetalLB speaker on every node) can read that node's VM user data,
including the role-scoped secrets above.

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
Application, the `node-drainer` ClusterRole and binding, and a repo-server sidecar
(`packages/argocd`) that renders kustomize with the image variables. ArgoCD reads the public repo
anonymously and never sees a secret. Once the first `deploy prod` creates the Application, ArgoCD
syncs `k3s/overlays/prod` from `main`. The `deploy-infra.yaml` workflow triggers a hard refresh when
`k3s/**`, `apps/*/kube/**`, or `scripts/cluster/**` changes, and fails unless prod becomes Synced
and Healthy at `main` within 10 minutes.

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

The cluster uses kube-prometheus-stack for monitoring. One shared `HelmChart` in
`k3s/bootstrap/core/kube-prometheus-stack.yaml` installs it and discovers embedded etcd nodes across
every environment.

### Structure

```
k3s/bootstrap/core/kube-prometheus-stack.yaml  → monitoring namespace, HelmChart (including etcd node-label discovery)
k3s/base/core/monitoring.yaml                  → Grafana Service and ExternalSecret
k3s/overlays/<stage>/<stage>-patch.yaml        → Tailscale access to <stage>-grafana (dev and prod)
k3s/base/monitoring/                           → HAProxy Grafana dashboards
```

### etcd Metrics

k3s embedded etcd requires `--etcd-expose-metrics` to expose metrics on port 2381:

- **k3d**: Set via `--k3s-arg "--etcd-expose-metrics@server:*"` in `scripts/cluster/k3d.sh`
- **Cloud-init**: Set in `infra/vps/cloud-config.yaml`

Embedded etcd has no pods for kube-prometheus-stack's default `kubeEtcd` service to select, and node
IPs vary across environments and `tailnet`. `k3s/bootstrap/core/kube-prometheus-stack.yaml` enables
`kubeEtcd` for its alerting rules and dashboard, disables `kubeEtcd.service` and
`kubeEtcd.serviceMonitor`, and adds a Prometheus `kube-etcd` scrape job that discovers nodes labeled
`node-role.kubernetes.io/etcd=true` and scrapes `InternalIP:2381`.

Clusters bootstrapped before this change keep an old `HelmChartConfig` (`kube-prometheus-stack` in
`kube-system`) because Argo CD and `pnpm cluster deploy` do not prune deleted resources. That
unpruned object overrides the bootstrap chart with stale static endpoints, so the owner must delete
it once (in production, as an owner-approved manual cleanup with exact command, target, and effect).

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

`failurePolicy: abort` on the `HelmChart` stops a failed release from being reinstalled. Once the
cause is fixed, roll it back to the revision `helm history` still shows as `deployed`, then delete
the Job as above:

```bash
helm --kube-context k3d-local-cluster -n monitoring history kube-prometheus-stack
helm --kube-context k3d-local-cluster -n monitoring rollback kube-prometheus-stack <revision>
```

Don't delete the HelmChart: helm-controller then uninstalls the release, which deletes Grafana's PVC
and its data. Prod only changes through `main`.
