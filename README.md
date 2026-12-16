<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="96" height="96">
  </a>

  <h1>Pandoks</h1>

  <p>
    <strong>Everything Pandoks, in one monorepo.</strong><br>
    The <a href="./apps/web/">SvelteKit site</a>, <a href="./infra/api.ts">APIs</a>, and
    <a href="./infra/">infrastructure</a> behind
    <a href="https://pandoks.com"><strong>pandoks.com</strong></a>.
  </p>

  <p>
    <a href="https://github.com/Pandoks/pandoks.com/actions/workflows/pipeline.yaml"><img src="https://github.com/Pandoks/pandoks.com/actions/workflows/pipeline.yaml/badge.svg" alt="Pipeline"></a>
    <a href="https://github.com/Pandoks/pandoks.com/actions/workflows/security-audit.yaml"><img src="https://github.com/Pandoks/pandoks.com/actions/workflows/security-audit.yaml/badge.svg" alt="Security Audit"></a>
  </p>

  <p>
    <a href="https://nodejs.org/"><img src="https://img.shields.io/badge/Node.js-24-5FA04E?logo=nodedotjs&logoColor=white" alt="Node.js 24"></a>
    <a href="https://pnpm.io/"><img src="https://img.shields.io/badge/pnpm-12-F69220?logo=pnpm&logoColor=white" alt="pnpm 12"></a>
    <a href="https://www.pulumi.com/docs/"><img src="https://img.shields.io/badge/Pulumi-IaC-8A3391?logo=pulumi&logoColor=white" alt="Pulumi"></a>
    <a href="https://k3s.io/"><img src="https://img.shields.io/badge/K3s-Kubernetes-FFC61C?logo=k3s&logoColor=black" alt="K3s"></a>
    <a href="https://mise.jdx.dev/"><img src="https://img.shields.io/badge/mise-toolchain-8B5CF6" alt="Managed with mise"></a>
  </p>

  <p>
    <samp>
      <a href="#getting-started"><strong>Get&nbsp;started</strong></a> &nbsp;·&nbsp;
      <a href="#local-kubernetes">Local&nbsp;K3s</a> &nbsp;·&nbsp;
      <a href="#infrastructure">Infrastructure</a><br>
      <a href="#new-org-setup">New&nbsp;org</a> &nbsp;·&nbsp;
      <a href="#device-login">Device&nbsp;login</a> &nbsp;·&nbsp;
      <a href="#repository-layout">Directories</a>
    </samp>
  </p>
</div>

---

## Getting Started

<sup><samp>DEVELOPERS</samp></sup>

Install [Git](https://git-scm.com/downloads), activate
[mise](https://mise.jdx.dev/installing-mise.html), and ask an admin for repo access plus AWS SSO on
`pandoks-dev`.

```sh
./scripts/setup.sh   # installs tools/deps, signs into AWS SSO, checks Pulumi state
```

> [!NOTE]
> **`Setup complete` means you're ready for local work.**
>
> No personal stack or production, Cloudflare, or Hetzner credentials needed.

| Next step                                 | Command                       |
| ----------------------------------------- | ----------------------------- |
| Refresh AWS SSO when your session expires | `pnpm sso`                    |
| [Start local K3s](#local-kubernetes)      | `pnpm local:init`             |
| [Enroll an always-on host](#device-login) | `./scripts/setup.sh --device` |

<details>
<summary><strong>Create a personal stack</strong> &nbsp; <sup><samp>OPTIONAL</samp></sup></summary>

```sh
# Own app stack in pandoks-dev (e.g., alice -> api.alice.pandoks.com)
pulumi stack init <personal-stack> --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack <personal-stack>

# In a fresh checkout, restore gitignored Pulumi.<personal-stack>.yaml from state:
pulumi config refresh --stack <personal-stack>
```

</details>

<details>
<summary><strong>Add a developer</strong> &nbsp; <sup><samp>ADMIN</samp></sup></summary>

1. In **IAM Identity Center** (`us-west-1`) → **Users → Add user**, grant `AdministratorAccess` on
   `pandoks-dev` (leave `pandoks-production` unassigned, or `ReadOnlyAccess` for logs; admins get
   both).
2. Add them to the GitHub repo (and [Tailscale](https://tailscale.com/download) for cloud clusters).

</details>

## Local Kubernetes

Run a local K3s mirror in [Docker](https://docs.docker.com/get-docker/) with [k3d](https://k3d.io/)
using shared `dev` stack outputs.

```sh
pnpm local:init   # deps + k3d + build/push + bootstrap + deploy local
```

**Teardown** · `pnpm local:destroy` deletes the cluster, local deps, and Docker volumes.

<details>
<summary><strong>Run steps individually</strong></summary>

```sh
pnpm cluster k3d deps up
pnpm cluster k3d up
pnpm local:build && pnpm local:push
pnpm cluster deploy local --bootstrap --kubeconfig "$(k3d kubeconfig write local-cluster)"
pnpm cluster deploy local --kubeconfig "$(k3d kubeconfig write local-cluster)"
```

Run `--bootstrap` once on a fresh cluster for Helm charts and CRDs, then deploy the `local` overlay.

</details>

<p align="center">
  <samp>
    <a href="./scripts/cluster/README.md">Cluster CLI</a> &nbsp;·&nbsp;
    <a href="./k3s/README.md">K3s</a> &nbsp;·&nbsp;
    <a href="./packages/e2e/README.md">Chart tests</a>
  </samp>
</p>

## Infrastructure

[Pulumi](./infra/) with [shared helpers](./packages/infra/), [Cloudflare R2 state](./Pulumi.yaml),
and one KMS key per AWS account. Shared stacks commit config and manage Hetzner K3s, EC2 runners/GPU
AMIs, R2 backups, S3 buckets, and GitHub environments.

| Stack                                    | Account &amp; Deploy                                                         | Scope                                                                                |
| ---------------------------------------- | ---------------------------------------------------------------------------- | ------------------------------------------------------------------------------------ |
| [`production`](./Pulumi.production.yaml) | `pandoks-production` · [CI on `main`](./.github/workflows/deploy-infra.yaml) | `api.pandoks.com`, Tailscale ACL, Pages, GitHub rules/secrets, Argo CD user, OVH VPS |
| [`dev`](./Pulumi.dev.yaml)               | `pandoks-dev` · Admin                                                        | `api.dev.pandoks.com`, device login, local k3d outputs                               |
| [`<personal-stack>`](./infra/api.ts)     | `pandoks-dev` · Developer                                                    | `api.<personal-stack>.pandoks.com` app resources only (`<personal-stack>-*`)         |

> [!IMPORTANT]
> **Never deploy the `production` Pulumi stack locally.**
>
> For a first deploy, merge the setup PR to `main` and wait for
> [GitHub Actions](./.github/workflows/deploy-infra.yaml) before deploying `dev`.

```sh
pulumi preview --stack <stack>   # dev or <personal-stack>
pulumi up --stack <stack>
```

- **Profiles** — Loaded from [.aws/config](./.aws/config) via `mise` (override `AWS_CONFIG_FILE` in
  gitignored `mise.local.toml`); each stack pins `aws:allowedAccountIds`.
- **Secrets** — Missing keys in [infra/secrets.ts](./infra/secrets.ts) block previews and deploys;
  update shared secrets by PR ([step `05`](#new-org-setup)).

<details>
<summary><strong>Use the production AWS profile</strong></summary>

Activate `mise` in your shell and sign in, then prefix each production command with
`AWS_PROFILE=pandoks-production`. **Never export it** — an export can leave later AWS commands
targeting production.

```sh
pnpm sso --profile pandoks-production
AWS_PROFILE=pandoks-production <cmd>
```

Outside CI, `mise exec` and shims reset `pandoks-production` to `pandoks-dev` or the saved device
profile ([mise.toml](./mise.toml)).

</details>

## New-Org Setup

<sup><samp>ADMINISTRATORS · ONE-TIME SETUP</samp></sup>

[`./scripts/bootstrap.sh`](./scripts/bootstrap.sh) creates AWS/Cloudflare/GitHub prerequisites, the
device CA, and **empty** `production` and `dev` stacks; deploy after GPU quota approval and secret
setup.

<details>
<summary><strong>Set up a new organization</strong> &nbsp; <sup><samp>8 STEPS</samp></sup></summary>

Prereqs: GitHub repo admin, Cloudflare R2 + `pandoks.com` zone, OpenSSL 3.5+ (`ML-DSA-65` CA).

### `01` Create AWS accounts &amp; admin SSO

1. In your AWS management account → **AWS Organizations → AWS accounts**, create
   `pandoks-production` and `pandoks-dev` (unique root emails).
2. Enable **IAM Identity Center** (`us-west-1`), create `AdministratorAccess` (and `ReadOnlyAccess`
   if needed), and assign your SSO user `AdministratorAccess` on both accounts.

### `02` Configure the repository

| File                                               | Changes                                                                                                                              |
| -------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------ |
| [.aws/config](./.aws/config)                       | Update `sso_start_url` and both AWS account IDs                                                                                      |
| [Pulumi.yaml](./Pulumi.yaml)                       | Set a fresh R2 bucket in `backend.url` and update Cloudflare account ID                                                              |
| [Pulumi.production.yaml](./Pulumi.production.yaml) | Set `aws:allowedAccountIds` (`pandoks-production`); remove `secretsprovider`, `encryptedkey`, `secure:` entries                      |
| [Pulumi.dev.yaml](./Pulumi.dev.yaml)               | Set `aws:allowedAccountIds` (`pandoks-dev`); remove `DeviceLoginCaCertificate`, `secretsprovider`, `encryptedkey`, `secure:` entries |

Delete any stale GitHub repo var `AWS_ROLE_ARN` (bootstrap stops on mismatch). Reusing a tailnet or
changing other providers? Check **Different provider accounts or existing org resources** below
first.

### `03` Bootstrap accounts &amp; empty stacks

```sh
./scripts/bootstrap.sh   # prompts for AWS SSO, GitHub, Cloudflare, 3 R2 tokens; skips existing stacks (needs fresh bucket)
```

### `04` Request EC2 GPU quotas

> [!NOTE]
> **Why this is required on new AWS accounts.**
>
> Both `production` and `dev` bake GitHub runner GPU AMIs (`g6.xlarge` and `g5g.2xlarge`) in
> `us-west-2` ([infra/runner/ami.ts](./infra/runner/ami.ts)). New AWS accounts default to `0` vCPUs
> for **Running On-Demand G and VT instances** (`L-DB2E81BA`), so the first deploy fails with
> `VcpuLimitExceeded` until AWS approves the increase. Skip this step if reusing accounts that
> already have the quota.

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
# Wait for approval on both accounts (new accounts can also hit PendingVerification).
# After approval, retry deploy-infra.yaml or rerun `pulumi up --stack dev`.
```

### `05` Set secrets on both stacks

Repeat for every `<Name>` in [infra/secrets.ts](./infra/secrets.ts) (append `--raw < <file>` for
multiline values; a new `HetznerOriginTlsKey` needs a paired `infra/vps/vps.origin.<stage>.csr` for
[infra/cloudflare.ts](./infra/cloudflare.ts)):

```sh
pnpm sso --profile pandoks-production
pulumi config set --secret --stack dev <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
```

### `06` Deploy `production` via PR to `main`

```sh
git switch -c infra/new-org
git add -u   # tracked files only; excludes untracked keys
git commit -m "update(infra): configure new org stacks"
git push -u origin HEAD && gh pr create
```

Merge and wait for [deploy-infra.yaml](./.github/workflows/deploy-infra.yaml) (production owns the
[Tailscale ACL](./infra/tailscale.ts) that defines `dev` tags; reserve manual `workflow_dispatch`
for recovery).

### `07` Deploy `dev` locally

```sh
git switch main && git pull
pulumi up --stack dev
```

Once live, [add developers](#getting-started) or [enroll hosts](#device-login).

### `08` Bring up cloud clusters &nbsp; <sup><samp>OPTIONAL</samp></sup>

Raise `CONTROL_PLANE_NODE_COUNT` in [infra/vps/vps.ts](./infra/vps/vps.ts), merge the PR to deploy
`production`, run `pulumi up --stack dev` from updated `main`, and wait for Tailscale proxy
`<dev|prod>-cluster` (`<stage>-hetzner-<type>-server-<i>`).

```sh
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev   # from updated main (dev tags follow branch)
```

For one-time `prod` K3s cluster bring-up (separate from the `production` Pulumi stack), see
[Cluster CLI](./scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale).

</details>

<details>
<summary><strong>Different provider accounts or existing org resources</strong></summary>

Changing provider accounts? Update `infra/`, `k3s/`, `apps/example/kube/`,
[scripts/cluster/deploy.sh](./scripts/cluster/deploy.sh), `.github/workflows/`, and
[renovate.json](./renovate.json):

| Provider   | Check                                               |
| ---------- | --------------------------------------------------- |
| Cloudflare | Domain and Pages project                            |
| GitHub     | Organization, repo, and GHCR registry               |
| Tailscale  | Tailnet owner, domain, hostnames, and cluster admin |
| OVH        | Application key and VPS                             |

- **Existing org** — Release or rename clashing [S3 runner buckets](./infra/storage.ts),
  [API Gateway domains](./infra/api.ts), and Cloudflare/Hetzner resources first.
- **Reused tailnet** — [Production replaces the tailnet ACL](./infra/tailscale.ts). With
  [zero nodes](./infra/vps/vps.ts) (default), a deploy deletes `<prod|dev>*` devices carrying both
  `tag:k8s` and that stage's tag.

</details>

<details>
<summary><strong>What <code>./scripts/bootstrap.sh</code> provisions</strong></summary>

| Target               | Provisioned                                                                                                                                                                                                      |
| -------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Cloudflare           | R2 state bucket from `backend.url` in [Pulumi.yaml](./Pulumi.yaml) (`pandoks-pulumi-state`)                                                                                                                      |
| `pandoks-production` | KMS `alias/pulumi-production`, SSM `/pulumi/r2-state-credentials`, `/pulumi/r2-state-read-credentials`, `/device-login/ca-key` (`ML-DSA-65` seed), GitHub OIDC + `PandoksGithubActions` role, `production` stack |
| `pandoks-dev`        | KMS `alias/pulumi-nonproduction`, SSM `/pulumi/r2-state-credentials`, `dev` stack                                                                                                                                |
| GitHub &amp; repo    | Vars `AWS_ROLE_ARN`, `AWS_REGION`; `DeviceLoginCaCertificate` in [Pulumi.dev.yaml](./Pulumi.dev.yaml); `secretsprovider` &amp; `encryptedkey` on new stacks                                                      |

</details>

## Device Login

<sup><samp>ALWAYS-ON HOSTS · DEV ONLY</samp></sup>

Always-on hosts use a client certificate (`1`–`3650` days; default `365`; certs stop working when
the 10-year root CA expires) to request 1-hour **`pandoks-dev` only** sessions via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html).

```sh
# Enroll (prompts for a unique device name, or pass --device my-host);
# reuses cert if >=30d left, or renews to 365d on rerun when <30d left or expired:
./scripts/setup.sh --device

# Set a custom lifetime (1-3650 days) or force early renewal with no rm needed:
./scripts/setup.sh --device my-host --days 730
```

- **Prereqs** — `dev` deployed; admin SSO on `pandoks-dev` + `pandoks-production`; host has `mise`,
  OpenSSL 3.5+ (macOS: Homebrew OpenSSL before `/usr/bin` on `PATH` for `ML-DSA-65`), and
  [`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
  v1.8.0+.
- **What it does** — When a reissue is needed, reads `/device-login/ca-key` from
  `pandoks-production` SSM over stdin, writes `~/.pandoks/device-login/` (auto-loaded across
  worktrees via [mise.toml](./mise.toml)), allowlists the device via targeted
  `pulumi up --stack dev` if missing, verifies access, and runs `aws sso logout` whenever SSO was
  used (**clears all cached AWS SSO sessions on this host**).
- **After enrolling** — **Open a PR for [Pulumi.dev.yaml](./Pulumi.dev.yaml)** so later deploys keep
  the device allowlisted. Sessions default to `AdministratorAccess` in `pandoks-dev`; set
  `DeviceLoginPolicyArns` to narrow them. Reissuing leaves an older unexpired cert valid until
  expiry; revoking a device name blocks new sessions for every cert with that name (existing 1-hour
  sessions last until expiry unless
  [separately revoked in IAM](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_revoke-sessions.html)),
  so re-enroll under a new name.

<details>
<summary><strong>Revoke, emergency disable, and CA rotation</strong></summary>

**Revoke a host** — Move `<name>` from `DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames`
in [Pulumi.dev.yaml](./Pulumi.dev.yaml), merge the PR, and run `pulumi up --stack dev` (revoked
names cannot be re-enrolled; pick a new name).

**Emergency disable** (admin SSO so commands still work while device login is off):

```sh
pnpm sso --profile pandoks-dev
AWS_PROFILE=pandoks-dev pulumi stack output --stack dev   # IDs at ends of DeviceLoginProfileArn & DeviceLoginTrustAnchorArn
aws rolesanywhere disable-profile --profile pandoks-dev --profile-id <profile-id>
aws rolesanywhere disable-trust-anchor --profile pandoks-dev --trust-anchor-id <trust-anchor-id>
```

Restore after fixing (rotate the CA first if leaked):
`AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev`.

**Rotate a leaked CA** ([Cloudflare R2 tokens](https://developers.cloudflare.com/r2/api/tokens/),
[AWS 30s delete wait](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html)):

```sh
# 1. Run Emergency disable above and keep device login disabled during rotation.
# 2. Remove CA cert config and CA private key:
AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate
aws ssm delete-parameter --profile pandoks-production --region us-west-1 --name /device-login/ca-key

# 3. If devices had AdministratorAccess, revoke the dev R2 token in Cloudflare and delete it in dev SSM:
aws ssm delete-parameter --profile pandoks-dev --region us-west-1 --name /pulumi/r2-state-credentials

# 4. Wait at least 30s, then rerun bootstrap (creates new CA; prompts for replacement R2 token if deleted):
./scripts/bootstrap.sh

# 5. Rotate exposed dev secrets at source, update & PR Pulumi.dev.yaml (secrets + CA cert), restore & re-enroll:
AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev
./scripts/setup.sh --device
```

</details>

## Repository Layout

| Directory                    | Contents                                                                                                                                                                         |
| ---------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| [`apps/`](./apps/)           | [web](./apps/web/), [functions](./apps/functions/), [example](./apps/example/)                                                                                                   |
| [`packages/`](./packages/)   | Shared libraries, Helm charts, and images                                                                                                                                        |
| [`templates/`](./templates/) | [Desktop](./templates/desktop/) and [mobile](./templates/mobile/) starters, never deployed                                                                                       |
| [`infra/`](./infra/)         | [Pulumi](https://www.pulumi.com/docs/) infrastructure                                                                                                                            |
| [`k3s/`](./k3s/)             | [Kustomize overlays and Argo CD](./k3s/README.md)                                                                                                                                |
| [`scripts/`](./scripts/)     | [Setup](./scripts/setup.sh), [bootstrap](./scripts/bootstrap.sh), [lint](./scripts/lint/main.sh), [format](./scripts/format/main.sh), [cluster CLI](./scripts/cluster/README.md) |

---

<p align="center">
  <a href="#pandoks">
    <img src="./apps/web/static/favicon/favicon.svg" width="36" height="36" alt="Pandoks">
  </a>
  <br>
  <samp>
    <a href="https://pandoks.com">pandoks.com</a> &nbsp;·&nbsp;
    <a href="#getting-started">Get&nbsp;started</a> &nbsp;·&nbsp;
    <a href="#pandoks">Back&nbsp;to&nbsp;top</a>
  </samp>
</p>
