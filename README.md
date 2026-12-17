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

For an already-bootstrapped org (new org: start at [Bootstrap](#bootstrap)):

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

**Admin-only** (idempotent — rerun anytime; needs OpenSSL 3.5+; developers use `./scripts/setup.sh`,
always-on hosts use [`./scripts/setup.sh --device`](#device-login)). New orgs: complete
[Initial AWS Setup](#1-initial-aws-setup-once) first:

```sh
# Installs tools & deps; prompts for AWS SSO, GitHub, Cloudflare, and 3 R2 API tokens
./scripts/bootstrap.sh

# Set every infra/secrets.ts secret (--raw < <file> for multiline keys; missing fails deploy)
pulumi config set --secret --stack dev <Name>
AWS_PROFILE=pandoks-production pulumi config set --secret --stack production <Name>

# PR & merge .aws/config, Pulumi.yaml & Pulumi.{production,dev}.yaml (main deploys production), then deploy dev
pulumi up --stack dev
```

`./scripts/bootstrap.sh` provisions:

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
   member accounts (`pandoks-production` and `pandoks-dev`, unique root email alias each). Also
   required: a Cloudflare account with R2 and the `pandoks.com` zone, plus GitHub repo admin.
2. Enable **IAM Identity Center** in `us-west-1`, create the `AdministratorAccess` permission set
   (plus `ReadOnlyAccess` if needed), create your SSO user (**Users → Add user**), and assign it
   `AdministratorAccess` on **both** accounts.
3. Update `.aws/config` (`sso_start_url`, both account IDs), `Pulumi.yaml` (`backend.url` bucket &
   Cloudflare account ID), and `Pulumi.{production,dev}.yaml` (`aws:allowedAccountIds`). Delete the
   previous org's `secretsprovider`, `encryptedkey`, and every key with a `secure:` value from both
   stack files, plus `DeviceLoginCaCertificate` from `Pulumi.dev.yaml` (otherwise stack init fails
   trying to decrypt the old key and bootstrap rejects the old CA), then run
   [Bootstrap](#bootstrap).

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

Always-on AWS `dev` login via
[IAM Roles Anywhere](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/introduction.html)
(`dev` only; developers use SSO). Issues a 1-year `ML-DSA-65` cert in `~/.pandoks/device-login/`
that mints 1-hour sessions on demand.

**Prerequisites:** `mise`, OpenSSL 3.5+ (`ML-DSA-65`; Homebrew `openssl` first on `PATH` on macOS),
[`aws_signing_helper`](https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html)
v1.8.0+, admin SSO on `pandoks-production`.

```sh
# 1. Admin, once: create CA, commit Pulumi.dev.yaml, deploy dev
./scripts/bootstrap.sh
pulumi up --stack dev

# 2. Target host: enroll, then commit Pulumi.dev.yaml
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

## If a production secret leaks

A leak exposes every production secret in `infra/secrets.ts`; rotate every credential among them.
Run these steps in order: step 1 removes GitHub access, step 2 closes the source, and step 3 strips
every other foothold before step 4 rotates anything, so an attacker can't watch or undo the
rotation. Only what needs the new values waits for step 5.

1. **Delete the PATs.**
   - Delete `GithubPersonalAccessToken` and `GithubPackageManagementToken` (**GitHub → Settings →
     Developer settings → Personal access tokens**); create no replacements until **Rotate**. The
     first manages the repo (copied to `GH_TOKEN`, Renovate, `NotionWebhookHandler`, cluster
     `ghcr-auth` Secrets, and SSM `/runners/prod/github-cloning-pat`, readable by any runner job)
     and can open `production` to another branch; the second can delete GHCR versions.
   - Remove unrecognized collaborators, invitations, deploy keys, webhooks, self-hosted runners, and
     account SSH/GPG keys.
   - Cancel unfinished workflow runs, repeating until output is empty (running `id-token: write`
     jobs can keep assuming the AWS role):

     ```sh
     for run_status in requested queued pending waiting in_progress; do
       gh run list --status "${run_status}" --limit 1000 --json databaseId --jq '.[].databaseId'
     done | xargs -r -n1 gh run cancel
     ```

2. **Close the source.** Before any new value exists:
   - Audit `main` commits, merged PRs, and Activity view for force pushes (`main` requires no
     approvals, so a PAT holder can merge).
   - PR and merge the fix removing the leaking dependency or input without dispatching workflows
     (`deploy-pulumi` installs it beside every secret). Deploys fail with 401 until **Rotate** (the
     GitHub provider uses `GithubPersonalAccessToken` from `Pulumi.production.yaml`), so
     **Deploy**'s is the first that lands.
   - If this machine installed the bad version, it may have persisted outside `node_modules` (shell
     rc, `~/.aws/config`, git hooks, mise config) — run later steps from a clean machine.
   - In a new terminal (used for all later steps), pull fixed `main` and run
     `pnpm install --frozen-lockfile` so no leftover `node` or `pulumi` on `PATH` intercepts secrets
     during **Rotate**.

3. **Remove access.** Strip every foothold back to the leak's start:
   - **AWS:**
     - Rerun step 1's cancel (a scheduled run from before step 2 merged can still start).
     - **IAM → Roles → `PandoksGithubActions` → Revoke sessions** (fixing trust policy leaves
       already-issued credentials valid).
     - **IAM → Users → `argo-cmp` → Security credentials:** delete its access key (reads
       `/pulumi/r2-state-read-credentials` and decrypts with `alias/pulumi-production`; **Deploy**
       recreates it; Argo can't render prod until then).
     - **SSM `/device-login/ca-key`:** ML-DSA-65 root CA seed in `pandoks-production`, readable by
       `PandoksGithubActions`, which can forge `pandoks-dev` IAM Roles Anywhere certs. Run
       [Device Login](#device-login) (**Emergency disable** — before deleting `pandoks-dev`'s R2
       token below, or read the profile/trust-anchor IDs via `aws rolesanywhere list-profiles` /
       `list-trust-anchors`), revoke active STS sessions on `pandoks-dev`'s **IAM → Roles →
       `device-login` → Revoke sessions**, and audit `pandoks-dev` CloudTrail across every enabled
       Region (undo unrecognized IAM/resource changes); complete **Rotate leaked CA** in **Rotate**.
     - **R2 state tokens:** Delete the old R2 API tokens backing `/pulumi/r2-state-credentials` and
       `/pulumi/r2-state-read-credentials` in Cloudflare (and `pandoks-dev`'s
       `/pulumi/r2-state-credentials` token if exposed); write replacements to SSM in **Rotate**,
       after the late-OIDC check.
     - **CloudTrail (`pandoks-production`) →
       [Event history](https://docs.aws.amazon.com/awscloudtrail/latest/userguide/view-cloudtrail-events.html)**
       (90 days, per Region): audit **every enabled Region** (`PandoksGithubActions` has
       `AdministratorAccess`; past 90 days with no trail, treat unaccounted principals/resources as
       compromised). Undo unrecognized IAM users, keys, roles, IdPs, trust policies (re-revoke
       sessions if changed), bucket policies, instances, and functions.
     - **Pulumi R2 state (`pandoks-pulumi-state`, `.pulumi/stacks/pandoks.com/production.json`):**
       check Cloudflare Audit Logs for R2 token/bucket changes, noting
       [R2 Audit Logs](https://developers.cloudflare.com/r2/platform/audit-logs/) exclude
       object/data-plane writes (`PutObject`). If `PandoksGithubActions` or R2 write tokens were
       abused, compare and restore `production.json` from an externally trusted checkpoint (not R2
       backups the same token can alter) or reconcile every provider resource before running
       `pulumi up --refresh --run-program`.
   - **GitHub:**
     - Audit Actions secrets/variables (`AWS_ROLE_ARN` tampering redirects **Deploy**'s credentials)
       and the `main` ruleset.
     - Check GHCR versions pushed or deleted since the leak, especially start-pulled tags:
       `argocd-pulumi-plugin:main` (beside AWS key) and example app `:latest` images (beside
       database/backup keys). Republish tampered tags from trusted `main` and verify digests
       (**Deploy** restarts workloads).
     - Confirm `production`'s branch policy prints
       `{"custom_branch_policies":true,"protected_branches":false}` then only `branch main`:

       ```sh
       gh api 'repos/{owner}/{repo}/environments/production' --jq .deployment_branch_policy
       gh api --paginate 'repos/{owner}/{repo}/environments/production/deployment-branch-policies' \
         --jq '.branch_policies[] | "\(.type) \(.name)"'
       ```

   - **Servers** (no Hetzner nodes in prod; only imported OVH `OvhDevVps`,
     `vps-54c42746.vps.ovh.us`):
     - Audit actions since leak: Hetzner `/servers/{id}/actions` (`create_image`, `enable_rescue`,
       `reset_password`, `request_console`, `attach_iso`, `rebuild_server`) and OVH
       `/vps/{serviceName}/tasks` (`createSnapshot`, `setNetboot`, `reinstallVm`,
       `openConsoleAccess`, `getConsoleUrl`, `changeRootPassword`, `restoreVeeamBackup`,
       `restoreFullVeeamBackup`), plus OVH `…/snapshot` and `…/veeam/restoredBackup`
       (downloads/mounted backups leave no task).
     - Isolate or power off any server with unrecognized actions; treat its data and
       snapshots/backups as read.
     - Delete unrecognized Hetzner resources (servers, networks, firewalls, load balancers, volumes,
       IPs, placement groups, snapshots, `/ssh_keys`) and OVH snapshots and `/me/sshKey` entries.
   - **OVH account:** Leaked consumer key can create persistent access. In the signed-in
     [API console](https://api.us.ovhcloud.com/console), `DELETE` unrecognized OAuth2 clients
     (`/me/api/oauth2/client/{clientId}`, beta), IAM users/tokens (`/me/identity/user/{user}`,
     `…/token/{name}`), SAML IdP (`/me/identity/provider`), IAM policies (v2
     `/iam/policy/{policyId}`), and applications (`/me/api/application/{applicationId}` via
     `GET /me/api/application`).
   - **Tailscale:**
     - Revoke `TailscaleOauthClient*` first (mints credentials/devices reaching every node;
       **Rotate** replaces it).
     - In
       [Settings → Trust credentials](https://console.tailscale.com/admin/settings/trust-credentials),
       revoke unrecognized OAuth clients/federated identities plus Pulumi's `prod github ci` and
       `prod k8s operator` (`tag:ci` reaches prod cluster API as `argocd-deployer` and can patch
       Argo `Application`s; **Deploy** replaces them; CI Argo refresh fails until then).
     - In [Settings → Keys](https://console.tailscale.com/admin/settings/keys), revoke auth keys and
       child credentials created by those clients (find by client ID in configuration audit logs).
     - In [Machines](https://console.tailscale.com/admin/machines), remove unrecognized devices
       (revoking keys leaves devices).
     - Revert unmanaged DNS nameservers, webhooks, and log streaming.
   - **Cloudflare:** Delete unrecognized API and R2 tokens in
     [Audit Logs](https://developers.cloudflare.com/fundamentals/account/account-security/review-audit-logs/)
     (18 months).
   - **Twilio:** `TwilioAuthToken` can create API keys and subaccounts that outlive **Rotate**.
     - Under **View Subaccounts**, close unrecognized subaccounts and rotate Auth Tokens of kept
       ones ([contain](https://www.twilio.com/docs/usage/fraud-response-guide/contain)).
     - In main and kept subaccounts (**Settings → Account settings → API keys & auth tokens → API
       keys**), delete unrecognized keys
       ([API keys](https://www.twilio.com/docs/iam/api-keys/keys-in-console)).
     - Verify phone number and messaging service webhook URLs.

4. **Rotate.**
   - **Check for late OIDC sessions:** List `PandoksGithubActions` `AssumeRoleWithWebIdentity`
     events since revoking sessions (CloudTrail has now caught up). Any unrecognized run used a
     pre-cancel OIDC token: re-revoke sessions, undo its writes, and recheck.
   - **Replace SSM R2 tokens & device-login CA:** Write new R2 API tokens to
     `/pulumi/r2-state-credentials` and `/pulumi/r2-state-read-credentials` in `pandoks-production`
     SSM Parameter Store (and `pandoks-dev`'s `/pulumi/r2-state-credentials` if rotated;
     `pulumi config set` below needs `/pulumi/r2-state-credentials`), then complete
     [Device Login](#device-login) (**Rotate leaked CA**).
   - **Rotate `production`'s Pulumi DEK (`encryptedkey`):** Because this repo is public and
     `Pulumi.production.yaml`'s `encryptedkey` wraps a static data encryption key that `argo-cmp` or
     `PandoksGithubActions` could have decrypted before AWS access was revoked, generate a new DEK
     before writing replacement secrets (re-encrypts `Pulumi.production.yaml` and the R2
     checkpoint):

     ```sh
     AWS_PROFILE=pandoks-production pulumi stack change-secrets-provider --stack production 'awskms://alias/pulumi-production?region=us-west-1'
     ```

   - **Write replacement credentials to `Pulumi.production.yaml`:** Start with new PATs in
     `GithubPersonalAccessToken` and `GithubPackageManagementToken`, then rotate every other
     credential in `infra/secrets.ts` — excluding fixed identifiers/phone numbers
     (`TwilioAccountSid`, `TwilioPhoneNumber`, `TwilioNotionMessagingServiceSid`, `KwokPhoneNumber`,
     `MichellePhoneNumber`) and special cases below:

     ```sh
     AWS_PROFILE=pandoks-production pulumi config set --secret --raw --stack production <Name> < <secret-file>
     ```

   - **Open Rotate PR & revoke old credentials:** Commit `Pulumi.production.yaml` to the **Rotate**
     PR (don't run `pulumi up` locally; **Deploy** merges on `main`), then revoke old credentials at
     each provider. `deploy-pulumi` uses OIDC (`AWS_ROLE_ARN` / `AWS_REGION`), decrypts
     `Pulumi.production.yaml` with KMS, and updates GitHub Actions secrets (`GH_TOKEN`,
     `GH_PACKAGE_MANAGEMENT_TOKEN`, `CLOUDFLARE_API_TOKEN`, `CLOUDFLARE_DEFAULT_ACCOUNT_ID`,
     `TS_OAUTH_CLIENT_ID`, `TS_OAUTH_SECRET`).
   - **OVH application:** Can't rotate in place. Read old `rules`
     (`GET /me/api/credential?applicationId=<id>`, then `GET /me/api/credential/{credentialId}`),
     create a new app + consumer key at [createToken](https://api.us.ovhcloud.com/createToken/) with
     same/narrower **Rights** and longest **Validity**, set `OvhApplicationSecret` and
     `OvhConsumerKey` in `Pulumi.production.yaml`, update `applicationKey` in `infra/providers.ts`
     in the **Rotate** PR (deploys fail until merged), and delete the old app
     (`DELETE /me/api/application/{applicationId}`).
   - **Made by Pulumi:** **Remove access** deleted `argo-cmp`'s key and both Tailscale clients;
     `deploy-pulumi` runs `pulumi up --yes --refresh --run-program --stack production`, configuring
     providers with new tokens, refreshing deleted resources out, and recreating
     `KubernetesArgocd*`, `KubernetesTailscaleOauthClient*`, and `TS_OAUTH_*`.
   - **Notion:** Regenerate the integration secret for `NotionApiKey`. For
     `NotionWebhookVerificationToken`, recreate the webhook subscription; the Lambda writes the
     token to SSM `/tmp/notion-verification-token` (anyone can post there, so set it only after
     Notion's Verify succeeds).
   - **Not covered yet** (skip in this pass):
     - `HetznerOriginTlsKey` and its Cloudflare origin certificate.
     - `MainMain*Password` and `KubernetesGrafanaAdminPassword` (config changes don't update live
       passwords: Postgres `cluster-init.sh` skips existing roles; Valkey, ClickHouse, and Grafana
       keep startup passwords).
     - `HetznerK3sToken` (nodes accept old token until `k3s token rotate`;
       `ignoreChanges: ['userData']` blocks deploys from passing a new one).
     - K3s servers' `CloudflareBackup*Key` copy (`cloud-config.yaml` sets `--etcd-s3-*` once; etcd
       snapshots fail after revocation until flags change and K3s restarts).
     - Cluster-generated secrets exposed via unencrypted etcd snapshots (e.g. cert-manager's
       `internal-root-ca-secret`, 10-year `rotationPolicy: Never`).

5. **Deploy.** Merge **Rotate**'s PR (runs `deploy-pulumi`, updating `KubernetesArgocd*` and
   `TS_OAUTH_*` in one pass) and wait for the `deploy-pulumi` job to succeed (`gh run watch <id>` —
   when `prod-cluster` has nodes, `deploy-kubernetes` in `deploy-infra.yaml` runs right after
   `deploy-pulumi` and is expected to fail until steps 5.3–5.4 update cluster Secrets and restart
   `argocd-repo-server`, so don't expect `gh run watch --exit-status` to pass first). If production
   has cluster nodes (`infra/vps/vps.ts`), run these (if `prod-cluster` is missing from
   `tailscale status`, restore access or rebuild first):
   1. `tailscale configure kubeconfig prod-cluster`.
   2. Before sending new values, verify `prod-cluster` Application's `spec.source` is `main`'s
      `k3s/overlays/prod` with no `spec.sources`, and delete unrecognized workloads and resources
      Argo marks for pruning (`prune: false` retains items from patched sources or reverted
      commits). If found, pods may have written to nodes — stop and rebuild first.
   3. `AWS_PROFILE=pandoks-production pnpm cluster deploy prod` (`mise.toml` defaults to
      `pandoks-dev`, while `Pulumi.production.yaml` uses `pandoks-production`'s KMS key; reads last
      deploy's outputs — running earlier re-applies old values, including revoked PAT in `ghcr-auth`
      in `argocd` namespace, which Argo can't self-heal).
   4. Restart workloads reading rotated Secrets only at start:
      `kubectl -n argocd rollout restart deployment argocd-repo-server` (AWS key), Postgres pods
      (`pgBackRest` backup keys), and any workload running a republished image (verify `imageID`
      digest).

   Run these yourself: they are the intended recovery paths `AGENTS.md` hazard 1 blocks agents from
   running.

6. **After the deploy.**
   - **Isolated servers:** Pulumi can't recreate `OvhDevVps` (`protect`, `retainOnDelete`,
     `ignoreChanges` on plan fields) — reinstall OS in OVH and re-provision by hand, or order a new
     VPS and update `import` in `infra/dev.ts` via PR. For Hetzner prod nodes, recreate from Pulumi
     (`protect` and `ignoreChanges: ['userData']` block plain deploy replacement).
   - **Tailscale:** Remove any remaining old Pulumi OAuth clients and their auth keys/child
     credentials as in **Remove access**.

7. **Audit.** Cloudflare, Hetzner, OVH, and Twilio stayed live until **Rotate**. Repeat **Remove
   access** for changes since it started; any unrecognized server action means the node may have
   read **Deploy**'s new values — isolate it and repeat **Rotate** and **Deploy**. Then:
   - **Cloudflare:** Undo unmanaged Audit Log writes since the leak (DNS, Workers, zone
     rules/Snippets, Email Routing, Pages domains/settings, R2 bucket access).
   - **Backups:** Backup keys can read, overwrite, and delete the backup bucket. Treat contents as
     read, check for deleted/replaced objects, and test-restore latest Postgres and ClickHouse
     backups somewhere disposable before trusting them.
   - **Twilio:** Undo unrecognized Monitor Events since the leak
     ([analyze](https://www.twilio.com/docs/usage/fraud-response-guide/analyze)) — geo permissions,
     phone numbers, messaging services.
   - **Usage:** Audit Twilio message/call logs, Oxylabs, and all provider usage/billing since the
     leak. Treat Notion-shared pages, `KwokPhoneNumber`, `MichellePhoneNumber`, and retained Twilio
     messages/media as read.
