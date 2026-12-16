<div align="center">
  <a href="https://pandoks.com">
    <img src="./apps/web/static/favicon/favicon.svg" alt="Pandoks" width="80" height="80">
  </a>

  <h1>Pandoks</h1>

  <p>
    SvelteKit, AWS Lambda and K3s for <a href="https://pandoks.com">pandoks.com</a>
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
    <a href="#repository-layout">Repo</a> ·
    <a href="#local-kubernetes">K3s</a> ·
    <a href="#infrastructure">Stacks</a> ·
    <a href="#device-login">Hosts</a> ·
    <a href="#new-org-setup">Admin</a>
  </p>
</div>

## Getting started

Install [Git](https://git-scm.com/downloads) and activate
[mise](https://mise.jdx.dev/installing-mise.html) in your shell. Skip cloning if you already have
the repo.

```sh
git clone https://github.com/Pandoks/pandoks.com.git
cd pandoks.com
```

Run from the repo root. Both scripts accept `--help`.

| Start here                           | Command                       |
| :----------------------------------- | :---------------------------- |
| [Developer laptop](#developer-setup) | `./scripts/setup.sh`          |
| [Always-on host](#device-login)      | `./scripts/setup.sh --device` |
| [New AWS org](#new-org-setup)        | `./scripts/bootstrap.sh`      |

### Developer setup

Ask an admin for [repo access and `pandoks-dev` SSO](#add-a-developer).

```sh
./scripts/setup.sh
```

Setup installs tools and dependencies. Approve AWS sign-in in your browser. **Setup complete**
confirms Pulumi access.

| Next task                   | Command                       |
| :-------------------------- | :---------------------------- |
| Refresh expired SSO         | `pnpm sso`                    |
| Verify AWS identity         | `aws sts get-caller-identity` |
| Check the web proxy         | `pnpm exec portless doctor`   |
| Start site if doctor passes | `pnpm --filter web dev`       |
| Type-check the workspace    | `pnpm check`                  |
| Run web unit tests          | `pnpm --filter web test:unit` |

## Repository layout

| Directory        | Role                                                           |
| :--------------- | :------------------------------------------------------------- |
| `apps/web`       | SvelteKit site and blog on Cloudflare Pages                    |
| `apps/functions` | Lambda for Notion webhooks and scheduled SMS                   |
| `apps/example`   | Example app in local, dev and prod K3s                         |
| `packages/`      | Svelte UI, Pulumi helpers, Helm charts, images and tests       |
| `infra/`         | Pulumi for AWS, Cloudflare, GitHub, Tailscale, Hetzner and OVH |
| `k3s/`           | Kustomize overlays for local, dev and prod                     |
| `scripts/`       | Setup, cluster deployment, lint and formatting                 |
| `templates/`     | Desktop and mobile starters, never deployed                    |

- **On push** · GitHub Actions checks affected packages and publishes images and charts to GHCR.
- **On `main`** · Pages builds site changes, CI applies Pulumi changes and Argo CD syncs production
  K3s.

## Local Kubernetes

Run k3d in [Docker](https://docs.docker.com/get-docker/) with shared `dev` outputs. No personal
stack needed.

```sh
pnpm local:init
```

[Individual steps](#local-cluster) · `pnpm local:destroy` removes the cluster, dependencies and
Docker volumes.

## Infrastructure

| Stack              | Deployment              |
| :----------------- | :---------------------- |
| `<personal-stack>` | Developer · own API     |
| `dev`              | Admin · shared services |
| `production`       | CI on `main` only       |

- **AWS** · Personal and dev use `pandoks-dev`. Production uses `pandoks-production`.
- **State** · Cloudflare R2, with KMS-encrypted secrets. Submit shared config by PR.
- **Scope** · Shared stacks manage K3s, EC2 runners, backups, S3 and GitHub environments.
- **APIs** · `api.dev.pandoks.com` in dev and `api.pandoks.com` in production.

### Personal stack

Replace `alice` with your stack name. This copies `dev` config for `api.alice.pandoks.com`.

```sh
stack=alice
pulumi stack init "$stack" --no-select \
  --secrets-provider 'awskms://alias/pulumi-nonproduction?region=us-west-1' \
  --copy-config-from dev
pulumi up --stack "$stack"
```

| Task           | Command                               |
| :------------- | :------------------------------------ |
| Fresh checkout | `pulumi config refresh --stack alice` |
| Preview        | `pulumi preview --stack alice`        |
| Deploy         | `pulumi up --stack alice`             |

### Use the production AWS profile

Prefix each command with `AWS_PROFILE=pandoks-production`. **Never export it or deploy the
production stack locally.**

```sh
pnpm sso --profile pandoks-production
AWS_PROFILE=pandoks-production aws sts get-caller-identity
```

Outside CI, `mise exec` and shims reset the production profile to dev or the saved device profile.

## Device login

**Always-on hosts** · A 365-day certificate grants one-hour IAM Roles Anywhere sessions in
`pandoks-dev` only.

- **Admin** · Deploy `dev` first. Use SSO on both AWS accounts.
- **Host** · OpenSSL 3.5+ for ML-DSA-65. On macOS, put Homebrew OpenSSL before `/usr/bin`.
- **mise** · Installs `aws_signing_helper` on macOS and Linux and loads `~/.pandoks/device-login/`
  across worktrees.

> [!IMPORTANT]
> If setup uses SSO, it clears all cached AWS SSO sessions on this host.

```sh
./scripts/setup.sh --device
```

1. Choose a unique name at the prompt or pass it as `--device <device-name>`.
2. Review the targeted `pulumi up --stack dev` if the name is new.
3. Submit `Pulumi.dev.yaml` changes by PR to keep access.

**Verify in a fresh shell** · Look for `assumed-role/device-login/` in the ARN.

```sh
aws sts get-caller-identity --query Arn --output text
```

### Certificate renewal

Rerun `./scripts/setup.sh --device`. Press Enter to keep the saved name.

| On rerun                 | Result                      |
| :----------------------- | :-------------------------- |
| 30+ days left            | Reuse the valid certificate |
| Under 30 days or expired | Renew for 365 days          |
| `--days` set (1–3650)    | Reissue immediately         |

**Two-year example** · The 10-year CA must remain valid.

```sh
./scripts/setup.sh --device --days 730
```

[Revoke a host](#revoke-a-host) · [Disable device login](#disable-device-login) ·
[Rotate a leaked CA](#rotate-a-leaked-ca)

## New-org setup

**Admins only** · Bootstrap creates empty `production` and `dev` stacks. Deploy them separately.

### 1. Prepare the accounts

1. **AWS Organizations** · From the management account, create `pandoks-production` and
   `pandoks-dev` with separate root emails.
2. **IAM Identity Center** · Enable in `us-west-1`. Create and assign `AdministratorAccess` to
   yourself on both accounts.
3. **Providers** · Get GitHub repo admin, Cloudflare R2 and the `pandoks.com` zone.
   [Check existing resources](#existing-resources) before reuse.

| Config | Set                                                                  |
| :----- | :------------------------------------------------------------------- |
| AWS    | `sso_start_url` and both IDs in `.aws/config`                        |
| Pulumi | New R2 bucket and Cloudflare ID in `Pulumi.yaml` under `backend.url` |
| Stacks | `aws:allowedAccountIds` per account                                  |

**Clear old settings**

- `Pulumi.production.yaml` and `Pulumi.dev.yaml` · `secretsprovider`, `encryptedkey` and all
  `secure:` entries
- Dev only · `DeviceLoginCaCertificate`
- GitHub · Stale `AWS_ROLE_ARN` repo variable

### 2. Bootstrap both accounts

Use OpenSSL 3.5+. Expect AWS SSO, GitHub, Cloudflare and three R2 token prompts.

```sh
./scripts/bootstrap.sh
```

| Target        | What bootstrap creates                                               |
| :------------ | :------------------------------------------------------------------- |
| Cloudflare    | R2 state bucket from `backend.url`                                   |
| Both accounts | KMS keys, SSM tokens and missing stacks                              |
| Production    | GitHub OIDC role and CA signing key in SSM                           |
| Repo          | `AWS_ROLE_ARN`, `AWS_REGION` and CA certificate in `Pulumi.dev.yaml` |

**Bootstrap complete** means the prerequisites are ready. Existing stacks are skipped.
[Resource names](#bootstrap-resource-names)

### 3. Request GPU quota

> [!NOTE]
> Both stacks build GPU runner images in `us-west-2`. New accounts start with **0 On-Demand G and VT
> vCPUs**.

Include only accounts that need an increase.

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

Wait for approval before deploying or retrying `PendingVerification` or `VcpuLimitExceeded`
failures.

### 4. Set secrets

List the required key names without exposing values.

```sh
sed -n "s/.*requireSecret('\([^']*\)').*/\1/p" infra/secrets.ts
```

Sign in once, then repeat both `config set` commands for each key. Missing secrets block previews
and deploys.

```sh
pnpm sso --profile pandoks-production
```

```sh
pulumi config set --secret --stack dev NotionApiKey
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production NotionApiKey
```

- **Multiline** · Append `--raw < <file>`.
- **New `HetznerOriginTlsKey`** · Pair with `infra/vps/vps.origin.<stage>.csr`.

### 5. Deploy production

Review tracked changes before staging. Keep private keys out of Git.

```sh
git switch -c infra/new-org
git add -u
git commit -m "update(infra): configure new org stacks"
git push -u origin HEAD && gh pr create
```

> [!IMPORTANT]
> Merge to `main` and wait for `deploy-infra.yaml`. Production defines the Tailscale ACL tags
> required by dev.

### 6. Deploy dev

```sh
git switch main && git pull
pulumi up --stack dev
```

You can now [enroll hosts](#device-login) or [start cloud clusters](#cloud-clusters).

### Add a developer

1. **IAM Identity Center** · In `us-west-1`, choose **Users → Add user**.
2. **AWS** · Grant `AdministratorAccess` on `pandoks-dev`. Production logs only need
   `ReadOnlyAccess`.
3. **GitHub** · Invite them to the repo. Add Tailscale for cloud clusters.
4. **Laptop** · Run `./scripts/setup.sh`. No production, Cloudflare or Hetzner credentials required.

## Cluster commands

### Local cluster

To run `pnpm local:init` step by step, bootstrap Helm charts and CRDs once before applying the
overlay.

```sh
pnpm cluster k3d deps up
pnpm cluster k3d up
pnpm local:build && pnpm local:push
pnpm cluster deploy local --bootstrap --kubeconfig "$(k3d kubeconfig write local-cluster)"
pnpm cluster deploy local --kubeconfig "$(k3d kubeconfig write local-cluster)"
```

### Cloud clusters

1. Raise `CONTROL_PLANE_NODE_COUNT` in `infra/vps/vps.ts`. Merge to deploy production.
2. On updated `main`, run `pulumi up --stack dev`.
3. Wait for Tailscale’s `<dev|prod>-cluster` proxy and `<stage>-hetzner-<type>-server-<i>` nodes.

```sh
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
```

[Production K3s recovery](./scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale) · Reserve
manual `workflow_dispatch` for recovery.

## Device recovery

Set `DeviceLoginPolicyArns` to narrow the default `AdministratorAccess` in dev.

### Revoke a host

Renewal leaves older certificates valid. Revoke the name to block new sessions for all of them.

1. In `Pulumi.dev.yaml`, move the name from `DeviceLoginDeviceNames` to
   `DeviceLoginRevokedDeviceNames`.
2. Merge and run `pulumi up --stack dev`. Re-enroll under a new name.

Existing sessions last up to an hour unless
[revoked separately in IAM](https://docs.aws.amazon.com/IAM/latest/UserGuide/id_roles_use_revoke-sessions.html).

### Disable device login

Use admin SSO to retain access.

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

Keep device login disabled until rotation is complete.

1. Remove the old certificate and signing key.

   ```sh
   AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate
   aws ssm delete-parameter --profile pandoks-production \
     --region us-west-1 --name /device-login/ca-key
   ```

2. If hosts had `AdministratorAccess`, revoke the
   [dev R2 token](https://developers.cloudflare.com/r2/api/tokens/) in Cloudflare, then delete its
   SSM copy.

   ```sh
   aws ssm delete-parameter --profile pandoks-dev \
     --region us-west-1 --name /pulumi/r2-state-credentials
   ```

3. Wait at least 30 seconds. Run `./scripts/bootstrap.sh` to replace the CA and any missing token.
4. Rotate exposed dev secrets at their source. Merge the new secrets and CA in `Pulumi.dev.yaml`.

**Restore access** · After fixing the issue, run
`AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev`. If the CA changed, rerun
`./scripts/setup.sh --device` on every host.

## Infrastructure reference

| Shared stack | Additional resources                                                     |
| :----------- | :----------------------------------------------------------------------- |
| Dev          | Device login and local k3d outputs                                       |
| Production   | Tailscale ACL, Pages, GitHub rules and secrets, Argo CD user and OVH VPS |

### Bootstrap resource names

- **R2** · `pandoks-pulumi-state` in this repo
- **KMS** · `alias/pulumi-nonproduction` (dev) and `alias/pulumi-production`
- **GitHub OIDC** · `PandoksGithubActions`
- **SSM** · `/pulumi/r2-state-credentials` in both accounts
- **Production SSM** · `/pulumi/r2-state-read-credentials` and `/device-login/ca-key`
- **Dev CA** · `DeviceLoginCaCertificate` in `Pulumi.dev.yaml`

Override `AWS_CONFIG_FILE` in gitignored `mise.local.toml`. Personal `Pulumi.<personal-stack>.yaml`
files are also gitignored.

### Existing resources

> [!WARNING]
> Production replaces the tailnet ACL. With zero nodes (default), deploys delete devices matching
> the stage prefix (`prod` or `dev`), `tag:k8s` and the stage tag.

Release or rename conflicting S3 buckets, API domains, Cloudflare and Hetzner resources.

| Provider   | Check before switching accounts            |
| :--------- | :----------------------------------------- |
| Cloudflare | Domain and Pages project                   |
| GitHub     | Organization, repo and GHCR registry       |
| Tailscale  | Owner, domain, hostnames and cluster admin |
| OVH        | Application key and VPS                    |

Check `infra/`, `k3s/`, `apps/example/kube/`, `scripts/cluster/deploy.sh`, `.github/workflows/` and
`renovate.json`.

[Back to top](#pandoks)
