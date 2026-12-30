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

Only the bootstrap control-plane server writes `external-secrets/external-secrets-aws` on first
boot, and nodes ignore user-data changes in every stage. In **dev**, updating the key does not
replace servers, so update `external-secrets/external-secrets-aws` in the running cluster after
`pnpm cluster scale dev`.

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
resources, and `CLUSTERS` ships with `count: 0` everywhere. On `dev`, slot `2` in the
`control-plane` pool of `cluster` is `dev-cluster-control-plane-2` (hostname, Kubernetes node,
Tailscale device), using `10.0.1.2` on a `10.0.0.0/16` vRack or its `tailscale ip -4` address on
`tailnet`.

Count all machines with the `control-plane` role across pools. For
[high availability](https://docs.k3s.io/datastore/ha-embedded), start with 3 on separate hosts on
the same low-latency private network. Two must be available for writes, so one can fail. Four still
tolerate only one failure, so use 5 to keep a majority if a second server fails during maintenance.
Electing a new leader can briefly pause writes. For dev, a single server is enough if downtime is
acceptable.

K3s servers can also run applications by default. With 3 machines, use all 3 as servers if the apps
fit on 2 after reserving
[CPU and memory for K3s](https://docs.k3s.io/installation/requirements#server-sizing-guide). Add
workers for capacity and leave room for a node failure. For example, 10 machines could run as 3
servers and 7 workers, and 30 as 3 servers and 27 workers.

- **Add, scale, or start nodes** — set `{ machine, count }` rows under `pools`, using `count: 0` to
  disable a row. Pulumi reads existing slots and `Release` receipts from `pulumi stack export`.
  Growing or replacing picks the lowest free slot numbers from 2 to 99, giving each cluster a
  98-node limit. Active, retiring, and released slots stay reserved until deletion finishes, so
  growth and replacements need spare capacity. On vRack, each slot sets the last octet of the
  private IP while MetalLB owns `.100-.200`. On `tailnet`, slots act as stable node IDs while
  Tailscale assigns IPs independently. When a row shrinks, Pulumi trims unfinished reservations
  first and then retires the highest slot numbers in that pool, role, and machine row. Counts cannot
  target an individual host. Stored node identities stay bound to their slot regardless of row
  order, and duplicate machine rows in one pool are rejected. On a new cluster, Pulumi bootstraps
  the lowest control-plane slot automatically, even when starting several servers or pools at once.
  It never auto-bootstraps while any provisioned control-plane server exists, and it blocks a fresh
  bootstrap until all released servers finish removal at zero counts.
- **Change hardware or mix providers** — add a new `{ machine, count }` row and verify real
  cross-node traffic before lowering the old row's `count` to `0`, because WireGuard can lag
  `Ready`. `ovh.vrack` runs OVHcloud nodes (`ovh.vm({ flavor })` or `ovh.metal({ serviceName })`)
  with `vxlan` Flannel over the private interface. `network: 'tailnet'` runs VMs or bare metal over
  `tailscale0` using each node's `tailscale ip -4` address and `wireguard-native` Flannel (requires
  kernel WireGuard support on every node), and checks `tailscale whois` so joining nodes only
  connect to the expected server name carrying both `tag:control-plane` and `tag:<stage>`.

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
        machines: [{ machine: ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' }), count: 3 }]
      },
      worker: {
        role: 'worker',
        machines: [
          { machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }), count: 1 },
          { machine: ovh.metal({ serviceName: 'ns1.example.com' }), count: 1 },
          {
            machine: ec2.vm({
              instanceType: 't3.medium',
              ami: 'ami-0123456789abcdef0',
              subnetId: 'subnet-123',
              securityGroupIds: ['sg-123']
            }),
            count: 1
          },
          { machine: digitalocean.vm({ size: 's-2vcpu-4gb', region: 'nyc3' }), count: 1 }
        ]
      }
    }
  }
  ```

  Existing clusters cannot change `network` in place, including between `ovh.vrack` and `'tailnet'`.
  Tear down and replace the cluster or start a new one instead. Keep control-plane (etcd) nodes
  colocated in one low-latency region and provider as k3s advises. `network: 'tailnet'` has no
  shared L2 network (MetalLB L2 in `k3s/base/core/metallb.yaml` does not span Tailscale), and the
  tailnet is flat because `infra/tailscale.ts` grants allow cross-stage host traffic, so `tailnet`
  does not isolate stages at the network layer.

- **Add bare metal** — order a server in the OVHcloud console with Bring Your Own Image support. On
  `ovh.vrack`, use Vint Hill (`vin`) for `US-EAST-VA-1` or Hillsboro (`hil`) for `US-WEST-OR-1` and
  one enabled single-NIC vRack interface. Put the server's service name in a row such as
  `{ machine: ovh.metal({ serviceName: 'ns1.example.com' }), count: 1 }`. Each dedicated server
  allows `count` at most `1`, with `0` disabling the row. Pulumi rejects duplicate `serviceName`
  ownership across all pools and clusters, including active, retiring, and released slots, so finish
  removing a server before reassigning it.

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

  If an install fails or times out, check the OVHcloud task first. Retrying with `count: 1` can
  reinstall after a late success and reuse the single-use 90-minute Tailscale key, which stops
  cloud-init before k3s if spent or expired. To clean up without reinstalling, set `count: 0` and
  run `pnpm cluster scale dev`, or merge to `main` in production. Pass 1 unprotects any surviving
  vRack attachment and Tailscale key without creating the install resource, and pass 2 removes them.
  Delete hooks skip a missing install, so inspect the host along with any stale Tailscale or
  Kubernetes `Node` entries. Wipe or reinstall the server if a late install succeeded before you
  reuse or terminate it.

- **Add a pool** — add a key under `pools` with its `role`, `machines` (rows of
  `{ machine, count }`), and optional `labels` and `taints` (applied when a node first registers).
  Dedicated database pools pair pool `labels` (`role=db`) and `taints` (`role=db:NoSchedule`) with
  matching `nodeSelector` and `tolerations` on the Postgres, ClickHouse, and Valkey charts.
- **Add a cluster** — add a one-word key in `CLUSTERS` with
  `network: ovh.vrack({ cidr, vlan, region })` (one region, unique VLAN, and a private `/16` outside
  `10.42` and `10.43`) or `network: 'tailnet'`. Each cluster gets its own join token, etcd snapshots
  (`kubernetes/<cluster>/etcd`), and API proxy (`<stage>-<cluster>`).
- **Add a provider** — follow `infra/vps/hetzner.ts` for a `tailnet`-only provider or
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
before merging a node change to `main`). The token must manage Droplets, tags, and firewalls.
Because DigitalOcean token scopes apply across the team and DigitalOcean has no provider deletion
lock, use a dedicated team for production. `Pulumi.yaml` disables the default `digitalocean`
provider, so stacks without DigitalOcean nodes need no token and nodes without the key fail instead
of using ambient credentials. Keep `DigitalOceanApiKey` set until the last DigitalOcean resource is
deleted.

```sh
pulumi config set --secret --stack dev DigitalOceanApiKey
```

Active machines, Tailscale keys, and vRack attachments stay protected in Pulumi. Shared OVHcloud
security groups, Hetzner firewalls, and DigitalOcean tags and firewalls also keep `protect` and
`retainOnDelete` until their last VM retires. Two internal unprotected `pulumi.Stash` records pin
existing assignments and reject `beforeUpdate` even in preview. One record per cluster slot pins the
node's name, pool, machine, role, and network, and one per dedicated server (`provider` and
`physicalId`) pins its node name. Leaving those records unprotected allows cleanup after a partial
deploy while blocking in-place edits or reassignments.

Scaling down or replacing nodes uses counts alone, with no manual unprotect step or flag. In dev,
run `pnpm cluster scale dev`, where normal interactive Pulumi approvals still apply on each pass. In
production, merge to `main` so `deploy-infra.yaml` runs the passes. When removals are needed, the
command runs two internal Pulumi updates automatically.

1. Pass 1 runs any new additions first and leaves existing machines protected if an addition fails
   before provisioning. For slots retiring below the new counts, it clears `protect` and
   `retainOnDelete` on the machines, Tailscale keys, and any vRack attachments, plus shared
   firewalls, tags, or security groups when their last VM retires. It also blocks creates or
   replacements with `beforeCreate` and attaches `beforeDelete` to each retiring machine. Once each
   retiring node finishes updating, pass 1 records its `Release` receipt and exports
   `VpsPendingRetirements`.
2. Pass 2 omits released nodes so Pulumi runs each machine's `beforeDelete` hook before provider
   deletion. Through the cluster API proxy, the hook checks every planned survivor, including both
   existing nodes and replacements. Surviving control-plane nodes must carry both
   `node-role.kubernetes.io/control-plane=true` and `node-role.kubernetes.io/etcd=true`. The hook
   waits up to 15 minutes in parallel for unready survivors, even when the retiring node is
   `NotReady` or absent. Next, it checks K3s `local-path` PVs
   (`local.path.provisioner/selected-node`) and blocks retirement if any remain, even on a
   `NotReady` or absent node. On a `Ready` retiring node only, it cordons
   (`spec.unschedulable=true`), rechecks `local-path` PVs, drains with up to a 15-minute wait for
   PodDisruptionBudgets, rechecks `local-path` PVs, and rechecks planned survivors after drain. The
   post-cordon and post-drain PV checks narrow the scheduling window without eliminating every
   concurrent-provisioning race. The hook then deletes the Kubernetes `Node`, tolerating a missing
   `Node` and removing its etcd member when present, and removes the Tailscale device. Only then
   does Pulumi run provider deletion, removing a VM and its disk or treating a bare metal install
   delete as a no-op before detaching any vRack interface. Because the dedicated server stays
   installed and billed with cluster secrets on disk, wipe or reinstall it after the deploy
   succeeds, and terminate it in the OVHcloud console if you want to stop billing.

The second pass needs `kubectl` and drain permission, meaning a cluster admin on `dev` or the
production `main` deploy job. In production, `deploy-infra.yaml` joins the tailnet once as
`tag:ci-production` before `pulumi up` so the retirement hook (with the `node-drainer` ClusterRole
in `overlays/prod/argocd.yaml`) and the post-deploy External Secrets key sync share that session.

- **Pre-deletion failure** — a refused PV check, unready planned survivor, failed cordon patch,
  failed drain, or unreachable API stops before `Node` and provider deletion with state records
  intact. A post-cordon failure can still leave the node cordoned. Resolve the cause and re-run with
  unchanged counts to finish removal without reusing slot numbers or names.
- **Confirmed releases survive failed updates and count increases** — once pass 1 records a node's
  `Release` receipt, a later failure in that update still leaves earlier releases confirmed. Raising
  `count` allocates a new slot instead of canceling retirement. Fix any blocker and re-run unchanged
  to finish removal, or keep the higher count so the replacement joins while the released node
  retires.
- **Failed-install retry vs cleanup** — if a create fails partway through and leaves a slot record,
  Tailscale key, shared firewall, tag, or vRack attachment without the machine, keeping `count`
  unchanged retries the install. Lowering `count` trims unprovisioned reservations before
  provisioned machines and cleans up leftover resources without creating or reinstalling the
  machine.
- **Tailscale operator moved during drain** — if draining moves the operator and drops the hook
  connection, re-run with unchanged counts once it is back.
- **Tailscale failure inside `beforeDelete`** — happens after Kubernetes `Node` deletion and etcd
  member removal, before provider deletion. Resolve the error or delete the stale device in
  Tailscale, then re-run unchanged.
- **Provider deletion refused after `beforeDelete`** — the Kubernetes `Node` and Tailscale access
  are already gone while Pulumi still tracks the machine, key, and any vRack attachment. Resolve the
  refusal and re-run unchanged.
- **Local-path storage** — K3s `local-path` PVs stay on node-local disk with no automatic transfer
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
  delete those obsolete PV objects only after verified recovery. Before lowering any `count`, check
  the **A dead node** rule for that pool and machine row and recover any dead slot the lower `count`
  would keep first, because lowering `count` retires the highest slots in that row rather than
  targeting a specific host.
- **Control-plane nodes** — add replacement servers first and confirm they are `Ready` with etcd
  before lowering the old row's count so etcd keeps quorum.
- **A dead node** — shrinking removes unfinished reservations first, then the highest slot numbers
  in that machine row. Counts cannot select a particular dead machine. If an offline member is
  selected to stay, retirement blocks until it recovers. Any offline member among the selected
  removals skips cordon and drain once its `local-path` PVs are cleared, as long as etcd keeps
  membership and quorum and planned survivors stay `Ready`. For example, with slots `2`, `3`, and
  `4`, lowering `count` to `2` keeps `3`, so if `3` is down you must recover it first. Lowering
  `count` to `1` selects both `3` and `4` to retire without needing explicit IDs. Retire bare metal
  before the server expires or is terminated, because vRack deploys and refreshes look up each
  configured server and `protect` blocks removing a missing one.
- **A whole cluster or stage** — set every row's `count` to `0` or remove the cluster definition
  from `CLUSTERS`, then run `pnpm cluster scale dev` or merge to `main` in production. Never run
  `pulumi destroy` for this, because it still sees configured servers and the last server cannot
  leave its own etcd cluster. Finish removing all released control-plane servers at zero counts
  before creating a new cluster. With no servers left in a cluster, hooks delete
  `<stage>-<cluster>`, and when no cluster in the stage has a server they also delete devices tagged
  both `tag:k8s` and `tag:<stage>` such as Grafana and ArgoCD.

  > [!WARNING]
  > Total teardown requires setting every row's `count` (including worker rows) to `0` or removing
  > the cluster definition from `CLUSTERS`, because keeping workers with no control-plane servers is
  > rejected. Total teardown skips cluster API access, survivor checks, `local-path` PV checks,
  > cordon, drain, and Kubernetes `Node` deletion, so back up and evacuate any `local-path` data
  > first.

- **After quorum loss** — the API is down so drain cannot run. Stop `k3s` and `k3s-agent` on all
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
  reachable server if needed, reload systemd, start `k3s-agent`, and verify recovery. Before
  lowering any `count`, check the **A dead node** rule for that pool and machine row and recover any
  dead slot the lower `count` would keep first. For example, if slot `4` is the only survivor of
  slots `2`, `3`, and `4`, lowering `count` to `1` would keep dead slot `2` and select survivor `4`
  to retire. In production, treat host recovery as an owner-approved manual exception (exact
  command, target, and effect).

OVHcloud VMs use an explicit security group allowing IPv4 and IPv6 UDP `41641` (plus the private
CIDR on `ovh.vrack`), Hetzner Cloud VMs attach a per-cluster cloud firewall allowing IPv4 and IPv6
UDP `41641`, DigitalOcean Droplets use a per-cluster cloud firewall targeted by a DigitalOcean tag
(inbound IPv4 and IPv6 UDP `41641` with TCP, UDP, and ICMP egress), and AWS EC2 VMs require explicit
`securityGroupIds` and use encrypted root disks with IMDSv2. Pulumi creates the DigitalOcean
firewall before the 30-minute Tailscale key so firewall provisioning does not spend the key's
lifetime. Host nftables accepts nothing new on the public interface except Tailscale's UDP port and
ICMPv6, NodePorts included. The cluster API stays reachable on the private network (on `ovh.vrack`)
and the shared tailnet, and the Tailscale operator (`<stage>-cluster`) is the supported login path.
Workers receive only the K3s agent token, with no server join token, S3 backup keys, Tailscale
operator OAuth secret, or External Secrets AWS key. Control-plane servers add the server join token
and R2 backup keys, and only the bootstrap control-plane server receives the `external-secrets-aws`
and Tailscale operator OAuth keys. Host nftables drops forwarded pod and non-root IPv4 and IPv6
access to cloud instance metadata, while root on `hostNetwork` keeps access because cloud-init runs
as root and host-network root is trusted. Root `hostNetwork` pods (such as the MetalLB speaker on
every node) can read that node's VM user data, including the role-scoped secrets above.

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

- **k3d**: Set via `--k3s-arg "--etcd-expose-metrics@server:*"` in `scripts/cluster/k3d.sh`, with
  `--cluster-init@server:0` so the single server runs etcd instead of SQLite
- **Cloud-init**: Set in `infra/vps/cloud-config.yaml`

Embedded etcd has no pods for kube-prometheus-stack's default `kubeEtcd` service to select, and node
IPs vary across environments and `tailnet`. `k3s/bootstrap/core/kube-prometheus-stack.yaml` enables
`kubeEtcd` for its alerting rules and dashboard, disables `kubeEtcd.service` and
`kubeEtcd.serviceMonitor`, and adds a Prometheus `kube-etcd` scrape job that discovers nodes labeled
`node-role.kubernetes.io/etcd=true` and scrapes `InternalIP:2381`.

Clusters bootstrapped before this change keep an old `HelmChartConfig` (`kube-prometheus-stack` in
`kube-system`) because Argo CD and `pnpm cluster deploy` do not prune deleted resources. The old
override can pin stale static endpoints or duplicate the shared settings. Remove it once (in
production, as an owner-approved manual cleanup with exact command, target, and effect).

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
