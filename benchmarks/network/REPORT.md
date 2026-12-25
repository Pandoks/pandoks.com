# Network Benchmark Results

**Keep K3s on Flannel VXLAN with HTTPS to the origin, and run the example app with an init container
and a 5-second `preStop` drain.** Two studies on 24 December 2026 compared six setups on throwaway
clusters.

- **Networking.** Cilium and Flannel `host-gw` moved traffic between nodes faster. As measured, both
  need every node on one layer 2 network, and
  [Hetzner private networks are layer 3](https://docs.hetzner.com/networking/networks/faq/). In a
  [routed lab](#nodes-behind-a-gateway), both lost cross-node traffic until the gateway had a route
  to each node's pods.
- **HAProxy and PgDog.** Backend connection reuse and a larger PgDog pool gave no dependable gain.
- **HTTP to the origin.** It was faster and stays ruled out, because it removes both the encryption
  and the certificate check between Cloudflare and the servers.
- **Example app.** After a pod was deleted, three pods were ready again in 7.4 seconds on average,
  down from 35.9, and nginx stopped restarting at startup. No request failed during those deletions
  with either version. The effect on speed under steady load is
  [not settled](#speed-under-steady-load).
- **Open mismatch.** The repository's load balancer sends PROXY protocol and its HAProxy Ingress
  does not accept it. HTTPS requests through that pair fail until both sides match.

With Cilium, a small cross-node round trip fell from a median of 62.7 to 39.0 µs in the first study,
and the rate rose from 14,244 to 21,936 per second (+54.0%). The gain was smaller on the longer path
through the ingress. Keep-alive requests rose from 10,887 to 11,695 per second (+7.4%), and their
p99 did not improve.

## What was run

All five data sets ran on 24 December 2026 on three-node K3s clusters on one Linux host. Each one
answers its own question, and their measurements are never combined.

This report uses two names for the example app.

- The **original app** is the
  [manifest at `c01054b8`](https://github.com/Pandoks/pandoks.com/blob/c01054b81fed911bca126e48b1eed9bdb29cde65/apps/example/kube/example.yaml).
- The **updated app** adds an init container and a 5-second drain, as in the
  [manifest at `85e58bcc`](https://github.com/Pandoks/pandoks.com/blob/85e58bcc98830fa1f2b0205fa5cc48f755a30e2a/apps/example/kube/example.yaml).
  Tables call it "init + 5 s drain", and the data files call it `initialized` or `candidate`.

| Data set              | Clusters | Example app                                         | Question                                                                  |
| --------------------- | -------: | --------------------------------------------------- | ------------------------------------------------------------------------- |
| First study           |       36 | Original                                            | How do six network setups compare?                                        |
| Second study          |       36 | Init + 5 s drain                                    | Do the network results repeat, and how fast is recovery?                  |
| Fresh pairs           |       12 | Both, `baseline` only                               | Do the two app configurations differ when run back to back?               |
| Same-cluster switches |        6 | Both, `baseline` only                               | Do the two app configurations differ when switched inside a live cluster? |
| Rolling updates       |        2 | Original, init + 5 s drain, and init container only | Do requests survive updates and deletions?                                |

Each study ran every setup once in each of six rounds. All 72 clusters in the two studies and all 12
in the pairs passed every functional check with no client errors under load.

Later [supplemental checks](#supplemental-checks) compared the labs with the repository's
deployment. They are pass or fail checks and add nothing to the scored results.

## Decisions

These figures come from the first study. The [second study](#second-study) supports the same
decisions.

| Arm       | What it changed                                                                     | Cost or limit                                                                                  | Decision                                                                             |
| --------- | ----------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------ |
| `cilium`  | Cross-node round trips +54.0%, Valkey `GET` +50.6%, Postgres with 96 clients +28.4% | Needs one layer 2 network as configured, replaces three K3s components, drops fragmented pings | Keep K3s networking, and retest on real servers only with routing that suits Hetzner |
| `host-gw` | Cross-node round trips +34.3%, Valkey `GET` +31.8%, Postgres with 96 clients +18.6% | Needs one layer 2 network                                                                      | Do not use on Hetzner private networks                                               |
| `http`    | New-connection requests +183.9%, keep-alive requests +10.8%                         | Sends origin traffic without encryption or certificate checks                                  | Lab only                                                                             |
| `reuse`   | Backend connections for 5,000 requests fell from 5,000 to about 2                   | New-connection rate +0.8% with mean p99 +31.3%, and requests must be safe to retry             | Keep HAProxy's default, `safe`                                                       |
| `pool`    | Postgres with 96 clients -3.5%, split three rounds each way                         | One user can hold 80 of Postgres's 100 connections, up from 40                                 | Keep 20 per replica                                                                  |

Keep both parts of the updated app together. With the init container alone, some requests hung
during rolling updates.

**Fix the PROXY protocol mismatch before sending traffic through the ingress.** At `c01054b8`, the
[load balancer](https://github.com/Pandoks/pandoks.com/blob/c01054b81fed911bca126e48b1eed9bdb29cde65/infra/vps/load-balancers.ts)
sends PROXY protocol, and the
[HAProxy Ingress config](https://github.com/Pandoks/pandoks.com/blob/c01054b81fed911bca126e48b1eed9bdb29cde65/k3s/bootstrap/core/haproxy-ingress.yaml)
leaves it off. All 72 clusters in the two studies failed the TLS handshake with that pairing and
served requests once
[`use-proxy-protocol`](https://haproxy-ingress.github.io/docs/configuration/keys/#proxy-protocol)
was on. Every measurement uses the matched setting. With it on, HAProxy trusts the client address it
is told, so only the load balancer may be able to reach those ports.

The
[infrastructure code](https://github.com/Pandoks/pandoks.com/blob/c01054b81fed911bca126e48b1eed9bdb29cde65/infra/vps/vps.ts)
at `c01054b8` requests zero nodes. That describes the code and does not show whether a cluster
exists.

## Parity with the deployment

The reference is the repository at `c01054b8`. No live environment was read, so this compares its
manifests with the labs. "Scored" means the two studies. "Supplemental" means the
[later checks](#supplemental-checks). Labs used generated credentials, a local certificate authority
and disposable storage inside the cluster.

| Area             | Repository                                                                     | Lab                                                                                                 | Result                                                                                       | Not covered                                                                   |
| ---------------- | ------------------------------------------------------------------------------ | --------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------- |
| Pod networking   | K3s v1.36.5+k3s1 with Flannel VXLAN, kube-proxy and the K3s policy controller  | The same in `baseline`                                                                              | Services, DNS and policies passed on all six arms                                            | Real servers                                                                  |
| Node network     | Hetzner private network, routed at layer 3                                     | One software bridge when scored, and a gateway-only lab as a supplement                             | VXLAN worked on both. `host-gw` and Cilium needed pod routes on the gateway                  | Hetzner's gateway, route API, firewall and physical links                     |
| Control plane    | Embedded etcd with backups                                                     | One server with SQLite, and one supplemental lab with a single etcd member                          | The same workload checks passed on both                                                      | Several servers, etcd backups                                                 |
| Load balancer    | Hetzner load balancer on 443 to NodePort 30443, with PROXY protocol            | HAProxy relay to the same NodePort                                                                  | Repository pairing fails every HTTPS request. The matched pairing works with PROXY v1 and v2 | The Hetzner load balancer                                                     |
| Origin TLS       | Cloudflare Full (strict) with a Cloudflare origin certificate                  | A client that trusts only the lab's certificate authority                                           | Trusted certificate accepted. Unknown authority, wrong name and invalid dates refused        | Cloudflare's edge                                                             |
| Example app      | Two Deployments, three pods each                                               | The same manifest                                                                                   | Original and updated apps gave the same answer to all 220 request pairs                      | Real client traffic                                                           |
| App updates      | Argo CD syncs `main` onto a cluster that `kubectl` brought up                  | Argo CD v3.4.4 with both tools owning the app                                                       | Upgrade, revert and fresh install work with `Replace=true`                                   | Argo CD's Git source and the repository's render plugin                       |
| PostgreSQL       | Chart with three Patroni members, two PgDog pods and backups to object storage | One server behind two PgDog pods when scored, and the chart with in-cluster storage as a supplement | 57 of 57 checks on each of VXLAN, Cilium and `host-gw`                                       | Restore into a new cluster, scheduled backups, node loss, real object storage |
| Valkey           | Chart with one master and no key persistence                                   | One standalone server when scored, and the chart as a supplement                                    | 121 of 121 checks on each of the three networks                                              | Failover, which one instance cannot offer                                     |
| ClickHouse       | Chart with two replicas, three Keepers and backups                             | One server when scored, and the chart without backups as a supplement                               | 173 of 173 checks on each of the three networks                                              | Backups, node loss                                                            |
| Secrets and Helm | External Secrets, charts from a registry                                       | Generated Kubernetes Secrets, charts installed from source                                          | Not compared                                                                                 | External Secrets and the chart install path                                   |

The public website on Cloudflare Pages and the API on API Gateway and Lambda do not run on this
cluster and were not tested.

### The same checks on every arm

| Check                                                               |    `baseline` |      `cilium` |     `host-gw` |        `http` |       `reuse` |        `pool` |
| ------------------------------------------------------------------- | ------------: | ------------: | ------------: | ------------: | ------------: | ------------: |
| Benchmark's own checks, both studies                                | 12 of 12 runs | 12 of 12 runs | 12 of 12 runs | 12 of 12 runs | 12 of 12 runs | 12 of 12 runs |
| [Service checks](#dns-services-and-policies-on-every-arm)           |    321 of 321 |    278 of 278 |    321 of 321 |    319 of 319 |    321 of 321 |    321 of 321 |
| Pod MTU, and largest ping payload that fits                         |   1400 / 1372 |   1450 / 1422 |   1450 / 1422 |   1400 / 1372 |   1400 / 1372 |   1400 / 1372 |
| Fragmented pings                                                    |        Arrive |       Dropped |        Arrive |        Arrive |        Arrive |        Arrive |
| Fragmented UDP                                                      |        Arrive |        Arrive |        Arrive |        Arrive |        Arrive |        Arrive |
| Traffic a policy denies                                             |      Rejected |     Times out |      Rejected |      Rejected |      Rejected |      Rejected |
| Certificate check at the origin                                     |        Passes |        Passes |        Passes |        No TLS |        Passes |        Passes |
| New PgDog pod in service after a deletion                           |        1.81 s |        1.65 s |        1.54 s |        1.68 s |        1.71 s |        1.02 s |
| [Nodes behind a gateway](#nodes-behind-a-gateway), no added routes  |         Works |         Fails |         Fails |    Not tested |    Not tested |    Not tested |
| [Nodes behind a gateway](#nodes-behind-a-gateway), pod routes added |    Not needed |         Works |         Works |    Not tested |    Not tested |    Not tested |
| Database charts, [Postgres](#postgres-chart)                        |      57 of 57 |      57 of 57 |      57 of 57 |    Not tested |    Not tested |    Not tested |
| Database charts, [Valkey](#valkey-chart)                            |    121 of 121 |    121 of 121 |    121 of 121 |    Not tested |    Not tested |    Not tested |
| Database charts, [ClickHouse](#clickhouse-chart)                    |    173 of 173 |    173 of 173 |    173 of 173 |    Not tested |    Not tested |    Not tested |

Totals differ because `cilium` needed one DNS client fewer to cover both node positions and `http`
skips two certificate checks. The PgDog times are single observations and do not rank the arms.

## Edge cases and bugs to avoid

"What happened" is what the labs showed, and "What to do" is the advice that follows from it. The
example app, its Argo CD option and the benchmark tooling already include their fixes. The other
rows still apply.

### Ingress and app updates

| Case                                                    | What happened                                                                                                                                                    | What to do                                                                                                          |
| ------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| PROXY protocol on one side only                         | Every HTTPS request failed while the relay's TCP health checks stayed green                                                                                      | Turn on both sides together, let only the load balancer reach the ports, and check health with a real HTTPS request |
| Init container without the drain                        | 72 of 4,230 requests timed out in the published test and 36 of 4,062 in the replay                                                                               | Keep the init container and the `preStop` sleep together                                                            |
| First update away from the original app                 | One HTTP 502 in 15,216 requests in the replay, with an unknown cause. None in 15,870 in the published run                                                        | Allow for an isolated failed request while the old pods stop                                                        |
| `kubectl` and Argo CD both own the app                  | Moving `config` was rejected with `Duplicate value: "config"`, and Argo CD's retries kept failing. The old pods kept serving                                     | Keep `Replace=true` on both Deployments, and let Argo CD sync before anyone runs the `kubectl` deploy again         |
| Renaming the init container to avoid that error         | Argo CD reported Synced and Healthy while the old `config` container still ran beside the new one                                                                | Keep the name                                                                                                       |
| Manual changes to a Deployment that uses `Replace=true` | The next sync dropped a hand-added label and undid a `rollout restart`                                                                                           | Make changes in Git                                                                                                 |
| Client sends its own `X-Forwarded-For`                  | HAProxy kept it and appended the real address after it                                                                                                           | Trust only the appended address                                                                                     |
| Assumptions about example app routes                    | HTTP redirects with 302, `/slug` also answers on plain HTTP, `localhost` returns 404 over HTTPS, and unknown paths return the page with 200. Both versions match | Do not test for a 301 or a 404 there                                                                                |

### Networking

| Case                                                                       | What happened                                                                                                                       | What to do                                                              |
| -------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------- |
| `host-gw` or Cilium native routing where nodes only meet through a gateway | All cross-node pod traffic failed                                                                                                   | Stay on VXLAN, or give the gateway one route per node's pod range first |
| Node status as a health check                                              | Under Cilium without those routes, every node was `Ready` while cluster DNS was down and worker pods could not reach the API server | Check DNS and the API from a pod on every node                          |
| Large pings under Cilium                                                   | Cilium 1.20.6 dropped fragmented pings both ways and delivered UDP of the same size                                                 | Test paths with UDP or TCP                                              |
| Denied traffic                                                             | The K3s controller rejected it at once. Cilium dropped it until the client timed out                                                | Expect slow failures from blocked clients under Cilium                  |
| Policy without a controller                                                | The API accepted the policy, and the denied pod still got HTTP 200 a minute later                                                   | Test a denied connection, because an accepted policy proves nothing     |
| Pod and Service with the same name                                         | Inside pod `cross`, the name `cross` led to the pod itself through `/etc/hosts`                                                     | Use the Service's full DNS name                                         |

### Databases

| Case                                         | What happened                                                                                                                                                               | What to do                                                                   |
| -------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------- |
| Postgres chart with `backup.enabled=false`   | The first member refused to start, because its setup always reads the backup repository path                                                                                | Leave backups on                                                             |
| New or returned Postgres replica             | PgDog sent it no reads for about five minutes, which is its [default `ban_timeout`](https://docs.pgdog.dev/features/load-balancer/healthchecks/). The primary took the load | Allow for that, or restart PgDog after the replicas are ready                |
| SQL `PREPARE` and `EXECUTE` through PgDog    | Rejected. Prepared statements sent by the driver worked, 600 of 600                                                                                                         | Use the driver's prepared statements                                         |
| Planned Postgres handoff                     | Idle sessions through PgDog survived. Open uncommitted writes were rolled back and their connections closed                                                                 | Reconnect and run the whole transaction again                                |
| Connection lost before `COMMIT` is answered  | None of 128 such transactions was stored in this test                                                                                                                       | Treat the result as unknown and look up the row's ID before sending it again |
| PgDog pool of 40                             | Two full pods used 86 to 87 of Postgres's 100 connections. When 40 clients per pod opened transactions at once, 7 to 19 were refused after 5 seconds                        | Keep 20                                                                      |
| Deleting a PgDog pod with a long transaction | PgDog allows 60 seconds to drain, and the connection was lost after 31 to 32, close to the pod's 30-second grace period                                                     | Keep transactions under 30 seconds, or align the two settings                |
| Restarting Valkey                            | Writes through the Service failed for 12 to 13 seconds, and all keys were gone                                                                                              | Treat it as a cache that can empty at any time                               |
| Valkey client libraries                      | The chart's client user cannot run `PING`, `CLUSTER SLOTS` or `CLUSTER SHARDS`. No client library was tested                                                                | Test the chosen library as that user                                         |
| ClickHouse write that times out              | 134 of 135 unanswered writes were stored anyway                                                                                                                             | Look the row up before sending it again                                      |
| ClickHouse without a Keeper majority         | Every pod stayed Ready and reads worked while no write was acknowledged                                                                                                     | Monitor writes or Keeper itself                                              |

### Benchmark tooling

| Case                                | What happened                                                                                                        | What to do                                                                |
| ----------------------------------- | -------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------- |
| `k3d image import`                  | One cluster received an incomplete image, which matches [k3d-io/k3d#1756](https://github.com/k3d-io/k3d/issues/1756) | The harness now preloads images before the nodes start                    |
| `psql` in the arm64 tools image     | Debian's older `libpq` loaded first, and `psql` stopped with an undefined symbol                                     | Fixed in the [Dockerfile](./Dockerfile) by listing `/usr/local/lib` first |
| Files extracted under a `077` umask | The relay could not read its config and exited                                                                       | Keep the [documented `022` umask](./README.md#before-you-start)           |

## Example app

### What was wrong

The original pod ran nginx next to a `config` container that wrote the nginx config and then slept.
Nothing made nginx wait for the file. In six pods inspected in a separate lab, nginx started 1.9 to
2.0 seconds before the config existed, so nothing listened on port 8080. The liveness probe then
restarted nginx, and the second start worked.

That happened in every original pod of the first study. All 216 pods from the first deployments and
all 36 replacement pods restarted nginx once.

### What changed

- `config` runs as an
  [init container](https://kubernetes.io/docs/concepts/workloads/pods/init-containers/). Kubernetes
  starts nginx only after it finishes, and its long `sleep` is removed.
- nginx runs a 5-second
  [`preStop` sleep](https://kubernetes.io/docs/concepts/containers/container-lifecycle-hooks/). It
  keeps serving while HAProxy learns that the pod is leaving, and only then receives the stop
  signal. The sleep counts against the pod's normal grace period.
- Both Deployments in the current [example.yaml](../../apps/example/kube/example.yaml) also carry
  Argo CD's `Replace=true` option, added after the studies so that
  [existing clusters can upgrade](#upgrading-the-example-app-with-argo-cd). It leaves the measured
  pods as they were.

Page content, nginx config, probes, security settings, TLS and networking match the original app.

### Recovery after losing a pod

Each run sent a request through the ingress every 50 ms and deleted one of the three pods. The clock
starts just before the delete request. It stops when the script, which polls the Service's
EndpointSlices, sees three ready endpoints without the deleted pod. The deleted pod can still be
finishing its shutdown at that point.

| Arm        |     Original app | Init + 5 s drain |     Change | Failed requests, original | Failed requests, init + 5 s drain | First-start restarts | Replacement restarts |
| ---------- | ---------------: | ---------------: | ---------: | ------------------------: | --------------------------------: | -------------------: | -------------------: |
| `baseline` |     34.5 ± 2.0 s |      7.6 ± 0.2 s |     -78.1% |                0 of 6,549 |                        0 of 3,319 |               36 → 0 |                6 → 0 |
| `cilium`   |     36.2 ± 0.4 s |      7.2 ± 0.5 s |     -80.2% |                0 of 6,758 |                        0 of 3,276 |               36 → 0 |                6 → 0 |
| `host-gw`  |     36.2 ± 0.4 s |      7.2 ± 0.1 s |     -80.2% |                0 of 6,757 |                        0 of 3,270 |               36 → 0 |                6 → 0 |
| `http`     |     36.3 ± 0.3 s |      7.6 ± 0.3 s |     -79.1% |                0 of 6,765 |                        0 of 3,321 |               36 → 0 |                6 → 0 |
| `reuse`    |     36.2 ± 0.3 s |      7.4 ± 0.2 s |     -79.7% |                0 of 6,755 |                        0 of 3,296 |               36 → 0 |                6 → 0 |
| `pool`     |     36.0 ± 1.6 s |      7.5 ± 0.4 s |     -79.1% |                0 of 6,726 |                        0 of 3,313 |               36 → 0 |                6 → 0 |
| **All 36** | **35.9 ± 1.2 s** |  **7.4 ± 0.3 s** | **-79.4%** |           **0 of 40,310** |                   **0 of 19,795** |          **216 → 0** |           **36 → 0** |

The two studies ran hours apart. The six fresh pairs remove that gap by running both versions back
to back in alternating order, and they show the same drop, from 36.2 ± 0.2 to 6.5 ± 1.8 seconds.

The third backend returned sooner. All sampled requests succeeded in both studies, so the test
cannot determine whether an outage shortened. The longest gap between requests was 127 ms in the
first study and 126 ms in the second, and an outage shorter than that could have gone unseen. The
faster recovery also left less time to observe, with 5,328 requests between deletion and recovery
against 25,846 before.

### Why the `preStop` sleep is needed

Without the sleep, a stopping pod disappeared in about a second while HAProxy could still send it
requests. One lab alternated rolling updates between the two versions to compare them.

| Pods being replaced                | Rolling updates | Requests | Timed out after 5 s | Old pod gone after |
| ---------------------------------- | --------------: | -------: | ------------------: | -----------------: |
| Init container only                |               3 |    4,230 |                  72 |       0.7 to 1.2 s |
| Init container and `preStop` sleep |               3 |    4,913 |                   0 |       5.8 to 6.3 s |

Every one of the three init-container-only updates had timeouts. In one more such update with a 20
second client limit, 16 of 1,458 requests took about 5 seconds and then succeeded, which matches
HAProxy's 5 second connect timeout. Deleting single pods showed the problem only some of the time.
With the init container alone, none of 12 deletions stalled a request in the published labs.

Two preliminary checks earlier that day did show it with the init container alone. In one, 3 of 12
deletions had requests that hung for about 5 seconds, against 0 of 12 with the sleep added. In the
other, deleting one pod made 2 of 544 requests time out. These checks led to the sleep. Their
records are not part of the published data, and their counts are not in any table here.

The updated app then went through every operation below. All 82,218 requests succeeded, and none of
the 120 new pods restarted nginx. The 4,913 requests in the table above are part of that total.

| Operation                                | Count | Requests | Failed | Took 1 s or longer | Slowest request |
| ---------------------------------------- | ----: | -------: | -----: | -----------------: | --------------: |
| Update from the original app             |     6 |   15,870 |      0 |                  0 |           55 ms |
| Roll back to the original app            |     5 |   25,514 |      0 |                  0 |           72 ms |
| Restart one Deployment                   |    12 |   19,093 |      0 |                  0 |           53 ms |
| Delete one pod                           |    24 |   15,160 |      0 |                  0 |           58 ms |
| Replace with the init-container-only app |     4 |    6,581 |      0 |                  0 |           61 ms |

These labs used `baseline` networking and the matched PROXY setting. Clients sent one HTTPS request
to the root page and one to the slug page every 50 ms, each on a new connection with a 5-second
limit. A request counted as good only with status 200 and the right page, and in this run every good
request also matched a line in a pod's access log. Updates used `kubectl apply --server-side`,
matching the repository deploy. Five seconds is the only length tested, so the shortest safe sleep
is unknown. The records are in [rollouts.json](./results/initialized/rollouts.json).

A later unscored [replay](#released-commands) had one failure on the same scope, an HTTP 502 while
original pods were stopping. No request failed in either run while drained pods were stopping.

### Speed under steady load

The evidence conflicts, so this report claims neither a speedup nor equal speed.

| Init + 5 s drain against original | Six pairs of fresh clusters | Six clusters, app switched inside each | Same six clusters, first repetition only |
| --------------------------------- | --------------------------: | -------------------------------------: | ---------------------------------------: |
| New connections, rate             |    -4.62%, higher in 0 of 6 |               +3.38%, higher in 4 of 6 |                 -1.48%, higher in 3 of 6 |
| New connections, CPU per request  |    +6.08%, higher in 6 of 6 |               -1.85%, higher in 2 of 6 |                 -1.07%, higher in 2 of 6 |
| New connections, p50              |    +6.16%, higher in 6 of 6 |               -1.88%, higher in 1 of 6 |                 -0.43%, higher in 3 of 6 |
| Keep-alive, p99                   |    +7.75%, higher in 6 of 6 |               +0.24%, higher in 3 of 6 |                 +4.10%, higher in 4 of 6 |

In the fresh pairs, the updated app looked worse on all four measures in all six pairs. Some
measures that never touch the app also moved one way in all six. For example, same-node round trips
fell 3.84% and Postgres p99 with 96 clients rose 19.18%. Differences between clusters can therefore
look like an app effect.

The next test kept each cluster and swapped only the app. Six more `baseline` clusters each ran four
periods. With A as the original app and B as the updated app, clusters 1, 3 and 5 used the order
ABBA, and clusters 2, 4 and 6 used BAAB. Before every period, both Deployments were deleted, their
pods and HAProxy targets had to be gone, and the next version was applied, even when the version
stayed the same. The certificate, HAProxy, relay and client stayed in place. Each period ran the
keep-alive, new-connection and handshake loads in that order, three times over, for 216 timed loads
with no errors. The differences did not repeat consistently.

That test has limits of its own.

- Each period began measuring about 60 seconds after its version was applied. That was 21 seconds
  after the original pods were ready and 50 seconds after the updated pods were ready.
- Back-to-back loads slowed down in both versions as retransmits grew, and the cause is unknown. The
  first repetition is closest to how the studies measure. That view was added after the runs, so
  treat it as exploratory.
- Six clusters cannot rule out a real change of a few percent in either direction.

| Repetition | Rate, original | Rate, init + 5 s drain | Pod retransmits, original | Pod retransmits, init + 5 s drain |
| ---------- | -------------: | ---------------------: | ------------------------: | --------------------------------: |
| 1          |     1,613 ± 54 |             1,589 ± 87 |                     7 ± 1 |                             7 ± 1 |
| 2          |    1,341 ± 162 |            1,485 ± 140 |                    71 ± 6 |                            72 ± 4 |
| 3          |     1,238 ± 65 |             1,260 ± 33 |                   184 ± 3 |                          190 ± 10 |

<details>
<summary><b>All measures from the fresh pairs</b></summary>

| Measure                                                      | Original app | Init + 5 s drain | Change of means | Higher with init + 5 s drain |     95% interval |
| ------------------------------------------------------------ | -----------: | ---------------: | --------------: | ---------------------------: | ---------------: |
| New connections, rate (per second)                           |   1,677 ± 66 |       1,600 ± 94 |          -4.62% |                       0 of 6 |   -8.3% to -1.0% |
| New connections, p50 (ms)                                    |  8.69 ± 0.35 |      9.23 ± 0.54 |          +6.16% |                       6 of 6 |  +1.8% to +10.5% |
| New connections, p99 (ms)                                    |   24.4 ± 4.7 |       23.6 ± 2.5 |          -3.48% |                       3 of 6 | -25.7% to +18.7% |
| New connections, CPU per request (µs)                        |  3,993 ± 115 |      4,236 ± 258 |          +6.08% |                       6 of 6 |  +1.7% to +10.4% |
| Keep-alive, rate (per second)                                | 11,487 ± 331 |     11,437 ± 467 |          -0.43% |                       4 of 6 |   -6.8% to +6.0% |
| Keep-alive, p50 (ms)                                         |  1.20 ± 0.03 |      1.18 ± 0.05 |          -1.68% |                       2 of 6 |   -7.1% to +3.7% |
| Keep-alive, p99 (ms)                                         |  3.94 ± 0.14 |      4.25 ± 0.10 |          +7.75% |                       6 of 6 |  +2.2% to +13.3% |
| Keep-alive, CPU per request (µs)                             | 590.8 ± 14.0 |     588.9 ± 22.8 |          -0.32% |                       2 of 6 |   -5.7% to +5.1% |
| TLS handshake only, rate (per second), never reaches the app | 334.8 ± 14.8 |     298.0 ± 58.4 |         -10.97% |                       2 of 6 |  -31.3% to +9.4% |
| Round trips, same node, rate (per second), no app            | 30,139 ± 681 |     28,981 ± 764 |          -3.84% |                       0 of 6 |   -7.2% to -0.5% |
| Round trips, cross-node, rate (per second), no app           | 14,739 ± 451 |     14,755 ± 724 |          +0.11% |                       4 of 6 |   -4.2% to +4.5% |
| Postgres, 96 clients, p99 (ms), no app                       |   35.1 ± 4.0 |       41.9 ± 2.7 |         +19.18% |                       6 of 6 |  +6.4% to +31.9% |

</details>

<details>
<summary><b>All measures from the same-cluster switches</b></summary>

Each value averages three repetitions in each period, then two periods per version in each cluster.

| Measure                                                      | Original app | Init + 5 s drain | Change of means | Higher with init + 5 s drain |    95% interval | Repetition 1 only |
| ------------------------------------------------------------ | -----------: | ---------------: | --------------: | ---------------------------: | --------------: | ----------------: |
| New connections, rate (per second)                           |   1,397 ± 63 |       1,445 ± 48 |          +3.38% |                       4 of 6 | -3.6% to +10.3% |            -1.48% |
| New connections, p50 (ms)                                    |  8.84 ± 0.21 |      8.67 ± 0.20 |          -1.88% |                       1 of 6 |  -6.1% to +2.4% |            -0.43% |
| New connections, p99 (ms)                                    |   24.1 ± 0.6 |       23.3 ± 1.7 |          -3.14% |                       2 of 6 | -13.1% to +6.8% |            +2.74% |
| New connections, CPU per request (µs)                        |   4,243 ± 78 |       4,164 ± 93 |          -1.85% |                       2 of 6 |  -5.5% to +1.8% |            -1.07% |
| Keep-alive, rate (per second)                                | 10,988 ± 119 |     10,970 ± 329 |          -0.16% |                       4 of 6 |  -2.5% to +2.2% |            -0.76% |
| Keep-alive, p50 (ms)                                         |  1.24 ± 0.02 |      1.25 ± 0.03 |          +0.28% |                       3 of 6 |  -1.4% to +1.9% |            +0.43% |
| Keep-alive, p99 (ms)                                         |  4.34 ± 0.15 |      4.35 ± 0.31 |          +0.24% |                       3 of 6 |  -5.8% to +6.3% |            +4.10% |
| Keep-alive, CPU per request (µs)                             |  616.0 ± 5.3 |     613.3 ± 16.8 |          -0.43% |                       2 of 6 |  -2.9% to +2.0% |            +0.43% |
| TLS handshake only, rate (per second), never reaches the app |  270.8 ± 9.5 |     275.3 ± 21.8 |          +1.68% |                       3 of 6 | -8.6% to +12.0% |            +4.19% |

</details>

Both tables show the mean of six clusters ± the sample standard deviation. The plan fixed the runs,
their order, the averages and the direction counts in advance. The 95% intervals are paired t
intervals added afterwards. They are not corrected for the number of measures, so they show spread
and do not settle the question.

## How to read the network tables

- The next sections, up to the second study, use the first study only.
- `baseline` models the 24 December 2026 repository setup. It uses Flannel VXLAN, kube-proxy with
  iptables, the K3s policy controller and HTTPS to the origin. The
  [README](./README.md#what-is-compared) describes every arm.
- Each cell is the mean of six clusters ± the sample standard deviation between them, then the
  change from `baseline`. **Bold** means all six rounds moved the same way.
- p50 and p99 describe requests inside one load. The tables average those six values and never pool
  requests across clusters.
- Paths an arm does not touch show the noise. Across 61 such throughput results the median shift was
  1.5% and the largest was 7.2%. For p99 those figures were 4.3% and 17.9%. These figures leave out
  the TCP connect step to the relay, whose p99 moved by as much as +112.8% in arms that do not touch
  it.
- Bold alone is not proof. A PgDog setting has no part in a TLS handshake, yet the `pool` handshake
  rate was lower in all six rounds (-7.2%).

## Network paths

Cilium was faster on every network path, and on 14 of 16 it won all six rounds. `host-gw` gave
repeated gains only between nodes. Cilium also beat `host-gw` on cross-node round trips by 14.7% and
on cross-node HTTP by 17.3%.

| Workload                                                  |  `baseline` |                  `cilium` |                 `host-gw` |              `http` |             `reuse` |              `pool` |
| --------------------------------------------------------- | ----------: | ------------------------: | ------------------------: | ------------------: | ------------------: | ------------------: |
| Round trips, same node, pod IP (thousand/s)               |  28.3 ± 1.3 |   33.3 ± 1.4 **(+17.7%)** |        28.3 ± 0.9 (-0.1%) |  27.8 ± 1.9 (-1.7%) |  28.8 ± 0.8 (+1.8%) |  28.2 ± 0.9 (-0.3%) |
| Round trips, same node, ClusterIP (thousand/s)            |  27.3 ± 1.6 |   32.7 ± 1.2 **(+19.5%)** |        26.7 ± 1.2 (-2.2%) |  27.3 ± 1.1 (-0.1%) |  27.5 ± 0.7 (+0.7%) |  27.2 ± 1.1 (-0.4%) |
| Round trips, cross-node, pod IP (thousand/s)              |  14.2 ± 0.6 |   21.9 ± 0.7 **(+54.0%)** |   19.1 ± 0.5 **(+34.3%)** |  14.6 ± 0.4 (+2.7%) |  14.3 ± 0.4 (+0.7%) |  14.2 ± 0.6 (-0.5%) |
| Round trips, cross-node, ClusterIP (thousand/s)           |  13.8 ± 0.6 |   21.8 ± 0.7 **(+57.9%)** |   19.0 ± 0.8 **(+37.8%)** |  13.8 ± 0.6 (-0.1%) |  14.6 ± 0.4 (+6.1%) |  14.2 ± 0.5 (+2.9%) |
| New connections, same node (per second)                   | 7,499 ± 366 |  9,538 ± 367 **(+27.2%)** |       7,517 ± 357 (+0.2%) | 7,680 ± 312 (+2.4%) | 7,702 ± 370 (+2.7%) | 7,556 ± 584 (+0.8%) |
| New connections, cross-node (per second)                  | 3,237 ± 174 |  5,298 ± 365 **(+63.7%)** |  4,747 ± 263 **(+46.7%)** | 3,231 ± 187 (-0.2%) | 3,293 ± 127 (+1.8%) | 3,254 ± 100 (+0.5%) |
| HTTP, same node, pod IP (thousand/s)                      | 108.5 ± 4.3 |  130.3 ± 5.2 **(+20.1%)** |       114.3 ± 4.0 (+5.4%) | 108.3 ± 5.0 (-0.1%) | 110.1 ± 4.9 (+1.5%) | 104.8 ± 3.7 (-3.4%) |
| HTTP, same node, ClusterIP (thousand/s)                   | 104.4 ± 5.5 |  127.1 ± 4.5 **(+21.8%)** |       103.2 ± 4.5 (-1.2%) | 107.5 ± 6.1 (+2.9%) | 102.9 ± 9.0 (-1.5%) | 101.5 ± 4.9 (-2.7%) |
| HTTP, cross-node, pod IP (thousand/s)                     |  56.3 ± 2.8 |   85.3 ± 4.0 **(+51.5%)** |   72.7 ± 2.5 **(+29.2%)** |  55.0 ± 3.6 (-2.4%) |  56.2 ± 1.8 (-0.2%) |  55.6 ± 1.3 (-1.4%) |
| HTTP, cross-node, ClusterIP (thousand/s)                  |  54.4 ± 3.4 |   83.1 ± 2.0 **(+52.8%)** |   74.3 ± 2.6 **(+36.6%)** |  53.4 ± 2.3 (-1.8%) |  53.6 ± 3.4 (-1.5%) |  54.2 ± 1.9 (-0.3%) |
| `iperf3` stream, same node (Gbit/s)                       |  19.4 ± 0.5 |        20.1 ± 2.3 (+3.3%) |        18.2 ± 2.0 (-6.1%) |  19.4 ± 0.7 (-0.1%) |  19.2 ± 0.8 (-1.0%) |  19.4 ± 0.4 (-0.3%) |
| `iperf3` stream, cross-node (Gbit/s)                      | 9.45 ± 0.29 | 14.44 ± 0.91 **(+52.7%)** | 12.44 ± 0.65 **(+31.6%)** | 9.38 ± 0.22 (-0.8%) | 9.60 ± 0.22 (+1.5%) | 9.58 ± 0.39 (+1.3%) |
| `qperf` stream, same node (Gbit/s)                        |  19.4 ± 1.0 |   22.9 ± 0.4 **(+18.2%)** |        19.3 ± 1.4 (-0.6%) |  19.1 ± 1.5 (-1.5%) |  19.1 ± 0.8 (-1.5%) |  18.9 ± 2.3 (-2.4%) |
| `qperf` stream, cross-node (Gbit/s)                       | 9.29 ± 0.25 | 14.67 ± 0.60 **(+57.9%)** | 11.87 ± 0.47 **(+27.7%)** | 8.99 ± 0.49 (-3.3%) | 9.49 ± 0.45 (+2.2%) | 9.25 ± 0.24 (-0.5%) |
| `qperf` one-way latency, same node (µs, lower is better)  |  17.9 ± 1.3 |        16.1 ± 0.8 (-9.9%) |        17.4 ± 0.6 (-2.4%) |  18.2 ± 0.7 (+2.0%) |  17.6 ± 0.9 (-1.4%) |  17.5 ± 0.5 (-2.0%) |
| `qperf` one-way latency, cross-node (µs, lower is better) |  34.8 ± 0.5 |   23.0 ± 1.1 **(-33.9%)** |   26.8 ± 1.3 **(-22.9%)** |  35.9 ± 2.0 (+3.0%) |  35.6 ± 2.1 (+2.3%) |  35.2 ± 1.8 (+1.2%) |

These gains come from several changes at once. Both arms drop VXLAN and raise the pod MTU from 1400
to 1450. Cilium also replaces service routing and network policy, so the results cannot credit eBPF
alone.

Service addresses cost little here. The table compares workloads inside each cluster and averages
the six changes in rate. The network loads reuse connections, so they say little about the cost of
setting up a new service connection.

| Comparison inside each cluster               |   `baseline` |     `cilium` |    `host-gw` |       `http` |      `reuse` |       `pool` |
| -------------------------------------------- | -----------: | -----------: | -----------: | -----------: | -----------: | -----------: |
| ClusterIP vs pod IP, round trips, same node  |  -3.3 ± 5.8% |  -1.8 ± 4.4% |  -5.4 ± 3.5% |  -1.6 ± 7.1% |  -4.4 ± 3.8% |  -3.4 ± 5.5% |
| ClusterIP vs pod IP, round trips, cross-node |  -3.2 ± 2.1% |  -0.8 ± 1.9% |  -0.6 ± 2.6% |  -5.8 ± 3.2% |  +2.1 ± 2.3% |  +0.3 ± 6.3% |
| ClusterIP vs pod IP, HTTP, same node         |  -3.7 ± 4.7% |  -2.3 ± 5.2% |  -9.7 ± 4.1% |  -0.7 ± 6.0% |  -6.5 ± 8.0% |  -3.1 ± 4.7% |
| ClusterIP vs pod IP, HTTP, cross-node        |  -3.4 ± 5.2% |  -2.4 ± 5.3% |  +2.2 ± 3.9% |  -2.5 ± 7.6% |  -4.7 ± 3.8% |  -2.4 ± 3.7% |
| Cross-node vs same node, round trips         | -49.6 ± 2.6% | -34.1 ± 1.4% | -32.3 ± 2.0% | -47.2 ± 3.7% | -50.2 ± 2.4% | -49.7 ± 3.4% |
| Ingress, new connection vs keep-alive        | -85.4 ± 0.4% | -86.3 ± 0.6% | -86.2 ± 0.7% | -62.6 ± 2.6% | -85.1 ± 0.8% | -85.5 ± 1.1% |

## Ingress and TLS

| Workload                                         |  `baseline` |               `cilium` |               `host-gw` |                   `http` |              `reuse` |                   `pool` |
| ------------------------------------------------ | ----------: | ---------------------: | ----------------------: | -----------------------: | -------------------: | -----------------------: |
| Ingress, keep-alive (thousand/s)                 |  10.9 ± 0.6 | 11.7 ± 0.3 **(+7.4%)** |      11.8 ± 0.5 (+8.0%) |  12.1 ± 0.6 **(+10.8%)** |   10.7 ± 1.1 (-1.3%) |       10.8 ± 0.7 (-1.2%) |
| Ingress, new connection per request (per second) |  1,585 ± 56 |     1,602 ± 60 (+1.0%) |      1,619 ± 80 (+2.1%) | 4,501 ± 80 **(+183.9%)** |  1,598 ± 118 (+0.8%) |       1,554 ± 90 (-2.0%) |
| Ingress, handshake only (per second)             | 319.2 ± 8.3 |   319.6 ± 17.5 (+0.1%) | 288.3 ± 9.7 **(-9.7%)** |                 TCP only | 308.3 ± 20.3 (-3.4%) | 296.3 ± 16.7 **(-7.2%)** |

The keep-alive gains for `cilium` and `host-gw` are close to the largest noise shift above, so treat
them as promising. `host-gw` also ran 9.7% fewer handshakes per second, slower in all six rounds.
That did not repeat in the second study (-2.5%).

`http` shows the most that removing origin TLS could save in this lab. Cloudflare was not part of
the test.
[Full (strict)](https://developers.cloudflare.com/ssl/origin-configuration/ssl-modes/full-strict/)
encrypts traffic between Cloudflare and the origin and checks the origin's certificate. Plain HTTP
gives up both, so real environments keep Full (strict).

A new connection is not always a full TLS handshake. In the new-connection load, the client resumed
just over half of its sessions. The handshake test forces a full handshake every time and took a
median of 2.61 ms on `baseline`, including the relay's own connection to HAProxy. Without TLS that
test stops at the relay, so its rate has no fair comparison and the table leaves it out.

### HAProxy backend reuse

The setting worked as intended. HAProxy almost stopped opening backend connections, but
new-connection throughput rose in only three of six rounds. These counts come from the timed loads.
Client TLS sessions are separate from HAProxy's connections to the app.

| Arm        | Keep-alive, backend opened | Keep-alive, backend reused | New connections, backend opened | New connections, backend reused | New connections, full TLS | New connections, resumed TLS |
| ---------- | -------------------------: | -------------------------: | ------------------------------: | ------------------------------: | ------------------------: | ---------------------------: |
| `baseline` |                 70.7 ± 4.1 |             54,416 ± 2,852 |                           5,000 |                               0 |                2,314 ± 34 |                   2,686 ± 34 |
| `cilium`   |                 74.2 ± 2.5 |             58,456 ± 1,460 |                           5,000 |                               0 |                2,278 ± 21 |                   2,722 ± 21 |
| `host-gw`  |                 73.2 ± 5.9 |             58,749 ± 2,300 |                           5,000 |                               0 |                2,282 ± 44 |                   2,718 ± 44 |
| `http`     |                 76.5 ± 3.7 |             60,282 ± 3,172 |                           5,000 |                               0 |                    No TLS |                       No TLS |
| `reuse`    |                 54.2 ± 7.8 |             53,724 ± 5,552 |                       1.7 ± 2.0 |                       4,998 ± 2 |                2,225 ± 48 |                   2,775 ± 48 |
| `pool`     |                 65.5 ± 4.4 |             53,758 ± 3,569 |                           5,000 |                               0 |                2,336 ± 25 |                   2,664 ± 25 |

Most of the higher p99 comes from two rounds. In round 5, work outside the lab used 13.3% of the
host's CPU during the `reuse` keep-alive load and 10.1% during the new-connection load, against 0.3%
and 1.1% for `baseline`. Round 6 was just as slow at p99 (43.8 ms) with only 0.2% outside CPU use,
so background load does not explain that round. Every table in this report keeps all six rounds. The
one below only shows how much those two matter.

| `reuse` against `baseline` | All six rounds | Without round 5 | Without rounds 5 and 6 |
| -------------------------- | -------------: | --------------: | ---------------------: |
| New connections, rate      |          +0.8% |           +2.5% |                  +3.7% |
| New connections, p99       |         +31.3% |          +20.8% |                  +1.5% |
| Keep-alive, rate           |          -1.3% |           +1.9% |                  +4.3% |
| Keep-alive, p99            |          +0.6% |           -4.9% |                  -9.3% |

HAProxy recommends `safe` and advises
[`always`](https://docs.haproxy.org/2.8/configuration.html#4-http-reuse) only when the path to the
server is known never to break idle connections quickly. This test did not cover that failure.

## Databases

| Workload                                        |  `baseline` |                 `cilium` |                `host-gw` |              `http` |             `reuse` |              `pool` |
| ----------------------------------------------- | ----------: | -----------------------: | -----------------------: | ------------------: | ------------------: | ------------------: |
| Postgres through PgDog, 1 client (per second)   | 5,467 ± 138 | 7,089 ± 228 **(+29.7%)** | 6,539 ± 314 **(+19.6%)** | 5,498 ± 341 (+0.6%) | 5,559 ± 314 (+1.7%) | 5,513 ± 388 (+0.8%) |
| Postgres through PgDog, 96 clients (thousand/s) |  25.8 ± 2.0 |  33.2 ± 1.5 **(+28.4%)** |  30.6 ± 1.9 **(+18.6%)** |  25.2 ± 1.5 (-2.3%) |  25.1 ± 1.5 (-2.8%) |  24.9 ± 1.9 (-3.5%) |
| Valkey `SET` (thousand/s)                       |  29.9 ± 1.5 |  43.0 ± 3.2 **(+43.9%)** |  39.1 ± 2.7 **(+30.9%)** |  28.9 ± 3.0 (-3.2%) |  29.1 ± 2.1 (-2.7%) |  29.2 ± 1.4 (-2.3%) |
| Valkey `GET` (thousand/s)                       |  29.8 ± 1.4 |  44.9 ± 2.0 **(+50.6%)** |  39.3 ± 2.8 **(+31.8%)** |  30.1 ± 1.7 (+1.1%) |  29.7 ± 1.8 (-0.2%) |  29.9 ± 2.1 (+0.2%) |
| ClickHouse over HTTP (per second)               |  2,613 ± 90 |  2,913 ± 84 **(+11.5%)** |      2,867 ± 179 (+9.7%) | 2,653 ± 142 (+1.5%) | 2,684 ± 134 (+2.7%) | 2,559 ± 216 (-2.1%) |
| ClickHouse native protocol (per second)         | 2,939 ± 149 |   3,178 ± 83 **(+8.1%)** | 3,243 ± 118 **(+10.3%)** | 2,901 ± 139 (-1.3%) | 2,891 ± 156 (-1.6%) | 2,879 ± 241 (-2.0%) |

Cilium and `host-gw` raised the average rate of every database load. The loads are small on purpose,
with `SELECT 1` queries and 64-byte Valkey values sent one command at a time. They measure round
trips and do not predict how much real queries or transactions would gain.

PgDog's pools were full before and after every 96-client load, with 20 server connections per
replica in five arms and 40 in `pool`. The extra connections did not raise throughput, and leaving
out any one round keeps the change between -7.0% and -0.5%.

## Latency

### Median (p50)

| Workload                                 |   `baseline` |                  `cilium` |                 `host-gw` |                   `http` |              `reuse` |                   `pool` |
| ---------------------------------------- | -----------: | ------------------------: | ------------------------: | -----------------------: | -------------------: | -----------------------: |
| Round trips, same node, pod IP (µs)      |   31.3 ± 1.5 |   25.8 ± 0.8 **(-17.6%)** |        30.5 ± 0.5 (-2.7%) |       32.0 ± 3.2 (+2.1%) |   30.0 ± 0.6 (-4.3%) |       31.0 ± 0.6 (-1.1%) |
| Round trips, same node, ClusterIP (µs)   |   32.3 ± 1.8 |   25.8 ± 0.8 **(-20.1%)** |         32.3 ± 1.0 (0.0%) |       32.0 ± 1.1 (-1.0%) |   31.5 ± 0.5 (-2.6%) |       32.2 ± 0.8 (-0.5%) |
| Round trips, cross-node, pod IP (µs)     |   62.7 ± 4.0 |   39.0 ± 1.3 **(-37.8%)** |   46.3 ± 1.2 **(-26.1%)** |       60.5 ± 1.4 (-3.5%) |   61.5 ± 1.9 (-1.9%) |        62.7 ± 2.6 (0.0%) |
| Round trips, cross-node, ClusterIP (µs)  |   65.2 ± 4.3 |   39.7 ± 1.4 **(-39.1%)** |   46.3 ± 1.8 **(-28.9%)** |       64.7 ± 2.9 (-0.8%) |   60.7 ± 1.0 (-6.9%) |       63.5 ± 2.3 (-2.6%) |
| New connections, same node (µs)          |  119.3 ± 4.8 |   91.7 ± 4.4 **(-23.2%)** |       118.5 ± 5.6 (-0.7%) |      117.2 ± 4.7 (-1.8%) |  117.0 ± 4.9 (-2.0%) |      118.7 ± 7.6 (-0.6%) |
| New connections, cross-node (µs)         | 285.3 ± 12.0 | 171.7 ± 11.0 **(-39.8%)** | 193.7 ± 10.6 **(-32.1%)** |     285.7 ± 16.5 (+0.1%) | 280.0 ± 11.0 (-1.9%) |      283.7 ± 7.4 (-0.6%) |
| HTTP, same node, pod IP (µs)             |  133.6 ± 4.9 |  106.6 ± 4.2 **(-20.2%)** |   126.4 ± 2.1 **(-5.4%)** |      131.2 ± 5.1 (-1.8%) |  131.6 ± 5.2 (-1.5%) |      136.5 ± 5.8 (+2.2%) |
| HTTP, same node, ClusterIP (µs)          | 141.7 ± 19.3 |  110.3 ± 3.7 **(-22.2%)** |      137.6 ± 20.5 (-2.9%) |      136.0 ± 9.3 (-4.0%) | 147.1 ± 19.9 (+3.8%) |      142.7 ± 9.4 (+0.7%) |
| HTTP, cross-node, pod IP (µs)            | 266.2 ± 12.4 |  167.3 ± 9.1 **(-37.2%)** |     214.5 ± 26.3 (-19.4%) |     268.5 ± 13.0 (+0.9%) | 266.8 ± 13.5 (+0.2%) |      259.7 ± 7.6 (-2.5%) |
| HTTP, cross-node, ClusterIP (µs)         | 270.8 ± 12.0 |  169.5 ± 6.9 **(-37.4%)** |  197.4 ± 6.2 **(-27.1%)** |      266.5 ± 8.2 (-1.6%) | 279.3 ± 29.5 (+3.1%) |     276.6 ± 16.7 (+2.1%) |
| Ingress, keep-alive (ms)                 |  1.24 ± 0.05 |   1.12 ± 0.02 **(-9.5%)** |   1.14 ± 0.04 **(-8.0%)** |  1.12 ± 0.05 **(-9.9%)** |  1.27 ± 0.14 (+2.8%) |      1.25 ± 0.08 (+0.5%) |
| Ingress, new connection per request (ms) |  9.21 ± 0.31 |       9.02 ± 0.27 (-2.0%) |       9.03 ± 0.53 (-1.9%) | 3.11 ± 0.07 **(-66.2%)** |  9.01 ± 0.57 (-2.2%) |      9.38 ± 0.60 (+1.9%) |
| Ingress, full TLS handshake (ms)         |  2.61 ± 0.06 |       2.63 ± 0.13 (+0.4%) |  2.88 ± 0.13 **(+10.3%)** |                   No TLS |  2.70 ± 0.16 (+3.2%) |      2.78 ± 0.17 (+6.4%) |
| Ingress, TCP connect to relay (µs)       |  114.7 ± 5.6 |      104.8 ± 10.9 (-8.6%) |  134.9 ± 9.2 **(+17.6%)** | 62.0 ± 15.4 **(-46.0%)** | 122.9 ± 17.4 (+7.2%) | 128.5 ± 9.5 **(+12.0%)** |
| Postgres through PgDog, 1 client (µs)    |  161.3 ± 3.9 |  123.5 ± 5.0 **(-23.5%)** |  134.7 ± 7.7 **(-16.5%)** |      162.5 ± 9.4 (+0.7%) |  159.8 ± 8.6 (-0.9%) |     159.3 ± 10.8 (-1.2%) |
| Postgres through PgDog, 96 clients (ms)  |  2.06 ± 0.23 |      1.69 ± 0.19 (-17.9%) |      1.78 ± 0.16 (-13.4%) |      2.15 ± 0.19 (+4.4%) |  2.11 ± 0.19 (+2.4%) |      1.92 ± 0.19 (-6.5%) |
| Valkey `SET` (µs)                        | 321.7 ± 26.6 | 201.7 ± 12.0 **(-37.3%)** | 235.0 ± 26.7 **(-26.9%)** |     333.7 ± 42.5 (+3.7%) | 332.3 ± 34.2 (+3.3%) |      321.7 ± 28.0 (0.0%) |
| Valkey `GET` (µs)                        | 305.7 ± 10.9 |  187.0 ± 6.7 **(-38.8%)** | 227.0 ± 14.1 **(-25.7%)** |      299.0 ± 8.4 (-2.2%) | 308.3 ± 17.3 (+0.9%) |     307.0 ± 27.1 (+0.4%) |
| ClickHouse over HTTP (ms)                |  5.54 ± 0.15 |  4.92 ± 0.11 **(-11.1%)** |       5.07 ± 0.28 (-8.5%) |      5.51 ± 0.31 (-0.5%) |  5.39 ± 0.21 (-2.7%) |      5.72 ± 0.52 (+3.2%) |
| ClickHouse native protocol (ms)          |  5.00 ± 0.00 |      4.50 ± 0.55 (-10.0%) |       4.67 ± 0.52 (-6.7%) |       5.00 ± 0.00 (0.0%) |   5.00 ± 0.00 (0.0%) |      5.17 ± 0.41 (+3.3%) |

### 99th percentile (p99)

| Workload                                 |    `baseline` |                  `cilium` |                  `host-gw` |                  `http` |                 `reuse` |                   `pool` |
| ---------------------------------------- | ------------: | ------------------------: | -------------------------: | ----------------------: | ----------------------: | -----------------------: |
| Round trips, same node, pod IP (µs)      |    81.8 ± 6.8 |        75.7 ± 6.7 (-7.5%) |        88.0 ± 15.5 (+7.5%) |     85.8 ± 14.7 (+4.9%) |      82.2 ± 5.3 (+0.4%) |       82.0 ± 5.4 (+0.2%) |
| Round trips, same node, ClusterIP (µs)   |   85.2 ± 13.8 |        79.8 ± 5.5 (-6.3%) |         88.8 ± 8.5 (+4.3%) |     85.8 ± 13.0 (+0.8%) |      83.7 ± 6.3 (-1.8%) |       81.8 ± 6.1 (-3.9%) |
| Round trips, cross-node, pod IP (µs)     |  148.5 ± 13.1 |  107.5 ± 6.1 **(-27.6%)** |  111.7 ± 10.4 **(-24.8%)** |    145.3 ± 12.1 (-2.1%) |    151.8 ± 11.7 (+2.2%) |     154.8 ± 11.9 (+4.3%) |
| Round trips, cross-node, ClusterIP (µs)  |  155.2 ± 14.5 |  108.2 ± 7.4 **(-30.3%)** |      114.8 ± 16.5 (-26.0%) |    156.3 ± 24.2 (+0.8%) |    141.3 ± 11.7 (-8.9%) |     144.0 ± 10.7 (-7.2%) |
| New connections, same node (µs)          |  301.2 ± 24.9 |     270.7 ± 26.2 (-10.1%) |       316.7 ± 51.2 (+5.1%) |    274.7 ± 25.0 (-8.8%) |    284.0 ± 25.5 (-5.7%) |     296.0 ± 58.7 (-1.7%) |
| New connections, cross-node (µs)         |  595.7 ± 64.2 | 396.7 ± 58.1 **(-33.4%)** |  424.2 ± 51.8 **(-28.8%)** |    627.7 ± 48.6 (+5.4%) |    611.5 ± 63.5 (+2.7%) |     586.2 ± 23.8 (-1.6%) |
| HTTP, same node, pod IP (µs)             |  366.7 ± 33.0 |      354.8 ± 29.7 (-3.2%) |       346.8 ± 35.2 (-5.4%) |    392.1 ± 44.5 (+6.9%) |  409.3 ± 137.5 (+11.6%) |     392.5 ± 12.0 (+7.0%) |
| HTTP, same node, ClusterIP (µs)          |  408.1 ± 63.8 |     366.0 ± 23.1 (-10.3%) |       424.5 ± 37.9 (+4.0%) |    371.7 ± 45.7 (-8.9%) |  453.8 ± 151.3 (+11.2%) |     418.8 ± 70.8 (+2.6%) |
| HTTP, cross-node, pod IP (µs)            |  686.8 ± 52.3 | 577.7 ± 70.7 **(-15.9%)** |  581.3 ± 54.5 **(-15.4%)** |   729.5 ± 145.9 (+6.2%) |   743.1 ± 107.8 (+8.2%) |     699.8 ± 42.9 (+1.9%) |
| HTTP, cross-node, ClusterIP (µs)         | 768.4 ± 123.4 | 563.5 ± 41.5 **(-26.7%)** |  546.7 ± 39.9 **(-28.9%)** |    757.4 ± 65.0 (-1.4%) |   781.1 ± 141.6 (+1.7%) |     775.0 ± 53.0 (+0.9%) |
| Ingress, keep-alive (ms)                 |   4.40 ± 0.35 |       4.61 ± 0.62 (+4.6%) |        4.30 ± 0.37 (-2.4%) |     4.38 ± 0.59 (-0.5%) |     4.43 ± 0.72 (+0.6%) |      4.67 ± 0.64 (+6.0%) |
| Ingress, new connection per request (ms) |    23.4 ± 1.9 |       26.8 ± 5.2 (+14.4%) |         25.2 ± 3.9 (+7.5%) | 10.4 ± 0.8 **(-55.8%)** |    30.8 ± 10.2 (+31.3%) |  26.6 ± 2.7 **(+13.3%)** |
| Ingress, full TLS handshake (ms)         |   4.43 ± 0.37 |       4.57 ± 0.31 (+3.0%) |       5.01 ± 0.48 (+12.9%) |                  No TLS |     4.58 ± 0.36 (+3.2%) | 5.23 ± 0.72 **(+17.9%)** |
| Ingress, TCP connect to relay (µs)       | 349.0 ± 114.1 |     303.4 ± 78.6 (-13.1%) |     437.8 ± 147.3 (+25.4%) |   266.1 ± 17.4 (-23.8%) | 742.5 ± 857.4 (+112.8%) |   461.5 ± 156.0 (+32.2%) |
| Postgres through PgDog, 1 client (µs)    |  469.3 ± 35.2 | 359.8 ± 21.1 **(-23.3%)** |  382.0 ± 19.1 **(-18.6%)** |    441.8 ± 65.8 (-5.9%) |    451.8 ± 69.0 (-3.7%) |    472.7 ± 120.5 (+0.7%) |
| Postgres through PgDog, 96 clients (ms)  |    37.1 ± 7.4 |       32.1 ± 5.6 (-13.4%) |         36.2 ± 4.9 (-2.5%) |      38.7 ± 4.7 (+4.3%) |      39.5 ± 3.9 (+6.5%) |       38.1 ± 2.3 (+2.6%) |
| Valkey `SET` (µs)                        |  847.0 ± 85.7 | 589.7 ± 89.7 **(-30.4%)** | 625.7 ± 128.5 **(-26.1%)** |    789.7 ± 84.3 (-6.8%) |    879.0 ± 64.0 (+3.8%) |    864.3 ± 107.0 (+2.0%) |
| Valkey `GET` (µs)                        |  841.7 ± 53.9 | 512.3 ± 48.9 **(-39.1%)** | 600.3 ± 105.8 **(-28.7%)** |    800.3 ± 62.7 (-4.9%) |    792.3 ± 71.8 (-5.9%) |     860.3 ± 87.6 (+2.2%) |
| ClickHouse over HTTP (ms)                |    15.7 ± 0.7 |       14.1 ± 0.9 (-10.2%) |        14.0 ± 1.2 (-10.6%) |      14.8 ± 0.7 (-5.8%) |      14.8 ± 1.2 (-5.6%) |       15.8 ± 2.1 (+0.6%) |
| ClickHouse native protocol (ms)          |    13.2 ± 1.5 |         13.2 ± 0.4 (0.0%) |        11.3 ± 1.0 (-13.9%) |      12.8 ± 1.2 (-2.5%) |      13.5 ± 1.0 (+2.5%) |        13.2 ± 1.9 (0.0%) |

ClickHouse's native client rounds percentiles to whole milliseconds. The
[summary](./results/summary.csv) also has the mean latency of each load.

## CPU

CPU time covers the three nodes and the relay, including the load clients and their startup. One µs
per operation equals one millicore per 1,000 operations per second. `iperf3` and `qperf` rows show
total CPU time for a 5-second run, so a faster stream can use more.

| Workload                                                  |   `baseline` |                  `cilium` |                 `host-gw` |                    `http` |              `reuse` |               `pool` |
| --------------------------------------------------------- | -----------: | ------------------------: | ------------------------: | ------------------------: | -------------------: | -------------------: |
| Round trips, same node, pod IP (µs per operation)         |   46.6 ± 2.6 |        43.3 ± 3.8 (-7.1%) |        48.2 ± 2.1 (+3.4%) |        48.3 ± 4.1 (+3.5%) |   45.5 ± 1.4 (-2.4%) |   46.7 ± 1.4 (+0.2%) |
| Round trips, same node, ClusterIP (µs per operation)      |   49.5 ± 3.7 |   43.4 ± 1.6 **(-12.4%)** |        50.3 ± 3.8 (+1.5%) |        48.7 ± 4.1 (-1.8%) |   48.6 ± 1.6 (-2.0%) |   49.1 ± 3.0 (-0.9%) |
| Round trips, cross-node, pod IP (µs per operation)        |   92.0 ± 5.5 |   65.0 ± 2.9 **(-29.3%)** |   69.9 ± 2.0 **(-24.0%)** |        91.1 ± 2.0 (-1.0%) |   93.6 ± 3.5 (+1.8%) |   94.0 ± 4.5 (+2.2%) |
| Round trips, cross-node, ClusterIP (µs per operation)     |   96.0 ± 6.6 |   65.8 ± 2.7 **(-31.5%)** |   69.4 ± 3.9 **(-27.7%)** |        95.1 ± 5.0 (-1.0%) |   89.7 ± 3.5 (-6.6%) |   92.2 ± 4.5 (-4.0%) |
| New connections, same node (µs per operation)             | 203.2 ± 15.1 |  171.6 ± 9.9 **(-15.5%)** |      201.7 ± 12.0 (-0.7%) |       198.8 ± 8.8 (-2.2%) |  193.2 ± 8.1 (-4.9%) | 204.0 ± 17.6 (+0.4%) |
| New connections, cross-node (µs per operation)            | 452.0 ± 29.2 | 298.7 ± 17.9 **(-33.9%)** | 313.9 ± 30.8 **(-30.6%)** |      450.2 ± 27.6 (-0.4%) | 436.2 ± 22.6 (-3.5%) | 434.4 ± 17.5 (-3.9%) |
| HTTP, same node, pod IP (µs per operation)                |   50.8 ± 1.5 |   44.7 ± 1.0 **(-12.0%)** |        48.8 ± 2.1 (-3.8%) |        51.2 ± 2.3 (+0.8%) |   49.9 ± 1.7 (-1.6%) |   51.8 ± 1.3 (+2.1%) |
| HTTP, same node, ClusterIP (µs per operation)             |   52.9 ± 1.7 |   44.9 ± 1.5 **(-15.1%)** |        53.8 ± 2.0 (+1.7%) |        52.7 ± 3.2 (-0.4%) |   53.3 ± 2.8 (+0.6%) |   54.7 ± 2.2 (+3.2%) |
| HTTP, cross-node, pod IP (µs per operation)               |   94.4 ± 4.4 |   66.1 ± 3.4 **(-30.0%)** |   72.7 ± 2.2 **(-23.1%)** |        97.1 ± 5.9 (+2.8%) |   93.9 ± 2.5 (-0.6%) |   95.9 ± 3.5 (+1.6%) |
| HTTP, cross-node, ClusterIP (µs per operation)            |   97.7 ± 6.1 |   67.0 ± 2.6 **(-31.4%)** |   72.5 ± 2.9 **(-25.8%)** |       100.1 ± 4.8 (+2.5%) |    97.7 ± 4.8 (0.0%) |   98.4 ± 4.6 (+0.7%) |
| `iperf3` stream, same node (CPU seconds per run)          |  9.70 ± 0.22 |  10.15 ± 0.13 **(+4.7%)** |       9.81 ± 0.08 (+1.1%) |       9.85 ± 0.26 (+1.6%) |  9.77 ± 0.30 (+0.8%) |  9.75 ± 0.12 (+0.5%) |
| `iperf3` stream, cross-node (CPU seconds per run)         |  9.66 ± 0.17 |  10.57 ± 0.15 **(+9.5%)** |  10.05 ± 0.17 **(+4.0%)** |       9.72 ± 0.18 (+0.7%) |  9.81 ± 0.13 (+1.6%) |   9.66 ± 0.08 (0.0%) |
| `qperf` stream, same node (CPU seconds per run)           |  9.72 ± 0.13 |       9.97 ± 0.19 (+2.6%) |       9.86 ± 0.15 (+1.4%) |       9.87 ± 0.22 (+1.5%) |  9.64 ± 0.08 (-0.9%) |  9.73 ± 0.13 (+0.1%) |
| `qperf` stream, cross-node (CPU seconds per run)          |   10.6 ± 0.1 |        10.9 ± 0.2 (+2.7%) |        10.6 ± 0.2 (-0.3%) |        10.7 ± 0.2 (+0.7%) |   10.7 ± 0.2 (+1.5%) |   10.6 ± 0.1 (+0.5%) |
| `qperf` one-way latency, same node (CPU seconds per run)  |  6.66 ± 0.10 |   7.23 ± 0.10 **(+8.6%)** |       6.71 ± 0.09 (+0.7%) |        6.66 ± 0.17 (0.0%) |  6.67 ± 0.13 (+0.2%) |  6.67 ± 0.14 (+0.1%) |
| `qperf` one-way latency, cross-node (CPU seconds per run) |  6.62 ± 0.08 |   7.25 ± 0.11 **(+9.6%)** |       6.75 ± 0.23 (+2.0%) |       6.66 ± 0.16 (+0.6%) |  6.71 ± 0.19 (+1.4%) |  6.66 ± 0.27 (+0.6%) |
| Ingress, keep-alive (µs per operation)                    | 621.4 ± 33.9 |  575.0 ± 12.7 **(-7.5%)** |  570.2 ± 19.1 **(-8.2%)** | 559.4 ± 28.4 **(-10.0%)** | 622.0 ± 41.2 (+0.1%) | 625.3 ± 41.4 (+0.6%) |
| Ingress, new connection per request (µs per operation)    |  4,270 ± 145 |       4,154 ± 144 (-2.7%) |       4,143 ± 216 (-3.0%) |   1,543 ± 31 **(-63.9%)** |  4,161 ± 195 (-2.6%) |  4,377 ± 241 (+2.5%) |
| Ingress, handshake only (µs per operation)                |  5,576 ± 205 |   5,804 ± 312 **(+4.1%)** |  6,606 ± 441 **(+18.5%)** |                  TCP only |  5,872 ± 473 (+5.3%) |  6,028 ± 696 (+8.1%) |
| Postgres through PgDog, 1 client (µs per operation)       | 266.9 ± 14.9 |  208.6 ± 8.7 **(-21.8%)** | 217.3 ± 16.1 **(-18.6%)** |      258.0 ± 21.0 (-3.3%) | 251.4 ± 19.7 (-5.8%) | 256.9 ± 25.7 (-3.7%) |
| Postgres through PgDog, 96 clients (µs per operation)     | 241.9 ± 18.2 |  197.3 ± 7.9 **(-18.4%)** | 207.7 ± 12.1 **(-14.2%)** |      246.7 ± 13.5 (+2.0%) | 245.7 ± 10.7 (+1.6%) | 256.5 ± 17.1 (+6.0%) |
| Valkey `SET` (µs per operation)                           |   80.3 ± 5.1 |   55.9 ± 4.6 **(-30.5%)** |   59.8 ± 4.1 **(-25.6%)** |        79.4 ± 7.5 (-1.1%) |   80.0 ± 5.2 (-0.4%) |   80.1 ± 5.6 (-0.4%) |
| Valkey `GET` (µs per operation)                           |   77.5 ± 2.5 |   54.8 ± 2.4 **(-29.3%)** |   59.6 ± 4.2 **(-23.0%)** |        76.0 ± 5.0 (-1.9%) |   77.0 ± 5.1 (-0.6%) |   77.0 ± 5.2 (-0.6%) |
| ClickHouse over HTTP (µs per operation)                   |   2,571 ± 68 |    2,324 ± 53 **(-9.6%)** |   2,374 ± 136 **(-7.7%)** |       2,577 ± 128 (+0.2%) |  2,543 ± 133 (-1.1%) |  2,623 ± 129 (+2.0%) |
| ClickHouse native protocol (µs per operation)             |  2,498 ± 130 |    2,277 ± 50 **(-8.8%)** |    2,272 ± 90 **(-9.1%)** |       2,533 ± 103 (+1.4%) |  2,554 ± 126 (+2.2%) |  2,527 ± 150 (+1.2%) |

## Packet size, fragmentation and drops

The timed loads recorded no interface drops on the nodes, relay and test pods, no IP fragments on
the nodes and test pods, and no listen-queue drops on the test pods. The test did not read the
relay's fragment counters or the listen queues of the nodes and relay, so these samples cannot prove
that traffic was free of loss.

| Arms                                | Node / pod MTU | MSS from MTU | TCP segment in use | Largest ping with DF |        1400 with DF |        1450 with DF |        1500 with DF |
| ----------------------------------- | -------------: | -----------: | -----------------: | -------------------: | ------------------: | ------------------: | ------------------: |
| `baseline`, `http`, `reuse`, `pool` |    1450 / 1400 |         1360 |               1348 |                 1372 | rejected as too big | rejected as too big | rejected as too big |
| `cilium`                            |    1450 / 1450 |         1410 |               1398 |                 1422 |           delivered | rejected as too big | rejected as too big |
| `host-gw`                           |    1450 / 1450 |         1410 |               1398 |                 1422 |           delivered | rejected as too big | rejected as too big |

Sizes are ping payload bytes, and headers add 28. DF is the "don't fragment" flag. A rejected packet
returned a clear error with the right MTU. The MSS column is the MTU minus 40 bytes of headers, and
TCP timestamps use 12 more. Hetzner documents the same
[1450 MTU and 1422-byte limit](https://docs.hetzner.com/networking/networks/troubleshooting/mtu/)
for private networks.

| Payload without DF | `baseline`, `http`, `reuse`, `pool` |             `cilium` |            `host-gw` |
| ------------------ | ----------------------------------: | -------------------: | -------------------: |
| Ping, 1400 bytes   |                72 of 72, fragmented |      18 of 18, whole |      18 of 18, whole |
| UDP, 1400 bytes    |                72 of 72, fragmented |      18 of 18, whole |      18 of 18, whole |
| Ping, 1450 bytes   |                72 of 72, fragmented |  0 of 18, fragmented | 18 of 18, fragmented |
| UDP, 1450 bytes    |                72 of 72, fragmented | 18 of 18, fragmented | 18 of 18, fragmented |
| Ping, 1500 bytes   |                72 of 72, fragmented |  0 of 18, fragmented | 18 of 18, fragmented |
| UDP, 1500 bytes    |                72 of 72, fragmented | 18 of 18, fragmented | 18 of 18, fragmented |

Cilium 1.20.6
[drops fragmented pings by design](https://github.com/cilium/cilium/blob/v1.20.6/bpf/lib/conntrack.h#L861-L869).
UDP packets of the same size arrived, so large pings are a poor health check under Cilium.

`iperf3` retransmits varied too much between runs to rank the arms.

| `iperf3` retransmits per run |  `baseline` |    `cilium` |   `host-gw` |    `http` |   `reuse` |    `pool` |
| ---------------------------- | ----------: | ----------: | ----------: | --------: | --------: | --------: |
| Same node                    | 827 ± 1,692 |   152 ± 325 | 886 ± 1,080 | 130 ± 315 | 134 ± 306 | 176 ± 307 |
| Cross-node                   |   332 ± 397 | 866 ± 1,127 |       0 ± 0 | 126 ± 131 | 138 ± 130 | 114 ± 135 |

In both studies the relay retransmitted 271 to 658 TCP segments per 5,000 new-connection requests in
the 60 runs with origin TLS, and 2 to 16 in the 12 `http` runs. None of those requests failed, and
the cause was not measured. These are the lowest and highest counts from single runs, so do not read
them as packet loss rates.

## Functional checks and network policy

| Arm        | Example app | Postgres via PgDog | Valkey | ClickHouse, both protocols |         Policy probes |   Policy engine | Backend opened / reused in 40 calls | Full pool per PgDog replica |
| ---------- | ----------: | -----------------: | -----: | -------------------------: | --------------------: | --------------: | ----------------------------------: | --------------------------: |
| `baseline` |      6 of 6 |             6 of 6 | 6 of 6 |                     6 of 6 | 24 denied, 36 allowed | K3s kube-router |                              40 / 0 |                          20 |
| `cilium`   |      6 of 6 |             6 of 6 | 6 of 6 |                     6 of 6 | 24 denied, 36 allowed |          Cilium |                              40 / 0 |                          20 |
| `host-gw`  |      6 of 6 |             6 of 6 | 6 of 6 |                     6 of 6 | 24 denied, 36 allowed | K3s kube-router |                              40 / 0 |                          20 |
| `http`     |      6 of 6 |             6 of 6 | 6 of 6 |                     6 of 6 | 24 denied, 36 allowed | K3s kube-router |                              40 / 0 |                          20 |
| `reuse`    |      6 of 6 |             6 of 6 | 6 of 6 |                     6 of 6 | 24 denied, 36 allowed | K3s kube-router |                              3 / 37 |                          20 |
| `pool`     |      6 of 6 |             6 of 6 | 6 of 6 |                     6 of 6 | 24 denied, 36 allowed | K3s kube-router |                              40 / 0 |                          40 |

Each cluster first proved that two pods could reach the same target. It then applied a policy
allowing one of them and removed it again. Once the policy took hold, every later check agreed, for
144 denials and 216 allowed connections in total. The K3s controller rejected connections with an
ICMP error, while Cilium dropped them until the client timed out. Both pods could connect again
after the policy was removed. These probes do not measure how fast a policy takes effect.

A [separate control run](./results/policy-control.json) turned the K3s policy controller off. The
denied pod could still connect after 60 seconds and the run failed, so the check catches a policy
that is accepted and never enforced.

## Losing a live pod

These are the per-arm details from the first study, using the original app with one pod per node.

| Arm        | Requests | Errors | Endpoint removed after | Replacement ready after | Slowest request | Longest gap between requests | Replacement nginx restarts |
| ---------- | -------: | -----: | ---------------------: | ----------------------: | --------------: | ---------------------------: | -------------------------: |
| `baseline` |    6,549 |      0 |          193 to 266 ms |          32.6 to 36.7 s |           57 ms |                        64 ms |                          6 |
| `cilium`   |    6,758 |      0 |          173 to 313 ms |          35.7 to 36.9 s |           38 ms |                        96 ms |                          6 |
| `host-gw`  |    6,757 |      0 |          168 to 215 ms |          35.8 to 36.8 s |           75 ms |                       127 ms |                          6 |
| `http`     |    6,765 |      0 |          177 to 217 ms |          35.9 to 36.6 s |           12 ms |                        68 ms |                          6 |
| `reuse`    |    6,755 |      0 |          179 to 232 ms |          35.8 to 36.6 s |           62 ms |                        77 ms |                          6 |
| `pool`     |    6,726 |      0 |          185 to 230 ms |          32.8 to 36.9 s |           40 ms |                        69 ms |                          6 |

## Second study

The second study repeated every load, check and round with the updated app. Its results are compared
only with its own `baseline`. **Bold** means all six rounds of that study moved the same way.

| Change from `baseline`, first / second study |                `cilium` |               `host-gw` |                    `http` |            `reuse` |             `pool` |
| -------------------------------------------- | ----------------------: | ----------------------: | ------------------------: | -----------------: | -----------------: |
| Cross-node round trips, rate                 | **+54.0%** / **+44.9%** | **+34.3%** / **+30.7%** |             +2.7% / -2.1% |      +0.7% / -1.2% |      -0.5% / -1.3% |
| Cross-node HTTP, rate                        | **+51.5%** / **+44.5%** | **+29.2%** / **+32.3%** |             -2.4% / -1.7% |      -0.2% / -1.1% |      -1.4% / -0.3% |
| Postgres with 96 clients, rate               | **+28.4%** / **+25.0%** | **+18.6%** / **+18.4%** |             -2.3% / -2.9% |      -2.8% / -2.7% |      -3.5% / -1.6% |
| Valkey `GET`, rate                           | **+50.6%** / **+38.3%** | **+31.8%** / **+26.9%** |             +1.1% / -4.9% |      -0.2% / -2.4% |      +0.2% / -5.1% |
| Ingress keep-alive, rate                     |   **+7.4%** / **+9.4%** |      +8.0% / **+11.2%** |       **+10.8%** / +11.2% |      -1.3% / -2.0% |      -1.2% / +0.7% |
| Ingress new connections, rate                |           +1.0% / +5.4% |           +2.1% / +3.6% | **+183.9%** / **+203.7%** |     +0.8% / +10.8% |      -2.0% / +7.2% |
| Ingress new connections, p99                 |         +14.4% / +21.3% |           +7.5% / -0.3% |   **-55.8%** / **-63.1%** |    +31.3% / -13.2% | **+13.3%** / +5.3% |
| Ingress new connections, CPU per request     |           -2.7% / -5.8% |           -3.0% / -3.3% |   **-63.9%** / **-65.7%** | -2.6% / **-13.5%** |      +2.5% / -6.9% |

- **The large gains repeated.** Cilium and `host-gw` were again much faster between nodes, and the
  layer 2 limit still applies.
- **`reuse` stayed unpredictable.** Its new-connection rate was +10.8% this time, after +0.8%.
  `pool`, which does not touch that path, also came out +7.2%, so part of the gap may be a slow
  `baseline`.
- **`pool` still did not help.** Postgres with 96 clients changed by -1.6%.
- **Noise was a little higher.** Paths an arm does not touch shifted by up to 8.4% in throughput and
  17.9% at p99, again leaving out TCP connect. Its p99 moved by as much as -39.6%.
- **Checks matched.** Services, policy probes, pool sizes, MTU and fragmentation gave the same
  results as the first study in every arm.

<details>
<summary><b>Throughput</b></summary>

| Workload                                                  |   `baseline` |                  `cilium` |                 `host-gw` |                    `http` |                 `reuse` |                  `pool` |
| --------------------------------------------------------- | -----------: | ------------------------: | ------------------------: | ------------------------: | ----------------------: | ----------------------: |
| Round trips, same node, pod IP (thousand/s)               |   27.7 ± 2.0 |   30.8 ± 1.8 **(+10.9%)** |        27.7 ± 1.8 (-0.2%) |         27.7 ± 2.5 (0.0%) |      28.1 ± 1.4 (+1.5%) |      27.7 ± 2.0 (-0.2%) |
| Round trips, same node, ClusterIP (thousand/s)            |   25.5 ± 1.9 |       30.0 ± 3.2 (+17.9%) |        26.3 ± 1.2 (+3.2%) |        27.0 ± 1.4 (+5.9%) |      26.7 ± 1.1 (+4.9%) |      26.8 ± 0.5 (+5.1%) |
| Round trips, cross-node, pod IP (thousand/s)              |   14.3 ± 0.4 |   20.7 ± 1.8 **(+44.9%)** |   18.7 ± 1.4 **(+30.7%)** |        14.0 ± 0.8 (-2.1%) |      14.1 ± 0.8 (-1.2%) |      14.1 ± 0.7 (-1.3%) |
| Round trips, cross-node, ClusterIP (thousand/s)           |   14.1 ± 0.7 |   21.2 ± 1.5 **(+50.6%)** |   18.2 ± 1.0 **(+29.7%)** |        14.1 ± 0.8 (-0.1%) |      13.8 ± 0.2 (-1.8%) |      13.9 ± 0.5 (-0.9%) |
| New connections, same node (per second)                   |  7,470 ± 527 |  9,266 ± 562 **(+24.0%)** |       7,378 ± 541 (-1.2%) |       7,340 ± 581 (-1.7%) |     7,790 ± 287 (+4.3%) |     7,347 ± 537 (-1.7%) |
| New connections, cross-node (per second)                  |  3,123 ± 137 |  5,250 ± 301 **(+68.1%)** |  4,738 ± 258 **(+51.7%)** |       3,106 ± 186 (-0.5%) | 3,222 ± 132 **(+3.2%)** |     3,219 ± 166 (+3.1%) |
| HTTP, same node, pod IP (thousand/s)                      |  103.6 ± 7.5 |  118.6 ± 8.7 **(+14.5%)** |       100.9 ± 8.5 (-2.5%) |       102.4 ± 8.0 (-1.2%) |      103.6 ± 5.9 (0.0%) | 107.8 ± 9.1 **(+4.1%)** |
| HTTP, same node, ClusterIP (thousand/s)                   |   99.4 ± 8.2 |  113.9 ± 5.5 **(+14.6%)** |       101.2 ± 7.3 (+1.8%) |        99.0 ± 8.8 (-0.4%) |     101.9 ± 5.6 (+2.5%) |     101.7 ± 6.2 (+2.3%) |
| HTTP, cross-node, pod IP (thousand/s)                     |   56.1 ± 1.9 |   81.0 ± 9.1 **(+44.5%)** |   74.2 ± 4.4 **(+32.3%)** |        55.1 ± 2.4 (-1.7%) |      55.4 ± 2.6 (-1.1%) |      55.9 ± 3.5 (-0.3%) |
| HTTP, cross-node, ClusterIP (thousand/s)                  |   54.4 ± 2.6 |   84.7 ± 3.3 **(+55.7%)** |   70.6 ± 4.4 **(+29.8%)** |        54.5 ± 3.8 (+0.2%) |      54.6 ± 2.7 (+0.5%) |      55.5 ± 2.8 (+2.0%) |
| `iperf3` stream, same node (Gbit/s)                       |   17.6 ± 1.5 |       19.9 ± 2.0 (+12.9%) |        17.2 ± 1.8 (-2.6%) |        16.1 ± 2.7 (-8.4%) |      16.6 ± 2.3 (-5.8%) |      18.8 ± 1.6 (+6.5%) |
| `iperf3` stream, cross-node (Gbit/s)                      |  8.83 ± 0.66 | 13.56 ± 0.93 **(+53.5%)** | 11.73 ± 1.07 **(+32.9%)** |       8.71 ± 0.76 (-1.3%) |     8.90 ± 0.84 (+0.8%) |     9.29 ± 0.82 (+5.2%) |
| `qperf` stream, same node (Gbit/s)                        |   18.1 ± 1.4 |        19.8 ± 3.6 (+9.4%) |        17.3 ± 2.3 (-4.6%) |        18.6 ± 1.9 (+2.9%) |      18.6 ± 3.2 (+3.0%) |      17.8 ± 2.2 (-1.8%) |
| `qperf` stream, cross-node (Gbit/s)                       |  8.92 ± 0.50 | 13.21 ± 1.22 **(+48.1%)** | 11.89 ± 1.10 **(+33.3%)** |       9.00 ± 0.70 (+0.9%) |     8.61 ± 0.89 (-3.5%) |     8.94 ± 0.94 (+0.3%) |
| `qperf` one-way latency, same node (µs, lower is better)  |   18.9 ± 1.5 |    17.1 ± 0.8 **(-9.3%)** |        17.9 ± 0.8 (-5.4%) |        18.3 ± 2.0 (-2.9%) |      18.5 ± 0.8 (-2.1%) |      17.9 ± 1.1 (-5.4%) |
| `qperf` one-way latency, cross-node (µs, lower is better) |   35.6 ± 0.8 |   23.8 ± 1.3 **(-33.2%)** |   26.9 ± 1.2 **(-24.5%)** |         35.6 ± 2.5 (0.0%) |      35.6 ± 2.2 (-0.1%) |      35.1 ± 2.2 (-1.4%) |
| Ingress, keep-alive (thousand/s)                          |   10.9 ± 0.4 |    11.9 ± 0.6 **(+9.4%)** |   12.1 ± 0.9 **(+11.2%)** |       12.1 ± 0.8 (+11.2%) |      10.7 ± 0.4 (-2.0%) |      11.0 ± 0.5 (+0.7%) |
| Ingress, new connection per request (per second)          |  1,507 ± 103 |        1,588 ± 80 (+5.4%) |       1,561 ± 135 (+3.6%) | 4,575 ± 403 **(+203.7%)** |    1,669 ± 198 (+10.8%) |      1,616 ± 77 (+7.2%) |
| Ingress, handshake only (per second)                      | 311.1 ± 16.7 |      313.6 ± 19.0 (+0.8%) |      303.2 ± 38.4 (-2.5%) |                  TCP only |    315.3 ± 14.3 (+1.4%) |    307.5 ± 22.8 (-1.1%) |
| Postgres through PgDog, 1 client (per second)             |  5,404 ± 344 |  6,852 ± 258 **(+26.8%)** |  6,632 ± 473 **(+22.7%)** |       5,694 ± 569 (+5.4%) |     5,379 ± 310 (-0.5%) |     5,839 ± 360 (+8.0%) |
| Postgres through PgDog, 96 clients (thousand/s)           |   26.2 ± 1.2 |   32.7 ± 2.1 **(+25.0%)** |   31.0 ± 2.2 **(+18.4%)** |        25.4 ± 1.6 (-2.9%) |      25.5 ± 1.0 (-2.7%) |      25.7 ± 1.8 (-1.6%) |
| Valkey `SET` (thousand/s)                                 |   28.2 ± 2.6 |       40.6 ± 6.2 (+43.8%) |   38.0 ± 3.1 **(+34.5%)** |        29.2 ± 1.1 (+3.5%) |      30.2 ± 2.3 (+7.0%) |      28.8 ± 2.0 (+2.0%) |
| Valkey `GET` (thousand/s)                                 |   29.8 ± 1.8 |   41.2 ± 3.4 **(+38.3%)** |   37.8 ± 2.3 **(+26.9%)** |        28.3 ± 0.6 (-4.9%) |      29.1 ± 1.5 (-2.4%) |      28.3 ± 1.7 (-5.1%) |
| ClickHouse over HTTP (per second)                         |  2,693 ± 104 |       2,807 ± 250 (+4.2%) |   2,892 ± 136 **(+7.4%)** |       2,747 ± 103 (+2.0%) |     2,535 ± 235 (-5.9%) |     2,745 ± 127 (+1.9%) |
| ClickHouse native protocol (per second)                   |  2,900 ± 105 |       3,177 ± 206 (+9.6%) |   3,168 ± 129 **(+9.3%)** |       2,937 ± 147 (+1.3%) |     2,787 ± 185 (-3.9%) |     2,919 ± 231 (+0.7%) |

</details>

<details>
<summary><b>Median latency (p50)</b></summary>

| Workload                                 |   `baseline` |                  `cilium` |                 `host-gw` |                   `http` |                  `reuse` |               `pool` |
| ---------------------------------------- | -----------: | ------------------------: | ------------------------: | -----------------------: | -----------------------: | -------------------: |
| Round trips, same node, pod IP (µs)      |   32.3 ± 3.4 |   29.0 ± 2.8 **(-10.3%)** |        33.0 ± 3.2 (+2.1%) |       32.2 ± 3.9 (-0.5%) |       31.5 ± 1.6 (-2.6%) |   32.0 ± 2.8 (-1.0%) |
| Round trips, same node, ClusterIP (µs)   |   35.8 ± 2.7 |       29.8 ± 4.6 (-16.7%) |        35.0 ± 3.3 (-2.3%) |       33.5 ± 2.3 (-6.5%) |       33.5 ± 2.2 (-6.5%) |   33.2 ± 1.3 (-7.4%) |
| Round trips, cross-node, pod IP (µs)     |   64.7 ± 2.3 |   43.7 ± 4.0 **(-32.5%)** |   49.3 ± 4.1 **(-23.7%)** |       65.2 ± 3.5 (+0.8%) |       64.3 ± 3.8 (-0.5%) |   64.5 ± 3.8 (-0.3%) |
| Round trips, cross-node, ClusterIP (µs)  |   64.3 ± 4.4 |   42.5 ± 3.6 **(-33.9%)** |   50.0 ± 3.7 **(-22.3%)** |       64.7 ± 3.8 (+0.5%) |       66.5 ± 1.0 (+3.4%) |   65.5 ± 2.8 (+1.8%) |
| New connections, same node (µs)          |  121.8 ± 7.7 |   96.0 ± 7.0 **(-21.2%)** |       121.7 ± 9.9 (-0.1%) |      123.0 ± 9.7 (+1.0%) |      116.5 ± 4.6 (-4.4%) |  123.8 ± 9.0 (+1.6%) |
| New connections, cross-node (µs)         |  295.8 ± 9.0 |  175.0 ± 9.7 **(-40.8%)** |  194.2 ± 8.4 **(-34.4%)** |     297.2 ± 18.3 (+0.5%) |     287.0 ± 10.3 (-3.0%) | 286.7 ± 17.3 (-3.1%) |
| HTTP, same node, pod IP (µs)             |  137.3 ± 6.2 |  117.5 ± 8.8 **(-14.4%)** |     156.1 ± 27.4 (+13.7%) |     142.7 ± 10.3 (+4.0%) |     145.4 ± 13.6 (+5.9%) |  130.4 ± 8.3 (-5.0%) |
| HTTP, same node, ClusterIP (µs)          | 144.6 ± 13.2 | 126.3 ± 11.9 **(-12.6%)** |       142.0 ± 7.5 (-1.8%) |     145.6 ± 11.3 (+0.7%) |      142.2 ± 8.3 (-1.6%) |  143.6 ± 6.2 (-0.6%) |
| HTTP, cross-node, pod IP (µs)            |  259.1 ± 7.9 |  174.5 ± 9.5 **(-32.6%)** | 201.0 ± 14.1 **(-22.4%)** |     264.5 ± 12.2 (+2.1%) |      257.6 ± 9.4 (-0.6%) | 272.0 ± 19.2 (+5.0%) |
| HTTP, cross-node, ClusterIP (µs)         | 274.6 ± 11.6 | 172.2 ± 10.9 **(-37.3%)** | 213.0 ± 12.3 **(-22.4%)** |     270.8 ± 11.1 (-1.4%) |     279.9 ± 12.4 (+2.0%) | 265.9 ± 14.2 (-3.2%) |
| Ingress, keep-alive (ms)                 |  1.23 ± 0.02 |  1.10 ± 0.05 **(-10.7%)** |       1.11 ± 0.09 (-9.8%) |  1.13 ± 0.07 **(-8.8%)** |      1.26 ± 0.06 (+2.1%) |  1.21 ± 0.05 (-2.1%) |
| Ingress, new connection per request (ms) |  9.77 ± 0.67 |       9.06 ± 0.20 (-7.3%) |       9.46 ± 0.89 (-3.2%) | 3.15 ± 0.25 **(-67.8%)** | 8.39 ± 0.47 **(-14.2%)** |  9.00 ± 0.41 (-7.9%) |
| Ingress, full TLS handshake (ms)         |  2.69 ± 0.14 |       2.69 ± 0.16 (-0.2%) |       2.79 ± 0.31 (+3.7%) |                   No TLS |      2.64 ± 0.09 (-2.0%) |  2.71 ± 0.19 (+0.6%) |
| Ingress, TCP connect to relay (µs)       | 121.7 ± 16.1 |     107.3 ± 12.0 (-11.8%) |      130.7 ± 23.9 (+7.4%) | 62.4 ± 17.6 **(-48.7%)** |     119.9 ± 10.3 (-1.5%) | 126.5 ± 17.0 (+3.9%) |
| Postgres through PgDog, 1 client (µs)    | 166.0 ± 11.1 |  128.7 ± 6.0 **(-22.5%)** |  134.8 ± 9.6 **(-18.8%)** |     156.5 ± 15.7 (-5.7%) |       166.0 ± 8.1 (0.0%) |  153.3 ± 7.7 (-7.6%) |
| Postgres through PgDog, 96 clients (ms)  |  2.11 ± 0.11 |  1.71 ± 0.15 **(-18.9%)** |  1.68 ± 0.19 **(-20.2%)** |      2.14 ± 0.16 (+1.5%) |      2.06 ± 0.14 (-2.5%) |  1.92 ± 0.13 (-9.2%) |
| Valkey `SET` (µs)                        | 335.0 ± 33.2 | 225.7 ± 40.1 **(-32.6%)** |     252.3 ± 42.2 (-24.7%) |     311.0 ± 10.1 (-7.2%) |     304.3 ± 25.0 (-9.2%) | 325.7 ± 28.8 (-2.8%) |
| Valkey `GET` (µs)                        | 313.7 ± 27.6 | 213.7 ± 22.3 **(-31.9%)** | 236.3 ± 15.7 **(-24.7%)** |      312.3 ± 6.0 (-0.4%) |     316.3 ± 23.6 (+0.9%) | 321.7 ± 19.4 (+2.6%) |
| ClickHouse over HTTP (ms)                |  5.41 ± 0.21 |       5.08 ± 0.39 (-6.1%) |   5.00 ± 0.26 **(-7.6%)** |      5.32 ± 0.14 (-1.8%) |      5.76 ± 0.52 (+6.3%) |  5.31 ± 0.23 (-1.9%) |
| ClickHouse native protocol (ms)          |  5.00 ± 0.00 |      4.50 ± 0.55 (-10.0%) |      4.50 ± 0.55 (-10.0%) |       5.00 ± 0.00 (0.0%) |      5.17 ± 0.41 (+3.3%) |  5.17 ± 0.41 (+3.3%) |

</details>

<details>
<summary><b>99th percentile latency (p99)</b></summary>

| Workload                                 |    `baseline` |                   `cilium` |                 `host-gw` |                 `http` |                   `reuse` |                    `pool` |
| ---------------------------------------- | ------------: | -------------------------: | ------------------------: | ---------------------: | ------------------------: | ------------------------: |
| Round trips, same node, pod IP (µs)      |   79.5 ± 10.7 |         84.3 ± 8.1 (+6.1%) |       78.5 ± 10.5 (-1.3%) |    82.2 ± 13.4 (+3.4%) |         79.5 ± 7.2 (0.0%) |       80.2 ± 11.8 (+0.8%) |
| Round trips, same node, ClusterIP (µs)   |   86.8 ± 13.5 |        87.3 ± 14.5 (+0.6%) |        80.3 ± 4.4 (-7.5%) |     80.0 ± 8.9 (-7.9%) |        80.3 ± 5.9 (-7.5%) |        82.0 ± 4.8 (-5.6%) |
| Round trips, cross-node, pod IP (µs)     |  137.2 ± 10.5 |      113.8 ± 15.4 (-17.0%) | 108.3 ± 11.5 **(-21.0%)** |   143.7 ± 21.4 (+4.7%) |      146.5 ± 16.6 (+6.8%) |      145.3 ± 14.7 (+6.0%) |
| Round trips, cross-node, ClusterIP (µs)  |  146.7 ± 20.4 |  108.2 ± 11.6 **(-26.2%)** |     114.2 ± 10.8 (-22.2%) |   144.7 ± 13.8 (-1.4%) |      150.5 ± 12.8 (+2.6%) |      147.3 ± 15.8 (+0.5%) |
| New connections, same node (µs)          |  283.2 ± 39.3 |       263.2 ± 27.8 (-7.1%) |      296.7 ± 38.7 (+4.8%) |   288.5 ± 37.2 (+1.9%) |      273.8 ± 10.9 (-3.3%) |      298.0 ± 40.2 (+5.2%) |
| New connections, cross-node (µs)         |  624.8 ± 83.8 |  406.0 ± 54.7 **(-35.0%)** | 423.8 ± 53.9 **(-32.2%)** |   659.2 ± 85.1 (+5.5%) |      604.5 ± 49.7 (-3.3%) |      594.3 ± 38.3 (-4.9%) |
| HTTP, same node, pod IP (µs)             |  400.1 ± 41.3 |       371.3 ± 46.5 (-7.2%) |      404.2 ± 91.0 (+1.0%) |   417.3 ± 45.6 (+4.3%) |      406.7 ± 46.0 (+1.6%) |      374.1 ± 31.5 (-6.5%) |
| HTTP, same node, ClusterIP (µs)          |  406.3 ± 58.4 |       389.3 ± 48.2 (-4.2%) |      424.8 ± 50.6 (+4.5%) |   417.8 ± 68.1 (+2.8%) |      384.9 ± 26.4 (-5.3%) |      385.6 ± 47.9 (-5.1%) |
| HTTP, cross-node, pod IP (µs)            |  668.4 ± 70.4 |     599.4 ± 244.8 (-10.3%) |     512.0 ± 82.3 (-23.4%) |   686.8 ± 92.6 (+2.8%) |      706.7 ± 82.0 (+5.7%) |      686.8 ± 82.7 (+2.8%) |
| HTTP, cross-node, ClusterIP (µs)         | 764.2 ± 209.0 |  498.8 ± 36.9 **(-34.7%)** |     537.0 ± 90.8 (-29.7%) |  731.1 ± 112.0 (-4.3%) |      723.7 ± 41.1 (-5.3%) |     664.9 ± 43.0 (-13.0%) |
| Ingress, keep-alive (ms)                 |   4.55 ± 0.65 |        4.40 ± 0.44 (-3.3%) |       4.21 ± 0.49 (-7.4%) |    4.16 ± 0.39 (-8.5%) |       4.60 ± 0.32 (+1.1%) |       4.63 ± 0.56 (+1.8%) |
| Ingress, new connection per request (ms) |    24.9 ± 2.8 |       30.2 ± 15.4 (+21.3%) |        24.8 ± 3.9 (-0.3%) | 9.2 ± 1.6 **(-63.1%)** |       21.6 ± 1.8 (-13.2%) |        26.2 ± 4.0 (+5.3%) |
| Ingress, full TLS handshake (ms)         |   4.48 ± 0.30 |        4.60 ± 0.33 (+2.6%) |       4.71 ± 0.71 (+5.1%) |                 No TLS |       4.50 ± 0.28 (+0.4%) |       4.51 ± 0.26 (+0.7%) |
| Ingress, TCP connect to relay (µs)       | 614.9 ± 826.1 |      337.4 ± 93.3 (-45.1%) |    484.6 ± 194.3 (-21.2%) |  278.0 ± 44.3 (-54.8%) |     438.4 ± 97.6 (-28.7%) |    371.2 ± 150.5 (-39.6%) |
| Postgres through PgDog, 1 client (µs)    |  425.6 ± 60.5 |      373.5 ± 23.5 (-12.2%) | 342.3 ± 29.5 **(-19.6%)** |   421.3 ± 80.3 (-1.0%) |      433.0 ± 50.3 (+1.7%) |      389.5 ± 38.0 (-8.5%) |
| Postgres through PgDog, 96 clients (ms)  |    36.5 ± 3.7 |        31.3 ± 3.6 (-14.4%) |        37.9 ± 7.0 (+3.8%) |     34.0 ± 2.9 (-7.0%) |        39.1 ± 5.6 (+7.0%) |        38.7 ± 5.8 (+5.9%) |
| Valkey `SET` (µs)                        | 935.0 ± 105.0 |  548.3 ± 83.7 **(-41.4%)** | 701.7 ± 97.2 **(-25.0%)** |  828.3 ± 83.5 (-11.4%) | 795.0 ± 93.0 **(-15.0%)** | 827.0 ± 47.1 **(-11.6%)** |
| Valkey `GET` (µs)                        |  817.7 ± 58.3 | 555.0 ± 106.1 **(-32.1%)** | 611.0 ± 95.8 **(-25.3%)** |   837.7 ± 60.2 (+2.4%) |      852.3 ± 63.5 (+4.2%) |     829.7 ± 129.7 (+1.5%) |
| ClickHouse over HTTP (ms)                |    14.8 ± 0.6 |         15.9 ± 3.3 (+7.1%) |    13.9 ± 0.7 **(-5.9%)** |     14.2 ± 0.9 (-4.0%) |       16.6 ± 2.2 (+11.9%) |        14.4 ± 0.8 (-2.9%) |
| ClickHouse native protocol (ms)          |    13.0 ± 0.9 |         12.7 ± 1.0 (-2.6%) |        11.8 ± 0.8 (-9.0%) |      13.0 ± 0.9 (0.0%) |       15.3 ± 2.3 (+17.9%) |        13.5 ± 1.8 (+3.8%) |

</details>

<details>
<summary><b>CPU</b></summary>

| Workload                                                  |   `baseline` |                  `cilium` |                 `host-gw` |                   `http` |                  `reuse` |                   `pool` |
| --------------------------------------------------------- | -----------: | ------------------------: | ------------------------: | -----------------------: | -----------------------: | -----------------------: |
| Round trips, same node, pod IP (µs per operation)         |   47.3 ± 3.6 |        46.4 ± 3.4 (-2.0%) |        47.8 ± 4.2 (+1.0%) |       48.7 ± 6.1 (+3.0%) |       47.4 ± 2.7 (+0.2%) |       47.1 ± 4.3 (-0.5%) |
| Round trips, same node, ClusterIP (µs per operation)      |   51.9 ± 4.9 |        47.5 ± 4.8 (-8.4%) |        49.9 ± 1.6 (-3.9%) |       48.5 ± 2.5 (-6.5%) |       49.3 ± 1.2 (-5.0%) |       48.9 ± 1.1 (-5.8%) |
| Round trips, cross-node, pod IP (µs per operation)        |   90.3 ± 3.7 |   69.5 ± 8.0 **(-23.0%)** |   71.3 ± 6.9 **(-21.0%)** |       93.3 ± 6.6 (+3.4%) |       92.3 ± 6.5 (+2.3%) |       94.1 ± 6.4 (+4.2%) |
| Round trips, cross-node, ClusterIP (µs per operation)     |   93.1 ± 7.4 |   67.1 ± 5.8 **(-28.0%)** |   71.6 ± 4.9 **(-23.1%)** |       92.1 ± 5.7 (-1.1%) |       93.7 ± 1.6 (+0.6%) |       94.5 ± 6.8 (+1.5%) |
| New connections, same node (µs per operation)             | 199.4 ± 15.0 |      182.1 ± 14.9 (-8.7%) |      203.2 ± 20.1 (+1.9%) |     203.6 ± 15.2 (+2.1%) |      189.4 ± 8.2 (-5.0%) |     209.7 ± 23.0 (+5.1%) |
| New connections, cross-node (µs per operation)            | 453.2 ± 30.8 | 300.2 ± 16.5 **(-33.8%)** | 308.1 ± 30.6 **(-32.0%)** |     474.7 ± 34.7 (+4.7%) |     447.0 ± 27.9 (-1.4%) | 436.4 ± 29.3 **(-3.7%)** |
| HTTP, same node, pod IP (µs per operation)                |   52.4 ± 3.5 |        47.7 ± 3.6 (-9.1%) |        52.2 ± 2.1 (-0.4%) |       53.2 ± 4.4 (+1.5%) |       51.9 ± 3.1 (-1.1%) |       50.8 ± 3.2 (-3.2%) |
| HTTP, same node, ClusterIP (µs per operation)             |   55.1 ± 3.1 |   49.0 ± 2.1 **(-11.2%)** |        55.2 ± 4.0 (+0.1%) |       56.4 ± 4.9 (+2.3%) |       54.2 ± 2.4 (-1.6%) |       54.2 ± 3.1 (-1.7%) |
| HTTP, cross-node, pod IP (µs per operation)               |   94.2 ± 2.9 |   68.8 ± 6.5 **(-27.0%)** |   71.9 ± 4.5 **(-23.6%)** |       95.7 ± 5.0 (+1.6%) |       95.0 ± 3.1 (+0.9%) |       93.4 ± 5.4 (-0.8%) |
| HTTP, cross-node, ClusterIP (µs per operation)            |   95.7 ± 4.9 |   66.1 ± 2.1 **(-31.0%)** |   74.4 ± 5.1 **(-22.3%)** |       97.1 ± 7.3 (+1.5%) |       95.9 ± 4.5 (+0.2%) |       94.4 ± 4.9 (-1.3%) |
| `iperf3` stream, same node (CPU seconds per run)          |  9.61 ± 0.11 |      10.02 ± 0.28 (+4.3%) |       9.81 ± 0.25 (+2.1%) |       9.61 ± 0.21 (0.0%) |      9.62 ± 0.17 (+0.1%) |      9.69 ± 0.12 (+0.9%) |
| `iperf3` stream, cross-node (CPU seconds per run)         |  9.62 ± 0.27 |  10.46 ± 0.35 **(+8.8%)** |       9.77 ± 0.26 (+1.6%) |      9.62 ± 0.18 (+0.1%) |      9.74 ± 0.22 (+1.3%) |      9.65 ± 0.16 (+0.3%) |
| `qperf` stream, same node (CPU seconds per run)           |  9.65 ± 0.19 |       9.79 ± 0.21 (+1.4%) |       9.53 ± 0.12 (-1.3%) |      9.62 ± 0.16 (-0.3%) |      9.49 ± 0.08 (-1.7%) |      9.49 ± 0.11 (-1.7%) |
| `qperf` stream, cross-node (CPU seconds per run)          |   10.5 ± 0.3 |        10.5 ± 0.3 (-0.1%) |        10.1 ± 0.3 (-3.7%) |       10.4 ± 0.2 (-1.0%) |       10.4 ± 0.1 (-1.3%) |       10.4 ± 0.3 (-1.0%) |
| `qperf` one-way latency, same node (CPU seconds per run)  |  6.73 ± 0.27 |       7.14 ± 0.27 (+6.0%) |       6.62 ± 0.15 (-1.7%) |      6.60 ± 0.15 (-2.0%) |      6.64 ± 0.07 (-1.4%) |      6.64 ± 0.06 (-1.3%) |
| `qperf` one-way latency, cross-node (CPU seconds per run) |  6.52 ± 0.10 |   7.13 ± 0.17 **(+9.5%)** |       6.60 ± 0.12 (+1.2%) |      6.60 ± 0.16 (+1.4%) |      6.67 ± 0.11 (+2.4%) |      6.66 ± 0.28 (+2.2%) |
| Ingress, keep-alive (µs per operation)                    | 615.6 ± 18.6 |  567.0 ± 28.4 **(-7.9%)** |  560.7 ± 41.1 **(-8.9%)** | 555.8 ± 25.8 **(-9.7%)** |     632.1 ± 25.8 (+2.7%) |     604.8 ± 15.0 (-1.7%) |
| Ingress, new connection per request (µs per operation)    |  4,479 ± 294 |       4,219 ± 183 (-5.8%) |       4,333 ± 391 (-3.3%) | 1,537 ± 130 **(-65.7%)** | 3,877 ± 194 **(-13.5%)** |      4,169 ± 224 (-6.9%) |
| Ingress, handshake only (µs per operation)                |  5,746 ± 319 |       6,068 ± 508 (+5.6%) |       5,905 ± 833 (+2.8%) |                 TCP only |      5,757 ± 425 (+0.2%) |      5,796 ± 495 (+0.9%) |
| Postgres through PgDog, 1 client (µs per operation)       | 250.7 ± 17.5 |  218.3 ± 8.1 **(-12.9%)** | 205.6 ± 16.3 **(-18.0%)** |     237.2 ± 27.3 (-5.4%) |     257.9 ± 17.0 (+2.9%) |     232.3 ± 18.2 (-7.3%) |
| Postgres through PgDog, 96 clients (µs per operation)     |  234.8 ± 8.3 | 198.5 ± 10.2 **(-15.5%)** | 207.3 ± 13.3 **(-11.7%)** |     240.2 ± 14.9 (+2.3%) |      245.8 ± 9.7 (+4.7%) |     246.1 ± 18.1 (+4.8%) |
| Valkey `SET` (µs per operation)                           |   83.0 ± 7.6 |   60.3 ± 9.5 **(-27.3%)** |   64.1 ± 6.8 **(-22.8%)** |       77.8 ± 2.6 (-6.2%) |       75.9 ± 6.8 (-8.5%) |       80.6 ± 7.4 (-2.9%) |
| Valkey `GET` (µs per operation)                           |   78.8 ± 6.8 |   59.4 ± 4.9 **(-24.6%)** |   61.8 ± 4.2 **(-21.5%)** |       86.4 ± 5.9 (+9.7%) |       80.5 ± 6.6 (+2.1%) |       80.9 ± 5.2 (+2.7%) |
| ClickHouse over HTTP (µs per operation)                   |  2,526 ± 107 |       2,375 ± 146 (-6.0%) |   2,355 ± 116 **(-6.7%)** |       2,481 ± 86 (-1.8%) |      2,615 ± 186 (+3.5%) |      2,484 ± 116 (-1.6%) |
| ClickHouse native protocol (µs per operation)             |   2,535 ± 89 |      2,278 ± 121 (-10.1%) |    2,297 ± 85 **(-9.4%)** |      2,504 ± 107 (-1.2%) |      2,559 ± 131 (+0.9%) |      2,513 ± 181 (-0.9%) |

</details>

<details>
<summary><b>HAProxy connections, TLS sessions and retransmits</b></summary>

| Arm        | Keep-alive, backend opened | Keep-alive, backend reused | New connections, backend opened | New connections, backend reused | New connections, full TLS | New connections, resumed TLS |
| ---------- | -------------------------: | -------------------------: | ------------------------------: | ------------------------------: | ------------------------: | ---------------------------: |
| `baseline` |                 68.2 ± 4.0 |             54,466 ± 1,903 |                           5,000 |                               0 |                2,339 ± 24 |                   2,661 ± 24 |
| `cilium`   |                 73.7 ± 6.7 |             59,614 ± 2,981 |                           5,000 |                               0 |                2,268 ± 14 |                   2,732 ± 14 |
| `host-gw`  |                 75.8 ± 2.6 |             60,596 ± 4,414 |                           5,000 |                               0 |                2,278 ± 45 |                   2,722 ± 45 |
| `http`     |                 74.8 ± 5.4 |             60,551 ± 4,057 |                           5,000 |                               0 |                    No TLS |                       No TLS |
| `reuse`    |                 55.8 ± 4.8 |             53,380 ± 2,171 |                       2.5 ± 1.5 |                       4,998 ± 2 |                2,237 ± 35 |                   2,763 ± 35 |
| `pool`     |                 67.5 ± 2.4 |             54,852 ± 2,530 |                           5,000 |                               0 |                2,311 ± 13 |                   2,689 ± 13 |

| `iperf3` retransmits per run | `baseline` |  `cilium` | `host-gw` |    `http` |   `reuse` |    `pool` |
| ---------------------------- | ---------: | --------: | --------: | --------: | --------: | --------: |
| Same node                    |  221 ± 360 |   24 ± 57 | 278 ± 445 | 401 ± 534 | 200 ± 489 | 313 ± 484 |
| Cross-node                   |  256 ± 225 | 587 ± 476 | 578 ± 458 | 418 ± 575 | 194 ± 201 | 112 ± 105 |

</details>

<details>
<summary><b>Losing a live pod</b></summary>

| Arm        | Requests | Errors | Endpoint removed after | Replacement ready after | Slowest request | Longest gap between requests | Replacement nginx restarts |
| ---------- | -------: | -----: | ---------------------: | ----------------------: | --------------: | ---------------------------: | -------------------------: |
| `baseline` |    3,319 |      0 |          152 to 254 ms |            7.3 to 7.8 s |           44 ms |                        90 ms |                          0 |
| `cilium`   |    3,276 |      0 |          163 to 203 ms |            6.2 to 7.6 s |           40 ms |                        62 ms |                          0 |
| `host-gw`  |    3,270 |      0 |          175 to 209 ms |            7.0 to 7.3 s |           31 ms |                        58 ms |                          0 |
| `http`     |    3,321 |      0 |          147 to 216 ms |            7.0 to 8.0 s |           10 ms |                        95 ms |                          0 |
| `reuse`    |    3,296 |      0 |          181 to 240 ms |            7.0 to 7.7 s |           41 ms |                        66 ms |                          0 |
| `pool`     |    3,313 |      0 |          176 to 219 ms |            7.1 to 7.9 s |           40 ms |                       126 ms |                          0 |

</details>

## Supplemental checks

These ran on 25 December 2026, one throwaway three-node cluster at a time. They ask whether things
work. Times here only place events and are not performance results, and no number here is mixed with
the studies.

The [released commands](#released-commands) are in this directory. Everything after them used
one-off drivers that are not published, so each section lists the steps to repeat it. Their setup
starts from the same cluster code, pinned images and `baseline`, `cilium` or `host-gw` settings.
Several first attempts failed on mistakes in those drivers. Each mistake was fixed and its lab rerun
in full, and the check counts below come from the final runs.

### Released commands

The current code ran once from start to finish.

| Command                                               | Ran                                     | Result                                                                                                  |
| ----------------------------------------------------- | --------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| `run.py`                                              | One round of all six arms               | 150 of 150 timed loads without errors, drops or restarts, in 6 to 7.5 minutes per cluster               |
| `controls.py fixed`                                   | All six clusters                        | 216 of 216 loads without errors, in about 12 minutes per cluster                                        |
| `controls.py rollouts`                                | One cluster                             | The table below, in 41 minutes                                                                          |
| [Policy control](./README.md#policy-negative-control) | One cluster without a policy controller | The denied pod still got HTTP 200 after 60 seconds, and the run failed as intended without writing data |

In `controls.py fixed`, every original pod restarted nginx once in all 12 of its periods and was
ready after 37.9 to 40.9 seconds. Updated pods never restarted it and were ready after 9.3 to 12.3
seconds.

| Pods stopping in `controls.py rollouts` | Client limit | Requests | Failed | Took 1 s or longer |
| --------------------------------------- | -----------: | -------: | -----: | -----------------: |
| Original app                            |          5 s |   19,228 |      1 |                  0 |
| Init + 5 s drain                        |          5 s |   61,613 |      0 |                  0 |
| Init container only                     |          5 s |   10,308 |     36 |                 36 |
| Init container only                     |         20 s |    1,340 |      0 |                 11 |

- **One request failed with HTTP 502** during the sixth update away from the original app, among
  15,216 requests in those updates. The cause is unknown. Deleting original pods one at a time
  failed 0 of 4,012.
- On the scope of the published 82,218 requests, the replay had 1 failure in 76,829.
- All 36 timeouts came from the three matched updates that stopped init-container-only pods, 36 of
  4,062 against 0 of 4,676 with the drain. With the 20 second limit, 11 requests took about 5
  seconds and then succeeded.
- None of the 120 updated pods restarted nginx.

The replay does not match requests to pod access logs, and its `rollouts.json` has a simpler layout
than the published one.

### Upgrading the example app with Argo CD

A cluster set up with `kubectl` and then handed to Argo CD has two owners for the old `config`
container. [Server-side apply](https://kubernetes.io/docs/reference/using-api/server-side-apply/)
removes a field only when every owner drops it, so the old container stays and its name collides
with the new init container.

These steps repeat it with Argo CD v3.4.4 (chart 9.7.1) and `kubectl` v1.37.2.

1. Apply the original app with `kubectl apply --server-side`, then let Argo CD sync the same
   manifest.
2. Sync the updated app without the annotation. Both Deployments fail with
   `initContainers[0].name: Duplicate value: "config"`.
3. Add `argocd.argoproj.io/sync-options: Replace=true` to both Deployments and sync.
4. Sync again, run the `kubectl` deploy, revert to the original manifest and upgrade once more.
5. After each step, compare the live objects with a server-side dry run, and check their UIDs, the
   ready pods and both routes over verified TLS.

Without the annotation, Argo CD was still failing after about five minutes of retries. The old pods
kept serving, with 0 of 250 sampled requests failed.

With [`Replace=true`](https://argo-cd.readthedocs.io/en/stable/user-guide/sync-options/), and no
`Force`, a stuck cluster recovered. Upgrades, repeated syncs, `kubectl` redeploys, plain reverts and
fresh installs also worked. All six objects kept their UIDs, both routes returned the right pages
after each step, and samples about every two seconds never showed fewer than three available pods
per app.

| Alternative                    | Why it was rejected                                                     |
| ------------------------------ | ----------------------------------------------------------------------- |
| Rename the init container      | The old container keeps running, so two containers write the config     |
| `ServerSideApply=false`        | Same duplicate error                                                    |
| Hand ownership to Argo CD once | Needs a manual production step, and the next `kubectl` deploy undoes it |

The option has costs.

- A sync overwrites manual changes to these two Deployments.
- Argo CD can report Synced after a field leaves the manifest while the live object still has it.
  The next sync that runs removes it.
- `kubectl` ignores the annotation. If it deploys before Argo CD has synced, both Deployments are
  rejected, the old pods keep serving, and Argo CD's sync then succeeds.

During these syncs 1 of 612 sampled requests timed out, while pods whose drain the test had removed
on purpose were being replaced. The missing drain is the likely cause, which was not proven.
Sampling this sparse cannot show that no other request was dropped.

Argo CD read a small chart inside the cluster. Its Git source, the repository's render plugin and a
real environment were not tested.

### HTTP, TLS and PROXY behavior

These steps repeat it on `baseline`.

1. Deploy the original app and send a fixed set of requests to both routes. Cover both workers and
   the relay, HTTP/1.1 and HTTP/2, GET, HEAD, POST and an invalid method, and PROXY v1 and v2.
2. Send them with the repository's receiver setting and again with PROXY protocol on.
3. Add certificates from an unknown authority, with a wrong name, expired and not yet valid. The two
   date cases move the client's verification time.
4. Deploy the updated app, repeat everything, compare each pair of answers, then roll back.
5. Make the init container fail, then let it recover.

All 115 checks passed, and all 220 pairs of requests matched on status, HTTP version, headers, page,
path and client address.

| Case                                           | Both versions                                                                                  |
| ---------------------------------------------- | ---------------------------------------------------------------------------------------------- |
| `/`, `/slug` and paths below them              | The right app and page, with `/slug/foo` reaching nginx as `/foo`                              |
| Repository receiver setting                    | Direct HTTPS works. With PROXY v1 or v2 it fails, and plain HTTP answered v1 with a 400        |
| PROXY protocol on                              | v1 and v2 work and carry the client address. Missing or malformed headers close the connection |
| Untrusted, misnamed or out-of-date certificate | Refused                                                                                        |
| Failing init container                         | nginx never starts, the pod gets no traffic, and it serves after recovery                      |

The updated app differs where intended. New pods were ready after 6 to 7 seconds, down from 35 to
37, nginx restarted in none of 12 pods against all 12, and a stopping pod still answered new
connections.

A follow-up tagged every request and traced it through HAProxy and nginx logs, over three updates
and one rollback. None of 96,512 requests failed. HAProxy moved 399 requests to another pod while
undrained pods stopped and none while drained pods stopped. The request rates differed, so compare
the pattern and leave the counts aside. The earlier 502 did not come back, so its cause stays
unknown. Another 291 requests took 1 to 4.1 seconds and succeeded. They were delayed before HAProxy
saw them, including outside the updates, for a reason that was not found.

### DNS, services and policies on every arm

These steps repeat it on a fresh cluster per arm.

1. Resolve Services from pods on the same node as CoreDNS and on other nodes. Use the system
   resolver and raw A, SRV and missing-name queries over UDP and TCP.
2. Send pings one byte below, at and above the limit in both directions, then fragmented pings and
   UDP.
3. Apply a policy for a same-node and a cross-node target, and probe each by pod IP and Service IP
   with an allowed pod, a denied pod and an unaffected target. Remove it and probe again.
4. Check both routes, then write, read, expire and delete Valkey keys, use a ClickHouse table over
   HTTP and native, and commit, roll back and recover from errors in Postgres through PgDog.
5. Delete one PgDog pod while querying the other pod and the Service.

All 1,881 checks passed. Each arm denied 8 of 8 policy probes, kept the allowed and unaffected
traffic working, and restored access afterwards. A replacement PgDog pod was in service after 1.02
to 1.81 seconds, none of the few queries sent meanwhile failed (at most five per arm), and 20 of 20
later queries worked.

### Nodes behind a gateway

Hetzner's private networks
[send traffic between servers through a gateway](https://docs.hetzner.com/networking/networks/technical-concepts/architecture/).
This lab imitates that path to see which setups depend on a direct one.

These steps repeat it.

1. Give each node a `/32` address inside its own network namespace, with a route to the other nodes
   through one router container. Turn redirects off on the router.
2. Confirm that all six node pairs use the router. Packets arrive with their TTL one lower, the
   router's counters rise, and no node learns another node's address directly.
3. Start K3s with one setup and test pods on every pair of nodes.
4. Add one route per node's pod range on the router, change nothing else, and test the same pods
   again.
5. Run the benchmark's service checks.

| Setup                                         | Cross-node pods without pod routes                | With pod routes               | Route errors logged before / after the routes |
| --------------------------------------------- | ------------------------------------------------- | ----------------------------- | --------------------------------------------: |
| VXLAN                                         | Work                                              | Not needed                    |                                             0 |
| `host-gw`                                     | Fail                                              | Work, all service checks pass |                                6 / 0 in 134 s |
| Cilium as measured                            | Fail, and worker pods cannot reach the API server | Work, all service checks pass |                              16 / 30 in 183 s |
| Cilium with `autoDirectNodeRoutes: false`     | Same failure                                      | Work, all service checks pass |                                             0 |
| The same, with pod routes added before Cilium | Not applicable                                    | Work from the first attempt   |                                             0 |

- The gateway's routes carried the recovered traffic. With `host-gw`, no node ever had a Flannel
  route to another node's pods.
- Cilium as measured kept logging errors while every check passed, so those errors do not show
  whether traffic works.
- With routes added first, 123 of 123 DNS and API attempts worked and no system pod restarted. That
  run also used etcd where the others used SQLite, so the startup times are not comparable.

[Cilium's routing guide](https://docs.cilium.io/en/stable/network/concepts/routing/) states the same
need. Native routing requires a network that can reach pod addresses, and automatic node routes
require a shared layer 2 network.

This is a model on one bridge, where the relay reached the workers directly. It says nothing about
Hetzner's route API, firewall, load balancer or speed. Adding or removing nodes was not tested.

### Postgres chart

These steps repeat it on `baseline`, `cilium` and `host-gw`.

1. Start an S3-compatible mock inside the cluster and confirm that the backup host name resolves
   only to it.
2. Install the repository's chart from source with backups on, three members, two PgDog pods and a
   pool of 20.
3. Check roles, replication, reads, writes, rollbacks, refused logins and backups.
4. Write rows with IDs chosen by the client, on a new connection every 0.25 seconds. Delete a
   replica, hand leadership over and back, delete the leader, delete a PgDog pod, and kill the
   leader's container six times.
5. Look up every ID on all three members.

All 57 checks passed on each network, and the network changed no outcome.

| Event                                  | Longest time without a successful write |
| -------------------------------------- | --------------------------------------: |
| Handoff, handoff back, leader deletion |                            1.5 to 3.7 s |
| Leader container killed, 18 times      |                           3.5 to 30.7 s |

- All 9,441 acknowledged rows were on all three members after 34 disruptions. Replication is
  asynchronous, so a crash can still lose an acknowledged row.
- Only 3 of the 18 kills moved leadership. Usually the same pod restarted, and repeated kills waited
  longer, in line with Kubernetes' restart delay.
- PgDog was restarted between events, because it avoids a new or returned replica for about five
  minutes. That delay was measured on `baseline` only.

Node loss, network partitions and a restore into a new cluster were not tested.

#### Open sessions and pool size

Two more `baseline` clusters kept `psql` sessions open through a handoff and a PgDog pod deletion,
with a pool of 20 and then 40. Both passed 32 of 32 checks and behaved the same.

| Session during a handoff            | What the client saw                                                |
| ----------------------------------- | ------------------------------------------------------------------ |
| Idle, through PgDog                 | Stayed connected                                                   |
| Short writes, through PgDog         | One read-only error, then the same session worked after `ROLLBACK` |
| Open uncommitted write              | Connection closed and the write rolled back. One reconnect worked  |
| Any session straight to the primary | Connection closed. Reconnects worked after about 2.4 s             |

- All 3,031 acknowledged commits were on all three members.
- In 128 transactions the connection closed before `COMMIT` was answered, and none was stored. Most
  sent `COMMIT` after the server had already closed the connection. A crash at the exact moment of a
  commit was not tested.
- With both pools full, Postgres had 44 to 47 of its 100 connections in use at a pool of 20, and 86
  to 87 at 40.
- PgDog opens a new server connection about every 0.33 seconds under a burst and refuses clients
  after 5 seconds. When clients opened transactions all at once, 0 of 20 per pod were refused at a
  pool of 20, and 7 to 19 of 40 at a pool of 40.

### Valkey chart

To repeat it on the same three networks, install the chart from source with one master and no
persistence, write through the Service and the pod name every 0.2 seconds, and delete the pod. All
121 checks passed on each network.

| After the pod was deleted                          |  VXLAN | Cilium | `host-gw` |
| -------------------------------------------------- | -----: | -----: | --------: |
| Start of the last failed write through the Service | 12.2 s | 13.2 s |    12.6 s |

The replacement kept all 16,384 hash slots, because the slot map is on the volume. The three test
keys were lost, as expected without persistence.

### ClickHouse chart

To repeat it on the same three networks, install the chart from source with two replicas, three
Keepers and backups off, and write and read through the Service over HTTP and native. Then delete a
replica, kill a replica's container, delete the Keeper leader, and scale Keeper to one member for
about 30 seconds. Look up every row on both replicas. All 173 checks passed on each network.

- All 7,353 acknowledged rows were on both replicas exactly once, over six completed runs.
- Of 135 writes that got no answer, 134 were stored.
- Without a Keeper majority, 0 of 10 writes per network were acknowledged, every read worked, and
  every pod stayed Ready.
- After a Keeper leader deletion, writes stalled for between 1.5 and 21.2 seconds. Repeating it on
  VXLAN and Cilium gave no sign that the network mattered.

### Tools image on arm64

`psql` in the tools image stopped with `undefined symbol: PQfullProtocolVersion` on arm64, because
the loader found Debian's `libpq` 17 before the copied one. The [Dockerfile](./Dockerfile) now lists
`/usr/local/lib` first. With PostgreSQL 18 and 19, on amd64 and on emulated arm64, SQL over the
network and 200 of 200 `pgbench` transactions worked. Physical arm64 hardware was not tested.

## Test conditions

- **Code and manifests.** All published records date from 24 December 2026. Commit
  [`65be5765`](https://github.com/Pandoks/pandoks.com/tree/65be57659f9890f0b5e0652ceb0a1af484ed3ba0/benchmarks/network)
  preserves the code of the first study and the original-app pairs. Commit
  [`85e58bcc`](https://github.com/Pandoks/pandoks.com/tree/85e58bcc98830fa1f2b0205fa5cc48f755a30e2a/benchmarks/network)
  preserves the code and app of the second study and the updated-app pairs. Both were committed
  after their runs.
- **Host.** 8 virtual CPUs, 22 GiB of memory, Linux 7.0.0-28 and Docker 29.8.1. All nodes shared the
  kernel, the CPUs and a software bridge.
- **Idle host.** Before each study, 60 samples of five seconds showed 3.1 ± 4.2% and 1.6 ± 1.3% CPU
  use. The samples are in [idle.jsonl](./results/idle.jsonl) and
  [initialized/idle.jsonl](./results/initialized/idle.jsonl).
- **Excluded data.** Unrelated CPU load distorted timings before 06:05 UTC on 24 December 2026. All
  of them are excluded, along with every pilot run.
- **Background load.** CPU use outside the lab had a median of 0.9% across the 900 timed loads of
  each study. It passed 5% in 45 loads of the first study and 39 of the second, and peaked at 21.4%
  and 22.0%. No result was removed for it.
- **First study.** It ran from 07:00:50 to 13:04:56 UTC. Two attempts at round 2 were cut off by a
  30-minute session limit during their fifth cluster. Their eight finished clusters were discarded
  and the whole round was rerun. From then on each cluster ran as its own command through a
  `--variant` option in [run.py](./run.py). Round 1 ran before that option existed. It selects one
  planned cluster and leaves the workloads, data format and order unchanged.
- **Second study.** Its first cluster started at 14:45:06 UTC and its last at 19:47:36. In round 5
  the fifth cluster failed during setup, before any measurement, because the nodes received an
  incomplete tools image. The four finished clusters of that round were discarded and the whole
  round was rerun.
- **Harness changes since the studies.** Every published record installed HAProxy Ingress with the
  `helm` CLI and the repository's chart values, and loaded the tools image with `k3d image import`.
  The current code installs HAProxy Ingress through K3s's `HelmChart` with a local
  `HelmChartConfig`, and preloads images before the nodes start, which avoids
  [k3d-io/k3d#1756](https://github.com/k3d-io/k3d/issues/1756). Services can be younger at the first
  load, and any effect on timings was not measured. The current code
  [works from start to finish](#released-commands), and its records never mix with the published
  studies.
- **Ingress path.** The client pod sent requests to the relay, which added PROXY protocol and
  forwarded them to NodePort 30443 on the two workers. HAProxy Ingress terminated TLS and connected
  directly to the example pods' IPs on port 8080. The `http` arm used NodePort 30080 without TLS.
- **Database path.** The same client pod connected across nodes to PgDog on port 6432, which
  connects to Postgres on 5432, to Valkey on 6379, and to ClickHouse on 8123 for HTTP and 9000 for
  the native protocol. All of these were private connections without TLS. The example app is static
  and makes no database calls, so these loads are separate from the ingress loads.
- **Lab-only settings.** HAProxy ran two threads without CPU pinning, the app had one pod per node,
  and every database pod shared one worker while the load client ran on the other.
  [measure.py](./measure.py) lists the exact load settings.
- **Software.** K3s v1.36.5+k3s1, Cilium 1.20.6, HAProxy 2.8.31 in the ingress and 3.0.11
  (`3.0.11-1+deb13u5`) in the relay, PgDog 0.1.69, Postgres 18.6, Valkey 9.1.3 and ClickHouse
  25.12.11.4. APT packages in the tools Dockerfile are unpinned, so later image rebuilds pick up
  newer Debian revisions such as HAProxy `3.0.11-1+deb13u6`.
- **Load tools.** `netperf` 2.7.1, `iperf3` 3.18, `qperf` 0.4.11, `oha` 1.17.0, `pgbench` 18.6 and
  `redis-benchmark` 8.0.2.

## What this does not show

- The relay stands in for a Hetzner load balancer. No physical network, provider load balancer or
  Cloudflare edge was measured.
- The public website on Cloudflare Pages and the API on API Gateway and Lambda were not tested.
- [K3s](https://docs.k3s.io/networking/basic-network-options) requires layer 2 between nodes for
  `host-gw`. The measured Cilium setup used
  [automatic direct node routes](https://docs.cilium.io/en/stable/network/concepts/routing/), which
  have the same requirement. Cilium without them was checked for function only, and its tunnel mode
  was not tested.
- BBR was not tested. The host offered only `reno` and `cubic`. The BBR module existed but was not
  loaded, and loading it would have changed a kernel shared with other work.
- The rolling-update and same-cluster tests used `baseline` networking only.
- Six clusters per arm can show repeated, large differences. They cannot settle small ones or
  describe rare tail events.
- The database charts were checked for function only. The scored database loads used one server
  each.

## Data

| Data set              | Raw records                                                                                                                      | Summary                                                      |
| --------------------- | -------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------ |
| First study           | [raw.jsonl](./results/raw.jsonl)                                                                                                 | [summary.csv](./results/summary.csv)                         |
| Second study          | [initialized/raw.jsonl](./results/initialized/raw.jsonl)                                                                         | [initialized/summary.csv](./results/initialized/summary.csv) |
| Fresh pairs           | [original](./results/initialized/pairs-original.jsonl) and [init + 5 s drain](./results/initialized/pairs-initialized.jsonl) app | Tables above                                                 |
| Same-cluster switches | [fixed.jsonl](./results/initialized/fixed.jsonl)                                                                                 | Tables above                                                 |
| Rolling updates       | [rollouts.json](./results/initialized/rollouts.json)                                                                             | Tables above                                                 |

Raw study files have one record per cluster. The summaries list every metric with its mean, median,
p99, standard deviation, change and paired counts. The
[README](./README.md#check-the-published-results) shows how to rebuild them and recompute the
smaller tests.

The idle CPU samples, same-cluster switches, rolling updates and policy control came from one-off
scripts that are not published. [controls.py](./controls.py) repeats the switches and the rolling
updates, and the [README](./README.md) has the steps for the other two. The published rolling-update
records also hold extra sampling and pod access log checks that `controls.py` leaves out.
