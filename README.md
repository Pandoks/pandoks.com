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
    <a href="#new-org-setup">New-Org Setup</a> ·
    <a href="#device-login">Device Login</a>
  </p>
</div>

---

| Directory    | Contents                                                                                                       |
| ------------ | -------------------------------------------------------------------------------------------------------------- |
| `apps/`      | Deployable apps (`web`, `functions`, `example`)                                                                |
| `packages/`  | Shared libraries, Helm charts & images (`svelte`, `postgres`, `clickhouse`, `valkey`, `argocd`, `e2e`)         |
| `templates/` | Starter apps (`desktop`, `mobile`, never deployed)                                                             |
| `infra/`     | [Pulumi](https://www.pulumi.com/docs/) cloud infrastructure (AWS, Cloudflare, Hetzner, OVH, Tailscale, GitHub) |
| `k3s/`       | Kustomize overlays & ArgoCD config ([k3s/README.md](./k3s/README.md))                                          |
| `scripts/`   | Setup, bootstrap, lint/format & cluster CLI ([scripts/cluster/README.md](./scripts/cluster/README.md))         |

## Getting Started

**Prerequisites:** [Git](https://git-scm.com/downloads),
[mise](https://mise.jdx.dev/installing-mise.html), [Docker](https://docs.docker.com/get-docker/),
and _(cloud clusters only)_ [Tailscale](https://tailscale.com/download).

| Role                             | Path                                |
| -------------------------------- | ----------------------------------- |
| **New developer** (existing org) | [Developer Setup](#developer-setup) |
| **Admin** (brand-new org)        | [New-Org Setup](#new-org-setup)     |
| **Always-on / agent host**       | [Device Login](#device-login)       |

### Developer Setup

Requires an admin-created IAM Identity Center login on `pandoks-dev` and GitHub repo access (plus
Tailscale for cloud `dev` cluster access) — no Cloudflare, Hetzner, or production AWS credentials.

```sh
# 1. Install mise tools & pnpm deps, sign into pandoks-dev SSO, verify Pulumi state (idempotent)
./scripts/setup.sh

# 2. Create & deploy your personal stack (copies config & secrets from dev)
pulumi stack init <name> --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack <name>
```

Shared AWS profiles live in `.aws/config` (wired via `mise`; override `AWS_CONFIG_FILE` in
gitignored `mise.local.toml` for custom profiles). Personal stacks need no secrets entered and
nothing committed (`Pulumi.<name>.yaml` is gitignored; `pulumi config refresh --stack <name>`
restores it from state).

> [!NOTE]
> AWS SSO sessions expire every 12 hours — run `pnpm sso` to refresh. Always-on or agent machines
> can use [`./scripts/setup.sh --device`](#device-login) instead of SSO.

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

`infra/` is a Pulumi program (helpers in `packages/infra/`) backed by Cloudflare R2 state
(`Pulumi.yaml`), with KMS-encrypted secrets pinned per account via `aws:allowedAccountIds`:

| Stack                 | AWS account          | Config file                          | Secrets                                                                     | Deployed by                                                                     |
| --------------------- | -------------------- | ------------------------------------ | --------------------------------------------------------------------------- | ------------------------------------------------------------------------------- |
| **`production`**      | `pandoks-production` | Committed (`Pulumi.production.yaml`) | Admin (`AWS_PROFILE=pandoks-production pulumi config set --secret`), via PR | GitHub Actions on `main` (`.github/workflows/deploy-infra.yaml`, never by hand) |
| **`dev`**             | `pandoks-dev`        | Committed (`Pulumi.dev.yaml`)        | Admin (`pulumi config set --secret`), via PR                                | Admin by hand: `pulumi up --stack dev`                                          |
| **Personal `<name>`** | `pandoks-dev`        | Gitignored (`Pulumi.<name>.yaml`)    | Copied from `dev` on init (`--copy-config-from dev`); none to enter         | Developer by hand: [init](#developer-setup), then `pulumi up --stack <name>`    |

- **`production`** — full prod infra (Tailscale ACL, Cloudflare Pages, GitHub ruleset/secrets,
  OVH/Hetzner, runners, API).
- **`dev`** — shared non-prod infra (dev K3s cluster, runner AMIs, R2 backups, `dev` GitHub env,
  device login) and outputs for local `k3d`.
- **Personal `<name>`** — isolated app resources (`<name>-*`, `api.<name>.pandoks.com`); skips core
  infra (`isCoreStack` in `packages/infra/src/stack.ts`).

**Non-AWS providers & secrets:** Cloudflare, Hetzner, OVH, Tailscale, GitHub, Twilio, Notion, and
Oxylabs only need credentials stored as Pulumi secrets — no separate deploy logins.
`infra/secrets.ts` is the authoritative list: provider tokens/keys/OAuth creds, app values,
self-generated passwords (`HetznerK3sToken`, Grafana, DBs), and `HetznerOriginTlsKey` (generated
once per stage — see the `NOTE` in `infra/secrets.ts` and `infra/cloudflare.ts`). Every entry uses
`config.requireSecret`, so a missing value fails every preview and deploy of that stack.

```sh
# Preview & deploy dev or personal stacks (defaults to AWS_PROFILE=pandoks-dev via mise.toml)
pulumi preview --stack <stack>
pulumi up --stack <stack>

# Set or rotate a secret (--raw < <file> for multiline keys like HetznerOriginTlsKey)
pulumi config set --secret --stack <stack> <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
```

## New-Org Setup

**Admin-only** (idempotent; needs OpenSSL 3.5+ for CA generation).

```mermaid
flowchart LR
  A["1. AWS Org + config"] --> B["2. ./scripts/bootstrap.sh"]
  B --> C["3. Set stack secrets"]
  C --> D["4. Merge PR (CI deploys prod)"]
  D --> E["5. pulumi up --stack dev"]
  E --> F["6. Cloud clusters (optional)"]
  E --> G["Developers & hosts"]
```

1. **Create the AWS org, accounts, SSO & update repo config.** Follow
   [Initial AWS Setup](#initial-aws-setup-once) in the **AWS Organizations & IAM Identity Center**
   section below to create accounts, update `.aws/config`, `Pulumi.yaml`, and
   `Pulumi.{production,dev}.yaml`, and strip the previous org's encrypted keys and
   `DeviceLoginCaCertificate`.

2. **Bootstrap accounts & empty stacks** (installs tools/deps; prompts for AWS SSO, GitHub,
   Cloudflare, and 3 R2 API tokens):

   ```sh
   ./scripts/bootstrap.sh
   ```

   Creates empty `production` and `dev` stacks (no secrets or resources yet) plus KMS keys, R2
   bucket, SSM tokens, GitHub OIDC CI role/vars, and the device-login CA (full list below).

3. **Set every secret in `infra/secrets.ts` on both stacks** (missing any fails preview/deploy; see
   [Infrastructure](#infrastructure) for value kinds):

   ```sh
   # Repeat for every key in infra/secrets.ts (--raw < <file> for multiline keys)
   pulumi config set --secret --stack dev <Name>
   AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
   ```

4. **Deploy `production` by merging a PR to `main`:**

   ```sh
   git switch -c infra/new-org
   git add .aws/config Pulumi.yaml Pulumi.production.yaml Pulumi.dev.yaml
   git commit -m "update(infra): configure new org stacks" && git push -u origin HEAD && gh pr create
   ```

   Merging `Pulumi.yaml` or `Pulumi.production.yaml` triggers `.github/workflows/deploy-infra.yaml`
   (`pulumi up --yes --refresh --run-program --stack production`). Wait for it before deploying
   `dev` (`production` owns the shared Tailscale ACL tags `dev` uses). Merges touching only
   `Pulumi.dev.yaml`, `.aws/config`, or workflows do not deploy `production`. Never run
   `pulumi up --stack production` locally (`workflow_dispatch` is owner-only recovery).

5. **Deploy `dev` by hand:**

   ```sh
   pulumi up --stack dev
   ```

   > [!WARNING]
   > **New-account EC2 GPU quota:** Core stacks (`production`, `dev`) bake GPU runner AMIs in
   > `us-west-2` on `g6.xlarge` and `g5g.2xlarge` (`infra/runner/ami.ts`). Brand-new accounts start
   > with quota `0` for **Running On-Demand G and VT instances** (`L-DB2E81BA`), causing
   > `RunInstances` to fail with `PendingVerification` (standard `c7i.large`/`c7g.large` images
   > build fine). Request the increase, wait for verification, then rerun `pulumi up` (use
   > `--profile pandoks-production` too if a new prod account starts at `0`):
   >
   > ```sh
   > aws service-quotas request-service-quota-increase --profile pandoks-dev --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
   > ```

6. **Bring up cloud clusters (optional).** Once the node counts in `infra/vps/vps.ts` are above `0`
   and the nodes join Tailscale as `<dev|prod>-cluster`, bootstrap once, then apply the overlay
   ([scripts/cluster/README.md](./scripts/cluster/README.md), [k3s/README.md](./k3s/README.md)):

   ```sh
   tailscale configure kubeconfig dev-cluster
   pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev

   # Prod (first-time only; installs the prod-cluster ArgoCD Application, which then syncs from main)
   tailscale configure kubeconfig prod-cluster
   AWS_PROFILE=pandoks-production pnpm cluster deploy prod --bootstrap
   AWS_PROFILE=pandoks-production pnpm cluster deploy prod
   ```

<details>
<summary><strong>What <code>./scripts/bootstrap.sh</code> provisions</strong></summary>

---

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
- **Repo**
  - `DeviceLoginCaCertificate` in `Pulumi.dev.yaml`
  - `secretsprovider` and `encryptedkey` in `Pulumi.<stack>.yaml`, when `production` or `dev` is
    initialized without them

---

</details>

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

#### Initial AWS Setup (once)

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
   trying to decrypt the old key and bootstrap rejects the old CA), then continue at step 2 of
   [New-Org Setup](#new-org-setup).

#### Add a Developer (SSO user)

1. In **IAM Identity Center** (`us-west-1`) → **Users → Add user**.
2. Assign their user `AdministratorAccess` on **`pandoks-dev`** (no access on `pandoks-production`,
   or `ReadOnlyAccess` for logs; admins get `AdministratorAccess` on both).
3. Add them to the GitHub repo (and Tailscale if they need cloud `dev` cluster access).
4. Point them to [Developer Setup](#developer-setup) to run `./scripts/setup.sh` (the `pandoks-dev`
   SSO profile is committed in `.aws/config`, so it prompts only for SSO sign-in) and initialize
   their personal Pulumi stack.

---

</details>

## Device Login

Always-on AWS `dev` login via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
(`dev` only; developers use SSO). Issues a 1-year `ML-DSA-65` cert in `~/.pandoks/device-login/`
that mints 1-hour sessions on demand.

**Prerequisites:** `mise`, OpenSSL 3.5+ (`ML-DSA-65`; Homebrew `openssl` first on `PATH` on macOS),
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
v1.8.0+, admin SSO on `pandoks-production`.

```sh
# 1. Admin, once (done during New-Org Setup): create CA, commit Pulumi.dev.yaml, deploy dev
./scripts/bootstrap.sh
pulumi up --stack dev

# 2. Target host: enroll, allowlist in dev & set default profile, then commit/PR Pulumi.dev.yaml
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
