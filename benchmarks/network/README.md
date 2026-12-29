# Network Benchmark

Compares six network setups for this repo's K3s stack on throwaway three-node k3d clusters.
[REPORT.md](./REPORT.md) has the findings, the comparison with the deployment, and the limits.

The published study ran twice, once with each version of the
[example app](../../apps/example/kube/example.yaml).

- **First study.** Code from
  [`65be5765`](https://github.com/Pandoks/pandoks.com/tree/65be57659f9890f0b5e0652ceb0a1af484ed3ba0/benchmarks/network)
  with the
  [original app](https://github.com/Pandoks/pandoks.com/blob/c01054b81fed911bca126e48b1eed9bdb29cde65/apps/example/kube/example.yaml).
- **Second study.** Code from
  [`85e58bcc`](https://github.com/Pandoks/pandoks.com/tree/85e58bcc98830fa1f2b0205fa5cc48f755a30e2a/benchmarks/network)
  with the
  [updated app](https://github.com/Pandoks/pandoks.com/blob/85e58bcc98830fa1f2b0205fa5cc48f755a30e2a/apps/example/kube/example.yaml),
  which adds an init container and a 5-second `preStop` sleep. The data files call it `initialized`.

| Records                                                                                                                                                    | What they hold                                                                                                 |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| [raw.jsonl](./results/raw.jsonl), [summary.csv](./results/summary.csv), [idle.jsonl](./results/idle.jsonl)                                                 | First study with one record per cluster, one summary row per workload, metric and arm, and host CPU while idle |
| [initialized/raw.jsonl](./results/initialized/raw.jsonl), [summary.csv](./results/initialized/summary.csv), [idle.jsonl](./results/initialized/idle.jsonl) | The same three files for the second study                                                                      |
| [pairs-original.jsonl](./results/initialized/pairs-original.jsonl), [pairs-initialized.jsonl](./results/initialized/pairs-initialized.jsonl)               | Six pairs of `baseline` clusters that ran the two app versions back to back                                    |
| [fixed.jsonl](./results/initialized/fixed.jsonl)                                                                                                           | Six `baseline` clusters that switched between the two app versions while running                               |
| [rollouts.json](./results/initialized/rollouts.json)                                                                                                       | Requests during rolling updates, restarts, and pod deletions                                                   |
| [policy-control.json](./results/policy-control.json)                                                                                                       | A negative control where the policy check fails because nothing enforces the policy                            |

## Before you start

- Use a Linux host with cgroup v2, a local Docker daemon with the containerd image store, Buildx and
  privileged containers. The runs were tested with Docker 29.8.1. The scripts read the host's
  `/proc` and `/sys/fs/cgroup`, so Docker Desktop and remote Docker contexts do not work.
- Install `openssl` and `mpstat` (`sysstat`) on the host, then run `mise install` for the pinned CLI
  tools.
- Allow outbound access to the image registries, GitHub, the Helm chart repositories, and DNS at
  `1.1.1.1`. Each cluster still pulls the PgDog, HAProxy Ingress and CoreDNS images and the Helm
  charts, so registry rate limits apply. Other pinned images are saved once per command.
- Keep the host idle. Builds and other clusters distort the timings.
- Run with a `022` umask, including when you extract copies of the repository below. The relay runs
  as a non-root user (`10001:10001`) and must read `ingress.cfg` and the public origin certificate.
  Directories from `mktemp -d` stay private either way, and each sample directory is mode `0700`
  with a `0600` kubeconfig.
- Leave `KUBECONFIG` unset or pointed away from any live cluster. [cluster.py](./cluster.py) uses a
  private kubeconfig inside the sample directory, and [k3d.yaml](./k3d.yaml) turns off default
  kubeconfig updates and context switches.
- Check the six host kernel settings below and stop if any differs. K3s runs with
  `--protect-kernel-defaults`, whose
  [kubelet check](https://github.com/k3s-io/kubernetes/blob/v1.36.5-k3s1/pkg/kubelet/cm/container_manager_linux.go#L481-L512)
  refuses to start on other
  [values](https://github.com/k3s-io/kubernetes/blob/v1.36.5-k3s1/staging/src/k8s.io/component-helpers/node/util/sysctl/sysctl.go#L48-L64)
  and leaves these six alone. `--kube-proxy-arg=conntrack-max-per-core=0` does the same for the
  connection tracking limit. Nodes share the host's kernel, so keep both flags.

| Setting                     | Required value |
| --------------------------- | -------------: |
| `vm.overcommit_memory`      |              1 |
| `vm.panic_on_oom`           |              0 |
| `kernel.panic`              |             10 |
| `kernel.panic_on_oops`      |              1 |
| `kernel.keys.root_maxkeys`  |        1000000 |
| `kernel.keys.root_maxbytes` |       25000000 |

```sh
sysctl vm.overcommit_memory vm.panic_on_oom kernel.panic kernel.panic_on_oops \
  kernel.keys.root_maxkeys kernel.keys.root_maxbytes
```

> [!WARNING]
> The YAML files here are inputs for `run.py` and `controls.py`. Never apply them yourself, because
> `kubectl` would send them to whatever cluster your current context points at.

## Run it

Run every command from the repository root. Build the tools image once and keep it for all six
rounds, since aggregation rejects records made with different images. The build uses a temporary
builder and replaces any local image tagged `pandoks-netbench-tools:local`.

```sh
(
  set -eu
  builder=$(docker buildx create --driver docker-container)
  trap 'docker buildx rm "$builder"' EXIT
  docker buildx build --builder "$builder" --load \
    --tag pandoks-netbench-tools:local \
    benchmarks/network
)
```

Record five minutes of idle host CPU after the build and before the first cluster. This writes 60
samples in UTC without hostnames or process names.

```sh
out=$(mktemp -d /var/tmp/pandoks-network.XXXXXXXX)
echo "$out"
(
  umask 077
  LC_ALL=C S_TIME_FORMAT=ISO TZ=UTC mpstat -o JSON 5 60 \
    | mise exec -- jq -c '.sysstat.hosts[0] | .date as $day | .statistics[] | {utc: ($day + "T" + .timestamp + "Z")} + ."cpu-load"[0]' \
    >"$out/idle.jsonl"
)
```

Run all 36 clusters, then aggregate. Clusters run one at a time in the foreground and take 6 to 7.5
minutes each, so plan about four hours and use `tmux` on a remote host.

```sh
mise exec -- python3 benchmarks/network/run.py "$out"
mise exec -- python3 benchmarks/network/aggregate.py "$out/raw.jsonl"
```

The last command writes `$out/summary.csv`. To split the work, keep the same `$out` and pass
`--round <1..6>` for one round, or `--round <1..6> --variant <arm>` for one cluster. Follow the
order under `SCHEDULE` in [run.py](./run.py). Once all 36 `trial-<round>-<arm>.jsonl` files exist,
the last run writes `raw.jsonl` in schedule order.

To stop, press Ctrl-C once and wait for cleanup. Closing the terminal skips it. To resume, move all
`trial-<round>-*.jsonl` files of the unfinished round out of `$out`, because `run.py` never
overwrites a record, and rerun that whole round. All six arms of a round then stay comparable. Never
rerun single arms to pick better results.

Treat your runs as a separate study and never add them to the files under `results/`. The current
code installs HAProxy Ingress and loads images
[differently from the published runs](./REPORT.md#test-conditions), and a rebuilt tools image can
pick up newer APT packages.

### Compare with the original app

This runs the full study with the original app. It works in a copy of `HEAD`, so your checkout stays
untouched.

```sh
(
  set -eu
  original=$(mktemp -d /var/tmp/pandoks-network-original.XXXXXXXX)
  git archive HEAD | tar -x -C "$original"
  git show c01054b81fed911bca126e48b1eed9bdb29cde65:apps/example/kube/example.yaml \
    >"$original/apps/example/kube/example.yaml"
  cd "$original"
  export MISE_TRUSTED_CONFIG_PATHS="$original"
  mise exec -- python3 benchmarks/network/run.py "$original/out"
  mise exec -- python3 benchmarks/network/aggregate.py "$original/out/raw.jsonl"
)
```

To repeat the fresh pairs, run `--round <1..6> --variant baseline` in both checkouts with separate
output directories, and alternate which app goes first. The 12 clusters take about 1.5 hours.
`aggregate.py` needs a complete 36-cluster study, so pairs produce no `raw.jsonl`.

The two commands below repeat the other app comparisons on `baseline` networking. They call the
original app **A** and the updated app, with its init container and 5-second `preStop` sleep, **B**.
Save the original manifest first.

```sh
scratch=$(mktemp -d /var/tmp/pandoks-network-controls.XXXXXXXX)
original="$scratch/example-original.yaml"
git show c01054b81fed911bca126e48b1eed9bdb29cde65:apps/example/kube/example.yaml >"$original"
```

`fixed` swaps the app inside a running cluster. Odd pairs run the periods in the order ABBA and even
pairs in the order BAAB. Every period deletes the app, applies the next version, starts measuring 60
seconds later and runs three ingress loads three times. All six pairs take about 72 minutes. Add
`--pair <1..6>` to run one cluster of about 12 minutes per command. Once all six pair files exist,
the last command also writes `fixed.jsonl`.

```sh
mise exec -- python3 benchmarks/network/controls.py fixed "$scratch/fixed" --original "$original"
```

`rollouts` sends HTTPS requests to `/` and `/slug` on one cluster while pods are replaced, and
writes `rollouts.json`. It takes about 41 minutes and ends on the updated app.

1. Delete one original pod of each app.
2. Update from A to B six times, with five rollbacks to A in between.
3. Restart each Deployment six times.
4. Delete 24 updated pods, one at a time.
5. Switch to a version with only the init container and delete 12 of its pods.
6. Alternate updates between that version and B three times with a 5-second client limit.
7. Replace the init-container-only pods once more with a 20-second client limit.

```sh
mise exec -- python3 benchmarks/network/controls.py rollouts "$scratch/rollouts" --original "$original"
```

The published `fixed.jsonl` and `rollouts.json` came from earlier one-off scripts. The `fixed`
output works with the `jq` summary below. The new `rollouts.json` has a simpler layout and no pod
access log checks. The [report](./REPORT.md#released-commands) has the results of running both.

### Policy negative control

This proves that the benchmark notices a `NetworkPolicy` that nothing enforces. It edits two lines
of `cluster.py` in a copy, turning the K3s policy controller off and expecting no policy rules.
Never make that edit in your checkout.

```sh
(
  set -eu
  control=$(mktemp -d /var/tmp/pandoks-network-policy-control.XXXXXXXX)
  git archive HEAD | tar -x -C "$control"
  cd "$control"
  export MISE_TRUSTED_CONFIG_PATHS="$control"
  mise exec -- python3 - "$control/benchmarks/network/cluster.py" <<'EOF'
import pathlib
import sys

path = pathlib.Path(sys.argv[1])
text = path.read_text()
old_args = 'FLANNEL_VXLAN = (1400, ["--flannel-backend=vxlan"])'
new_args = 'FLANNEL_VXLAN = (1400, ["--flannel-backend=vxlan", "--disable-network-policy"])'
old_check = '    require(evidence["network_policy_rules"], "kube-router installed no policy rules")'
new_check = '    require(not evidence["network_policy_rules"], "kube-router installed policy rules")'
assert text.count(old_args) == 1 and text.count(old_check) == 1
path.write_text(text.replace(old_args, new_args, 1).replace(old_check, new_check, 1))
EOF
  mise exec -- python3 benchmarks/network/run.py "$control/out" --round 1 --variant baseline
)
```

After about four minutes the run must exit with status 1 and
`denied pod did not become reachable=False`. The denied pod still gets HTTP 200 a minute after the
policy is applied, no trial file is written, and the cluster is removed. The published
[policy-control.json](./results/policy-control.json) used the same two edits on
[`65be5765`](https://github.com/Pandoks/pandoks.com/blob/65be57659f9890f0b5e0652ceb0a1af484ed3ba0/benchmarks/network/cluster.py)
and records the hash of `cluster.py` before and after them.

### Check the code

CI runs these on every change under `benchmarks/`, along with the summary check below. To fix
formatting, run the first `ruff` command without `--check`.

```sh
requirements=benchmarks/network/requirements-dev.txt
mise exec -- uv run --isolated --no-project --with-requirements "$requirements" ruff format --check --line-length 100 benchmarks
mise exec -- uv run --isolated --no-project --with-requirements "$requirements" ruff check --line-length 100 benchmarks
mise exec -- uv run --isolated --no-project --with-requirements "$requirements" mypy --check-untyped-defs benchmarks/network
```

### Check the published results

Rebuild both summaries from the published records. No output from `diff` means they match.

```sh
recheck=$(mktemp -d /var/tmp/pandoks-network-summary.XXXXXXXX)
for results in benchmarks/network/results benchmarks/network/results/initialized; do
  mise exec -- python3 benchmarks/network/aggregate.py "$results/raw.jsonl" "$recheck/$(basename "$results").csv"
  diff -u "$results/summary.csv" "$recheck/$(basename "$results").csv"
done
```

Recompute the main averages for the pairs.

```sh
for app in original initialized; do
  mise exec -- jq -s --arg app "$app" 'def mean: add / length; {
    app: $app,
    replaced_ms: (map(.failover.endpoint_replaced_ms) | mean),
    fresh_rate: (map(.measurements.ingress_fresh.rate) | mean),
    fresh_cpu_per_op_usec: (map(.measurements.ingress_fresh.cpu_per_op_usec) | mean),
    keepalive_p99_us: (map(.measurements.ingress_keepalive.p99_us) | mean)
  }' "benchmarks/network/results/initialized/pairs-$app.jsonl"
done
```

Do the same for the clusters that switched apps. Every cluster has two periods per app and three
repetitions per period, so a plain mean gives each cluster equal weight. Add
`select(.repetition == 1) |` before `.measurements` to see only the first repetition.

```sh
mise exec -- jq -s 'def mean: add / length;
  [.[].periods[] | .arm as $app | .repetitions[] | .measurements | {
    $app,
    fresh_rate: .ingress_fresh.rate,
    fresh_cpu_per_op_usec: .ingress_fresh.cpu_per_op_usec,
    keepalive_p99_us: .ingress_keepalive.p99_us
  }] | group_by(.app) | map({
    app: .[0].app,
    fresh_rate: (map(.fresh_rate) | mean),
    fresh_cpu_per_op_usec: (map(.fresh_cpu_per_op_usec) | mean),
    keepalive_p99_us: (map(.keepalive_p99_us) | mean)
  })' benchmarks/network/results/initialized/fixed.jsonl
```

To compare one metric across the arms, filter by workload and metric.

```sh
grep -E '^(workload|ingress_fresh),(metric|p99_us),' benchmarks/network/results/summary.csv
```

## Isolation and cleanup

- Each cluster gets a random `netbench-` name, its own Docker network, and an API server on
  `127.0.0.1`. Its kubeconfig and client cache sit in a private `.trial-*`, `.pair-*`, or
  `.rollouts-*` directory inside `$out` and are deleted with the cluster. Saved images sit in
  `.images-*` inside `$out` until the command ends.
- A per-user lock at `/tmp/pandoks-netbench-<uid>.lock` blocks overlapping runs. The kernel releases
  it when the process exits, so leave the file in place.
- [cluster.py](./cluster.py) checks that `kubectl` points at the new loopback cluster before any API
  call, and stops the run if a cluster changes either host setting it watches. Linux may still load
  networking modules on demand.
- Pulled images, the tools image, and `-netbench` tags added to digest-pinned images stay in Docker
  after a run.

A killed process, a host crash, or a failed cleanup step can leave a cluster behind. Confirm that no
`run.py` or `controls.py` is still running, then recover that one cluster by exact name. Never
delete with prune commands, wildcards, or `--all`, since they also remove unrelated resources.
Listing with `docker ps --all` below is read-only.

1. Find the full `netbench-` name, including its eight hex digits, in `docker ps --all` or
   `docker network ls`. The relay is `<name>-relay` and the nodes start with `k3d-<name>-`.
2. In a new shell, export `KUBECONFIG` as an absolute path to a file that does not exist yet, inside
   a fresh private directory. This keeps `k3d` away from your real kubeconfig.
3. Remove that relay container, delete that k3d cluster through `mise exec`, then remove the Docker
   network called `<name>`. Skip any that are already gone.
4. Delete that cluster's leftover `.trial-*`, `.pair-*`, `.rollouts-*`, and `.images-*` directories
   from `$out`. A leftover sample directory can hold a kubeconfig.

## What is compared

`baseline` models the checked-in setup with Flannel VXLAN, kube-proxy in iptables mode, the K3s
network policy controller, and HTTPS to the origin. The other arms start from it.

| Arm       | Change from `baseline`                                                       |
| --------- | ---------------------------------------------------------------------------- |
| `cilium`  | Cilium native routing, eBPF service routing and Cilium network policy        |
| `host-gw` | Flannel `host-gw` routes without VXLAN                                       |
| `http`    | Plain HTTP to the origin, for the lab only                                   |
| `reuse`   | HAProxy `http-reuse always`                                                  |
| `pool`    | PgDog pool of 40 server connections per replica, up from 20, on two replicas |

`cilium` and `host-gw` also raise the pod MTU from 1400 to 1450, so their results combine several
changes. Each of the six rounds runs every arm on a fresh cluster. Across the [schedule](./run.py),
every arm takes each position once and follows every other arm once, which spreads slow host drift
evenly.

[measure.py](./measure.py) holds the exact flags for the 25 workloads.

| Path      | Workloads                                                                       |
| --------- | ------------------------------------------------------------------------------- |
| Network   | `netperf`, `iperf3`, `qperf` and HTTP, on one node and across nodes             |
| Services  | `netperf` round trips and HTTP through ClusterIP                                |
| Ingress   | Keep-alive requests, fresh connections and full TLS handshakes through HAProxy  |
| Databases | Postgres through PgDog, Valkey `SET` and `GET`, ClickHouse over HTTP and native |

Timed loads run for 5 seconds after a 1 second warmup. The 96-client Postgres load (`c96`) warms up
for 8 seconds because PgDog needs several seconds to open its connections. Fresh connections,
handshakes, `TCP_CRR`, and Valkey run a fixed number of operations.

Every cluster must also pass checks for real responses, pool limits, MTU, fragmentation, allowed and
denied policy traffic, and recovery after a live pod is deleted. A failed check stops the run.

## Read the results

- **Two studies.** Compare each arm only with the `baseline` of its own study. The studies ran hours
  apart, so use the pairs and same-cluster switches to compare the two app versions.
- **Requests and trials.** `p50_us` and `p99_us` describe requests within one load. The `trial_*`
  columns describe how a metric varied across six clusters. With six values, `trial_p99` sits close
  to the maximum and says nothing about tail latency.
- **Paired rounds.** `paired_higher` and `paired_lower` count the rounds where an arm was above or
  below `baseline`. Workloads an arm does not touch, such as Valkey under `http`, show the noise.
- **CPU.** `cpu_per_op_usec` is CPU time per completed operation across the three nodes and the
  relay. It includes the load clients and their startup. `host_cpu_other_busy_pct` shows what the
  rest of the host was using.
- **Drops.** `node_*`, `relay_*` and `pod_*` counters cover the three nodes, the relay and the test
  pods. Interface drops are read on all three, IP fragments on nodes and test pods, and listen-queue
  drops on test pods only.
- **Recovery time.** `endpoint_replaced_ms` runs from just before the delete request until a poll of
  the Service's EndpointSlices shows three ready endpoints without the deleted pod. That pod may
  still be shutting down.
- **Fresh connections.** `ingress_fresh` opens a TCP connection per request, and its client may
  resume TLS sessions. `ingress_handshake` allows only full handshakes, and its TLS time includes
  the relay's hop to HAProxy. Under `http` it times only the TCP connection to the relay.
- **Connection evidence.** `ingress_ssl_*` counts new and resumed client TLS sessions, and
  `ingress_backend_*` separately counts HAProxy's new and reused backend connections. Failed
  handshakes include the relay's health checks. `pgdog*_server_connections_*` shows the pool size
  before and after each Postgres load.
- **Tool differences.** `qperf` estimates one-way latency, and `netperf` reports round trips.
  ClickHouse native percentiles are whole milliseconds. For Postgres, `mean_us` comes from
  per-transaction logs and `pgbench_avg_us` is the client loop average.
- **Fragmentation.** Cilium 1.20.6
  [drops fragmented IPv4 pings](https://github.com/cilium/cilium/blob/v1.20.6/bpf/lib/conntrack.h#L861-L869)
  by design. The records keep that loss, and UDP packets of the same size check the path.

See [REPORT.md](./REPORT.md#decisions), [Test conditions](./REPORT.md#test-conditions), and
[What this does not show](./REPORT.md#what-this-does-not-show) for architecture decisions, the PROXY
protocol mismatch, layer 2 constraints, database query scope, and study limits.
