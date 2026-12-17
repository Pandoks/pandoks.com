# Cluster CLI

This directory contains the shell-based CLI used for managing local k3d clusters, shared
dependencies, and Kubernetes resources during development. All commands are POSIX-compliant `sh`
scripts—no Bash-specific features are required.

## Entry Point

```sh
./scripts/cluster/main.sh <command> [subcommand] [options]
```

Use `help`, `--help`, or `-h` at the top level or with `k3d`, `k3d deps`, or `deploy` to view
detailed options. Package scripts in `package.json` are wired directly to
`./scripts/cluster/main.sh`, so you can invoke everything via `pnpm` as well.

## Top-Level Commands

| Command  | Description                                       |
| -------- | ------------------------------------------------- |
| `k3d`    | Manage the local k3d cluster and dependencies.    |
| `deploy` | Deploy environment overlay (local, dev, or prod). |

## k3d Subcommands

```sh
./scripts/cluster/main.sh k3d <subcommand>
```

| Subcommand | Description                                           |
| ---------- | ----------------------------------------------------- |
| `up`       | Create `local-cluster` on pandoks-net.                |
| `down`     | Delete the cluster if it exists.                      |
| `start`    | Start an existing cluster.                            |
| `stop`     | Stop the running cluster.                             |
| `restart`  | Stop and start the cluster sequentially.              |
| `deps`     | Manage Docker Compose dependencies (up/down/restart). |

## deploy

`deploy` applies environment-specific kustomize paths to the cluster:

```sh
./scripts/cluster/main.sh deploy <local|dev|prod> [--bootstrap] [--dry-run] [--kubeconfig <PATH>] [--quiet]
```

Without `--bootstrap`, deploys the **overlay** at `k3s/overlays/<env>`. With `--bootstrap`, deploys
the **bootstrap layer** at `k3s/bootstrap/<env>` instead (helm charts, CRDs, base resources). The
two are separate kustomize paths — to deploy a fresh cluster end-to-end, run
`deploy <env> --bootstrap` first, then `deploy <env>` again without the flag.

| Environment | Description                                                                            |
| ----------- | -------------------------------------------------------------------------------------- |
| `local`     | Local k3d cluster with images (`:latest`) and charts from `local-registry:5000`.       |
| `dev`       | Dev cloud cluster with pinned GHCR images (`k3s/components/images`) and charts.        |
| `prod`      | Production cloud cluster with pinned GHCR images (`k3s/components/images`) and charts. |

| Option         | Description                                                                  |
| -------------- | ---------------------------------------------------------------------------- |
| `--bootstrap`  | Apply `k3s/bootstrap/<env>` (helm charts + CRD providers) and wait for CRDs. |
| `--dry-run`    | Render manifests with Kustomize without applying.                            |
| `--kubeconfig` | Kubeconfig file for kubectl operations.                                      |
| `--quiet`/`-q` | Suppress status messages; with `--dry-run`, output only YAML.                |

You will be prompted to confirm the destination kubectl context before anything is applied (unless
using `--dry-run`).

`deploy` renders manifests directly with `kustomize build --load-restrictor LoadRestrictionsNone`
and applies them with server-side apply — there is no script templating, and it reads no Pulumi
stack or AWS since External Secrets Operator syncs every secret
([k3s/README.md](../../k3s/README.md#secrets)). Dev and prod pull digest pins from
`k3s/components/images/kustomization.yaml` (via `k3s/overlays/shared`), while `k3s/overlays/local`
overrides images to `local-registry:5000/<image>:latest` and app `local-patch.yaml` files switch
charts to `oci://local-registry:5000/charts/<chart>`.

## Examples

### Local k3d Cluster

```sh
# Start dependencies and create the k3d cluster
./scripts/cluster/main.sh k3d deps up
./scripts/cluster/main.sh k3d up

# Build and push images/charts to the local registry
pnpm local:build && pnpm local:push

# Deploy in two steps: bootstrap (helm charts + CRDs), then overlay
./scripts/cluster/main.sh deploy local --bootstrap
./scripts/cluster/main.sh deploy local

# Tear down everything, local S3 data included
./scripts/cluster/main.sh k3d down
./scripts/cluster/main.sh k3d deps destroy
```

### Cloud Cluster (Hetzner via Tailscale)

```sh
# Check out the latest deploy/production release before bootstrapping (dev deploys from main)
git fetch origin deploy/production
git switch --detach origin/deploy/production

# Switch to the prod cluster context in your tailnet
tailscale configure kubeconfig prod-cluster

# Two-step deploy on a fresh cluster
./scripts/cluster/main.sh deploy prod --bootstrap
./scripts/cluster/main.sh deploy prod

# Re-apply just the overlay (no bootstrap) on subsequent deploys
./scripts/cluster/main.sh deploy prod
```

For dev, stay on `main`, connect to `dev-cluster`, and use `deploy dev` in both steps, keeping
`--bootstrap` on the first.

The first prod overlay deploy creates the `prod-cluster` ArgoCD Application, which then keeps prod
in sync with `k3s/overlays/prod` on `deploy/production` (`pipeline.yaml` publishes each `main`
release to `deploy/production`, triggers a hard refresh, and waits for prod to be Synced and
Healthy).

### Preview Without Applying

```sh
./scripts/cluster/main.sh deploy prod --dry-run
./scripts/cluster/main.sh deploy prod --bootstrap --dry-run
```

---

If you add new commands or options, update `usage.sh` so help output stays accurate, and document
anything notable here for future contributors.
