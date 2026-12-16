# Infrastructure guide

[Setup](../README.md) · [First deploy](#first-deploy) · [Resources](#bootstrap-resources) ·
[Clusters](#clusters) · [Recovery](#device-recovery)

## Add a developer

1. **IAM Identity Center** · In `us-west-1`, select **Users → Add user**.
2. **AWS** · Grant `AdministratorAccess` on `pandoks-dev`. For production logs, use
   `ReadOnlyAccess`.
3. **GitHub** · Invite them to the repo. Add [Tailscale](https://tailscale.com/download) for cloud
   clusters.

[Developer setup](../README.md#getting-started) installs tools and dependencies. No production,
Cloudflare or Hetzner credentials required.

## First deploy

**Admins** · Run from the repo root with [mise](https://mise.jdx.dev/installing-mise.html) active.

### 1. Prepare the accounts

- **AWS Organizations** · From the management account, create `pandoks-production` and `pandoks-dev`
  with distinct root emails.
- **Identity Center** · Enable in `us-west-1`. Create and assign `AdministratorAccess` to yourself
  on both accounts.
- **Providers** · GitHub repo admin, Cloudflare R2 and the `pandoks.com` zone.
  [Check existing resources](#existing-resources) before reuse.

| File                                                            | Set                                                |
| :-------------------------------------------------------------- | :------------------------------------------------- |
| [AWS](../.aws/config)                                           | `sso_start_url` and both account IDs               |
| [Pulumi](../Pulumi.yaml)                                        | Fresh R2 bucket and Cloudflare ID in `backend.url` |
| [Prod](../Pulumi.production.yaml) and [dev](../Pulumi.dev.yaml) | Each stack’s `aws:allowedAccountIds`               |

**Remove old values**

- Both stacks · `secretsprovider`, `encryptedkey` and all `secure:` entries
- Dev · `DeviceLoginCaCertificate`
- GitHub · Stale `AWS_ROLE_ARN` repo variable

### 2. Bootstrap both accounts

**Requires** · OpenSSL 3.5+, AWS SSO, GitHub, Cloudflare and three R2 tokens.

```sh
./scripts/bootstrap.sh
```

[Bootstrap](../scripts/bootstrap.sh) skips existing stacks.
[See all resources](#bootstrap-resources).

### 3. Request GPU quota

> [!NOTE]
> Both stacks [build GPU runner images](./runner/ami.ts) in `us-west-2`. New accounts start with **0
> On-Demand G and VT vCPUs**.

Skip accounts with sufficient quota.

```sh
for profile in pandoks-production pandoks-dev; do
  aws service-quotas request-service-quota-increase --profile "$profile" \
    --region us-west-2 --service-code ec2 --quota-code L-DB2E81BA --desired-value 64
done
```

Wait for both approvals before deploying or retrying `PendingVerification` or `VcpuLimitExceeded`
failures.

### 4. Set secrets

Repeat for every [required key](./secrets.ts). Missing keys block previews and deploys.

```sh
pnpm sso --profile pandoks-production
pulumi config set --secret --stack dev NotionApiKey
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production NotionApiKey
```

- **Multiline** · Append `--raw < <file>`.
- **New `HetznerOriginTlsKey`** · Pair with [Cloudflare’s](./cloudflare.ts)
  `infra/vps/vps.origin.<stage>.csr`.

### 5. Deploy production

Review tracked changes. Keep private keys out of Git.

```sh
git switch -c infra/new-org
git add -u
git commit -m "update(infra): configure new org stacks"
git push -u origin HEAD && gh pr create
```

> [!IMPORTANT]
> Merge to `main` and wait for [CI](../.github/workflows/deploy-infra.yaml). Production defines dev
> tags in the [Tailscale ACL](./tailscale.ts).

### 6. Deploy dev

```sh
git switch main && git pull
pulumi up --stack dev
```

[Add a developer](#add-a-developer) · [Enroll a host](../README.md#device-login) ·
[Start cloud clusters](#cloud-clusters)

## Bootstrap resources

| Target   | Resource                                                |
| :------- | :------------------------------------------------------ |
| R2       | [State bucket](../Pulumi.yaml) · `pandoks-pulumi-state` |
| AWS      | KMS key per account                                     |
| Prod IAM | GitHub OIDC and `PandoksGithubActions` role             |
| GitHub   | `AWS_ROLE_ARN` and `AWS_REGION`                         |
| Pulumi   | Empty stacks with `secretsprovider` and `encryptedkey`  |

**SSM parameters**

- Both accounts · `/pulumi/r2-state-credentials`
- Production · `/pulumi/r2-state-read-credentials` and `/device-login/ca-key`

Bootstrap writes `DeviceLoginCaCertificate` to [Pulumi.dev.yaml](../Pulumi.dev.yaml).

## Stack resources

[Pulumi](./index.ts) · [Shared helpers](../packages/infra/) · [State backend](../Pulumi.yaml)

| Stack      | API                                |
| :--------- | :--------------------------------- |
| Personal   | `api.<personal-stack>.pandoks.com` |
| Dev        | `api.dev.pandoks.com`              |
| Production | `api.pandoks.com`                  |

- **Personal** · `<personal-stack>-*` app resources only
- **Shared stacks** · Hetzner K3s, EC2 runners and GPU images, R2 backups, S3 buckets, GitHub
  environments
- **Dev only** · Device login and local k3d outputs
- **Production only** · Tailscale ACL, Pages, GitHub rules and secrets, Argo CD user, OVH VPS

### AWS profiles

| AWS account                      | KMS key alias          |
| :------------------------------- | :--------------------- |
| `pandoks-dev` (dev and personal) | `pulumi-nonproduction` |
| `pandoks-production`             | `pulumi-production`    |

- **Config** · Commit shared stacks by PR. Personal `Pulumi.<personal-stack>.yaml` files are
  gitignored.
- **Profiles** · Override [.aws/config](../.aws/config) via `AWS_CONFIG_FILE` in gitignored
  `mise.local.toml`.
- **Production** · Outside CI, mise shims and `mise exec` reset production to dev or the device
  profile. [Prefix each command](../README.md#use-the-production-aws-profile).

## Existing resources

> [!WARNING]
> Production [replaces the tailnet ACL](./tailscale.ts). With [zero nodes](./vps/vps.ts) (default),
> deploys delete devices matching the stage prefix (`prod` or `dev`), `tag:k8s` and the stage tag.

Release or rename conflicting [S3 buckets](./storage.ts), [API domains](./api.ts), Cloudflare and
Hetzner resources.

| Provider   | Check before switching accounts            |
| :--------- | :----------------------------------------- |
| Cloudflare | Domain and Pages project                   |
| GitHub     | Organization, repo and GHCR registry       |
| Tailscale  | Owner, domain, hostnames and cluster admin |
| OVH        | Application key and VPS                    |

Check [infra](./index.ts) · [K3s](../k3s/) · [Apps](../apps/example/kube/) ·
[Deploys](../scripts/cluster/deploy.sh) · [Workflows](../.github/workflows/) ·
[Renovate](../renovate.json)

## Clusters

### Local cluster

Run `--bootstrap` once for Helm charts and CRDs, then apply the overlay.

```sh
pnpm cluster k3d deps up
pnpm cluster k3d up
pnpm local:build && pnpm local:push
pnpm cluster deploy local --bootstrap --kubeconfig "$(k3d kubeconfig write local-cluster)"
pnpm cluster deploy local --kubeconfig "$(k3d kubeconfig write local-cluster)"
```

### Cloud clusters

1. Raise `CONTROL_PLANE_NODE_COUNT` in [vps.ts](./vps/vps.ts). Merge to deploy production.
2. On updated `main`, run `pulumi up --stack dev`.
3. Wait for Tailscale’s `<dev|prod>-cluster` proxy and `<stage>-hetzner-<type>-server-<i>` nodes.

```sh
tailscale configure kubeconfig dev-cluster
pnpm cluster deploy dev --bootstrap && pnpm cluster deploy dev
```

[Production K3s setup](../scripts/cluster/README.md#cloud-cluster-hetzner-via-tailscale) · Reserve
manual `workflow_dispatch` for recovery.

## Device recovery

### Device credentials

[Enroll a host](../README.md#device-login) · [Renew a certificate](../README.md#certificate-renewal)

- **Signing** · Production SSM stores the 10-year CA’s ML-DSA-65 seed. On macOS, put Homebrew
  OpenSSL before `/usr/bin`.
- **Host** · [mise](../mise.toml) installs
  [`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
  and loads `~/.pandoks/device-login/` across worktrees.
- **Access** · Setup adds new names with a targeted `pulumi up --stack dev`. The helper signs
  [IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
  requests. Setup verifies the resulting role.
- **Permissions** · Set `DeviceLoginPolicyArns` to narrow the default `AdministratorAccess`.

### Revoke a host

Renewal leaves old certificates valid. Revoke the name to block new sessions for all of them.

1. Move it from `DeviceLoginDeviceNames` to `DeviceLoginRevokedDeviceNames` in
   [Pulumi.dev.yaml](../Pulumi.dev.yaml).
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

**Keep device login disabled** until rotation is complete.

1. Remove the old certificate and signing key.

   ```sh
   AWS_PROFILE=pandoks-dev pulumi config rm --stack dev DeviceLoginCaCertificate
   aws ssm delete-parameter --profile pandoks-production \
     --region us-west-1 --name /device-login/ca-key
   ```

2. For hosts with `AdministratorAccess`, revoke the
   [dev R2 token](https://developers.cloudflare.com/r2/api/tokens/) in Cloudflare, then delete its
   SSM copy.

   ```sh
   aws ssm delete-parameter --profile pandoks-dev \
     --region us-west-1 --name /pulumi/r2-state-credentials
   ```

3. [Wait at least 30 seconds](https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_DeleteParameter.html).
   Run `./scripts/bootstrap.sh` to replace the CA and any missing token.
4. Rotate exposed dev secrets at their source. Merge the new secrets and CA in `Pulumi.dev.yaml`.

### Restore access

After remediation, run `AWS_PROFILE=pandoks-dev pulumi up --refresh --stack dev`. If the CA changed,
rerun `./scripts/setup.sh --device` on every host.
