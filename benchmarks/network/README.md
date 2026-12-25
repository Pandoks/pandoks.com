# Network Benchmark

Compares six network setups for this repo's K3s stack on throwaway three-node k3d clusters. Findings
are in [REPORT.md](./REPORT.md).

The full study ran twice, first with the original
[example app](../../apps/example/kube/example.yaml) and then with its current version, which the
files under `initialized` call the initialized app.

| Records                                                                                                                                                    | What they hold                                                                                                 |
| ---------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| [raw.jsonl](./results/raw.jsonl), [summary.csv](./results/summary.csv), [idle.jsonl](./results/idle.jsonl)                                                 | First study with one record per cluster, one summary row per workload, metric and arm, and host CPU while idle |
| [initialized/raw.jsonl](./results/initialized/raw.jsonl), [summary.csv](./results/initialized/summary.csv), [idle.jsonl](./results/initialized/idle.jsonl) | The same three files for the second study                                                                      |
| [pairs-original.jsonl](./results/initialized/pairs-original.jsonl), [pairs-initialized.jsonl](./results/initialized/pairs-initialized.jsonl)               | Six pairs of `baseline` clusters that ran the two app versions back to back                                    |
| [fixed.jsonl](./results/initialized/fixed.jsonl)                                                                                                           | Six `baseline` clusters that switched between the two app versions while running                               |
| [rollouts.json](./results/initialized/rollouts.json)                                                                                                       | Requests during rolling updates and pod deletions                                                              |
| [policy-control.json](./results/policy-control.json)                                                                                                       | A control run where the policy check fails because nothing enforces the policy                                 |

## Before you start

- Use a Linux host with cgroup v2 and a local Docker daemon that has Buildx and allows privileged
  containers. The scripts read the host's `/proc` and `/sys/fs/cgroup`, so Docker Desktop and remote
  Docker contexts do not work.
- Install `openssl` on the host, then run `mise install` for the other command-line tools.
- Allow outbound access to the image registries, GitHub, the Helm chart repositories and DNS at
  `1.1.1.1`. Every cluster pulls its application images again, so registry rate limits apply.
- Keep the host otherwise idle. Builds and other clusters distort the timings.
- Keep an ordinary `022` umask when running `run.py`, so the non-root relay container can read the
  mounted public origin certificate and `ingress.cfg`. Each sample directory stays mode `0700` and
  its kubeconfig mode `0600`.

> [!WARNING]
> The YAML files here are inputs for `run.py`. Never apply them yourself, because `kubectl` would
> send them to whatever cluster your current context points at.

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

Run all 36 clusters, then aggregate. Clusters run one at a time in the foreground. Each takes about
6 minutes, so plan for about four hours and use `tmux` or similar on a remote host.

```sh
out=$(mktemp -d /var/tmp/pandoks-network.XXXXXXXX)
echo "$out"
mise exec -- python3 benchmarks/network/run.py "$out"
mise exec -- python3 benchmarks/network/aggregate.py "$out/raw.jsonl"
```

The last command writes `$out/summary.csv`. To split the work, add `--round 1` to the `run.py`
command and repeat through `--round 6` with the same `$out`. When a session timeout is shorter than
one six-cluster round and you need one command per cluster, pass both `--round <round>` and
`--variant <variant>` in the order listed under `SCHEDULE` in [run.py](./run.py), keeping the same
`$out`. Either way, the final command writes `raw.jsonl` in schedule order once all 36 trial files
exist.

To stop, press Ctrl-C once and wait while the current cluster is removed. Closing the terminal skips
that cleanup. To resume an interrupted or failed round, move all of that unfinished round's
`trial-<round>-*.jsonl` files out of `$out`, because `run.py` never overwrites them. Rerun the full
round in schedule order with `--round` or one cluster at a time with `--round` and `--variant`, then
run the later rounds, so all six arms of a round stay comparable. Never retry individual variants to
select better results.

### Compare with the original app

The first study used the example app from commit `c01054b8`. This makes a separate copy of the
committed repo, puts the original app in it and runs there, so your checkout stays as it is. Each
cluster takes about 7 minutes.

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

To repeat the pairs, add `--round 1 --variant baseline` to `run.py` in both places, give each app
its own output directory, and swap which app goes first in every round through round 6. Such partial
runs have no `raw.jsonl`, and `aggregate.py` only accepts a full study.

Do not mix new records with the published ones. Those loaded the tools image with `k3d image import`
after the services were running. The scripts now give it to K3s before the nodes start, which avoids
an [open k3d bug](https://github.com/k3d-io/k3d/issues/1756) but can make services younger when the
first load begins.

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

- Each cluster gets a random `netbench-` name, its own Docker network and an API server on
  `127.0.0.1`. Its kubeconfig and client cache sit in a private `.trial-*` directory inside `$out`
  and are deleted with the cluster. Your own kubeconfig, current context and shell stay as they
  were.
- A per-user lock in the system temp directory blocks a second run. The kernel releases it when the
  process exits, so leave the file in place.
- [cluster.py](./cluster.py) stops the run if a new cluster changes either host kernel setting it
  guards. Linux may still load networking modules on demand.
- Pulled images and the tools image stay in Docker after a run.

A killed process, a host crash or a failed cleanup step can leave a cluster behind. Confirm that no
`run.py` is still running, then recover that one cluster by exact name. Never delete with prune
commands, wildcards or `--all`, since they also remove unrelated resources. Listing with
`docker ps --all` below is read-only.

1. Find the full `netbench-` name, including its eight hex digits, in `docker ps --all` or
   `docker network ls`. The relay is `<name>-relay` and the nodes start with `k3d-<name>-`.
2. In a new shell, export `KUBECONFIG` as an absolute path to a file that does not exist yet, inside
   a fresh private directory. This keeps `k3d` away from your real kubeconfig.
3. Remove that relay container, delete that k3d cluster through `mise exec`, then remove the Docker
   network called `<name>`. Skip any that are already gone.
4. Delete that cluster's leftover `.trial-*` directory from `$out`. It can hold a kubeconfig.

## What is compared

`baseline` models the checked-in setup with Flannel VXLAN, kube-proxy in iptables mode, the K3s
network policy controller and HTTPS to the origin. The other arms start from it.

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
handshakes, `TCP_CRR` and Valkey run a fixed number of operations.

Every cluster must also pass checks for real responses, pool limits, MTU, fragmentation, allowed and
denied policy traffic, and recovery after a live pod is deleted. A failed check stops the run.

## Read the results

- **Two studies.** Compare each arm only with the `baseline` of its own study. The studies ran hours
  apart, so use the pairs to compare the two app versions.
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
- **Fresh connections.** `ingress_fresh` opens a TCP connection per request, but its client may
  resume TLS sessions. `ingress_handshake` allows only full handshakes, and its TLS time includes
  the relay's hop to HAProxy. Under `http` it times only the TCP connection to the relay.
- **Connection evidence.** `ingress_ssl_*` counts new and resumed client TLS sessions, and
  `ingress_backend_*` separately counts HAProxy's new and reused backend connections. Failed
  handshakes include the relay's health checks. `pgdog*_server_connections_*` shows the pool size
  before and after each Postgres load.
- **Tool differences.** `qperf` estimates one-way latency while `netperf` reports round trips.
  ClickHouse native percentiles are whole milliseconds. For Postgres, `mean_us` comes from
  per-transaction logs and `pgbench_avg_us` is the client loop average.
- **Fragmentation.** Cilium 1.20.6
  [drops fragmented IPv4 pings](https://github.com/cilium/cilium/blob/v1.20.6/bpf/lib/conntrack.h#L861-L869)
  by design. The records keep that loss, and UDP packets of the same size check the path.

## Limits

- All nodes share one kernel, one CPU pool and a software bridge. Physical networks, Hetzner load
  balancers, Cloudflare, the public website and the API are outside the test.
- Database loads are `SELECT 1` and 64-byte values, which leaves out disk work and real
  transactions. They do not predict how much real queries would gain.
- Failover requests start every 50 ms, so a run without errors can still miss a shorter outage.
- `host-gw` needs nodes on one layer 2 network, and
  [Hetzner private networks are layer 3](https://docs.hetzner.com/networking/networks/faq/).
- `http` only bounds the cost of origin TLS. It drops the encryption and the certificate check
  between Cloudflare and the servers, so real environments stay on Cloudflare Full (strict).
- `reuse` needs
  [requests that are safe to retry](https://docs.haproxy.org/2.8/configuration.html#4-http-reuse).
- The repo's [load balancer](../../infra/vps/load-balancers.ts) sends PROXY protocol, which its
  [HAProxy Ingress config](../../k3s/bootstrap/core/haproxy-ingress.yaml) does not accept. Each run
  confirms the mismatch, then enables PROXY protocol on both sides for the measurements.
