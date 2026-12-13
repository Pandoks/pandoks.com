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
[mise](https://mise.jdx.dev/installing-mise.html) (activated in your shell — `./scripts/setup.sh`
activates it only inside its own process, so `pulumi` and `.aws/config` aren't available afterwards
without it), [Docker](https://docs.docker.com/get-docker/), and _(cloud clusters only)_
[Tailscale](https://tailscale.com/download).

New org: [New-Org Setup](#new-org-setup) · Always-on / agent host: [Device Login](#device-login).

### Developer Setup

Requires an admin-created IAM Identity Center login on `pandoks-dev` and GitHub repo access (plus
Tailscale for cloud `dev` cluster access) — no Cloudflare, Hetzner, or production AWS credentials.

```sh
# 1. Install mise tools & pnpm deps, sign into pandoks-dev SSO, verify Pulumi state (idempotent)
./scripts/setup.sh

# 2. Optional — only needed for your own app infra (api.<personal-stack>.pandoks.com); local k3d reads dev
pulumi stack init <personal-stack> --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack <personal-stack>
```

Shared AWS profiles live in `.aws/config` (via `mise`; override `AWS_CONFIG_FILE` in gitignored
`mise.local.toml`). Personal stacks need no secrets entered or committed
(`Pulumi.<personal-stack>.yaml` is gitignored; `pulumi config refresh --stack <personal-stack>`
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

| Stack                           | Account & config file                                      | Provisions                                                                                                                                                                           | Deployed by                                                                                                                          |
| ------------------------------- | ---------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------ |
| **`production`**                | `pandoks-production`, `Pulumi.production.yaml` (committed) | API (`infra/api.ts`, `api.pandoks.com`), core infra (Hetzner K3s, full EC2 runner stack, R2 backups, GitHub env), Tailscale ACL, Pages, GitHub ruleset/secrets, ArgoCD user, OVH VPS | GitHub Actions on `main` merges touching Pulumi inputs (the `pulumi` filter in `.github/workflows/deploy-infra.yaml`), never by hand |
| **`dev`**                       | `pandoks-dev`, `Pulumi.dev.yaml` (committed)               | API (`api.dev.pandoks.com`), core infra (Hetzner K3s, full EC2 runner stack, R2 backups, `dev` GitHub env), device login, and local `k3d` outputs                                    | Admin: `pulumi up --stack dev`                                                                                                       |
| **Personal `<personal-stack>`** | `pandoks-dev`, `Pulumi.<personal-stack>.yaml` (gitignored) | App infra only (`infra/api.ts`: `<personal-stack>-*`, `api.<personal-stack>.pandoks.com`); skips everything behind `isCoreStack` (`packages/infra/src/stack.ts`)                     | Developer: [init](#developer-setup), then `pulumi up --stack <personal-stack>`                                                       |

**Secrets & non-AWS providers:** Admin sets `production`/`dev` secrets via PR; personal stacks copy
`dev`'s on init (none to enter). Non-AWS providers authenticate via Pulumi secrets, not separate
logins (`infra/secrets.ts`: provider creds, app values, passwords, `HetznerOriginTlsKey` — see
`infra/cloudflare.ts`); every key uses `config.requireSecret`, so missing any fails preview/deploy.

```sh
# Preview & deploy dev or personal stacks (defaults to AWS_PROFILE=pandoks-dev via mise.toml)
pulumi preview --stack <stack>
pulumi up --stack <stack>

# Set or rotate a secret (--raw < <file> for multiline keys; a new HetznerOriginTlsKey also needs a new CSR, see infra/cloudflare.ts)
pulumi config set --secret --stack <stack> <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
```

`AWS_PROFILE=pandoks-production` requires `pnpm sso --profile pandoks-production` and a
mise-activated shell (`mise exec` and shims reset it to `pandoks-dev`; see `mise.toml`).

## New-Org Setup

**Admin-only** (needs OpenSSL 3.5+ for CA generation).

<details>
<summary><strong>Setup steps</strong></summary>

---

### Initial AWS Setup (once)

#### 1. Create AWS accounts & admin SSO user

- **Prerequisites:** Cloudflare account with R2 and the `pandoks.com` zone, plus GitHub repo admin.
- **Management account:** Create an AWS management account.
- **Member accounts:** Open **AWS Organizations → AWS accounts** and create two member accounts:
  `pandoks-production` and `pandoks-dev` (unique root email alias each).
- **IAM Identity Center:** Enable it in `us-west-1` and create the `AdministratorAccess` permission
  set (plus `ReadOnlyAccess` if needed).
- **Admin SSO user:** Open **Users → Add user** and assign your SSO user `AdministratorAccess` on
  **both** accounts.

#### 2. Update repo config

| File                     | What to change                                                                                        |
| ------------------------ | ----------------------------------------------------------------------------------------------------- |
| `.aws/config`            | Update `sso_start_url` and both account IDs                                                           |
| `Pulumi.yaml`            | Update `backend.url` bucket and Cloudflare account ID                                                 |
| `Pulumi.production.yaml` | Update `aws:allowedAccountIds`; strip old org's `secretsprovider`, `encryptedkey`, and `secure:` keys |
| `Pulumi.dev.yaml`        | Same as above, plus strip `DeviceLoginCaCertificate`                                                  |

- **Why strip old values:** Otherwise init and bootstrap fail on the old key or CA.
- **Common path:** Assumes the same Cloudflare, GitHub, Tailscale, and OVH accounts and no existing
  old org.

<details>
<summary><strong>Rare: different provider accounts or existing old org</strong></summary>

---

**Different Cloudflare, GitHub, Tailscale, or OVH accounts**

Replace hard-coded account-specific values:

- **Files:** `infra/`, `k3s/`, `apps/example/kube/`, `scripts/cluster/deploy.sh`,
  `.github/workflows/`, and `renovate.json`.
- **Values:** domain & Pages project, GitHub org/repo & GHCR registry, tailnet owner/domain & device
  hostnames, OVH app key & VPS, and cluster-admin user.

**If an old org still exists**

- **Cloud resources:** Delete what the old org still holds first, or change the names `infra/`
  creates.
  - S3 runner buckets in `infra/storage.ts` and API Gateway domains in `infra/api.ts` are unique
    across AWS accounts.
  - The old org's Cloudflare and Hetzner resources block the new ones.
- **`AWS_ROLE_ARN` repo variable:** Delete the old variable (bootstrap stops on the old variable).
- **`backend.url` bucket:** Use a new bucket (bootstrap skips `stack init` for stacks the bucket
  already holds).

---

</details>

### Bootstrap & deploy

#### 3. Bootstrap accounts & empty stacks

```sh
./scripts/bootstrap.sh
```

- **Idempotent:** Rerun anytime; installs tools and deps.
- **Prompts for:** AWS SSO, GitHub, Cloudflare, and 3 R2 API tokens.
- **Result:** Stacks start empty (full list in **What `./scripts/bootstrap.sh` provisions** below).

#### 4. Request EC2 GPU quota on both accounts

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

- **Why:** Both core stacks (`production`, `dev`) bake GPU runner AMIs in `us-west-2`; see
  `infra/runner/ami.ts`.
- **Default limit:** New accounts start at `0` for **Running On-Demand G and VT instances**
  (`L-DB2E81BA`).
- **Timing:** Request on both accounts before step 6 and wait for approval; otherwise the first
  deploy fails in `RunInstances`.

| `RunInstances` error  | Cause                              | Fix                                           |
| --------------------- | ---------------------------------- | --------------------------------------------- |
| `PendingVerification` | AWS is still verifying the account | Wait for verification, then re-run            |
| `VcpuLimitExceeded`   | Quota `L-DB2E81BA` is `0`          | Request above, wait for approval, then re-run |

**Re-running a failed deploy:** Re-run the failed `deploy-infra.yaml` job for `production`, or
`pulumi up --stack dev` for `dev`.

#### 5. Set every `infra/secrets.ts` secret on both stacks

```sh
# A new HetznerOriginTlsKey also needs infra/vps/vps.origin.<stage>.csr (see infra/cloudflare.ts)
pulumi config set --secret --stack dev <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
```

- **Details:** See [Infrastructure](#infrastructure) for value kinds and the `pandoks-production`
  caveat.

#### 6. Deploy `production` by merging a PR to `main`

```sh
git switch -c infra/new-org
git add -u
git commit -m "update(infra): configure new org stacks" && git push -u origin HEAD && gh pr create
```

- **Staging:** Every file edited above is tracked, so `git add -u` stages them all and never a stray
  key file.
- **Trigger:** Merging runs `.github/workflows/deploy-infra.yaml` to deploy `production`.
- **Wait before step 7 (`dev`):** `production` owns the tailnet ACL defining `dev`'s tags in
  `infra/tailscale.ts`.
- **Never deploy `production` locally:** `workflow_dispatch` is for recovery only.

#### 7. Deploy `dev` by hand

```sh
git switch main && git pull
pulumi up --stack dev
```

- **Ready for onboarding:** Once up, developers and device-login hosts can onboard.

#### 8. Bring up cloud clusters (optional)

- **Provision nodes:** Raise `CONTROL_PLANE_NODE_COUNT` in `infra/vps/vps.ts` via a merged PR.
  Merging deploys `production`; for `dev`, run `pulumi up --stack dev` from `main`.
- **Wait for Tailscale:** Wait until the cluster API proxy joins as `<dev|prod>-cluster` (nodes join
  as `<stage>-hetzner-<type>-server-<i>`).

**Bootstrap once, then apply (`dev`):**

```sh
# From an up-to-date main: dev image tags follow the branch name
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
```

**One-time `prod` bring-up:**
[scripts/cluster/README.md](./scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale).

---

</details>

<details>
<summary><strong>What <code>./scripts/bootstrap.sh</code> provisions</strong></summary>

---

| Target                            | Resource                | Details                                                                                        |
| --------------------------------- | ----------------------- | ---------------------------------------------------------------------------------------------- |
| `pandoks-production` (production) | R2 state bucket         | Cloudflare R2 bucket `pandoks-pulumi-state`                                                    |
| `pandoks-production`              | KMS key                 | `alias/pulumi-production`                                                                      |
| `pandoks-production`              | SSM R2 tokens           | `/pulumi/r2-state-credentials`, `/pulumi/r2-state-read-credentials`                            |
| `pandoks-production`              | SSM device-login CA key | `/device-login/ca-key` (ML-DSA-65 seed)                                                        |
| `pandoks-production`              | Pulumi stack            | `production` (initialized if missing)                                                          |
| `pandoks-production`              | GitHub CI               | GitHub OIDC provider, `PandoksGithubActions` CI role, repo vars (`AWS_ROLE_ARN`, `AWS_REGION`) |
| `pandoks-dev` (non-production)    | KMS key                 | `alias/pulumi-nonproduction`                                                                   |
| `pandoks-dev`                     | SSM R2 token            | `/pulumi/r2-state-credentials`                                                                 |
| `pandoks-dev`                     | Pulumi stack            | `dev` (initialized if missing)                                                                 |
| Repo                              | `Pulumi.dev.yaml`       | `DeviceLoginCaCertificate`                                                                     |
| Repo                              | `Pulumi.<stack>.yaml`   | `secretsprovider` and `encryptedkey` (when `production` or `dev` is initialized without them)  |

---

</details>

<details>
<summary><strong>AWS terms</strong></summary>

---

| Term                   | Meaning                                                                                                                                            |
| ---------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Management account** | Top-level account for billing, AWS Organizations, and IAM Identity Center (`us-west-1`). Runs no workloads.                                        |
| **Member accounts**    | Hard-siloed child accounts (`pandoks-production`, `pandoks-dev`) under the management account; resources and permissions never cross accounts.     |
| **SSO users**          | Personal MFA logins used to access member accounts. Always add an **SSO user** for new developers, never a new AWS account; CI uses OIDC, not SSO. |

---

</details>

<details>
<summary><strong>Add a developer (SSO user)</strong></summary>

---

1. **Create SSO user:** Open **IAM Identity Center** (`us-west-1`) → **Users → Add user**.
2. **Assign AWS access:** Grant `AdministratorAccess` on **`pandoks-dev`**.
   - `pandoks-production`: no access, or `ReadOnlyAccess` for logs.
   - Admins: `AdministratorAccess` on both accounts.
3. **Grant repo & cluster access:** Add them to the GitHub repo (and Tailscale if they need cloud
   `dev` cluster access).
4. **Onboard:** Point them to [Developer Setup](#developer-setup) to run `./scripts/setup.sh`
   (`.aws/config` already configures `pandoks-dev`, so it prompts only for SSO sign-in).

---

</details>

## Device Login

Always-on AWS `dev` login via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
(`dev` only; developers use SSO). Issues a 1-year `ML-DSA-65` cert in `~/.pandoks/device-login/`
that mints 1-hour sessions on demand.

<details>
<summary><strong>Enroll a host</strong></summary>

---

**Prerequisites:** `mise`, OpenSSL 3.5+ (`ML-DSA-65`; Homebrew `openssl` first on `PATH` on macOS),
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
v1.8.0+, admin SSO on `pandoks-production`.

```sh
# 1. Admin, once (done during New-Org Setup): create CA, commit Pulumi.dev.yaml, deploy dev
./scripts/bootstrap.sh
pulumi up --stack dev

# 2. Target host: enrolls & allowlists via targeted pulumi up --stack dev; commit/PR Pulumi.dev.yaml
./scripts/setup.sh --device [<name>]
```

`mise.toml` auto-loads `~/.pandoks/device-login/profile` across worktrees. Defaults to
`AdministratorAccess` in `dev`; set `DeviceLoginPolicyArns` in `Pulumi.dev.yaml` to narrow it.

---

</details>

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
