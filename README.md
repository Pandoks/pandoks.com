<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="96" height="96">
  </a>

  <h1>Pandoks</h1>

  <p>
    Everything Pandoks, in one monorepo.<br>
    Applications, infrastructure, clusters, automation, and development tooling.
  </p>

  <p>
    <a href="https://github.com/Pandoks/pandoks.com/actions/workflows/pipeline.yaml"><img src="https://github.com/Pandoks/pandoks.com/actions/workflows/pipeline.yaml/badge.svg" alt="Pipeline"></a>
    <a href="https://github.com/Pandoks/pandoks.com/actions/workflows/security-audit.yaml"><img src="https://github.com/Pandoks/pandoks.com/actions/workflows/security-audit.yaml/badge.svg" alt="Security Audit"></a>
  </p>

  <p>
    <img src="https://img.shields.io/badge/Node.js-24-5FA04E?logo=nodedotjs&logoColor=white" alt="Node.js 24">
    <img src="https://img.shields.io/badge/pnpm-12-F69220?logo=pnpm&logoColor=white" alt="pnpm 12">
    <img src="https://img.shields.io/badge/Pulumi-IaC-8A3391?logo=pulumi&logoColor=white" alt="Pulumi">
    <img src="https://img.shields.io/badge/K3s-Kubernetes-FFC61C?logo=k3s&logoColor=black" alt="K3s">
    <img src="https://img.shields.io/badge/mise-toolchain-8B5CF6" alt="Managed with mise">
  </p>

  <p>
    <a href="#getting-started">Getting Started</a> ·
    <a href="#local-kubernetes">Local Kubernetes</a> ·
    <a href="#infrastructure">Infrastructure</a> ·
    <a href="#bootstrap">Bootstrap</a> ·
    <a href="#device-login">Device Login</a>
  </p>
</div>

---

| Directory    | Contents                                                                                                            |
| ------------ | ------------------------------------------------------------------------------------------------------------------- |
| `apps/`      | Deployable apps (`web`, `functions`, `push`, `example`)                                                             |
| `packages/`  | Shared libraries, Helm charts & images (`svelte`, `postgres`, `clickhouse`, `valkey`, `argocd`, `e2e`)              |
| `templates/` | Starter apps (`desktop`, `mobile`, never deployed)                                                                  |
| `infra/`     | [Pulumi](https://www.pulumi.com/docs/) cloud infrastructure (AWS, Cloudflare, GCP, Hetzner, OVH, Tailscale, GitHub) |
| `k3s/`       | Kustomize overlays & ArgoCD config ([k3s/README.md](./k3s/README.md))                                               |
| `scripts/`   | Setup, bootstrap, lint/format & cluster CLI ([scripts/cluster/README.md](./scripts/cluster/README.md))              |

## Getting Started

**Prerequisites:** [Git](https://git-scm.com/downloads),
[mise](https://mise.jdx.dev/installing-mise.html), [Docker](https://docs.docker.com/get-docker/),
and _(cloud clusters only)_ [Tailscale](https://tailscale.com/download).

For an already-bootstrapped org (new org: start at [Bootstrap](#bootstrap)):

```sh
./scripts/setup.sh
```

Installs `mise` tools and `pnpm` dependencies, signs into `pandoks-dev` AWS SSO, and verifies Pulumi
state access (idempotent). Shared AWS profiles live in `.aws/config` (wired via `mise`; override
`AWS_CONFIG_FILE` in gitignored `mise.local.toml` for custom profiles). Developers only need an IAM
Identity Center login for `pandoks-dev` — no Cloudflare, Hetzner, or production AWS credentials.

> [!NOTE]
> AWS SSO sessions expire every 12 hours — run `pnpm sso` to refresh. Always-on or agent machines
> can use [`./scripts/setup.sh --device`](#device-login) instead of SSO.

Deploying the shared `dev` stack also needs Google credentials for `pandoks-dev` (see
[apps/push/README.md](./apps/push/README.md#setup)):

```sh
gcloud auth application-default login
gcloud auth application-default set-quota-project pandoks-dev
```

## Local Kubernetes

Run a local K3s mirror in Docker with [k3d](https://k3d.io/) (`local` reads shared outputs from the
`dev` stack):

```sh
pnpm local:init      # Start deps, create k3d cluster, build/push images, bootstrap & deploy
pnpm local:destroy   # Tear down cluster and local dependencies
```

<details>
<summary><strong>Step-by-step local cluster commands</strong></summary>

---

```sh
pnpm cluster k3d deps up               # Start docker compose dependencies
pnpm cluster k3d up                    # Create k3d cluster
pnpm local:build && pnpm local:push    # Build and push images/charts to local registry
pnpm cluster deploy local --bootstrap  # First-time: install helm charts + CRDs
pnpm cluster deploy local              # Apply local overlay
```

---

</details>

More docs: [scripts/cluster/README.md](./scripts/cluster/README.md) ·
[k3s/README.md](./k3s/README.md) · [packages/e2e/README.md](./packages/e2e/README.md)

## Infrastructure

`infra/` is a Pulumi program (generic helpers in `packages/infra/`) backed by Cloudflare R2 state
(`Pulumi.yaml`), with each stack's secrets KMS-encrypted and pinned to its AWS account via
`aws:allowedAccountIds`:

- **`production`** (`pandoks-production`, committed) — full prod infra, deployed only by GitHub
  Actions on `main`.
- **`dev`** (`pandoks-dev`, committed) — shared by personal stacks, PR previews, and local clusters
  (dev K3s cluster, EC2 runner AMIs, R2 backups, `dev` GitHub environment).
- **Personal stacks `<name>`** (`pandoks-dev`, gitignored) — isolated per-dev app resources
  (`<name>-*`, `api.<name>.pandoks.com`) on top of `dev`'s shared infra.

```sh
# Preview & deploy (defaults to AWS_PROFILE=pandoks-dev via mise.toml)
pulumi preview --stack <stack>
pulumi up --stack <stack>

# Initialize a personal stack (copies aws:allowedAccountIds & non-prod secrets from dev)
pulumi stack init <name> --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev

# Set secrets (--raw < <file> for multiline keys)
pulumi config set --secret --stack <stack> <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
```

> [!TIP]
> Personal stack files stay gitignored — `pulumi config refresh --stack <name>` restores them from
> state. `production` and `dev` secrets ship via PR.

## Bootstrap

**Admin-only** (idempotent — rerun anytime; needs OpenSSL 3.5+; developers use `./scripts/setup.sh`,
always-on hosts use [`./scripts/setup.sh --device`](#device-login)). New orgs: complete
[Initial AWS Setup](#1-initial-aws-setup-once) first:

```sh
# Installs tools & deps; prompts for AWS SSO, GitHub, Cloudflare, and 3 R2 API tokens
./scripts/bootstrap.sh

# Set every infra/secrets.ts secret (--raw < <file> for multiline keys; missing fails deploy)
pulumi config set --secret --stack dev <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>

# PR & merge .aws/config, Pulumi.yaml & Pulumi.{production,dev}.yaml (main deploys production), then deploy dev
pulumi up --stack dev
```

`./scripts/bootstrap.sh` provisions:

- **`pandoks-production`** (production)
  - Cloudflare R2 state bucket (`pandoks-pulumi-state`)
  - KMS key `alias/pulumi-production`
  - SSM R2 tokens (`/pulumi/r2-state-credentials`, `/pulumi/r2-state-read-credentials`) and
    device-login CA key (`/device-login/ca-key`, ML-DSA-65 seed)
  - Pulumi `production` stack (initialized if missing)
  - GitHub OIDC provider, `PandoksGithubActions` CI role, and repo vars (`AWS_ROLE_ARN`,
    `AWS_REGION`)
- **`pandoks-dev`** (non-production)
  - KMS key `alias/pulumi-nonproduction`
  - SSM R2 token (`/pulumi/r2-state-credentials`)
  - Pulumi `dev` stack (initialized if missing)
- **`pandoks-prod`** (Google Cloud)
  - GitHub OIDC Workload Identity pool/provider (`environment:production`), `github-actions` service
    account, and repo vars (`GCP_WORKLOAD_IDENTITY_PROVIDER`, `GCP_SERVICE_ACCOUNT`)
- **Repo**
  - `DeviceLoginCaCertificate` in `Pulumi.dev.yaml`
  - `secretsprovider` and `encryptedkey` in `Pulumi.<stack>.yaml`, when `production` or `dev` is
    initialized without them

<details>
<summary><strong>AWS Organizations &amp; IAM Identity Center (SSO) setup</strong></summary>

---

> **AWS terms**
>
> - **Management account:** top-level account for billing, AWS Organizations, and IAM Identity
>   Center (`us-west-1`) — runs no workloads.
> - **Member accounts (`pandoks-production`, `pandoks-dev`):** hard-siloed child accounts under the
>   management account; resources and permissions never cross accounts.
> - **SSO users:** personal logins (with MFA) used to access member accounts — always add an **SSO
>   user** for new developers, never a new AWS account (CI uses OIDC, not SSO).

#### 1. Initial AWS Setup (once)

1. Create an AWS **management account**, open **AWS Organizations → AWS accounts**, and create two
   member accounts (`pandoks-production` and `pandoks-dev`, unique root email alias each). Also
   required: a Cloudflare account with R2 and the `pandoks.com` zone, plus GitHub repo admin.
2. Enable **IAM Identity Center** in `us-west-1`, create the `AdministratorAccess` permission set
   (plus `ReadOnlyAccess` if needed), create your SSO user (**Users → Add user**), and assign it
   `AdministratorAccess` on **both** accounts.
3. Update `.aws/config` (`sso_start_url`, both account IDs), `Pulumi.yaml` (`backend.url` bucket &
   Cloudflare account ID), and `Pulumi.{production,dev}.yaml` (`aws:allowedAccountIds`). Delete the
   previous org's `secretsprovider`, `encryptedkey`, and every key with a `secure:` value from both
   stack files, plus `DeviceLoginCaCertificate` from `Pulumi.dev.yaml` (otherwise stack init fails
   trying to decrypt the old key and bootstrap rejects the old CA), then run
   [Bootstrap](#bootstrap).

#### 2. Add a Developer (SSO user)

1. In **IAM Identity Center** (`us-west-1`) → **Users → Add user**.
2. Assign their user `AdministratorAccess` on **`pandoks-dev`** (no access on `pandoks-production`,
   or `ReadOnlyAccess` for logs; admins get `AdministratorAccess` on both).
3. Add them to the GitHub repo (and Tailscale if they need cloud `dev` cluster access).
4. On their laptop, they run `./scripts/setup.sh` — the `pandoks-dev` SSO profile is committed in
   `.aws/config`, so it prompts only for the browser SSO sign-in.

---

</details>

## Device Login

Always-on AWS `dev` login via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
(`dev` only; developers use SSO). Issues a 1-year `ML-DSA-65` cert in `~/.pandoks/device-login/`
that mints 1-hour sessions on demand.

**Prerequisites:** `mise`, OpenSSL 3.5+ (`ML-DSA-65`; Homebrew `openssl` first on `PATH` on macOS),
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
v1.8.0+, admin SSO on `pandoks-production`, and Google Application Default Credentials
(`gcloud auth application-default login`) for `pulumi up --stack dev`.

```sh
# 1. Admin, once: create CA, commit Pulumi.dev.yaml, deploy dev
./scripts/bootstrap.sh
pulumi up --stack dev

# 2. Target host: enroll, then commit Pulumi.dev.yaml
./scripts/setup.sh --device [<name>]
```

`mise.toml` auto-loads `~/.pandoks/device-login/profile` across worktrees. Defaults to
`AdministratorAccess` in `dev`; set `DeviceLoginPolicyArns` in `Pulumi.dev.yaml` to narrow it.

<details>
<summary><strong>Renew, revoke &amp; rotate</strong></summary>

---

- **Renew:** Rerun `./scripts/setup.sh --device` (delete `~/.pandoks/device-login/<name>.pem` first
  if not yet expired).
- **Revoke:** Move `<name>` from `DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames` in
  `Pulumi.dev.yaml`, PR, and run `pulumi up --stack dev`.
- **Emergency disable** (IDs from `pulumi stack output --stack dev`; re-enable via
  `pulumi up --refresh --stack dev`):

  ```sh
  aws rolesanywhere disable-profile --profile-id <id>
  aws rolesanywhere disable-trust-anchor --trust-anchor-id <id>
  ```

- **Rotate leaked CA:** Disable anchor, delete SSM `/device-login/ca-key` (`pandoks-production`),
  `pulumi config rm --stack dev DeviceLoginCaCertificate`, rerun `./scripts/bootstrap.sh`, PR,
  `pulumi up --refresh --stack dev`, then rerun `./scripts/setup.sh --device` per host (and rotate
  dev `/pulumi/r2-state-credentials` if using `AdministratorAccess`).

---

</details>
