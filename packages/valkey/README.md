# Valkey

This implements [Valkey](https://valkey.io/) clusters as a Helm chart.

## Usage

We use the [HelmChart](https://docs.k3s.io/add-ons/helm) kind to install our Valkey cluster:

```yaml
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: <namespace>-valkey-<name>-cluster
  namespace: kube-system # the helm chart controller that k3s uses needs to be in the kube-system namespace
spec:
  chart: oci://${ImageRegistry}/charts/valkey
  version: 0.1.6
  targetNamespace: &namespace <namespace>
  createNamespace: true
  failurePolicy: abort
  plainHTTP: ${IsLocal}
  set:
    namespace: *namespace
    field: string value
```

`${ImageRegistry}`, `${ImageTag}`, and `${IsLocal}` are substituted by `pnpm cluster deploy`, so the
same manifest pulls from `local-registry:5000` locally and `ghcr.io/pandoks` in the cloud. See
[apps/example/kube/valkey.yaml](/apps/example/kube/valkey.yaml) for a full example.

For chart 0.1.6, set both `image` and `cluster.reconcilerImage` as shown below. The default images
predate `apply-config`.

The default values are in [values.yaml](./chart/values.yaml). The common values to set are:

```yaml
spec:
  set:
    name: <name>
    namespace: <namespace>
    image: ${ImageRegistry}/valkey:${ImageTag}
    cluster.reconcilerImage: ${ImageRegistry}/valkey-reconciler:${ImageTag}
    persistence: ~ # No persistence by default (options: rdb,aof | rdb | aof | ~)
    cluster.masters: <number of masters>
    cluster.replicasPerMaster: <number of replicas per master>
    credentials.secret: <secret name>
    credentials.dataKeys.adminPassword: <key for admin password in secret>
    credentials.dataKeys.clientPassword: <key for client password in secret>
```

The chart expects the `valkey-reconciler` ClusterRole from
[k3s/base/core/valkey.yaml](/k3s/base/core/valkey.yaml) and the Prometheus Operator CRDs (for its
`ServiceMonitor`) to already be in the cluster.

To pin Valkey to the dedicated database nodes (label and taint `role=db`), patch the HelmChart in
the shared overlay, since local k3d has no such nodes. Put the patch in the app's
`shared-patch.yaml` and add it to the `patches` in
[k3s/overlays/shared/kustomization.yaml](/k3s/overlays/shared/kustomization.yaml), which `dev` and
`prod` share:

```yaml
# apps/<app>/kube/shared-patch.yaml
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: <namespace>-valkey-<name>-cluster
  namespace: kube-system
spec:
  set:
    nodeSelector.role: db
    tolerations[0].key: role
    tolerations[0].operator: Equal
    tolerations[0].value: db
    tolerations[0].effect: NoSchedule
```

### Scaling

It is recommended to scale up the cluster by adding more masters as reading from replicas is not
standard. Replicas are generally only used for HA and are rarely used for reading. This is because
the cluster auto shards the slots across the masters so the benefits of reading from replicas are
lost when there are many masters. You tend to only need 1-2 replicas per master. Replicas also
usually contain stale data because they're not completely synced with the masters.

Changing `cluster.masters` or `cluster.replicasPerMaster` is handled by the
[reconciler](#reconciler) hooks, which move slots off removed masters and rebalance slots onto new
ones.

### Local Development

The registry and tag are templated, so local patches only need to make the hook jobs fail fast and
stick around for debugging. Put them in the app's `local-patch.yaml`. If you have multiple valkey
clusters, you put all of the patches in the same file:

```yaml
# apps/<app>/kube/local-patch.yaml
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: <namespace>-valkey-<name>-cluster
  namespace: kube-system
spec:
  set:
    hooks.restartPolicy: Never
    hooks.backoffLimit: 0
    hooks.ttlSecondsAfterFinished: 86400 # 24 hours
    hooks.hookDeletePolicy: before-hook-creation
```

Only `hooks.hookDeletePolicy` applies to the `apply-config` Job, which never retries.

_If you haven't already, remember to add all `local-patch.yaml` files to the `patches` in the
[/k3s/overlays/local/kustomization.yaml](/k3s/overlays/local/kustomization.yaml) file._

#### Images & Helm Charts

You'll have to build and push the images and chart at least once before the local k3d cluster can
pull them from the local registry (`localhost:12345` on your machine, `local-registry:5000` inside
the cluster):

```sh
pnpm local:build && pnpm local:push
```

Run the same command from the repo root to do this for every package.

If you make a change to the images or helm template run the build and push commands to make the
changes accessible to the local k3d cluster:

| Command                       | Description                                                           |
| ----------------------------- | --------------------------------------------------------------------- |
| `pnpm local:build:image`      | Builds the valkey docker image locally                                |
| `pnpm local:build:helm`       | Packages the helm chart into a `.tgz` locally                         |
| `pnpm local:build:reconciler` | Builds the valkey reconciler docker image locally                     |
| `pnpm local:build`            | All of the build commands above                                       |
| `pnpm local:push:image`       | Pushes the local valkey image to the local k3d registry               |
| `pnpm local:push:helm`        | Pushes the local helm chart package to the local k3d registry via oci |
| `pnpm local:push:reconciler`  | Pushes the local valkey reconciler image to the local k3d registry    |
| `pnpm local:push`             | All of the push commands above                                        |
| `pnpm test`                   | Runs the reconciler Go tests                                          |

## Reconciler

[reconciler](./reconciler) is a Go CLI that the chart runs as Helm hook jobs to manage the cluster
topology:

| Hook                                                           | Command        | Description                                                                             |
| -------------------------------------------------------------- | -------------- | --------------------------------------------------------------------------------------- |
| `post-install`                                                 | `init`         | Creates the cluster from the initial masters and replicas                               |
| `pre-upgrade`                                                  | `scale-down`   | Moves slots off masters being removed, then removes excess nodes                        |
| `post-upgrade`                                                 | `scale-up`     | Adds new masters and replicas, then rebalances slots across shards                      |
| `pre-upgrade`, `post-install`, `post-upgrade`, `post-rollback` | `apply-config` | Sets `parameters` and `users.acl` on every node, before `scale-down` and after the rest |

The `valkey-<name>-applied` Role and RoleBinding that `apply-config` needs are
[hooks](https://helm.sh/docs/topics/charts_hooks/) themselves, created before every install, upgrade
and rollback, since Helm creates a release's resources only after its pre-upgrade hooks. So are the
`valkey-<name>-metrics` and `valkey-<name>-applied` Secrets, created only before an install or
upgrade that doesn't find them. They stay after `helm uninstall`, except `valkey-<name>-applied`,
which `apply-config` makes the StatefulSet own so it is deleted with it.

## Configuration

There are two configuration files that are used by the valkey cluster: `valkey.conf` and
`users.acl`. They live in [chart/files](./chart/files) and are both templated so that `envsubst` can
be used to inject secrets into the configuration files via env variables; it expands only the
variables they use, so other `$` stay as written. All clusters use the same templated configuration
files via config maps.

The `valkey.conf` file is used to configure the valkey cluster. The `users.acl` file is used to
configure the users that can access the cluster. Passwords can't contain spaces, tabs, carriage
returns or newlines, which `users.acl` can't hold.

### valkey.conf

[valkey.conf](./chart/files/valkey.conf) is used to configure the valkey cluster. Replicas
authenticate to their primary as **admin**. Without `persistence`, a primary that restarts comes
back empty with the same node ID, and its replicas resync to empty. On `SIGTERM` (pod delete,
rollout, drain), a primary first fails over to a replica, but only when the cluster has at least 3
masters (the replica needs votes from a majority of masters, and the stopping one can't vote) and a
replica catches up within `shutdown-timeout` (10s). Replicas turn ready only once synced, so a
rollout, which restarts one pod at a time from the highest ordinal, waits for each restarted replica
before stopping the next pod. It doesn't wait for a replica in a lower-numbered pod than its
primary, so a primary whose replica is still resyncing then restarts empty. Use `persistence` if a
shard's data must survive a restart with no such failover: the default `replicasPerMaster: 0`, fewer
than 3 masters, or a crash or OOM kill.

Nodes reach each other only at the IPs in their `nodes.conf`, so when every pod restarts at once on
new IPs, like after a node outage or `kubectl delete pods`, no node reaches another. Every 5
seconds, each pod's entrypoint looks up the hostname of each peer it sees failing and, if the IP
changed and that node answers `CLUSTER MYID` with the same node ID, runs `CLUSTER MEET` on it, so
the cluster re-forms on its own.

For more information about the configuration options, visit
[valkey.io/topics/configuration](https://valkey.io/topics/valkey.conf/).

### parameters

Settings Valkey can change at runtime, like `maxmemory`, go in `parameters` instead:

```yaml
spec:
  set:
    parameters.maxmemory: 800mb
```

New pods start with them in `valkey.conf`. After every install, upgrade and rollback, the
[reconciler](#reconciler)'s `apply-config` Job sets them on every node in one `CONFIG SET` and
prints what `CONFIG GET` reports, so no pod restarts. It waits up to 5 minutes for nodes that don't
answer yet and fails at once on an error from Valkey, like an invalid value. The render fails for
settings Valkey can't change at runtime, like `cluster-enabled` or `aclfile`, and for ones the chart
sets itself; those belong in `valkey.conf`. It also fails for secrets like `requirepass`, which
would show in the ConfigMap and the Job's logs, and for a setting and its alias together, like
`slave-read-only` next to the default `replica-read-only`. A key removed from `parameters` keeps its
value until its pod restarts. Helm prints a failed Job's logs. By default, the Job stays until the
next run so you can read them with `kubectl logs -n <namespace> job/valkey-<name>-apply-config`.

Before an upgrade, `apply-config` sets the new chart's `parameters` on the old pods, so a setting
only a newer `image` knows needs two upgrades: the image first, then the setting. A rejected value
fails the release, and with `failurePolicy: abort` the HelmChart then stops upgrading it. Fix the
value, then roll back to the last good revision so the next `helm-install` run upgrades again:

```sh
helm rollback -n <namespace> <namespace>-valkey-<name>-cluster
```

Pods restart when their template changes, including changes to `valkey.conf`, `image`,
`persistence`, `resources`, `nodeSelector`, `tolerations` or the Secret name or keys in
`credentials`.

### users.acl

[users.acl](./chart/files/users.acl) is used to configure the users that can access the cluster.

For better security practices, we use multiple users to access the cluster. We have an **admin**
user, a **client** user and a **metrics** user:

| User    | Description                          | Permissions                                      |
| ------- | ------------------------------------ | ------------------------------------------------ |
| admin   | Has full access to the cluster       | All permissions                                  |
| client  | Has read/write access to the cluster | Read, Write, String, Hash, List, Set, Sorted Set |
| metrics | Used by the Prometheus exporter      | Only what the exporter's scrape runs, no keys    |

_The **client** user doesn't have dangerous permissions like `FLUSHALL`, `CONFIG`, etc._

The chart generates the **metrics** password into the `valkey-<name>-metrics` Secret on install and
keeps it on upgrades, so it needs no secret of yours and never rotates with **admin**. The exporter
skips its config metrics, since `CONFIG GET` would show `primaryauth`, the admin password, and its
last-slow-command metrics, since `SLOWLOG GET` shows commands' arguments, like `SET`'s values. The
exporter still runs `SLOWLOG GET` on every scrape, so each node's `acl_access_denied_cmd` (in
`INFO stats`) climbs by one per scrape. An exporter option that runs more commands, like
`check-keys`, needs them added to its `users.acl` line.

The `apply-config` Job also resets each user to its line (`ACL SETUSER <user> reset <rules>`) and
deletes users without one, like `ACL LOAD`, so rule changes and new passwords apply without a
restart, and connections that already logged in stay open. After rotating a leaked password, close
them with `CLIENT KILL USER <user>` on every node. A password changed in the secret reaches the
nodes at the next chart upgrade, since only the Job applies it.

The Job keeps the admin password it last applied in the `valkey-<name>-applied` Secret, which the
chart creates empty. When the secret has a different one, it rotates it before `scale-down` logs in:
on every node it logs in with either password, adds the new one to **admin** and saves it. Then, on
every run, it sets `primaryauth` to the secret's password on every node, only then resets the users
to `users.acl`, which drops the old password, and sets `parameters` last, so a rejected value can't
stop a rotation halfway. It fails if a node accepts neither, like after the Secret is deleted (the
next upgrade recreates it empty) or changed by hand; set its `adminPassword` to the one the nodes
accept. A pod that starts between the secret change and the rotation accepts both passwords and
replicates with the last-applied one. The readiness probe tries both from a secret volume, which the
kubelet refreshes within about a minute, so when the rotation runs sooner, like when Argo applies
the secret and the chart together, pods can turn unready and leave the `valkey-<name>-cluster`
Service until it catches up.

For more information about the permissions, visit
[valkey.io/topics/acl](https://valkey.io/topics/acl/).

#### Permissions Cheat Sheet

| Permission Symbol | Description                                                             |
| ----------------- | ----------------------------------------------------------------------- |
| `on`              | Enables the user                                                        |
| `~<pattern>`      | Key access pattern (`~*` means all keys)                                |
| `&<pattern>`      | Pub/Sub channel pattern (`&*` means all channels)                       |
| `+@<category>`    | Allow command category (`+@all`, `+@read`, `+@write`, etc.)             |
| `-@<category>`    | Deny command category (`-@dangerous` blocks `FLUSHALL`, `CONFIG`, etc.) |
| `+<command>`      | Allow specific command                                                  |
| `-<command>`      | Deny specific command                                                   |
