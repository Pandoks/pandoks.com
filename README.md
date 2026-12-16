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
    <a href="#infrastructure">Stacks</a> ·
    <a href="#new-org-setup">Admin</a> ·
    <a href="#repository-layout">Repo</a>
  </p>
</div>

## Getting started

- **Tools** · Install [Git](https://git-scm.com/downloads) and activate
  [mise](https://mise.jdx.dev/installing-mise.html) in your shell.
- **Access** · Ask an admin for
  [repo access and `pandoks-dev` SSO](./infra/README.md#add-a-developer).

```sh
./scripts/setup.sh
```

**Setup complete** confirms Pulumi access. Refresh expired SSO with `pnpm sso`.

## Local Kubernetes

[Docker](https://docs.docker.com/get-docker/) + [k3d](https://k3d.io/) · Shared `dev` outputs, no
personal stack required.

```sh
pnpm local:init
```

**Teardown** · `pnpm local:destroy` deletes the cluster, dependencies and Docker volumes.

[Steps](./infra/README.md#local-cluster) · [Cluster CLI](./scripts/cluster/README.md) ·
[K3s](./k3s/README.md) · [Tests](./packages/e2e/README.md)

## Device login

**Always-on hosts** · A 365-day certificate grants one-hour sessions in `pandoks-dev` only.

- **Admin** · Deploy `dev` first. Use admin SSO on both accounts.
- **Host** · Use OpenSSL 3.5+. On macOS and Linux, mise installs
  [`aws_signing_helper`](./infra/README.md#device-credentials).

> [!IMPORTANT]
> If setup uses SSO, it clears all cached AWS SSO sessions on this host.

```sh
./scripts/setup.sh --device
```

1. Choose a unique name. On reruns, press Enter to keep it.
2. Submit [Pulumi.dev.yaml](./Pulumi.dev.yaml) changes by PR to keep access.

### Certificate renewal

| Rerun with                    | Result                     |
| :---------------------------- | :------------------------- |
| 30+ days left                 | Keep the valid certificate |
| Under 30 days left or expired | Renew for 365 days         |
| `--days` (1–3650)             | Reissue immediately        |

**Two-year example** · The certificate needs a valid CA throughout its lifetime.

```sh
./scripts/setup.sh --device --days 730
```

[How it works](./infra/README.md#device-credentials) ·
[Revoke a host](./infra/README.md#revoke-a-host) ·
[Recovery](./infra/README.md#disable-device-login)

## Infrastructure

| Stack                                    | Deployed by                                                |
| :--------------------------------------- | :--------------------------------------------------------- |
| [`<personal-stack>`](./infra/api.ts)     | Developer                                                  |
| [`dev`](./Pulumi.dev.yaml)               | Admin                                                      |
| [`production`](./Pulumi.production.yaml) | [CI on `main`](./.github/workflows/deploy-infra.yaml) only |

### Personal stack

Replace `alice` with your stack name. This copies `dev` config and deploys `api.alice.pandoks.com`.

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

Activate mise. Prefix each command with `AWS_PROFILE=pandoks-production`. **Never export it or
deploy the production stack locally.**

```sh
pnpm sso --profile pandoks-production
AWS_PROFILE=pandoks-production aws sts get-caller-identity
```

[Stack resources](./infra/README.md#stack-resources) ·
[AWS profiles](./infra/README.md#aws-profiles) · [Secrets](./infra/README.md#4-set-secrets)

## New-org setup

**Admins** · [Prepare AWS and the repo](./infra/README.md#1-prepare-the-accounts). Bootstrap creates
[empty `production` and `dev` stacks](./infra/README.md#bootstrap-resources).

```sh
./scripts/bootstrap.sh
```

1. [Request GPU quota](./infra/README.md#3-request-gpu-quota) in both accounts and
   [set secrets](./infra/README.md#4-set-secrets) on both stacks.
2. [Merge to `main`](./infra/README.md#5-deploy-production). Wait for production.
3. [Deploy dev](./infra/README.md#6-deploy-dev) with `pulumi up --stack dev`.

[Admin guide](./infra/README.md) · [Cloud clusters](./infra/README.md#cloud-clusters)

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
