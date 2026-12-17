<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="96" height="96">
  </a>

  <h1>Pandoks</h1>

  <p>
    <strong>Everything Pandoks, in one monorepo.</strong><br>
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
[mise](https://mise.jdx.dev/installing-mise.html). Run from the repo root (both scripts accept
`--help`).

| Workflow                                | Command                       |
| :-------------------------------------- | :---------------------------- |
| **Developer laptop**                    | `./scripts/setup.sh`          |
| [**Always-on dev host**](#device-login) | `./scripts/setup.sh --device` |
| [**New AWS org**](#new-org-setup)       | `./scripts/bootstrap.sh`      |

### Developer setup

Ask an admin for repo access and `pandoks-dev` AWS SSO, then run setup.

```sh
./scripts/setup.sh
```

> [!NOTE]
> **`Setup complete` confirms Pulumi access and you're ready for local work.**
>
> No personal stack or production, Cloudflare, or Hetzner credentials required.

| Common task                   | Command                       |
| :---------------------------- | :---------------------------- |
| Refresh expired AWS SSO       | `pnpm sso`                    |
| Verify AWS identity           | `aws sts get-caller-identity` |
| Check local web proxy         | `pnpm exec portless doctor`   |
| Start site (if doctor passes) | `pnpm --filter web dev`       |
| Type-check workspace          | `pnpm check`                  |
| Run web unit tests            | `pnpm --filter web test:unit` |

<details>
<summary><strong>Add a developer</strong> &nbsp; <sup><samp>ADMIN</samp></sup></summary>

1. **IAM Identity Center (`us-west-1`)** — Open **Users → Add user** and grant `AdministratorAccess`
   on `pandoks-dev` (leave production unassigned, or `ReadOnlyAccess` for logs; admins get both).
2. **Access** — Invite them to the GitHub repo (and [Tailscale](https://tailscale.com/download) for
   cloud clusters).
3. **Onboarding** — Have them run `./scripts/setup.sh`.

</details>

## Repository Layout

| Directory                             | Contents                                                                                        |
| :------------------------------------ | :---------------------------------------------------------------------------------------------- |
| [`apps/web`](./apps/web/)             | SvelteKit site and blog on Cloudflare Pages                                                     |
| [`apps/functions`](./apps/functions/) | AWS Lambda for Notion webhooks and scheduled SMS                                                |
| [`apps/example`](./apps/example/)     | Example app deployed to local, dev, and prod K3s                                                |
| [`packages/`](./packages/)            | Svelte UI, Pulumi helpers, Helm charts, images, and tests                                       |
| [`infra/`](./infra/)                  | [Pulumi](https://www.pulumi.com/docs/) for AWS, Cloudflare, GitHub, Tailscale, Hetzner, and OVH |
| [`k3s/`](./k3s/)                      | [Kustomize overlays and Argo CD](./k3s/README.md) for local, dev, and prod                      |
| [`scripts/`](./scripts/)              | Setup, bootstrap, [cluster CLI](./scripts/cluster/README.md), lint, and formatting              |
| [`templates/`](./templates/)          | Desktop and mobile starters, never deployed                                                     |

- **On push** — GitHub Actions checks affected packages and publishes branch images and charts to
  GHCR.
- **On `main`** — Pages deploys site edits, CI applies `production` Pulumi changes, and Argo CD
  syncs production K3s.

## Local Kubernetes

Run a local K3s mirror in [Docker](https://docs.docker.com/get-docker/) with [k3d](https://k3d.io/)
using shared `dev` stack outputs.

```sh
pnpm local:init
```

**Teardown** · `pnpm local:destroy` deletes the cluster, local dependencies, and Docker volumes.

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

| Stack              | Deployment                                                               |
| :----------------- | :----------------------------------------------------------------------- |
| `<personal-stack>` | Developer · isolated app API (`api.<personal-stack>.pandoks.com`)        |
| `dev`              | Admin · shared K3s, runners, backups, device login, k3d outputs          |
| `production`       | CI on `main` only · `api.pandoks.com`, Tailscale ACL, Pages, GitHub, OVH |

- **AWS accounts** — Personal and `dev` use `pandoks-dev`; `production` uses `pandoks-production`.
- **State & secrets** — Cloudflare R2 (`Pulumi.yaml`) with AWS KMS encryption; shared configs ship
  by PR.

> [!IMPORTANT]
> **Never deploy the `production` Pulumi stack locally.**
>
> For a first deploy, merge the setup PR to `main` and wait for
> [deploy-infra.yaml](./.github/workflows/deploy-infra.yaml) before deploying `dev`.

<details>
<summary><strong>Create a personal stack</strong> &nbsp; <sup><samp>OPTIONAL</samp></sup></summary>

Replace `alice` with your stack name to copy `dev` config and deploy `api.alice.pandoks.com`.

```sh
stack=alice
pulumi stack init "$stack" --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack "$stack"
```

| Task                        | Command                               |
| :-------------------------- | :------------------------------------ |
| Restore in a fresh checkout | `pulumi config refresh --stack alice` |
| Preview changes             | `pulumi preview --stack alice`        |
| Deploy changes              | `pulumi up --stack alice`             |

</details>

<details>
<summary><strong>Use the production AWS profile</strong></summary>

Prefix each production command with `AWS_PROFILE=pandoks-production`. **Never export it** — an
export can leave later AWS commands targeting production.

```sh
pnpm sso --profile pandoks-production
AWS_PROFILE=pandoks-production aws sts get-caller-identity
```

Outside CI, `mise exec` and shims reset `pandoks-production` to `pandoks-dev` or the saved device
profile ([mise.toml](./mise.toml)). Override `AWS_CONFIG_FILE` in gitignored `mise.local.toml` if
you need custom profiles.

</details>

## Device Login

Always-on hosts use a client certificate (default `365` days, configurable `1–3650` within the
10-year root CA) to request one-hour IAM Roles Anywhere sessions in **`pandoks-dev` only**.

- **Admin** — Deploy `dev` first and sign in with SSO on both AWS accounts.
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

| Rerun behavior             | Result                                        |
| :------------------------- | :-------------------------------------------- |
| `30+` days left            | Reuses the valid certificate                  |
| Under `30` days or expired | Renews automatically for `365` days           |
| `--days N` (`1–3650`)      | Forces immediate reissue with custom lifetime |

Custom lifetime or forced early renewal example:

```sh
./scripts/setup.sh --device --days 730
```

<details>
<summary><strong>Revoke, emergency disable, and CA rotation</strong> &nbsp; <sup><samp>RECOVERY</samp></sup></summary>

Set `DeviceLoginPolicyArns` in `Pulumi.dev.yaml` to narrow the default `AdministratorAccess` in dev.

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

#### Rotate a leaked CA

Keep device login disabled until rotation finishes.

1. Remove the CA cert config and signing key:

   ```sh
   AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate
   aws ssm delete-parameter --profile pandoks-production --region us-west-1 --name /device-login/ca-key
   ```

2. If hosts had `AdministratorAccess`, revoke the
   [dev R2 token](https://developers.cloudflare.com/r2/api/tokens/) in Cloudflare and delete its SSM
   copy:

   ```sh
   aws ssm delete-parameter --profile pandoks-dev --region us-west-1 --name /pulumi/r2-state-credentials
   ```

3. Wait at least 30 seconds, then run `./scripts/bootstrap.sh` to create the new CA (and replacement
   R2 token if deleted).
4. Rotate exposed dev secrets at their source and merge the updated `Pulumi.dev.yaml`.
5. Restore access and re-enroll every host:

   ```sh
   AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev
   ```

   Then rerun `./scripts/setup.sh --device` on each host.

</details>

## New-Org Setup

One-time admin bootstrap provisions AWS, Cloudflare, and GitHub prerequisites, the device CA, and
**empty** `production` and `dev` stacks.

```sh
./scripts/bootstrap.sh
```

| Target               | Provisioned                                                                                                     |
| :------------------- | :-------------------------------------------------------------------------------------------------------------- |
| Cloudflare           | R2 state bucket from `backend.url` (`pandoks-pulumi-state`)                                                     |
| `pandoks-production` | KMS `alias/pulumi-production`, SSM R2 tokens &amp; `/device-login/ca-key`, GitHub OIDC role, `production` stack |
| `pandoks-dev`        | KMS `alias/pulumi-nonproduction`, SSM R2 token, `dev` stack                                                     |
| GitHub &amp; repo    | Vars `AWS_ROLE_ARN` &amp; `AWS_REGION`, `DeviceLoginCaCertificate` in `Pulumi.dev.yaml`                         |

<details>
<summary><strong>Full new-org walkthrough</strong> &nbsp; <sup><samp>6 STEPS · ADMIN</samp></sup></summary>

#### 1. Prepare accounts and repo config

1. **AWS Organizations** — Create `pandoks-production` and `pandoks-dev` with unique root emails.
2. **IAM Identity Center (`us-west-1`)** — Enable SSO and assign your user `AdministratorAccess` on
   both accounts.
3. **Providers** — Ensure GitHub repo admin, Cloudflare R2 + `pandoks.com` zone, and OpenSSL 3.5+.

| File                           | Update                                                                                                                        |
| :----------------------------- | :---------------------------------------------------------------------------------------------------------------------------- |
| [`.aws/config`](./.aws/config) | `sso_start_url` and both AWS account IDs                                                                                      |
| [`Pulumi.yaml`](./Pulumi.yaml) | Fresh R2 bucket and Cloudflare account ID under `backend.url`                                                                 |
| `Pulumi.{production,dev}.yaml` | `aws:allowedAccountIds`; clear `secretsprovider`, `encryptedkey`, all `secure:` entries, and dev's `DeviceLoginCaCertificate` |

Delete any stale GitHub repo variable `AWS_ROLE_ARN` before bootstrapping.

#### 2. Run bootstrap

Expect AWS SSO, GitHub, Cloudflare, and three R2 API token prompts. Existing stacks are skipped.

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

Sign in once, then set each key on both stacks (append `--raw < file` for multiline values; pair a
new `HetznerOriginTlsKey` with `infra/vps/vps.origin.<stage>.csr`):

```sh
pnpm sso --profile pandoks-production
```

```sh
pulumi config set --secret --stack dev NotionApiKey
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production NotionApiKey
```

#### 5. Deploy `production` via PR to `main`

```sh
git switch -c infra/new-org
git add -u
git commit -m "update(infra): configure new org stacks"
git push -u origin HEAD && gh pr create
```

> [!IMPORTANT]
> Merge to `main` and wait for [deploy-infra.yaml](./.github/workflows/deploy-infra.yaml) to finish.
> Production owns the Tailscale ACL tags required by `dev`.

#### 6. Deploy `dev` locally

```sh
git switch main && git pull
pulumi up --stack dev
```

Once live, [enroll hosts](#device-login) or bring up cloud clusters below.

</details>

<details>
<summary><strong>Cloud clusters, resource names, and existing orgs</strong> &nbsp; <sup><samp>REFERENCE</samp></sup></summary>

#### Cloud clusters

1. Raise `CONTROL_PLANE_NODE_COUNT` in [`infra/vps/vps.ts`](./infra/vps/vps.ts), merge to deploy
   `production`, then run `pulumi up --stack dev` from updated `main`.
2. Wait for Tailscale proxy `<dev|prod>-cluster` (`<stage>-hetzner-<type>-server-<i>`), then deploy:

```sh
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
```

For one-time `prod` cluster bring-up, see
[Cluster CLI](./scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale) (reserve manual
`workflow_dispatch` for recovery).

#### Resource names

| Resource              | Name                                                                 |
| :-------------------- | :------------------------------------------------------------------- |
| R2 state bucket       | `pandoks-pulumi-state`                                               |
| KMS aliases           | `alias/pulumi-nonproduction` (dev), `alias/pulumi-production` (prod) |
| GitHub OIDC role      | `PandoksGithubActions`                                               |
| SSM (both accounts)   | `/pulumi/r2-state-credentials`                                       |
| SSM (production only) | `/pulumi/r2-state-read-credentials`, `/device-login/ca-key`          |

#### Reusing a tailnet or switching provider accounts

> [!WARNING]
> Production replaces the tailnet ACL. With zero nodes (default), deploys delete devices matching
> the stage prefix (`prod` or `dev`), `tag:k8s`, and the stage tag.

Release or rename conflicting S3 buckets, API domains, and Cloudflare/Hetzner resources first.

| Provider   | Update before switching accounts            |
| :--------- | :------------------------------------------ |
| Cloudflare | Domain and Pages project                    |
| GitHub     | Organization, repo, and GHCR registry       |
| Tailscale  | Owner, domain, hostnames, and cluster admin |
| OVH        | Application key and VPS                     |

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
    <a href="https://pandoks.com">pandoks.com</a> &nbsp;·&nbsp;
    <a href="#getting-started">Get&nbsp;started</a> &nbsp;·&nbsp;
    <a href="#pandoks">Back&nbsp;to&nbsp;top</a>
  </samp>
</p>
