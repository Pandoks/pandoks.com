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

**Admin-only** one-time setup for the production (`pandoks-production`) and non-production
(`pandoks-dev`) AWS accounts (idempotent — rerun anytime; developers use `./scripts/setup.sh`,
always-on hosts use [`./scripts/setup.sh --device`](#device-login)):

```sh
pnpm bootstrap
```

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
   member accounts (`pandoks-production` and `pandoks-dev`, unique root email alias each).
2. Enable **IAM Identity Center** in `us-west-1` and create the `AdministratorAccess` permission set
   (plus `ReadOnlyAccess` if needed).
3. Put each member account's 12-digit ID in `Pulumi.{production,dev}.yaml` (`aws:allowedAccountIds`)
   and `.aws/config`, then run `pnpm bootstrap`.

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

Per-machine AWS `dev` login via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
for always-on/agent hosts (`dev` only, never `production`; developers keep SSO). 1-hour sessions
auto-renew using a 1-year `ML-DSA-65` cert in `~/.pandoks/device-login/`.

**Prerequisites:** [mise](https://mise.jdx.dev/installing-mise.html), OpenSSL 3.5+ with `ML-DSA-65`
(Homebrew `openssl` ahead of `/usr/bin` on macOS),
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
v1.8.0+, and admin SSO on `pandoks-production` (only when bootstrapping, enrolling, or renewing).

```sh
# 1. Admin, once: create CA (key in pandoks-production SSM, cert in Pulumi.dev.yaml), PR, deploy
pnpm bootstrap
pulumi up --stack dev

# 2. On each host: enroll (signs cert, updates Pulumi.dev.yaml, configures profile, logs out of SSO)
./scripts/setup.sh --device [<device-name>]
```

After enrolling, commit/PR `Pulumi.dev.yaml` so `main` keeps the device in `DeviceLoginDeviceNames`
(keep `infra/` synced with `main` before enrolling). `mise.toml` auto-selects
`~/.pandoks/device-login/profile` across every checkout and worktree on that host.

> [!NOTE]
> Defaults to `AdministratorAccess` in `dev` (which can read `/pulumi/r2-state-credentials`, a
> read-write R2 token for all Pulumi state). Set `DeviceLoginPolicyArns` in `Pulumi.dev.yaml` to
> narrow it.

<details>
<summary><strong>Renew, revoke &amp; recovery</strong></summary>

---

- **Renew:** Expired certs renew automatically on `./scripts/setup.sh --device`; to renew early,
  delete `~/.pandoks/device-login/<name>.pem` first.
- **Revoke a device:** Move its name from `DeviceLoginDeviceNames` to
  `DeviceLoginRevokedDeviceNames` in `Pulumi.dev.yaml`, PR it, and run `pulumi up --stack dev` (new
  sessions stop immediately; active ones expire within 1 hour).
- **Emergency disable** (IDs from `pulumi stack output --stack dev`; re-enable with
  `pulumi up --refresh --stack dev`):

  ```sh
  aws rolesanywhere disable-profile --profile-id <profile-id>
  aws rolesanywhere disable-trust-anchor --trust-anchor-id <trust-anchor-id>
  ```

- **Rotate a leaked CA:** Disable the trust anchor, delete `/device-login/ca-key` in
  `pandoks-production` SSM, run `pulumi config rm --stack dev DeviceLoginCaCertificate`, rerun
  `pnpm bootstrap`, PR `Pulumi.dev.yaml`, run `pulumi up --refresh --stack dev`, then rerun
  `./scripts/setup.sh --device` on each host (and rotate `/pulumi/r2-state-credentials` in
  `pandoks-dev` if using default `AdministratorAccess`).

---

</details>
