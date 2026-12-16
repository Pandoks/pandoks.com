<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="80" height="80">
  </a>

  <h1>Pandoks</h1>

  <p>
    <a href="./apps/web/">Web</a>, <a href="./infra/api.ts">APIs</a> and <a href="./infra/">infra</a> for <a href="https://pandoks.com">pandoks.com</a>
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
    <a href="#getting-started">Setup</a> ·
    <a href="#local-kubernetes">K3s</a> ·
    <a href="#device-login">Hosts</a> ·
    <a href="#new-org-setup">Admin</a> ·
    <a href="#infrastructure">Stacks</a> ·
    <a href="#repository-layout">Repo</a>
  </p>
</div>

## Getting started

Install [Git](https://git-scm.com/downloads) and activate
[mise](https://mise.jdx.dev/installing-mise.html) in your shell. You’ll need repo access and
`pandoks-dev` SSO.

```sh
./scripts/setup.sh
```

Wait for **Setup complete**. Refresh expired sessions with `pnpm sso`.

<details>
<summary><strong>Create a personal stack</strong></summary>

Replace `alice` with your stack name. This copies the `dev` configuration and deploys
`api.alice.pandoks.com`.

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
<summary><strong>Add a developer</strong></summary>

1. In **IAM Identity Center** (`us-west-1`), choose **Users → Add user**.
2. Grant `AdministratorAccess` on `pandoks-dev`. Reserve production access for admins, or grant
   `ReadOnlyAccess` for logs.
3. Invite them to GitHub and, for cloud clusters, [Tailscale](https://tailscale.com/download).
4. Have them run `./scripts/setup.sh` to install dependencies, sign in and verify Pulumi state.

Developers don’t need production, Cloudflare or Hetzner credentials.

</details>

## Local Kubernetes

Run [k3d](https://k3d.io/) in [Docker](https://docs.docker.com/get-docker/) with shared `dev`
outputs. No personal stack needed.

```sh
pnpm local:init
```

<details>
<summary><strong>Manual setup and teardown</strong></summary>

On a fresh cluster, install Helm charts and CRDs with `--bootstrap` before applying the local
overlay.

```sh
pnpm cluster k3d deps up
pnpm cluster k3d up
pnpm local:build && pnpm local:push
pnpm cluster deploy local --bootstrap --kubeconfig "$(k3d kubeconfig write local-cluster)"
pnpm cluster deploy local --kubeconfig "$(k3d kubeconfig write local-cluster)"
```

`pnpm local:destroy` removes the cluster, local dependencies, and their Docker volumes.

[Cluster CLI](./scripts/cluster/README.md) · [K3s](./k3s/README.md) ·
[Chart tests](./packages/e2e/README.md)

</details>

## Device login

Enroll an always-on host for **365 days** by default. You’ll need a deployed `dev` stack, admin SSO
on both accounts and OpenSSL 3.5+.

> [!IMPORTANT]
> Using SSO during setup signs out **all AWS SSO sessions** cached on this host.

```sh
./scripts/setup.sh --device
```

Choose a unique name. Submit [Pulumi.dev.yaml](./Pulumi.dev.yaml) changes by PR to keep access.

<details>
<summary><strong>Renew or change the lifetime</strong></summary>

Rerun `./scripts/setup.sh --device` and press Enter to keep the saved name.

| Time left                | On rerun                        |
| :----------------------- | :------------------------------ |
| 30 days or more          | Reuse the valid certificate     |
| Under 30 days or expired | Issue a new 365-day certificate |

To reissue immediately, pass `--days` with 1–3650 days. This example requests two years.

```sh
./scripts/setup.sh --device --days 730
```

The 10-year CA must remain valid for the certificate to work.

</details>

<details>
<summary><strong>How device access works</strong></summary>

- **Signing** · Setup uses `/device-login/ca-key` from production SSM to issue an `ML-DSA-65`
  certificate. On macOS, put Homebrew OpenSSL before `/usr/bin` on `PATH`.
- **Host** · [mise](./mise.toml) loads `~/.pandoks/device-login/` across worktrees and installs
  [`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
  on macOS and Linux.
- **Sessions** · The helper signs requests for one-hour
  [IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
  sessions in `pandoks-dev` only.
- **Permissions** · Setup adds missing names via a targeted `pulumi up --stack dev` and verifies
  access. Set `DeviceLoginPolicyArns` to narrow the default `AdministratorAccess`.

</details>

<details>
<summary><strong>Revoke access or rotate the CA</strong></summary>

### Revoke one host

Renewal leaves older certificates valid. Revoking the name blocks new sessions for all of them.

1. Move the name from `DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames` in
   [Pulumi.dev.yaml](./Pulumi.dev.yaml).
2. Merge the PR and run `pulumi up --stack dev`. Use a new name for re-enrollment.

Existing sessions last up to an hour unless
[revoked separately in IAM](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_revoke-sessions.html).

### Disable all hosts

Use admin SSO so the commands still work after device login stops.

```sh
pnpm sso --profile pandoks-dev
profile_arn=$(AWS_PROFILE=pandoks-dev pulumi stack output --stack dev \
  DeviceLoginProfileArn)
anchor_arn=$(AWS_PROFILE=pandoks-dev pulumi stack output --stack dev \
  DeviceLoginTrustAnchorArn)
aws rolesanywhere disable-profile --profile pandoks-dev \
  --profile-id "${profile_arn##*/}"
aws rolesanywhere disable-trust-anchor --profile pandoks-dev \
  --trust-anchor-id "${anchor_arn##*/}"
```

### Rotate a leaked CA

Keep device login disabled through all four steps.

1. Remove the old certificate and signing key.

   ```sh
   AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate
   aws ssm delete-parameter --profile pandoks-production \
     --region us-west-1 --name /device-login/ca-key
   ```

2. If devices had `AdministratorAccess`, revoke the
   [dev R2 token](https://developers.cloudflare.com/r2/api/tokens/) in Cloudflare, then delete its
   SSM copy.

   ```sh
   aws ssm delete-parameter --profile pandoks-dev \
     --region us-west-1 --name /pulumi/r2-state-credentials
   ```

3. [Wait at least 30 seconds](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html),
   then run `./scripts/bootstrap.sh` to replace the CA and any missing token.
4. Rotate exposed dev secrets at their source. Merge the updated secrets and CA certificate in
   `Pulumi.dev.yaml`.

**Restore access** · After fixing the issue, run
`AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev`. After CA rotation, rerun
`./scripts/setup.sh --device` on each host.

</details>

## New-org setup

Admins run bootstrap once to create **empty** `production` and `dev` stacks.

<details>
<summary><strong>Prepare AWS and the repository</strong></summary>

You'll need GitHub repo admin access, Cloudflare R2, the `pandoks.com` zone, and OpenSSL 3.5+ for
the `ML-DSA-65` CA.

### AWS accounts

1. In the management account, open **AWS Organizations → AWS accounts**. Create `pandoks-production`
   and `pandoks-dev` with unique root emails.
2. Enable **IAM Identity Center** in `us-west-1`. Create the `AdministratorAccess` permission set
   and assign it to your SSO user on both accounts. Add `ReadOnlyAccess` if needed.

### Repository

- [.aws/config](./.aws/config) · Set `sso_start_url` and both account IDs.
- [Pulumi.yaml](./Pulumi.yaml) · Set a fresh R2 bucket and Cloudflare account ID in `backend.url`.
- [Production](./Pulumi.production.yaml) and [dev](./Pulumi.dev.yaml) · Pin each account ID in
  `aws:allowedAccountIds`. Remove old `secretsprovider`, `encryptedkey`, and `secure:` entries.
  Remove `DeviceLoginCaCertificate` from dev.
- **GitHub** · Delete any stale `AWS_ROLE_ARN` repo variable. Bootstrap stops on a mismatch.

Bootstrap prompts for AWS SSO, GitHub, Cloudflare and three R2 tokens.

### Existing resources

**Reusing a tailnet?** [Production replaces its ACL](./infra/tailscale.ts). With
[zero nodes](./infra/vps/vps.ts) (the default), a deploy deletes devices matching the stage prefix
(`prod` or `dev`) and both tags (`tag:k8s` and the stage tag).

Release or rename conflicting [S3 runner buckets](./infra/storage.ts),
[API Gateway domains](./infra/api.ts), and Cloudflare or Hetzner resources.

**Changing provider accounts?** Check [infra](./infra/), [K3s](./k3s/),
[app manifests](./apps/example/kube/), [cluster deploys](./scripts/cluster/deploy.sh),
[workflows](./.github/workflows/), and [Renovate](./renovate.json).

| Provider   | Account-specific settings                           |
| ---------- | --------------------------------------------------- |
| Cloudflare | Domain and Pages project                            |
| GitHub     | Organization, repo, and GHCR registry               |
| Tailscale  | Tailnet owner, domain, hostnames, and cluster admin |
| OVH        | Application key and VPS                             |

</details>

```sh
./scripts/bootstrap.sh
```

> [!IMPORTANT]
> Wait for CI to deploy `production` before deploying `dev` locally.

<details>
<summary><strong>Quotas, secrets and first deploy</strong></summary>

### 1. Request GPU quota

Both stacks [build GPU runner images](./infra/runner/ami.ts) in `us-west-2`. New accounts start with
**0 On-Demand G and VT vCPUs**. Skip accounts with enough quota.

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

Wait for both approvals. If a deploy failed with `PendingVerification` or `VcpuLimitExceeded`, retry
the production workflow or rerun `pulumi up --stack dev` after approval.

### 2. Set secrets

Repeat for every key in [infra/secrets.ts](./infra/secrets.ts) on both stacks.

```sh
pnpm sso --profile pandoks-production
pulumi config set --secret --stack dev NotionApiKey
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production NotionApiKey
```

- For multiline values, append `--raw < <file>`.
- Pair a new `HetznerOriginTlsKey` with `infra/vps/vps.origin.<stage>.csr` for
  [Cloudflare](./infra/cloudflare.ts).

### 3. Deploy production

Review tracked changes before staging. Keep private keys out of Git.

```sh
git switch -c infra/new-org
git add -u
git commit -m "update(infra): configure new org stacks"
git push -u origin HEAD && gh pr create
```

Merge to `main` and wait for [GitHub Actions](./.github/workflows/deploy-infra.yaml). Production
creates the [Tailscale ACL](./infra/tailscale.ts) that defines dev tags. Reserve manual
`workflow_dispatch` for recovery.

### 4. Deploy dev

```sh
git switch main && git pull
pulumi up --stack dev
```

You can now [add developers](#getting-started) and [enroll hosts](#device-login).

</details>

<details>
<summary><strong>Bring up cloud clusters</strong></summary>

1. Raise `CONTROL_PLANE_NODE_COUNT` in [infra/vps/vps.ts](./infra/vps/vps.ts). Merge to deploy
   production.
2. From updated `main`, run `pulumi up --stack dev`. Wait for the Tailscale proxy
   `<dev|prod>-cluster` and nodes named `<stage>-hetzner-<type>-server-<i>`.
3. Bootstrap the dev cluster once, then apply the overlay.

```sh
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
```

For the production cluster, follow the
[one-time K3s setup](./scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale).

</details>

<details>
<summary><strong>What bootstrap creates</strong></summary>

[Bootstrap](./scripts/bootstrap.sh) skips existing stacks.

### Both accounts

- KMS · `alias/pulumi-production` in production and `alias/pulumi-nonproduction` in dev
- SSM · `/pulumi/r2-state-credentials` per account
- Pulumi · `production` and `dev` stacks with `secretsprovider` and `encryptedkey` on initialization

### Production only

- SSM · `/pulumi/r2-state-read-credentials` and `/device-login/ca-key` (`ML-DSA-65` seed)
- GitHub OIDC provider and `PandoksGithubActions` role

### Cloudflare and repository

- R2 state bucket from [Pulumi.yaml](./Pulumi.yaml) (`pandoks-pulumi-state`)
- GitHub variables `AWS_ROLE_ARN` and `AWS_REGION`
- `DeviceLoginCaCertificate` in [Pulumi.dev.yaml](./Pulumi.dev.yaml)

</details>

## Infrastructure

| Stack                                    | Deployed by                                           |
| :--------------------------------------- | :---------------------------------------------------- |
| [`<personal-stack>`](./infra/api.ts)     | Developer                                             |
| [`dev`](./Pulumi.dev.yaml)               | Admin                                                 |
| [`production`](./Pulumi.production.yaml) | [CI on `main`](./.github/workflows/deploy-infra.yaml) |

<details>
<summary><strong>Stack resources and deployment</strong></summary>

Replace `alice` with your personal stack name or `dev` for the shared stack. **Never deploy the
production stack locally.**

```sh
pulumi preview --stack alice
pulumi up --stack alice
```

[Pulumi](./infra/) stores state in [Cloudflare R2](./Pulumi.yaml) and encrypts secrets with a KMS
key per AWS account. Commit shared config changes by PR. Missing [secrets](./infra/secrets.ts) block
previews and deploys.

### Resources by stack

Both shared stacks manage Hetzner K3s, EC2 runners and GPU images, R2 backups, S3 buckets, and
GitHub environments.

- **Personal** · `pandoks-dev` hosts `api.<personal-stack>.pandoks.com` and `<personal-stack>-*` app
  resources.
- **Dev** · `pandoks-dev` hosts `api.dev.pandoks.com`, device login, and outputs for local k3d.
- **Production** · `pandoks-production` hosts `api.pandoks.com` and manages the Tailscale ACL,
  Pages, GitHub rules and secrets, the Argo CD user, and the OVH VPS.

[Pulumi program](./infra/) · [Shared helpers](./packages/infra/)

</details>

<details>
<summary><strong>Use the production AWS profile</strong></summary>

Activate mise in your shell. Prefix each production command with `AWS_PROFILE=pandoks-production`.
**Never export it.** Later commands could target production.

```sh
pnpm sso --profile pandoks-production
AWS_PROFILE=pandoks-production aws sts get-caller-identity
```

- [mise](./mise.toml) loads [.aws/config](./.aws/config). Override `AWS_CONFIG_FILE` in gitignored
  `mise.local.toml`. Each stack pins `aws:allowedAccountIds`.
- Outside CI, `mise exec` and shims reset the production profile to `pandoks-dev` or the saved
  device profile.

</details>

## Repository layout

| Directory                    | Contents                                                                                                                                                                     |
| :--------------------------- | :--------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| [`apps/`](./apps/)           | [Website](./apps/web/), [functions](./apps/functions/), [example](./apps/example/)                                                                                           |
| [`packages/`](./packages/)   | Libraries, Helm charts, and images                                                                                                                                           |
| [`templates/`](./templates/) | [Desktop](./templates/desktop/) and [mobile](./templates/mobile/) starters, never deployed                                                                                   |
| [`infra/`](./infra/)         | [Pulumi](https://www.pulumi.com/docs/) infrastructure                                                                                                                        |
| [`k3s/`](./k3s/)             | Kustomize overlays and Argo CD                                                                                                                                               |
| [`scripts/`](./scripts/)     | [Setup](./scripts/setup.sh), [bootstrap](./scripts/bootstrap.sh), [lint](./scripts/lint/main.sh), [format](./scripts/format/main.sh), [cluster](./scripts/cluster/README.md) |

[Back to top](#pandoks)
