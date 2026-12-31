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

Pulumi provisions dev and prod nodes from independent stage blocks in `CLUSTERS`
(`infra/vps/vps.ts`), and `infra/vps/cloud-config.yaml` installs k3s and Tailscale. Clusters default
to a routed private network (`network: { cidr }`) across OVHcloud, Hetzner Cloud, AWS EC2, and
DigitalOcean, with legacy `network: 'tailnet'` and standalone `ovh.vrack` still supported. Empty
clusters create no resources, and `CLUSTERS` ships with independent dev and prod counts at `0`
(`10.64.0.0/12` in prod and `10.80.0.0/12` in dev). On `dev`, slot `2` in the `control-plane` pool
of `cluster` is `dev-cluster-control-plane-2` (hostname, Kubernetes node, Tailscale device), using a
private IP in its site CIDR (such as `10.80.1.2` on `10.80.0.0/16`), `<prefix>.1.2` on standalone
`ovh.vrack`, or its `tailscale ip -4` address on `'tailnet'`.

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

- **Add, scale, or start nodes** — set `{ machine, site, count }` rows under `pools` on routed
  networks (`{ machine, count }` on `'tailnet'` or standalone `ovh.vrack`), with `count: 0` to
  disable a row. Pulumi reads existing slots and `Release` receipts from `pulumi stack export`
  (secrets stay encrypted). Growth picks the lowest free slots from 2 to 99 (98-node limit per
  cluster), and active, retiring, and released slots stay reserved until deletion finishes. On
  `ovh.vrack` and `hetzner.network`, slots set `.1.<slot>` (MetalLB owns `.100-.200` on standalone
  vRack). On EC2 and DigitalOcean the VPC assigns private IPs, and on `'tailnet'` Tailscale assigns
  IPs independently. Shrinking trims unfinished reservations first, then retires the highest slots
  in that row (counts cannot target an individual host). Node identities stay bound to their slot
  regardless of row order, and duplicate rows are rejected only when the same machine and site
  repeat in one pool (same machine on `'tailnet'` or standalone `ovh.vrack`). On a new cluster,
  Pulumi auto-bootstraps the lowest control-plane slot. It never auto-bootstraps while any
  provisioned server exists, and blocks a fresh bootstrap until all released servers finish removal
  at zero counts.
- **Change hardware or mix providers** — add a new row and verify the new hosts before lowering the
  old row's `count` to `0`. On routed networks and `'tailnet'`, WireGuard can lag `Ready`, so test
  pod-to-pod traffic from a surviving host to a ready pod on the new host first. Editing machine,
  site CIDR, pool role, or pool name in place retires affected slots and creates replacements in the
  same deploy with no pause for that check.

  In routed mode, reserve one private IPv4 range for the cluster (`network: { cidr }`) and a
  non-overlapping range inside it for each site. Reuse a site across rows to put machines on the
  same private network. Keep the range clear of the K3s pod and service networks (`10.42.0.0/15`)
  and every other routed cluster on the tailnet. Pulumi checks overlap within the current stack.

  - Within one site, hosts use the provider's private network.
  - Between sites with a private interconnect, set reciprocal `links: [{ cidr, via }]`. Each `cidr`
    identifies the remote site. Each `via` must be an existing local gateway reachable from all
    participating subnets. Pulumi configures host routes. You supply the circuit and upstream
    routes. A missing private path stops traffic to that site.
  - All other sites communicate over Tailscale. Each node advertises only its own private IPv4
    address (`/32`). Pulumi verifies the device's name, hostname, authorization and tags before
    approving that route.

  Use Ubuntu with `systemd-networkd` and kernel WireGuard. Cloud-init manages policy routing and
  enables `tailscale up --accept-routes`. Flannel uses the interface's first global IPv4 address,
  which must be the only address in the site range on the host. Its `wireguard-native` backend uses
  Tailscale's 1280-byte MTU, leaving a 1200-byte pod MTU. On first boot, a joining node checks the
  server's hostname and tags (`tag:control-plane` and `tag:<stage>`) with `tailscale whois`. It
  fetches `/cacerts` through that peer to pin the cluster CA and joins through the peer's approved
  private IP. Established private paths keep working during a Tailscale outage.

  Omit `site` for `network: 'tailnet'` (Flannel WireGuard over `tailscale0`) or standalone
  `network: ovh.vrack({ cidr, vlan, region })` (OVHcloud-only VXLAN on one private `/16` without
  `links`).

  - `ovh.vm({ flavor, region })` (`region` required on `'tailnet'`, rejected on `ovh.vrack`) and
    `ovh.metal({ serviceName })`
  - `ovh.vrack({ cidr, vlan, region, networkId, subnetId, links })` (`/16` CIDR, VLAN `1`–`4000`,
    optional existing `networkId` and `subnetId` passed together in routed or standalone mode to
    reuse an existing OVHcloud private network and configure static `/16` VM addressing instead of
    DHCP, and optional `links` in routed mode only)
  - `hetzner.vm({ serverType, location })` and
    `hetzner.network({ cidr, networkZone, networkId, links })` (`/16` CIDR, `location` in
    `networkZone`, optional existing numeric `networkId` required when `links` is set)
  - `ec2.vm({ instanceType, ami, subnetId, securityGroupIds })` and
    `ec2.vpc({ cidr, vpcId, links })` (Ubuntu AMI, existing VPC matching `cidr` or default VPC when
    `vpcId` is omitted, `subnetId` in that VPC and `cidr` with a `local` route and internet egress,
    and non-empty `securityGroupIds` permitting public IPv4/IPv6 UDP `41641`, outbound egress, and
    on routed sites UDP `51820` plus TCP `2379-2381`, `6443`, `9100`, `10250`, `30080`, `30443` from
    the native site and any linked CIDRs)
  - `digitalocean.vm({ size, region })` and `digitalocean.vpc({ cidr, vpcUuid, links })` (Ubuntu
    24.04 Droplet, existing VPC matching `cidr` in `region` or the region's default VPC when
    `vpcUuid` is omitted, and optional `links`)

  ```ts
  const ovhSite = ovh.vrack({
    cidr: '10.64.0.0/16',
    vlan: 10,
    region: 'US-WEST-OR-1',
    networkId: '00000000-0000-4000-8000-000000000001',
    subnetId: '00000000-0000-4000-8000-000000000002',
    links: [{ cidr: '10.65.0.0/16', via: '10.64.0.1' }]
  });

  const hetznerSite = hetzner.network({
    cidr: '10.65.0.0/16',
    networkZone: 'eu-central',
    networkId: 12345,
    links: [{ cidr: '10.64.0.0/16', via: '10.65.0.1' }]
  });

  const ec2Site = ec2.vpc({ cidr: '10.66.0.0/16', vpcId: 'vpc-123' });
  const doSite = digitalocean.vpc({
    cidr: '10.67.0.0/20',
    vpcUuid: '00000000-0000-4000-8000-000000000003'
  });

  const CLUSTERS: Record<string, Cluster<Provider>> = {
    cluster: {
      network: { cidr: '10.64.0.0/12' },
      pools: {
        'control-plane': {
          role: 'control-plane',
          machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), site: ovhSite, count: 3 }]
        },
        worker: {
          role: 'worker',
          machines: [
            {
              machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }),
              site: hetznerSite,
              count: 2
            },
            {
              machine: ec2.vm({
                instanceType: 't3.medium',
                ami: 'ami-0123456789abcdef0',
                subnetId: 'subnet-123',
                securityGroupIds: ['sg-123']
              }),
              site: ec2Site,
              count: 1
            },
            {
              machine: digitalocean.vm({ size: 's-2vcpu-4gb', region: 'nyc3' }),
              site: doSite,
              count: 1
            }
          ]
        }
      }
    }
  };
  ```

  Existing clusters cannot change `network` in place. Every row sharing a `site.cidr` must use the
  exact same `site` definition, and an occupied site CIDR rejects edits to its `site` settings or
  `links` (including its security-group, firewall, and host link rules) until all nodes on that site
  are removed. Change a cluster's network only by draining to zero counts or starting a new cluster
  key. K3s does not support embedded etcd in
  [distributed multicloud deployments](https://docs.k3s.io/networking/distributed-multicloud), so
  keep all embedded-etcd `control-plane` servers colocated on one low-latency private network (one
  site). Workers may span sites and providers, though losing the servers' provider still loses etcd
  quorum.

  Keep public UDP `41641` reachable between hosts (`tailscale status` verifies direct links). Host
  nftables blocks Tailscale UDP over `flannel-wg`, drops misrouted local/linked/cluster traffic in
  `forward` and `output`, and policy rules block Tailscale-marked traffic to `10.42.0.0/16`. Routed
  networks and `'tailnet'` have no shared L2 across sites (MetalLB L2 in
  `k3s/base/core/metallb.yaml` does not span sites or Tailscale), and `infra/tailscale.ts` grants a
  flat tailnet, so Tailscale does not isolate stages at the network layer.

- **Add bare metal** — order an OVHcloud server with Bring Your Own Image support. On `ovh.vrack`
  (standalone or routed site), use Vint Hill (`vin`) for `US-EAST-VA-1` or Hillsboro (`hil`) for
  `US-WEST-OR-1` and one enabled single-NIC vRack interface. Add
  `{ machine: ovh.metal({ serviceName: 'ns1.example.com' }), site: ovhSite, count: 1 }` (omit `site`
  on standalone `ovh.vrack` or `'tailnet'`). Each dedicated server allows `count` at most `1`, and
  duplicate `serviceName` ownership is rejected across all pools and clusters (including active,
  retiring, and released slots) until removal finishes.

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

  Check the OVHcloud task before retrying a failed or timed-out install. If it completed late,
  retrying with `count: 1` can wipe the server again. To clean up without reinstalling, set
  `count: 0` and run `pnpm cluster scale dev`, or merge to `main` in production. Pass 1 unprotects
  any surviving vRack attachment and Tailscale key without creating the install resource, and pass 2
  removes them. Delete hooks skip a missing install, so inspect the host along with any stale
  Tailscale or Kubernetes `Node` entries. Wipe or reinstall the server if a late install succeeded
  before you reuse or terminate it. After cleanup finishes and you have checked the host, setting
  `count: 1` again gives a fresh reservation and key.

- **Add a pool** — add a key under `pools` with its `role`, `machines` (rows of
  `{ machine, count }`), and optional `labels` and `taints` (applied when a node first registers).
  Dedicated database pools pair pool `labels` (`role=db`) and `taints` (`role=db:NoSchedule`) with
  matching `nodeSelector` and `tolerations` on the Postgres, ClickHouse, and Valkey charts.
- **Add a cluster** — add a one-word key in `CLUSTERS` with `network: { cidr }` (private IPv4
  outside `10.42.0.0/15`, distinct across all stacks on the shared tailnet), standalone
  `ovh.vrack({ cidr, vlan, region })` (unique VLAN, `/16` outside `10.42`/`10.43`), or
  `network: 'tailnet'`. Each cluster gets its own join token, etcd snapshots
  (`kubernetes/<cluster>/etcd`), and API proxy (`<stage>-<cluster>`).
- **Add a provider** — follow `infra/vps/hetzner.ts` for a routed and `'tailnet'` provider (export a
  site helper and return `{ machine, privateIp }` in routed mode) or `infra/vps/ovh.ts` if it also
  implements `createNetwork`. Register it in `infra/vps/vps.ts`, `infra/providers.ts`,
  `infra/secrets.ts`, `Pulumi.yaml` (`pulumi:disable-default-providers`), and `infra/tailscale.ts`
  (`tagOwners` and SSH rule).

For routed clusters, add `devices:routes` and device read access (`devices:core:read` or
`devices:core`) to Pulumi’s existing Tailscale OAuth permissions. Hosts never receive those
credentials. Hetzner tokens need server, firewall, and network access. For EC2, provide a VPC,
subnets with a local route and outbound egress, and security groups.

Every OVHcloud VM needs `OvhCloudProjectId` and permission to manage security groups. For
`ovh.vrack`, attach the project to a vRack and grant private network and subnet permissions. To
reuse a network, allow listing project networks and reading its subnet. Use the private network UUID
for `networkId` (the `pn-...` identifier names the enclosing vRack). Only OVHcloud bare metal on
plain `'tailnet'` can omit the OVHcloud project. For production, only the owner sets
`OvhCloudProjectId` on `production` before merging a node change to `main`.

```sh
pulumi config set --stack dev OvhCloudProjectId <project-id>
```

Before a stack's first DigitalOcean node, ensure `main` has deployed `tag:digitalocean` in the
Tailscale ACL and set `DigitalOceanApiKey` (for production, only the owner sets it on `production`
before merging). The token must manage Droplets, tags, and firewalls, and read VPCs for routed
`digitalocean.vpc` sites. Use a dedicated team for production because DigitalOcean token scopes are
team-wide and DigitalOcean has no provider deletion lock. `DigitalOceanApiKey` is optional (the
explicit provider is created only when set, and `Pulumi.yaml` disables the default provider so
ambient credentials are never used). Keep it set until the last DigitalOcean resource is deleted.

```sh
pulumi config set --secret --stack dev DigitalOceanApiKey
```

Active machines, Tailscale keys, vRack attachments, Pulumi-created OVHcloud private networks and
subnets, shared OVHcloud security groups, Hetzner firewalls, Pulumi-created Hetzner networks and
subnets, and DigitalOcean tags and firewalls keep `protect` and `retainOnDelete` until their last
active node retires (see below for interrupted creates). Routed `DeviceSubnetRoutes` stay
unprotected with `retainOnDelete` so retiring nodes keep their `/32` routes through drain until
`beforeDelete` deletes the Tailscale device. Pulumi keeps separate `Stash` records for slot
assignments (node name, machine, site, role and network), dedicated hardware ownership, and each
routed node's device ID and private address. A refresh can forget a deleted device's route. The
independent record prevents another device with the same name from inheriting the approval on retry.
These records reject updates even in preview and stay unprotected for cleanup after a partial
deploy.

To scale down or replace nodes, edit `CLUSTERS`. In dev, `pnpm cluster scale dev` prompts for Pulumi
approval on each pass. In production, merging to `main` runs both passes automatically when removals
are pending. There is no approval between passes.

To retry, run `pnpm cluster scale dev` again in dev. In production, the owner can start a fresh
`deploy-infra.yaml` run on the current `main`. Never retry an older workflow run. It deploys its
original commit, whose lower counts could delete newer nodes. A blocked retirement also stops later
production Pulumi deploys before the External Secrets key sync and Argo refresh.

1. Pass 1 provisions any additions first (leaving existing machines protected if an addition fails).
   For each retiring slot, it clears `protect` and `retainOnDelete` on machines, Tailscale keys, and
   vRack attachments, plus shared firewalls, tags, security groups, and Pulumi-created OVHcloud or
   Hetzner networks and subnets when their last active node retires. It blocks creates/replacements
   with `beforeCreate`, attaches `beforeDelete` to retiring machines, records `Release` receipts
   once updates finish, and exports `VpsPendingRetirements`.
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
- **A release cannot be canceled** — once pass 1 records a node's `Release` receipt, retirement is
  irreversible. The next full `pulumi up` of that stack from any entry point, including a plain
  `pulumi up --stack dev`, `pnpm cluster scale dev`, or a `main` deploy in production, drains and
  removes the node, deleting a VM and its local disk or detaching bare metal from the cluster. A
  failed or aborted update still leaves every earlier confirmed `Release` receipt in state, and
  raising `count` again allocates a new slot and name instead of keeping the released node. Fix any
  blocker and re-run unchanged to finish removal, or keep the higher count so the replacement joins
  while the released node retires.
- **Failed-install retry vs cleanup** — Check the OVHcloud task first for bare metal. Keep `count`
  unchanged to retry, or lower it to clean up the unfinished reservation without creating the
  machine. If Pulumi has a key but no machine in state, a refreshed retry temporarily unprotects
  just that key and replaces it if invalid. The next update that sees the machine in state protects
  the key again. Without refresh, `pulumi up` can reuse an expired key (30 minutes for VMs, 90 for
  bare metal).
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
  **A dead node** for that pool and machine row so you do not keep a dead slot.
- **Control-plane nodes** — add replacement servers first and confirm they are `Ready` with etcd
  before lowering the old row's count so etcd keeps quorum.
- **A dead node** — a planned survivor that is offline blocks retirement. With provisioned slots
  `2`, `3`, and `4` in one row, lowering `count` to `2` keeps `2` and `3`. If `2` is dead, even
  lowering the count to `1` keeps it. Recover it or replace the whole row. If etcd has lost quorum,
  restore quorum first. Add a distinct machine row or a new pool for the same VM type. Use different
  hardware for each dedicated server. Verify new nodes are `Ready` and new servers are voting etcd
  members. Check cross-node pod traffic on routed networks and `tailnet`. Move or recover local data
  and clear the old row’s `local-path` PVs first. Once the replacements can carry the workload, set
  the old row's `count` to `0`. This retires every old slot, including healthy ones. Offline nodes
  selected for removal skip drain. Retire bare metal before the server expires or is terminated. On
  `ovh.vrack`, every deploy looks up the dedicated server whenever a vRack attachment is registered,
  even for a retiring node (including the `count: 0` pass that would clear `protect`), so a missing
  server can block deploy.
- **A whole cluster or stage** — set every row's `count` to `0` or remove the cluster definition
  from `CLUSTERS`, then run `pnpm cluster scale dev` or merge to `main` in production. Never run
  `pulumi destroy` for this, because it still sees configured servers and the last server cannot
  leave its own etcd cluster. With no servers left in a cluster, hooks delete `<stage>-<cluster>`,
  and when no cluster in the stage has a server they also delete devices tagged both `tag:k8s` and
  `tag:<stage>` such as Grafana and ArgoCD.

  > [!WARNING]
  > Total teardown requires setting every row's `count` (including worker rows) to `0` or removing
  > the cluster definition from `CLUSTERS`, because keeping workers with no control-plane servers is
  > rejected. Total teardown skips cluster API access, survivor checks, `local-path` PV checks,
  > cordon, drain, and Kubernetes `Node` deletion, so back up and evacuate any `local-path` data
  > first.

- **After quorum loss** — the API is down so drain cannot run. Stop `k3s` and `k3s-agent` on all
  surviving nodes first. On one surviving server, export both `K3S_TOKEN` and `K3S_AGENT_TOKEN` from
  `k3s.service.env` for the reset, even without a snapshot. Run `k3s server --cluster-reset` once
  with the node's `--node-ip`, `--advertise-address`, and `--tls-san` from `k3s.service`. Omit
  `--server`, which prevents reset. For a snapshot restore, use the original server token and
  `--cluster-reset-restore-path` with the local path or the snapshot name and S3 settings. On a
  fresh host, `--token-file` alone fails the restore. Start `k3s` normally
  ([k3s etcd-snapshot docs](https://docs.k3s.io/cli/etcd-snapshot)). On each other surviving server,
  back up then move aside or remove `/var/lib/rancher/k3s/server/db/`, set
  `--server=https://<reset-server-ip>:6443` in `k3s.service` (replacing `--cluster-init` or a dead
  server), reload systemd, and start `k3s`. Point stopped workers' `k3s-agent.service` at a
  reachable server if needed, reload systemd, start `k3s-agent`, and verify recovery. Before
  lowering any `count`, check **A dead node** for that pool and machine row. For example, if slot
  `4` is the only survivor of slots `2`, `3`, and `4`, lowering `count` to `1` would keep dead slot
  `2` and select survivor `4` to retire, so recover the dead lower slots first or replace the row
  with a distinct replacement row, verify its servers, then set the old row's `count` to `0`. In
  production, treat host recovery as an owner-approved manual exception (exact command, target, and
  effect).

All provider firewalls and host nftables permit incoming public IPv4 and IPv6 UDP `41641` for
Tailscale. OVHcloud VMs use an explicit security group adding native site and linked CIDRs on
`ovh.vrack` (bare metal uses host nftables). Hetzner Cloud VMs use a per-cluster cloud firewall for
UDP `41641` while host nftables filters private traffic. DigitalOcean Droplets use a per-site cloud
firewall targeted by a DigitalOcean tag (per-cluster on `'tailnet'`) allowing public IPv4/IPv6 UDP
`41641`, outbound TCP/UDP/ICMP, and on routed sites UDP `51820` plus TCP `2379-2381`, `6443`,
`9100`, `10250`, `30080`, `30443` only from native site and linked CIDRs (created before the
30-minute Tailscale key). AWS EC2 VMs require explicit `securityGroupIds` (public IPv4/IPv6 UDP
`41641`, outbound egress, and on routed sites UDP `51820` plus TCP `2379-2381`, `6443`, `9100`,
`10250`, `30080`, `30443` from native site and linked CIDRs) with encrypted root disks and IMDSv2.
Host nftables accepts nothing new on the public interface except UDP `41641` and ICMPv6 (NodePorts
included), restricts routed private-interface ingress to native site and linked CIDRs, and drops
forwarded pod and non-root IPv4/IPv6 access to cloud instance metadata. The cluster API stays
reachable on private networks and the shared tailnet (`<stage>-cluster` is the supported login
path). Workers get only the K3s agent token. Control-plane servers add the server token and R2
backup keys. Only the bootstrap server gets `external-secrets-aws` and Tailscale operator OAuth
keys. Root `hostNetwork` pods (such as the MetalLB speaker) can read that node's VM user data,
including its role-scoped secrets.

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
