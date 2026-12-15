<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="96" height="96">
  </a>

  <h1>Pandoks</h1>

  <p>
    <strong>Everything Pandoks, in one monorepo.</strong><br>
    The <a href="./apps/web/">SvelteKit site</a>, <a href="./infra/api.ts">APIs</a>, and
    <a href="./infra/">infrastructure</a> behind <a href="https://pandoks.com">pandoks.com</a>.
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
      <a href="#getting-started"><strong>Get&nbsp;started</strong></a> &ensp;
      <a href="#local-kubernetes">Local&nbsp;K3s</a> &ensp;
      <a href="#infrastructure">Infrastructure</a> &ensp;
      <a href="#new-org-setup">New&nbsp;org</a> &ensp;
      <a href="#device-login">Device&nbsp;login</a> &ensp;
      <a href="#repository-layout">Directories</a>
    </samp>
  </p>
</div>

---

## Getting Started

Install [Git](https://git-scm.com/downloads) and activate
[mise](https://mise.jdx.dev/installing-mise.html) in your shell.

### Developer Setup

Ask an admin for **repo access** and **AWS SSO** on `pandoks-dev`. Run setup from the repo root.

```sh
./scripts/setup.sh
```

Sign in when prompted. Setup installs the tools and dependencies, then checks access to Pulumi
state.

> [!NOTE]
> **When you see `Setup complete`, you're ready for local work.**
>
> You can skip the personal stack. You won't need production, Cloudflare, or Hetzner credentials.

- **Developers** — Refresh AWS SSO every 12 hours with `pnpm sso`.
- **Always-on hosts** — Use [`./scripts/setup.sh --device`](#device-login).

<details>
<summary><strong>Create a personal stack</strong> <code>optional</code></summary>

Use a personal stack to deploy your own copy of the app infrastructure in `pandoks-dev`. Replace
`<personal-stack>` with a unique name. For example, `alice` gets `api.alice.pandoks.com`.

```sh
pulumi stack init <personal-stack> --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack <personal-stack>
```

Pulumi copies the config and secrets from `dev`. Git ignores `Pulumi.<personal-stack>.yaml`. In a
new checkout, restore it with `pulumi config refresh --stack <personal-stack>`.

</details>

<details>
<summary><strong>Add a developer</strong> <code>admins</code></summary>

1. In **IAM Identity Center** (`us-west-1`), add a user under **Users → Add user**.
2. Grant `AdministratorAccess` on `pandoks-dev`. Leave production unassigned unless they need
   `ReadOnlyAccess` for logs. Admins get `AdministratorAccess` on both accounts.
3. Add them to the GitHub repo and, for cloud cluster access,
   [Tailscale](https://tailscale.com/download).
4. Send them to [Developer Setup](#developer-setup).

</details>

## Local Kubernetes

Run a local K3s cluster in [Docker](https://docs.docker.com/get-docker/) with [k3d](https://k3d.io/)
using shared `dev` stack outputs.

```sh
pnpm local:init
```

**Teardown** — `pnpm local:destroy` deletes the cluster, local dependencies, and their Docker
volumes.

<details>
<summary><strong>Run local cluster steps individually</strong></summary>

```sh
pnpm cluster k3d deps up
pnpm cluster k3d up
pnpm local:build && pnpm local:push
pnpm cluster deploy local --bootstrap
pnpm cluster deploy local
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

`production` runs in `pandoks-production`. Shared `dev` and personal stacks run in `pandoks-dev`.

| Stack              |          Created by           |                       Deployed by                       |
| ------------------ | :---------------------------: | :-----------------------------------------------------: |
| `production`       |  [Bootstrap](#new-org-setup)  | [GitHub Actions](./.github/workflows/deploy-infra.yaml) |
| `dev`              |  [Bootstrap](#new-org-setup)  |                          Admin                          |
| `<personal-stack>` | [Developer](#developer-setup) |                        Developer                        |

> [!IMPORTANT]
> **Never deploy `production` locally.**
>
> For the first deploy, merge the setup PR to `main` and wait for GitHub Actions to finish before
> deploying `dev`.

<details>
<summary><strong>Use the production AWS profile</strong></summary>

Activate `mise` in your shell and run `pnpm sso --profile pandoks-production`. Prefix each
production command with `AWS_PROFILE=pandoks-production`. **Do not export it.** An export can leave
later AWS commands targeting production.

Outside CI, `mise exec` and shims reset the production profile to `pandoks-dev` or the saved device
profile ([mise.toml](./mise.toml)).

</details>

<details>
<summary><strong>What each stack runs</strong></summary>

The [Pulumi program](./infra/) uses [shared helpers](./packages/infra/),
[Cloudflare R2 state](./Pulumi.yaml), and a KMS key per AWS account.

Both [shared stacks](./packages/infra/src/stack.ts) manage Hetzner K3s, EC2 runners and GPU images,
R2 backups, S3 runner buckets, and a GitHub environment. Their config files are committed.

| Stack                                  | API                                | Additional resources                                                  |
| -------------------------------------- | ---------------------------------- | --------------------------------------------------------------------- |
| [Production](./Pulumi.production.yaml) | `api.pandoks.com`                  | Tailscale ACL, Pages, GitHub rules and secrets, Argo CD user, OVH VPS |
| [Dev](./Pulumi.dev.yaml)               | `api.dev.pandoks.com`              | Device login and outputs for local k3d                                |
| [Personal](./infra/api.ts)             | `api.<personal-stack>.pandoks.com` | App resources only (`<personal-stack>-*`)                             |

</details>

<details>
<summary><strong>Commands, profiles, and secrets</strong></summary>

Replace `<stack>` with `dev` or your personal stack name.

| Task            | Command                          |
| --------------- | -------------------------------- |
| Preview changes | `pulumi preview --stack <stack>` |
| Deploy          | `pulumi up --stack <stack>`      |

- **Production** deploys on merges to `main` that match the
  [workflow's `pulumi` filter](./.github/workflows/deploy-infra.yaml).
- **AWS profiles** load from [.aws/config](./.aws/config) through `mise`. Override `AWS_CONFIG_FILE`
  in gitignored `mise.local.toml`. Each stack pins its account with `aws:allowedAccountIds`.
- **Secrets** include credentials for non-AWS providers. A missing
  [required key](./infra/secrets.ts) blocks previews and deploys. Admins change shared secrets by PR
  using step 5 of [New-Org Setup](#new-org-setup).

</details>

## New-Org Setup

After setting up AWS and the repo, an admin runs [`./scripts/bootstrap.sh`](./scripts/bootstrap.sh)
once. It creates **empty** `production` and `dev` stacks. Deploy them after quota approval and
secret setup.

<details>
<summary><strong>New-org walkthrough</strong> <code>8 steps</code></summary>

**Before you start**, get GitHub repo admin access, Cloudflare R2 and the `pandoks.com` zone, and
OpenSSL 3.5+ for the certificate authority (CA).

### `1.` Create the AWS accounts and your admin login

1. Create an AWS management account. Under **AWS Organizations → AWS accounts**, add
   `pandoks-production` and `pandoks-dev`, each with a unique root email.
2. Enable **IAM Identity Center** in `us-west-1`. Create the `AdministratorAccess` permission set
   and, if needed, `ReadOnlyAccess`.
3. Under **Users → Add user**, create your SSO user. Grant `AdministratorAccess` on both accounts.

### `2.` Point the repo at the new accounts

| File                                               | Required changes                                                                                  |
| -------------------------------------------------- | ------------------------------------------------------------------------------------------------- |
| [.aws/config](./.aws/config)                       | Update `sso_start_url` and both AWS account IDs                                                   |
| [Pulumi.yaml](./Pulumi.yaml)                       | Set a new R2 bucket in `backend.url` and update the Cloudflare account ID                         |
| [Pulumi.production.yaml](./Pulumi.production.yaml) | Set `aws:allowedAccountIds` to the `pandoks-production` account ID                                |
| [Pulumi.dev.yaml](./Pulumi.dev.yaml)               | Set `aws:allowedAccountIds` to the `pandoks-dev` account ID and remove `DeviceLoginCaCertificate` |

- **Both stack files** — remove `secretsprovider`, `encryptedkey`, and every config entry containing
  `secure:`. The new accounts cannot decrypt the old values.
- **GitHub** — delete the repo variable `AWS_ROLE_ARN` if it points to the previous role. Bootstrap
  stops on a mismatch.
- **Other providers** — if accounts changed or you're reusing a tailnet or other resources, check
  **Different provider accounts or existing org resources** below before continuing.

### `3.` Bootstrap accounts and empty stacks

```sh
./scripts/bootstrap.sh
```

- **Prompts** — AWS SSO, GitHub, Cloudflare, and three R2 API tokens.
- **Setup** — tools and dependencies, state storage, encryption, CI access, and the device CA.
- **Reruns** skip existing stacks. This is why a new org needs a fresh bucket.

### `4.` Request EC2 GPU quotas

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

- Both stacks bake GPU AMIs in `us-west-2` ([infra/runner/ami.ts](./infra/runner/ami.ts)), where new
  accounts start at `0` for **Running On-Demand G and VT instances** (`L-DB2E81BA`).
- **Wait for approval on both accounts before deploying.** `RunInstances` can fail with
  `PendingVerification` during account verification or `VcpuLimitExceeded` at the quota limit.
- After approval, retry a failed [production job](./.github/workflows/deploy-infra.yaml) or rerun
  `pulumi up --stack dev` for `dev`.

### `5.` Set secrets on both stacks

Follow **Use the production AWS profile** under [Infrastructure](#infrastructure). Repeat these
commands for every `<Name>` in [infra/secrets.ts](./infra/secrets.ts).

```sh
pulumi config set --secret --stack dev <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>
```

- For multiline values, append `--raw < <file>`.
- A new `HetznerOriginTlsKey` needs a paired `infra/vps/vps.origin.<stage>.csr`
  ([infra/cloudflare.ts](./infra/cloudflare.ts)).

### `6.` Deploy `production` via PR to `main`

```sh
git switch -c infra/new-org
git add -u
git commit -m "update(infra): configure new org stacks" &&
  git push -u origin HEAD &&
  gh pr create
```

- `git add -u` stages tracked changes and leaves untracked keys out.
- Merge the PR and wait for [deploy-infra.yaml](./.github/workflows/deploy-infra.yaml). Production
  owns the [Tailscale ACL](./infra/tailscale.ts) that defines the `dev` tags. Reserve manual
  `workflow_dispatch` for recovery.

### `7.` Deploy `dev` by hand

```sh
git switch main && git pull
pulumi up --stack dev
```

Once `dev` is live, [add developers](#developer-setup) or [enroll hosts](#device-login).

### `8.` Bring up cloud clusters (optional)

- Raise `CONTROL_PLANE_NODE_COUNT` in [infra/vps/vps.ts](./infra/vps/vps.ts). Merge the PR to deploy
  `production`, then run `pulumi up --stack dev` from the updated `main`.
- Wait for [Tailscale](https://tailscale.com/download) API proxy `<dev|prod>-cluster` (nodes join as
  `<stage>-hetzner-<type>-server-<i>`).
- Deploy `dev` from updated `main` (`dev` image tags follow the branch name). For one-time `prod`
  bring-up, see [Cluster CLI](./scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale).

```sh
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
```

</details>

<details>
<summary><strong>Different provider accounts or existing org resources</strong></summary>

**If you change provider accounts**, update the values in `infra/`, `k3s/`, `apps/example/kube/`,
[scripts/cluster/deploy.sh](./scripts/cluster/deploy.sh), `.github/workflows/`, and
[renovate.json](./renovate.json).

| Provider   | Check                                               |
| ---------- | --------------------------------------------------- |
| Cloudflare | Domain and Pages project                            |
| GitHub     | Organization, repo, and GHCR registry               |
| Tailscale  | Tailnet owner, domain, hostnames, and cluster admin |
| OVH        | Application key and VPS                             |

**If the old org still owns resources**, rename conflicting resources or release unused ones first.
[S3 runner bucket names](./infra/storage.ts) and [API Gateway domains](./infra/api.ts) can clash
across AWS accounts. Check for conflicts in Cloudflare and Hetzner too.

**Before reusing a Tailscale tailnet**, check its policy and devices.
[Production replaces the tailnet ACL](./infra/tailscale.ts). With [zero nodes](./infra/vps/vps.ts)
(the default), a deploy deletes devices whose names start with the stage (`prod` or `dev`) and carry
both `tag:k8s` and that stage's tag.

</details>

<details>
<summary><strong>What <code>./scripts/bootstrap.sh</code> provisions</strong></summary>

| Target               | Resource                             | Details                                                                                    |
| -------------------- | ------------------------------------ | ------------------------------------------------------------------------------------------ |
| Cloudflare           | R2 state bucket                      | Bucket from `backend.url` in [Pulumi.yaml](./Pulumi.yaml) (`pandoks-pulumi-state` default) |
| `pandoks-production` | KMS key                              | `alias/pulumi-production`                                                                  |
| `pandoks-production` | SSM R2 tokens                        | `/pulumi/r2-state-credentials`, `/pulumi/r2-state-read-credentials`                        |
| `pandoks-production` | SSM device-login CA key              | `/device-login/ca-key` (`ML-DSA-65` seed)                                                  |
| `pandoks-production` | GitHub OIDC and CI role              | GitHub OIDC provider, `PandoksGithubActions` role                                          |
| `pandoks-production` | Pulumi stack                         | `production` (initialized if missing)                                                      |
| `pandoks-dev`        | KMS key                              | `alias/pulumi-nonproduction`                                                               |
| `pandoks-dev`        | SSM R2 token                         | `/pulumi/r2-state-credentials`                                                             |
| `pandoks-dev`        | Pulumi stack                         | `dev` (initialized if missing)                                                             |
| GitHub repo          | Repository variables                 | `AWS_ROLE_ARN`, `AWS_REGION`                                                               |
| Repo config          | [Pulumi.dev.yaml](./Pulumi.dev.yaml) | `DeviceLoginCaCertificate`                                                                 |
| Repo config          | `Pulumi.<stack>.yaml`                | `secretsprovider` and `encryptedkey` on newly initialized stacks                           |

</details>

<details>
<summary><strong>AWS account terms</strong></summary>

| Term               | Meaning                                                                                               |
| ------------------ | ----------------------------------------------------------------------------------------------------- |
| Management account | Top-level account for billing, AWS Organizations, and IAM Identity Center (`us-west-1`), no workloads |
| Member accounts    | `pandoks-production` and `pandoks-dev` have separate resources and permissions                        |
| SSO users          | Give each developer a personal login with MFA. CI uses OIDC                                           |

</details>

## Device Login

An always-on host uses a one-year certificate to request one-hour sessions in **`pandoks-dev` only**
through
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html).

<details>
<summary><strong>Enroll a host</strong></summary>

| Prerequisite    | Requirement                                                                                                                                |
| --------------- | ------------------------------------------------------------------------------------------------------------------------------------------ |
| Organization    | [Deploy `dev`](#new-org-setup) first                                                                                                       |
| Enrolling admin | SSO access to `pandoks-dev` and `pandoks-production`                                                                                       |
| Host            | `mise`, OpenSSL 3.5+ and [`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html) v1.8.0+ |

On macOS, put Homebrew OpenSSL before `/usr/bin` on `PATH` for ML-DSA-65 support.

**On the target host**, run the command and enter a unique device name when prompted. You can also
pass the name after `--device`.

```sh
./scripts/setup.sh --device
```

Setup signs the certificate using the CA key in `pandoks-production` SSM. It adds the name to
`DeviceLoginDeviceNames`, runs a targeted `pulumi up --stack dev`, verifies access, and signs out of
SSO.

**Open a PR for the updated [Pulumi.dev.yaml](./Pulumi.dev.yaml)** so later deploys keep the device
on the allowlist. The certificate, key, and profile stay in `~/.pandoks/device-login/`.
[mise.toml](./mise.toml) loads the profile across worktrees.

Sessions default to `AdministratorAccess` in `pandoks-dev`. Set `DeviceLoginPolicyArns` in
`Pulumi.dev.yaml` to narrow permissions.

</details>

<details>
<summary><strong>Renew, revoke, disable, and rotate</strong></summary>

### Renew yearly

Delete `~/.pandoks/device-login/<name>.pem` if unexpired, then rerun `./scripts/setup.sh --device`.

### Revoke a host

Move `<name>` from `DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames` in
[Pulumi.dev.yaml](./Pulumi.dev.yaml), merge a PR, and run `pulumi up --stack dev`.

### Emergency disable

Use admin SSO so both commands still work when device login is disabled. Run
`pnpm sso --profile pandoks-dev`, then get the IDs from the ends of `DeviceLoginProfileArn` and
`DeviceLoginTrustAnchorArn` in `AWS_PROFILE=pandoks-dev pulumi stack output --stack dev`.

```sh
aws rolesanywhere disable-profile --profile pandoks-dev --profile-id <profile-id>
aws rolesanywhere disable-trust-anchor --profile pandoks-dev --trust-anchor-id <trust-anchor-id>
```

To restore access, run `AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev`. If the CA leaked,
rotate it first.

### Rotate a leaked CA

1. Follow **Emergency disable** above. Keep device login disabled during rotation.
2. Run `AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate`. Delete the
   SSM parameter `/device-login/ca-key` in `pandoks-production`.
3. If devices had `AdministratorAccess`, revoke the old dev R2 state token in
   [Cloudflare](https://developers.cloudflare.com/r2/api/tokens/) and delete the SSM parameter
   `/pulumi/r2-state-credentials` in **`pandoks-dev`**. Bootstrap skips existing parameters.
4. [Wait at least 30 seconds](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html)
   after deleting parameters. Rerun `./scripts/bootstrap.sh` to create the new CA and supply a
   replacement R2 token if prompted.
5. Rotate any exposed dev secrets at their source. Update [Pulumi.dev.yaml](./Pulumi.dev.yaml) with
   the new encrypted values and CA certificate, then merge the PR.
6. Run `AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev` to restore access. Re-enroll each
   host with `./scripts/setup.sh --device`.

</details>

## Repository Layout

| Directory                    | Contents                                                                                                                                                                             |
| ---------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| [`apps/`](./apps/)           | Deployable apps ([web](./apps/web/), [functions](./apps/functions/), [example](./apps/example/))                                                                                     |
| [`packages/`](./packages/)   | Shared libraries, Helm charts, and images                                                                                                                                            |
| [`templates/`](./templates/) | [Desktop](./templates/desktop/) and [mobile](./templates/mobile/) starters, never deployed                                                                                           |
| [`infra/`](./infra/)         | [Pulumi](https://www.pulumi.com/docs/) infrastructure                                                                                                                                |
| [`k3s/`](./k3s/)             | [Kustomize overlays and Argo CD](./k3s/README.md)                                                                                                                                    |
| [`scripts/`](./scripts/)     | [Setup](./scripts/setup.sh), [bootstrap](./scripts/bootstrap.sh), [lint](./scripts/lint/main.sh), [format](./scripts/format/main.sh), and [cluster CLI](./scripts/cluster/README.md) |

<p align="center">
  <a href="#pandoks">
    <img src="./apps/web/static/favicon/favicon.svg" width="32" height="32" alt=""><br>
    <samp>Back to top</samp>
  </a>
</p>
