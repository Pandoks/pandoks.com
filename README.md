<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="96" height="96">
  </a>

  <h1>Pandoks</h1>

  <p>
    <strong>Everything Pandoks, in one&nbsp;monorepo.</strong><br>
    SvelteKit, AWS Lambda, Pulumi, and K3s for
    <a href="https://pandoks.com"><strong>pandoks.com</strong></a>.
  </p>

  <p>
    <a href="https://github.com/Pandoks/pandoks.com/actions/workflows/pipeline.yaml"><img src="https://github.com/Pandoks/pandoks.com/actions/workflows/pipeline.yaml/badge.svg" alt="Pipeline"></a>
    <a href="https://github.com/Pandoks/pandoks.com/actions/workflows/security-audit.yaml"><img src="https://github.com/Pandoks/pandoks.com/actions/workflows/security-audit.yaml/badge.svg" alt="Security Audit"></a>
    <br>
    <a href="https://nodejs.org/"><img src="https://img.shields.io/badge/Node.js-24-5FA04E?logo=nodedotjs&logoColor=white" alt="Node.js 24"></a>
    <a href="https://pnpm.io/"><img src="https://img.shields.io/badge/pnpm-12-F69220?logo=pnpm&logoColor=white" alt="pnpm 12"></a>
    <a href="https://www.pulumi.com/docs/"><img src="https://img.shields.io/badge/Pulumi-IaC-8A3391?logo=pulumi&logoColor=white" alt="Pulumi"></a>
    <a href="https://k3s.io/"><img src="https://img.shields.io/badge/K3s-Kubernetes-FFC61C?logo=k3s&logoColor=black" alt="K3s"></a>
    <a href="https://mise.jdx.dev/"><img src="https://img.shields.io/badge/mise-toolchain-8B5CF6" alt="Managed with mise"></a>
  </p>

  <p>
    <samp>
      <a href="#getting-started"><strong>Start</strong></a> ·
      <a href="#repository-layout">Layout</a> ·
      <a href="#local-kubernetes">Local&nbsp;K3s</a><br>
      <a href="#infrastructure">Infra</a> ·
      <a href="#device-login">Devices</a> ·
      <a href="#new-org-setup">New&nbsp;org</a>
    </samp>
  </p>
</div>

---

## Getting Started

Install [Git](https://git-scm.com/downloads) and activate
[mise](https://mise.jdx.dev/installing-mise.html). Run scripts from the repo root (`--help` lists
options).

- **Developer laptop** — `./scripts/setup.sh`
- [**Always-on dev host**](#device-login) — `./scripts/setup.sh --device`
- [**New AWS org**](#new-org-setup) — follow the 6-step admin walkthrough

### Developer setup

Ask an admin for repo access and `pandoks-dev` AWS SSO, then run setup.

```sh
./scripts/setup.sh
```

> [!NOTE]
> **`Setup complete` confirms Pulumi access and you're ready for local work.**
>
> No personal stack or production, Cloudflare, OVH, Hetzner, or DigitalOcean credentials required.

| Common task                            | Command                       |
| :------------------------------------- | :---------------------------- |
| Refresh expired AWS SSO                | `pnpm sso`                    |
| Verify AWS identity                    | `aws sts get-caller-identity` |
| Check local web proxy                  | `pnpm exec portless doctor`   |
| Start site (after resolving warn/fail) | `pnpm --filter web dev`       |
| Type-check workspace                   | `pnpm check`                  |
| Run web unit tests                     | `pnpm --filter web test:unit` |

<details>
<summary><strong>Add a developer</strong></summary>

1. **IAM Identity Center (`us-west-1`)** — In **Users → Add user**, grant `pandoks-dev`
   `AdministratorAccess` (leave production unassigned, or `ReadOnlyAccess` for logs; admins get
   both).
2. **Access** — Invite them to the GitHub repo (and [Tailscale](https://tailscale.com/download) for
   cloud clusters).
3. **Onboarding** — Have them run `./scripts/setup.sh`.

</details>

## Repository Layout

| Directory                             | Contents                                                                                               |
| :------------------------------------ | :----------------------------------------------------------------------------------------------------- |
| [`apps/web`](./apps/web/)             | SvelteKit site and blog on Cloudflare Pages                                                            |
| [`apps/functions`](./apps/functions/) | AWS Lambda for Notion webhooks and scheduled SMS                                                       |
| [`apps/example`](./apps/example/)     | Example app deployed to local, dev, and prod K3s                                                       |
| [`packages/`](./packages/)            | Svelte UI, Pulumi helpers, Helm charts, images, and tests                                              |
| [`infra/`](./infra/)                  | [Pulumi](https://www.pulumi.com/docs/): AWS, Cloudflare, GitHub, Tailscale, OVH, Hetzner, DigitalOcean |
| [`k3s/`](./k3s/)                      | [Kustomize overlays and Argo CD](./k3s/README.md) for local, dev, and prod                             |
| [`scripts/`](./scripts/)              | Setup, bootstrap, [cluster CLI](./scripts/cluster/README.md), lint, and formatting                     |
| [`templates/`](./templates/)          | Desktop and mobile starters, never deployed                                                            |

- **On push** — GitHub Actions checks affected packages and publishes branch images and charts to
  GHCR.
- **On `main`** — Pages deploys site edits, CI applies `production` Pulumi changes, and Argo CD
  syncs production K3s.

## Local Kubernetes

Run a local K3s mirror in [Docker](https://docs.docker.com/get-docker/) with [k3d](https://k3d.io/).
It needs no AWS login or Pulumi stack: its secrets are placeholders in
`k3s/overlays/local/cluster-secrets.yaml`.

```sh
pnpm local:init
```

**Teardown** — `pnpm local:destroy` deletes the cluster, local dependencies, and Docker volumes.

<details>
<summary><strong>Run local cluster steps individually</strong></summary>

Bootstrap Helm charts and CRDs once on a fresh cluster before applying the `local` overlay.

```sh
pnpm cluster k3d deps up
pnpm cluster k3d up
pnpm local:build && pnpm local:push
pnpm cluster deploy local --bootstrap --kubeconfig "$(k3d kubeconfig write local-cluster)"
pnpm cluster deploy local --kubeconfig "$(k3d kubeconfig write local-cluster)"
```

Related guides: [Cluster CLI](./scripts/cluster/README.md) · [K3s](./k3s/README.md) ·
[Chart tests](./packages/e2e/README.md)

</details>

## Infrastructure

| Stack        | Deployment                                                                            |
| :----------- | :------------------------------------------------------------------------------------ |
| Personal     | Developer · isolated per-stack app API                                                |
| `dev`        | Admin · shared K3s, runners, backups, device login                                    |
| `production` | CI on `main` only · site, prod API, Tailscale ACL, GitHub, OVH, Hetzner, DigitalOcean |

- **AWS accounts** — Personal and `dev` use `pandoks-dev`; `production` uses `pandoks-production`.
- **APIs** — `api.<name>.pandoks.com` (personal), `api.dev.pandoks.com`, and `api.pandoks.com`.
- **State & secrets** — Cloudflare R2 (`Pulumi.yaml` for non-production, `mise.toml` for
  `production`) with AWS KMS encryption; shared configs ship by PR. Cluster secrets are mirrored to
  SSM `/kubernetes/<prod|dev>/<Name>` and synced in by External Secrets Operator
  ([k3s/README.md](./k3s/README.md#secrets)).

> [!IMPORTANT]
> **Never deploy the `production` Pulumi stack locally.**
>
> Any full `pulumi up --stack dev` can start or finish deleting nodes on the shared dev cluster.
> Check [pending retirements](./k3s/README.md#cloud-clusters) before applying unrelated changes. Use
> `pnpm cluster scale dev` for count changes.
>
> For a first deploy, merge the setup PR to `main` and wait for
> [deploy-infra.yaml](./.github/workflows/deploy-infra.yaml) before deploying `dev`.

<details>
<summary><strong>Create a personal stack</strong></summary>

Replace `alice` with your stack name to copy `dev` config and deploy `api.alice.pandoks.com`.

```sh
stack=alice
pulumi stack init "$stack" --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev \
  && pulumi up --stack "$stack"
```

| Task                        | Command                               |
| :-------------------------- | :------------------------------------ |
| Restore in a fresh checkout | `pulumi config refresh --stack alice` |
| Preview changes             | `pulumi preview --stack alice`        |
| Deploy changes              | `pulumi up --stack alice`             |

</details>

<details>
<summary><strong>Run a command against production</strong></summary>

Prefix each production command with `mise -E production exec --`. It loads the AWS profile and state
bucket from [mise.toml](./mise.toml) for that command only.

```sh
pnpm sso --profile pandoks-production
mise -E production exec -- aws sts get-caller-identity
```

> [!WARNING]
> A mistyped environment name silently uses dev. If Pulumi offers to create a `production` stack,
> decline.

A plain `AWS_PROFILE=pandoks-production` prefix isn't enough: outside CI, `mise exec` and shims
reset it to `pandoks-dev` or the saved device profile ([mise.toml](./mise.toml)). Override
`AWS_CONFIG_FILE` in gitignored `mise.local.toml` if you need custom profiles.

</details>

## Device Login

Always-on hosts use a client certificate (default 365 days, configurable 1–3650 via `--days`; access
ends when the 10-year root CA expires) to request one-hour IAM Roles Anywhere sessions in
**`pandoks-dev` only**.

- **Admin** — Deploy `dev` first; requires admin SSO access on `pandoks-dev` and
  `pandoks-production`.
- **Host** — OpenSSL 3.5+ for `ML-DSA-65` (on macOS, put Homebrew OpenSSL before `/usr/bin` on
  `PATH`).
- **mise** — Automatically installs `aws_signing_helper` on macOS/Linux and loads
  `~/.pandoks/device-login/` across worktrees.

> [!IMPORTANT]
> Whenever setup uses SSO, it runs `aws sso logout` afterward — **clearing all cached AWS SSO
> sessions on this host**.

```sh
./scripts/setup.sh --device
```

1. Enter a unique device name at the prompt (or pass `--device my-host`).
2. Confirm the targeted `pulumi up --stack dev` if the host is new.
3. Open a PR for `Pulumi.dev.yaml` so later deploys keep the host allowlisted.

Verify in a fresh shell (look for `assumed-role/device-login/`):

```sh
aws sts get-caller-identity --query Arn --output text
```

<details>
<summary><strong>Renew, revoke, disable, and rotate CA</strong></summary>

Set `DeviceLoginPolicyArns` in `Pulumi.dev.yaml` to narrow the default `AdministratorAccess` in dev.

#### Renew or set custom lifetime

Rerun `./scripts/setup.sh --device` and press Enter to keep the saved name.

| Rerun behavior           | Result                                        |
| :----------------------- | :-------------------------------------------- |
| 30+ days left            | Reuses the valid certificate                  |
| Under 30 days or expired | Renews automatically for 365 days             |
| `--days N` (1–3650)      | Forces immediate reissue with custom lifetime |

Two-year example (or forced early renewal without deleting `.pem`):

```sh
./scripts/setup.sh --device --days 730
```

#### Revoke a host

Renewal leaves older unexpired certificates valid. Revoking the device name blocks new sessions for
every cert with that name (live 1-hour sessions last until expiry unless
[revoked in IAM](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_revoke-sessions.html)).

1. Move the name from `DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames` in
   `Pulumi.dev.yaml`.
2. Merge the PR and run `pulumi up --stack dev`. Re-enroll under a new name.

#### Emergency disable

Sign in with admin SSO so commands keep working while device login is disabled.

```sh
pnpm sso --profile pandoks-dev
profile_arn=$(AWS_PROFILE=pandoks-dev pulumi stack output --stack dev DeviceLoginProfileArn)
anchor_arn=$(AWS_PROFILE=pandoks-dev pulumi stack output --stack dev DeviceLoginTrustAnchorArn)
aws rolesanywhere disable-profile --profile pandoks-dev --profile-id "${profile_arn##*/}"
aws rolesanywhere disable-trust-anchor --profile pandoks-dev --trust-anchor-id "${anchor_arn##*/}"
```

Re-enable after fixing (rotate the CA below first if leaked):
`AWS_PROFILE=pandoks-dev pulumi up --refresh --run-program --stack dev`.

#### Rotate a leaked CA

Keep device login disabled until rotation finishes.

1. Remove the CA cert config and signing key:

   ```sh
   AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate \
     && aws ssm delete-parameter --profile pandoks-production --region us-west-1 \
       --name /device-login/ca-key
   ```

2. If hosts had `AdministratorAccess`, revoke the
   [dev R2 token](https://developers.cloudflare.com/r2/api/tokens/) in Cloudflare and delete its SSM
   copy:

   ```sh
   aws ssm delete-parameter --profile pandoks-dev --region us-west-1 \
     --name /pulumi/r2-state-credentials
   ```

3. Wait at least 30 seconds, then run `./scripts/bootstrap.sh` to create the new CA (and replacement
   R2 token if deleted).
4. Rotate exposed dev secrets at their source and merge the updated `Pulumi.dev.yaml`.
5. Restore access and re-enroll every host:

   ```sh
   AWS_PROFILE=pandoks-dev pulumi up --refresh --run-program --stack dev
   ```

   Then rerun `./scripts/setup.sh --device` on each host.

</details>

## New-Org Setup

One-time admin bootstrap provisions AWS, Cloudflare, and GitHub prerequisites, the device CA, and
**empty** `production` and `dev` stacks.

| Target     | Provisioned                                   |
| :--------- | :-------------------------------------------- |
| Cloudflare | R2 state buckets (`production` and `dev`)     |
| Production | KMS key, SSM R2 token, CA key, CI role, stack |
| Dev        | KMS key, SSM R2 token, stack                  |
| Repo       | GitHub vars and CA cert in `Pulumi.dev.yaml`  |

<details>
<summary><strong>Set up a new org (6 steps)</strong></summary>

#### 1. Prepare accounts and repo config

1. **AWS Organizations** — Create `pandoks-production` and `pandoks-dev` with unique root emails.
2. **IAM Identity Center (`us-west-1`)** — Enable SSO and assign your user `AdministratorAccess` on
   both accounts.
3. **Providers** — Ensure GitHub repo admin, Cloudflare R2 + `pandoks.com` zone, and OpenSSL 3.5+.

Update repo config:

- **`.aws/config`** — `sso_start_url` and both AWS account IDs.
- **`Pulumi.yaml`** (non-production), `PULUMI_PRODUCTION_BUCKET` in `scripts/bootstrap.sh`, and
  `PULUMI_BACKEND_URL` in `mise.toml`, `.github/workflows/deploy-infra.yaml`, and
  `.github/workflows/sync-notion.yaml` — fresh R2 buckets and Cloudflare ID.
- **`Pulumi.production.yaml` & `Pulumi.dev.yaml`** — set `aws:allowedAccountIds` per account.

Clear old entries before bootstrapping:

- `Pulumi.production.yaml` and `Pulumi.dev.yaml` — `secretsprovider`, `encryptedkey`, and all
  `secure:` entries.
- Dev stack — `DeviceLoginCaCertificate`.
- GitHub — any stale `AWS_ROLE_ARN` repo variable.

Reusing an existing org or switching non-AWS provider accounts? Check **Switching provider
accounts** under **Manage cloud clusters and reference** below before continuing.

#### 2. Run bootstrap

Expect AWS SSO, GitHub, Cloudflare, and two R2 API token prompts. Existing stacks are skipped.

```sh
./scripts/bootstrap.sh
```

#### 3. Request EC2 GPU quotas

> [!NOTE]
> Both stacks bake GPU runner AMIs (`g6.xlarge` and `g5g.2xlarge`) in `us-west-2`
> ([infra/runner/ami.ts](./infra/runner/ami.ts)). New AWS accounts start with **0 On-Demand G and VT
> vCPUs** (`L-DB2E81BA`), so the first deploy fails with `VcpuLimitExceeded` until approved.

Include only accounts that need an increase, then wait for approval before deploying (new accounts
can also hit `PendingVerification`):

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

#### 4. Set required secrets on both stacks

List every required secret name without printing values:

```sh
sed -n "s/.*requireSecret('\([^']*\)').*/\1/p" infra/secrets.ts
```

Sign in once:

```sh
pnpm sso --profile pandoks-production
```

Then, for each key, set it on both stacks (append `--raw < file` for multiline values):

```sh
pulumi config set --secret --stack dev NotionApiKey
mise -E production exec -- pulumi config set --secret --stack production NotionApiKey
```

For a new `HetznerOriginTlsKey`, generate each stage's key and CSR (`vps.origin.dev.csr` /
`vps.origin.prod.csr`) with [`infra/vps/vps.openssl.conf`](./infra/vps/vps.openssl.conf), set the
private key as `HetznerOriginTlsKey`, delete `/tmp/origin.key`, and commit only the `.csr` files:

```sh
openssl req -new -newkey rsa:2048 -nodes -config infra/vps/vps.openssl.conf \
  -keyout /tmp/origin.key -out infra/vps/vps.origin.dev.csr
```

#### 5. Deploy `production` via PR to `main`

> [!WARNING]
> Production replaces the tailnet ACL.

Stage tracked changes only (`git add -u` picks up updated `.csr` files and provider-account edits
while excluding untracked private keys):

```sh
git switch -c infra/new-org \
  && git add -u \
  && git commit -m "update(infra): configure new org stacks" \
  && git push -u origin HEAD \
  && gh pr create
```

> [!IMPORTANT]
> Merge to `main` and wait for [deploy-infra.yaml](./.github/workflows/deploy-infra.yaml) to finish
> (reserve manual `workflow_dispatch` for recovery). Production owns the Tailscale ACL tags required
> by `dev`.

#### 6. Deploy `dev` locally

```sh
git switch main && git pull && pulumi up --stack dev
```

Once live, [enroll hosts](#device-login) or bring up cloud clusters below.

</details>

<details>
<summary><strong>Manage cloud clusters and reference</strong></summary>

#### Cloud clusters

1. Configure `CLUSTERS` in [`infra/vps/vps.ts`](./infra/vps/vps.ts) (see
   [k3s/README.md](./k3s/README.md#cloud-clusters)) and merge to deploy `production`.
2. From updated `main`, run `pnpm cluster scale dev` to update dev and finish any pending node
   retirements.
3. Wait for Tailscale proxy `<dev|prod>-cluster` (nodes join as `<stage>-<cluster>-<pool>-<n>`),
   then deploy `dev`.

   ```sh
   tailscale configure kubeconfig dev-cluster \
     && pnpm cluster deploy dev --bootstrap \
     && pnpm cluster deploy dev
   ```

4. For one-time `prod` cluster bring-up (separate from the `production` Pulumi stack, with Argo CD
   syncing `main` afterward) run the following commands.

   ```sh
   tailscale configure kubeconfig prod-cluster \
     && pnpm cluster deploy prod --bootstrap \
     && pnpm cluster deploy prod
   ```

#### Resource names

- **R2 buckets** — `pandoks-pulumi-state` (prod), `pandoks-pulumi-state-nonproduction` (dev)
- **KMS aliases** — `alias/pulumi-nonproduction` (dev), `alias/pulumi-production` (prod)
- **GitHub OIDC role** — `PandoksGithubActions`
- **SSM (both accounts)** — `/pulumi/r2-state-credentials`
- **SSM (production)** — `/device-login/ca-key`
- **SSM (cluster secrets)** — `/kubernetes/<prod|dev>/*`
- **GitHub vars** — `AWS_ROLE_ARN`, `AWS_REGION`
- **Dev config** — `DeviceLoginCaCertificate` in `Pulumi.dev.yaml`

#### Switching provider accounts

Release or rename conflicting S3 buckets, API domains, and Cloudflare/OVH/Hetzner/DigitalOcean
resources first.

| Provider   | Update before switching accounts            |
| :--------- | :------------------------------------------ |
| Cloudflare | Domain and Pages project                    |
| GitHub     | Organization, repo, and GHCR registry       |
| Tailscale  | Owner, domain, hostnames, and cluster admin |
| OVH        | Application key and VPS                     |
| Hetzner    | API key and VPS                             |

Also check `infra/`, `k3s/`, `apps/example/kube/`, `scripts/cluster/deploy.sh`,
`.github/workflows/`, and `renovate.json`.

</details>

---

<p align="center">
  <a href="#pandoks">
    <img src="./apps/web/static/favicon/favicon.svg" width="32" height="32" alt="Pandoks">
  </a>
  <br>
  <samp>
    <a href="https://pandoks.com">pandoks.com</a> ·
    <a href="#getting-started">Start</a> ·
    <a href="#pandoks">Top</a>
  </samp>
</p>
