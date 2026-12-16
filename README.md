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
`pandoks-dev`. Setup installs tools and dependencies, signs in, and checks Pulumi state.

```sh
./scripts/setup.sh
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

Replace `alice` with your stack name. This example creates `api.alice.pandoks.com` in `pandoks-dev`.

```sh
stack=alice
pulumi stack init "$stack" --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack "$stack"
```

In a fresh checkout, restore the gitignored `Pulumi.<personal-stack>.yaml` from state.

```sh
pulumi config refresh --stack alice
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
pnpm local:init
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

Use your personal stack name in place of `alice`, or `dev` for the shared stack.

```sh
pulumi preview --stack alice
pulumi up --stack alice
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
AWS_PROFILE=pandoks-production aws sts get-caller-identity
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

Have AWS SSO, GitHub, Cloudflare, and three R2 tokens ready. Bootstrap skips existing stacks.

```sh
./scripts/bootstrap.sh
```

### `04` Request EC2 GPU quotas

> **Why GPUs?** Both stacks [build GPU runner images](./infra/runner/ami.ts) in `us-west-2`. New
> accounts start with **0 On-Demand G and VT vCPUs**, so the first deploy can fail with
> `VcpuLimitExceeded`. Skip accounts that already have enough quota.

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

Wait for both approvals. If a deploy failed with `PendingVerification` or `VcpuLimitExceeded`, retry
the production workflow or rerun `pulumi up --stack dev` after approval.

### `05` Set secrets on both stacks

Repeat the `NotionApiKey` example for every key in [infra/secrets.ts](./infra/secrets.ts) (append
`--raw < <file>` for multiline values; a new `HetznerOriginTlsKey` needs a paired
`infra/vps/vps.origin.<stage>.csr` for [infra/cloudflare.ts](./infra/cloudflare.ts)):

```sh
pnpm sso --profile pandoks-production
pulumi config set --secret --stack dev NotionApiKey
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production NotionApiKey
```

### `06` Deploy `production` via PR to `main`

Review tracked changes before staging. Keep private keys out of Git.

```sh
git switch -c infra/new-org
git add -u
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
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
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

Each host uses a certificate to get **1-hour sessions** in `pandoks-dev` through
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html).
Certificates last **365 days** by default. Access ends sooner if the 10-year CA expires.

**Before enrollment** · Deploy `dev` first. Use admin SSO on both accounts and OpenSSL 3.5+ (on
macOS, put Homebrew OpenSSL before `/usr/bin` for `ML-DSA-65`).

On macOS and Linux, `mise` installs
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
with the other tools. It signs AWS session requests with the device key.

**Enroll** · Choose a unique host name at the prompt. On reruns, press Enter to keep the saved name.

```sh
./scripts/setup.sh --device
```

**Renew** · Rerun the same command. It reuses a valid certificate with at least 30 days left. With
less time left or after expiry, it issues a new 365-day certificate.

**Custom lifetime or early renewal** · `--days` accepts 1–3650 days and always issues a new
certificate.

```sh
./scripts/setup.sh --device --days 730
```

> [!IMPORTANT]
> If setup uses SSO, it signs out **all cached AWS SSO sessions** on this host. Open a PR for any
> [Pulumi.dev.yaml](./Pulumi.dev.yaml) changes so later deploys keep the host enrolled.

<details>
<summary><strong>What enrollment changes</strong></summary>

- **Host** · Setup signs with `/device-login/ca-key` from production SSM. [mise](./mise.toml) loads
  `~/.pandoks/device-login/` across worktrees.
- **AWS** · Setup adds missing names via a targeted `pulumi up --stack dev` and verifies access. Set
  `DeviceLoginPolicyArns` to narrow the default `AdministratorAccess` in `pandoks-dev`.

</details>

<details>
<summary><strong>Revoke, emergency disable, and CA rotation</strong></summary>

**Revoke a host** · Renewal leaves previous certificates valid. Move the name from
`DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames` in [Pulumi.dev.yaml](./Pulumi.dev.yaml),
merge the PR, then run `pulumi up --stack dev`. This blocks new sessions for every certificate with
that name. Re-enroll under a new name.

Existing sessions last up to an hour unless
[revoked separately in IAM](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_revoke-sessions.html).

**Emergency disable** (admin SSO so commands still work while device login is off):

```sh
pnpm sso --profile pandoks-dev
profile_arn=$(AWS_PROFILE=pandoks-dev pulumi stack output --stack dev DeviceLoginProfileArn)
anchor_arn=$(AWS_PROFILE=pandoks-dev pulumi stack output --stack dev DeviceLoginTrustAnchorArn)
aws rolesanywhere disable-profile --profile pandoks-dev --profile-id "${profile_arn##*/}"
aws rolesanywhere disable-trust-anchor --profile pandoks-dev --trust-anchor-id "${anchor_arn##*/}"
```

Restore after fixing (rotate the CA first if leaked):
`AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev`.

**Rotate a leaked CA** · Keep device login disabled. Remove the old CA certificate and key.

```sh
AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate
aws ssm delete-parameter --profile pandoks-production --region us-west-1 --name /device-login/ca-key
```

If devices had `AdministratorAccess`, revoke the
[dev R2 token in Cloudflare](https://developers.cloudflare.com/r2/api/tokens/) and remove its SSM
copy.

```sh
aws ssm delete-parameter --profile pandoks-dev --region us-west-1 --name /pulumi/r2-state-credentials
```

[Wait at least 30 seconds](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html)
after deletion, then run `./scripts/bootstrap.sh` to replace the CA and any missing token.

Rotate exposed dev secrets at their source and merge the updated secrets and CA certificate in
`Pulumi.dev.yaml`. Run the restore command above, then rerun `./scripts/setup.sh --device` on each
host.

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
