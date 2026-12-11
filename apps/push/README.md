# Push

Sends APNs and FCM push notifications. It runs as the `push` Deployment in the `main` namespace and
is reachable only inside the cluster at `http://push.main.svc.cluster.local`.

```mermaid
graph LR
    Caller[In-cluster caller] -->|HTTP| API[push API]
    API -->|devices, jobs| Postgres[(Postgres<br/>push_jobs, push_devices)]
    Postgres -->|NOTIFY on enqueue, leased claims| Workers[push workers]
    Workers -->|HTTP/2| APNs[APNs production / sandbox]
    Workers -->|HTTP/2| FCM
```

## API

| Method   | Path                  | Body                                                                   | Response                                            |
| -------- | --------------------- | ---------------------------------------------------------------------- | --------------------------------------------------- |
| `PUT`    | `/devices/{token}`    | `{"platform", "apns_environment", "app", "user_id", "kind"}`           | `204`                                               |
| `DELETE` | `/devices/{token}`    |                                                                        | `204`                                               |
| `POST`   | `/notifications`      | `{"app", "push_type", "user_ids", "tokens", "apns", "fcm", "send_at"}` | `201 {"id"}`                                        |
| `DELETE` | `/notifications/{id}` |                                                                        | `204`, or `404` if no part is waiting or being sent |

- `platform` is `ios` (raw APNs token) or `android` (FCM token). iOS devices need
  `apns_environment`: `sandbox` for development-signed builds, `production` otherwise. `app` is the
  bundle ID or package name and is the APNs topic. `kind` is `device` or `liveactivity` for Live
  Activity push-to-start and update tokens.
- `push_type` is `alert`, `background`, or `liveactivity`. `liveactivity` sends only to
  `liveactivity` tokens with topic `<app>.push-type.liveactivity`; the others send only to `device`
  tokens. `background` sends with APNs priority 5.
- A notification goes to every registered token of `user_ids`, or to the registered `tokens`, now or
  at `send_at`; it can't set both, or list an empty one. `apns` is the APNs JSON payload sent as is,
  and `fcm` is the FCM v1 `message` without `token`. iOS tokens are skipped without `apns` and
  Android tokens without `fcm`.
- Cancelling removes the parts of a notification no worker has claimed, retries waiting out their
  backoff included. A claimed part still goes out, even one waiting for a free send slot, and so do
  its retries.

```sh
curl -X PUT http://push.main.svc.cluster.local/devices/$TOKEN -d '{
  "platform": "ios", "apns_environment": "production", "kind": "device",
  "app": "com.pandoks.app", "user_id": "42"
}'
curl -X POST http://push.main.svc.cluster.local/notifications -d '{
  "app": "com.pandoks.app", "push_type": "alert", "user_ids": ["42"],
  "apns": {"aps": {"alert": {"title": "Hi"}}},
  "fcm": {"notification": {"title": "Hi"}},
  "send_at": "2026-11-01T09:00:00Z"
}'
```

## Delivery

- A notification is split into jobs of at most 500 recipients in `push_jobs`, grouped by
  notification ID, so a fan-out spreads across every replica. Each pod runs 32 jobs and 1,000 sends
  at a time, each job under a 30-second lease that it renews while sending. Delivery is at least
  once: a replica that dies mid-job leaves the job to another worker once the lease runs out, within
  30 seconds, and that worker sends it again. A stopping replica starts no more sends and requeues
  the tokens it hasn't sent.
- A job ends in one transaction that deletes unregistered tokens, requeues retries grouped by delay
  bucket as new jobs, and deletes the completed job. If that fails, the worker retries the job after
  1, 2, 4, and 8 seconds, then drops it and logs an error.
- Each pod opens at most 5 Postgres connections: LISTEN holds one, and the jobs and the API share
  the other 4. A job takes one only briefly to claim, read its devices, heartbeat, and finish, never
  across sends, so the 32 jobs and the API wait on them only while others make those short calls. A
  rollout runs up to 4 pods at once, the 2 old ones still draining for up to 50 seconds beside the 2
  new ones, so push stays within 20 of the 25 connections PgDog leaves free.
- Database calls time out after 5 seconds, and `GET /readyz` fails while Postgres is unreachable.
- APNs `429` and `5xx` and FCM `429` and `5xx` are retried 4 times with exponential backoff, or
  after FCM's `Retry-After` as given if that's longer; APNs sends none. The first retry waits at
  least a minute after an APNs `5xx` or FCM `429` and 10 seconds after an FCM `5xx` or a failed
  connection. Retries are grouped by second-rounded delay so a slow `Retry-After` never holds back
  faster tokens. A send whose next retry would wait over 8 minutes fails instead, so a stale alert
  is dropped and an APNs `5xx` stops retrying after 15 minutes. A retry of a `user_ids` notification
  skips a token registered to another user meanwhile.
- Tokens APNs reports as `410` or `BadDeviceToken` are deleted, and so are FCM tokens reported as
  `UNREGISTERED`, or as `INVALID_ARGUMENT` when another token took the same message. A device that
  registered again while the job ran keeps its token.

## Setup

It reads `AppleTeamId`, `AppleApnsKeyId`, and `AppleApnsKey` (the `.p8` contents, a P-256 key; push
won't start with another) from [infra/secrets.ts](/infra/secrets.ts), and
`FirebaseServiceAccountJson` from [infra/firebase.ts](/infra/firebase.ts). Set the Apple secrets on
every stack:

```sh
pulumi config set --secret --stack <stack> AppleTeamId
pulumi config set --secret --stack <stack> AppleApnsKeyId
pulumi config set --secret --raw --stack <stack> AppleApnsKey < AuthKey_XXXXXXXXXX.p8
```

For the core stacks (`production` and `dev`), [infra/firebase.ts](/infra/firebase.ts) enables the
Firebase/FCM APIs, registers `templates/mobile`'s Android app (`com.pandoks.mobiletemplate`), and
creates the `push-service` service account with `roles/firebasecloudmessaging.admin` in
`pandoks-prod` (`production`) or `pandoks-dev` (`dev`), exporting `FirebaseServiceAccountJson`
(secret) and `FirebaseMobileTemplateAndroidConfig` as Pulumi stack outputs. Create both Google Cloud
projects by hand in the [console](https://console.cloud.google.com/projectcreate), since a service
account can't create projects without an organization.

Deploying `dev` locally needs Google Application Default Credentials:

```sh
gcloud auth application-default login
gcloud auth application-default set-quota-project pandoks-dev
```

Production deploys from CI authenticate via Workload Identity Federation scoped to GitHub's
`production` environment; `./scripts/bootstrap.sh` provisions the `github` Workload Identity pool,
OIDC provider, `github-actions` service account with least-privilege IAM roles, and the
`GCP_WORKLOAD_IDENTITY_PROVIDER` and `GCP_SERVICE_ACCOUNT` repository variables.

## Development

| Command            | Description                                       |
| ------------------ | ------------------------------------------------- |
| `pnpm local:build` | Builds the image as `localhost:12345/push:latest` |
| `pnpm local:push`  | Pushes the image to the local k3d registry        |
| `pnpm test`        | Runs the tests against real Postgres              |

The tests run the service against fake APNs and FCM servers and need Postgres (`PG*` variables):

```sh
docker run -d --rm --name push-postgres -e POSTGRES_PASSWORD=postgres -p 5432:5432 postgres:18
PGHOST=localhost PGUSER=postgres PGPASSWORD=postgres pnpm test
```
