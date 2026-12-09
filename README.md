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
state access (idempotent — rerun anytime). Shared AWS profiles live in `.aws/config`, which `mise`
points AWS tools at (run `aws`/`pulumi` via `mise`); for extra or different profiles (e.g.
`ReadOnlyAccess` on production), point `AWS_CONFIG_FILE` in gitignored `mise.local.toml` at your own
copy instead of editing the tracked file (it replaces `.aws/config` rather than merging). Developers
only need an IAM Identity Center login for `pandoks-dev` — no Cloudflare, Hetzner, or production AWS
credentials.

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

Per-device AWS dev login via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
for always-on/agent hosts (`dev` stack only in `infra/device-login.ts`, never `production`; no
key/cert files in the repo, `Pulumi.dev.yaml` ships via PR). **Developers still use SSO**
(`./scripts/setup.sh`, `pnpm sso`) — per-machine only; 1-hour sessions auto-renew.

**Prerequisites:** [mise](https://mise.jdx.dev/installing-mise.html) (setup installs `pnpm`, `aws`,
`jq`, `pulumi`), OpenSSL 3.5+ with `ML-DSA-65` support (on macOS, install Homebrew `openssl` and put
it ahead of `/usr/bin` on `PATH`),
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
v1.8.0+ on `PATH`, and admin AWS SSO access on `pandoks-production` (only needed when bootstrapping,
issuing, or renewing a cert).

**Access & risk:** default `AdministratorAccess` in the dev AWS account can read
`/pulumi/r2-state-credentials` (a read-write token for the R2 bucket holding `production`'s state
too). SSO devs have the same reach, but here it is an unattended 1-year cert; set optional
`DeviceLoginPolicyArns` (a list of policy ARNs) to replace the default with narrower access
(`setup.sh` verifies Pulumi state, which requires `ssm:GetParameter` on
`/pulumi/r2-state-credentials` and `kms:Decrypt` on `alias/pulumi-nonproduction`). Enrollment and
renewal briefly use AWS SSO (including admin SSO on `pandoks-production` when issuing/renewing a
cert) and run `aws sso logout` afterward (including on error/interrupt), which signs out all AWS SSO
sessions on the host so no cached SSO token stays behind.

### Setup

1. **Admin, once — run bootstrap:** `pnpm bootstrap` generates a 10-year post-quantum ML-DSA-65 root
   CA, stores its 128-byte PEM (32-byte seed) private key KMS-encrypted in `pandoks-production` SSM
   (`/device-login/ca-key`, uploaded from a `600` temp file in a `700` temp dir that is deleted
   right after), and writes the public `DeviceLoginCaCertificate` into `Pulumi.dev.yaml` (no devices
   allowlisted yet).

2. **Admin, once — PR & deploy `dev`:** commit/PR `Pulumi.dev.yaml` (optionally set
   `DeviceLoginPolicyArns`), then deploy `dev` (creates the Trust Anchor; the Roles Anywhere profile
   stays disabled and the role denies all until a device is enrolled):

   ```sh
   pulumi up --stack dev
   ```

3. **Each target machine — run setup:** no files to copy or passphrases to remember — just run:

   ```sh
   ./scripts/setup.sh --device
   ```

   Installs `mise` tools and `pnpm` deps, signs into AWS SSO first (issuing or renewing a cert
   requires admin SSO on `pandoks-production` to read `/device-login/ca-key`, which is piped to
   OpenSSL over stdin without writing the CA key to disk), prompts for `<device-name>` (use a
   distinct name per device — defaults to the saved `~/.pandoks/device-login/profile` or
   `pandoks-host`, or pass `--device <device-name>`; ASCII `A-Za-z0-9._-`, ≤64 chars, not `default`,
   `pandoks-dev`, `pandoks-production`, `pandoks-pulumi-state`, or leading `.`/`-`), issues a 1-year
   ML-DSA-65 cert and unencrypted `600` private key
   (`~/.pandoks/device-login/<device-name>.{pem,key}` on both macOS and Linux), appends
   `<device-name>` to `DeviceLoginDeviceNames` in `Pulumi.dev.yaml` and runs a targeted
   `pulumi up --stack dev` on the device-login role and profile (note: targeted `pulumi up` still
   executes the full dev Pulumi program — including dev's zero-node Tailscale cleanup in
   `infra/vps/vps.ts` — rewrites all dev stack outputs from the checkout, and prompts to confirm, so
   keep `infra/` and `Pulumi.dev.yaml` synced with `main`), writes `[<device-name>]` with
   `aws_signing_helper` to `~/.pandoks/device-login/credentials`, verifies the `device-login` role,
   saves `<device-name>` to `~/.pandoks/device-login/profile` (read automatically by `mise.toml`
   across every checkout and worktree on the host; one device profile per host — running setup with
   a different name replaces it), signs out of all AWS SSO sessions on this host when SSO was used,
   and verifies Pulumi state. Commit/PR `Pulumi.dev.yaml` to keep the new device in `main`.
   Idempotent — rerunning as the enrolled device profile with a valid cert changes nothing and never
   touches AWS SSO or `pandoks-production`, and plain `./scripts/setup.sh` works afterward too.

### Renew & Revoke

- **Yearly renewal:** valid certs are never reissued — to renew early, delete
  `~/.pandoks/device-login/<device-name>.pem` first; expired ones are replaced automatically. Rerun
  `./scripts/setup.sh --device` (prompts for admin SSO on `pandoks-production`, fetches
  `/device-login/ca-key` from SSM and pipes it to OpenSSL over stdin, reissues the cert, and signs
  out of all AWS SSO sessions on the host).
- **Revoke one (or all / stolen key):** move its name from `DeviceLoginDeviceNames` to
  `DeviceLoginRevokedDeviceNames` in `Pulumi.dev.yaml` (removing the last allowed name disables the
  profile and sets the role trust policy to `Deny`; revoked names are rejected by Pulumi and
  `setup.sh --device` so they can't be re-enrolled), PR it, and run `pulumi up --stack dev` (new
  sessions stop at once, live ones last up to 1 hour).
- **Leaked CA key:** disable the profile or trust anchor, delete `/device-login/ca-key` in
  `pandoks-production` SSM
  (`aws ssm delete-parameter --profile pandoks-production --region us-west-1 --name /device-login/ca-key`),
  run `pulumi config rm --stack dev DeviceLoginCaCertificate`, rerun `pnpm bootstrap`, PR
  `Pulumi.dev.yaml`, run `pulumi up --refresh --stack dev`, then pull `main` on each device before
  rerunning `./scripts/setup.sh --device <device-name>` (auto-reissues against the new CA). With the
  default `AdministratorAccess`, also rotate the dev R2 token (`/pulumi/r2-state-credentials` in
  `pandoks-dev`) and audit dev IAM / CloudTrail activity.
- **Emergency disable (without waiting for Pulumi):** disable via the ID suffix of
  `DeviceLoginProfileArn` / `DeviceLoginTrustAnchorArn` (`pulumi stack output --stack dev`):

  ```sh
  aws rolesanywhere disable-profile --profile-id <profile-id>
  aws rolesanywhere disable-trust-anchor --trust-anchor-id <trust-anchor-id>
  ```

  Plain `pulumi up` diffs against state and leaves them disabled, while
  `pulumi up --refresh --stack dev` re-enables the trust anchor (and the profile when
  `DeviceLoginDeviceNames` is non-empty).
