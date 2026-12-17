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

| Path from the repo root  | What goes here                                                                                                                                   |
| ------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------ |
| `k3s/bootstrap/core/`    | Install controllers every cluster needs, including MetalLB, cert-manager, External Secrets Operator, kube-prometheus-stack and HAProxy ingress.  |
| `k3s/bootstrap/local/`   | Add k3d prerequisites. Currently imports only the shared controllers.                                                                            |
| `k3s/bootstrap/dev/`     | Add dev prerequisites, including the system upgrade CRDs.                                                                                        |
| `k3s/bootstrap/prod/`    | Install Argo CD and the system upgrade CRDs alongside the shared controllers.                                                                    |
| `k3s/base/core/`         | Configure shared resources such as the MetalLB address pool, certificate issuers, cluster roles and Grafana ExternalSecret.                      |
| `k3s/base/apps/`         | Register apps that run in local, dev and prod.                                                                                                   |
| `k3s/base/monitoring/`   | Package Grafana dashboards into a ConfigMap. Put the JSON in `k3s/base/monitoring/dashboards/`.                                                  |
| `k3s/components/images/` | Pin first-party GHCR image digests for dev and prod (Renovate updates `main`; replaced per release on `deploy/production`).                      |
| `k3s/overlays/local/`    | Add k3d settings to the base: fake secret store, Docker address range, local etcd endpoints, and `local-registry:5000/<image>:latest` overrides. |
| `k3s/overlays/shared/`   | Extend the base for dev and prod: `k3s/components/images`, AWS secret store, Tailscale operator, node upgrades, and cloud etcd endpoints.        |
| `k3s/overlays/dev/`      | Set the shared dev cluster's SSM prefix, Tailscale hostnames and tags.                                                                           |
| `k3s/overlays/prod/`     | Set production's SSM prefix, Tailscale hostnames and tags. Configure Argo CD to sync from `deploy/production`.                                   |
| `apps/<app>/kube/`       | Define the app's workloads, services, ingress, databases, ExternalSecrets and optional patches.                                                  |

To add an app, list its manifests in `apps/<app>/kube/kustomization.yaml` and register the directory
once in [k3s/base/apps/kustomization.yaml](base/apps/kustomization.yaml).

Only add a patch when an app setting differs. Keep `local-patch.yaml`, `dev-patch.yaml` or
`prod-patch.yaml` with the app and list it under `patches` in the matching overlay. For example,
[k3s/overlays/prod/kustomization.yaml](overlays/prod/kustomization.yaml) includes
[apps/example/kube/prod-patch.yaml](../apps/example/kube/prod-patch.yaml) to set the ClickHouse
backup bucket to `prod-backups`.

[`pnpm cluster deploy`](../scripts/cluster/README.md) renders manifests with stock Kustomize
(`--load-restrictor LoadRestrictionsNone`) with no script templating. App `HelmChart` manifests use
bare `ghcr.io/pandoks/<image>` names (mapped in
[k3s/base/image-fields.yaml](base/image-fields.yaml)); `k3s/overlays/shared` pins them by digest via
`k3s/components/images`, while `k3s/overlays/local` rewrites them to
`local-registry:5000/<image>:latest` and app `local-patch.yaml` files switch charts to
`oci://local-registry:5000/charts/<chart>` with `plainHTTP: true`.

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
# For prod, check out the latest deploy/production release before bootstrapping (dev deploys from main)
git fetch origin deploy/production
git switch --detach origin/deploy/production

# Connect via tailscale (cluster appears as <stage>-cluster in your tailnet)
tailscale configure kubeconfig <stage>-cluster
kubectl --context <tailscale-context> get pods

# Install base infrastructure (helm charts + CRDs)
./scripts/cluster/main.sh deploy prod --bootstrap

# Deploy overlay (AWS secret store, tailscale operator, system-upgrade controller)
./scripts/cluster/main.sh deploy prod
```

For dev, stay on `main` and use `deploy dev` in both commands, keeping `--bootstrap` on the first.

### ArgoCD (prod)

`bootstrap/prod` installs ArgoCD configured with stock Kustomize
(`kustomize.buildOptions: --load-restrictor LoadRestrictionsNone`), and `overlays/prod/argocd.yaml`
adds the `prod-cluster` Application. ArgoCD reads the public repo anonymously and never sees a
secret. Once the first `deploy prod` creates it, ArgoCD syncs `k3s/overlays/prod` from
`deploy/production`.

On `main` pushes, `pipeline.yaml` diffs against the last released `SOURCE_REVISION` on
`deploy/production` (or selects all inputs on the first release). When `changes.yaml`'s `pulumi`
filter matches, `pipeline.yaml` waits for checks, scans, builds and tests before calling
`deploy-infra.yaml` to apply Pulumi `production` and sync prod's External Secrets access key. Once
all checks, scans, tests, builds, e2e, GHCR publishes, and any `deploy-infra` job pass (including
manifest-only commits), `release` pushes a snapshot commit to `deploy/production` (protected by a
deploy-key ruleset from `infra/github.ts`, using `PRODUCTION_DEPLOY_KEY` in the `main`-only
`production` environment). It writes `SOURCE_REVISION`, replaces first-party image digests in
[k3s/components/images/kustomization.yaml](components/images/kustomization.yaml), and sets
first-party charts to `0.0.0-ci.<run>.<attempt>`, reusing previous release pins for unchanged
inputs. A retry uses the latest successful upload for each image and chart in that run.
`wait-for-argocd` then triggers a hard refresh on `prod-cluster` and fails unless prod becomes
Synced and Healthy at that release within 10 minutes.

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
k3s/overlays/local/prom-etcd-config.yaml       → HelmChartConfig with k3d control plane IPs (172.30.0.4-6)
k3s/overlays/shared/prom-etcd-config.yaml      → HelmChartConfig with Hetzner IPs (10.0.1.10+)
k3s/base/core/monitoring.yaml                  → Grafana Service and ExternalSecret
k3s/overlays/<stage>/<stage>-patch.yaml        → Tailscale access to <stage>-grafana (dev and prod)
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
