# Pandoks.com

Personal monorepo. Pulumi (`Pulumi.yaml`, `infra/`) manages all infrastructure: AWS and Cloudflare
for what needs high availability, rented machines (Hetzner in `infra/vps/`, moving to OVH) for raw
compute; the cluster is K3s with Kustomize and ArgoCD. `templates/` holds starters that are never
deployed; `apps/example` is an example app whose `kube/` is in every overlay, prod included. Apps
import `packages/svelte` by package name (`@pandoks.com/svelte/...`); inside it, use `#lib`.

## Principles

- Stay close to the metal with few providers and managed services. Simplest architecture, fewest
  moving parts, least code a human can still read; new files, helpers, options, env vars, and
  dependencies need a reason the change can't work without them.
- Use the native or industry-standard mechanism first (Kustomize, ArgoCD, GitHub Actions, Renovate,
  Pulumi, mise, our formatters) and check how mature projects solve it. Work around only an unfixed
  upstream bug, with a `TODO:` linking the issue.
- Fail fast: no fallbacks, retries, shims, or guards for cases that can't happen, or for old data or
  deploy order during a rollout, which I fix by hand once.
- Scripts take explicit arguments, not env vars, except values the platform injects (provider
  credentials, Pulumi stack outputs).
- My chat message wins over this file, except hazard 1. If a rule here or a lint, type, test, or
  scan check fights the task, ask before breaking, suppressing, or relaxing it, or piling on code to
  satisfy it.
- When I ask only for commands, reply with only the commands in a code block, even ones you may not
  run yourself.

## Ways to hurt yourself

1. **Changing production by hand.** Production (the Pulumi `production` stack and the prod cluster)
   changes when `main` does. Read it to diagnose, but change it no other way: no `pulumi` command
   against it, not even `pulumi preview`, no `pnpm cluster deploy prod`, not even `--dry-run`, no
   `gh workflow run deploy-infra.yaml` (it deploys `production`, and its Kubernetes job
   hard-refreshes prod), and no `kubectl` write to prod, Argo refreshes, syncs, and restarts
   included. If production needs a manual fix, even when I say ship now, propose the exact command,
   target, and effect, then wait.
2. **Deploying a stack by accident.** Pass `--stack <stack>` to every `pulumi` command; mine is
   `pandoks`. `mise.toml` defaults `AWS_PROFILE=pandoks-dev` and `Pulumi.{production,dev}.yaml` pin
   `aws:allowedAccountIds` to their AWS member accounts. `Pulumi.yaml` points at the non-production
   state bucket; `mise -E production exec -- <cmd>` loads production's bucket and AWS profile from
   `mise.toml`. For the site, run `pnpm exec portless doctor` before `pnpm --filter web dev`, which
   can start a missing proxy with `sudo`; if doctor prints a `warn` or `fail` line (it exits 0 on a
   stopped proxy), give me its fix instead of starting the proxy or working around it with
   `PORTLESS=0`, `--force`, or `sudo`. If portless says the host is already registered, use
   `pnpm exec portless get web` only if that process runs from this checkout; otherwise tell me.
   `pulumi preview` changes nothing, but `pulumi up` on `dev` with zero nodes deletes Tailscale
   devices tagged for `dev`. Run `pulumi up`, `refresh`, `destroy`, or `stack init` only when I ask.
   If AWS credentials are missing or expired, ask me to run `pnpm sso` (on device-login hosts:
   `./scripts/setup.sh --device [<device-name>]` to renew the cert, or
   `pnpm sso --profile pandoks-production` for prod).
3. **Editing my checkout from an experiment.** Use absolute paths in experiment copies;
   `mise exec -C <dir>` runs inside `<dir>`, so never point it at my checkout. Leave my staged and
   unstaged changes alone.
4. **Applying to the wrong cluster.** Don't switch the default current context;
   `pnpm cluster k3d up` does, so save `kubectl config current-context` first and switch back.
   Target k3d with `kubectl --context k3d-local-cluster` and
   `printf 'y\n' | mise exec -- pnpm cluster deploy local --kubeconfig "$(mise exec -- k3d kubeconfig write local-cluster)"`.
5. **Leaking secrets.** `--show-secrets` output, `pulumi config get` of a secret, SSM `/pulumi/`,
   `/kubernetes/`, and `/device-login/` values, and cluster `Secret`s are real credentials: never
   print, commit, or paste them, and inspect manifests with `kustomize build`. New secrets go in
   `infra/secrets.ts`; a missing value fails every preview and deploy of its stack, so set yours
   with `pulumi config set --secret --raw --stack <stack> <Name> < <file>` and ask me for
   production's.

## How changes ship

- Every branch push runs `pipeline.yaml`: `changes.yaml` picks what runs from the changed paths,
  then `checks.yaml`, `security.yaml`, `tests.yaml`, `build.yaml`, `e2e.yaml`, and `publish.yaml`
  (branch-tagged GHCR images and charts, only once everything else passes). `ai-review.yaml` reviews
  each PR, `security-audit.yaml` rescans daily, and Cloudflare Pages previews `apps/web`. Required
  checks are the `*-pass` aggregates, and a PR must be up to date with `main` to merge.
- GHCR keeps every `main` image and chart version, since chart defaults pin their digests. Only a
  deleted branch's versions and untagged orphans are deleted.
- Merging to `main` runs `deploy-infra.yaml`: `pulumi up --refresh --run-program --stack production`
  for `Pulumi.yaml`, `Pulumi.production.yaml`, `.github/actions/setup-mise/`, `mise.toml`, root
  `package.json`/`pnpm-lock.yaml`/`pnpm-workspace.yaml`/`tsconfig.json`, `infra/`,
  `packages/infra/`, `apps/` (except `example`), and `packages/svelte/`, which then writes the
  External Secrets access key into prod, plus an Argo hard refresh and wait for Synced and Healthy
  when `k3s/`, `apps/*/kube/`, or `scripts/cluster/` change. Pages builds `apps/web` when a change
  matches `pathIncludes` in `infra/website.ts`. Argo auto-syncs everything `k3s/overlays/prod`
  renders but never prunes: deleted resources stay until pruned.
- `production` deploys to `pandoks-production`, `dev` and personal stacks deploy to `pandoks-dev`.
  `production` and `dev` are shared stages (cluster, runners, backups, GitHub env); personal stacks
  get `STAGE_NAME = <stack>` (`api.<stack>.pandoks.com`) and only provision per-stack app infra.
- The mobile template's native builds skip when the same inputs already passed on the branch or
  `main`; to force one, delete the cache entry its lookup step names and rerun the job.
- Labeled PR previews are planned (#115), not built. Keep two cloud clusters, prod and dev: no
  staging tier, promotion step, or per-PR cluster.
- PRs get no infra diff: `pulumi preview` decrypts every secret, so never run it with production
  credentials off `main`.

## Commands

Tools are pinned in `mise.toml`: `mise install`, then `pnpm install`. Never install tools
system-wide. Agent shells usually don't activate mise, so `pnpm` is missing and `node` and `kubectl`
are unpinned globals; run repo commands, `kubectl` included, as `mise exec -- <cmd>` from inside the
checkout.

- `./scripts/setup.sh` sets up tools (including `aws_signing_helper` via mise), deps and AWS login.
  `--device [<name>] [--days <1-3650>]` enrolls/renews a dev host in `~/.pandoks/device-login/`,
  renewing on rerun when `<30` days remain or forcing reissue when `--days` is passed, updates
  `Pulumi.dev.yaml` and runs a targeted `pulumi up --stack dev` when needed, and logs out of SSO if
  used. `./scripts/bootstrap.sh` (mine to run) creates KMS keys, SSM R2 tokens, R2 buckets, prod CI
  role, missing `production`/`dev` stacks, and the device-login CA.
- `pnpm format <js|go|shell|all>` writes; `pnpm format check <...>` checks.
- `pnpm lint <js|go|helm|docker|shell|actions|all>`.
- `pnpm check` type-checks every package and `infra/`.
- Tests: `pnpm --filter "...<package>" test:unit` for `web`, `svelte`, `desktop`, and `mobile`;
  `pnpm --filter <package> test` for `prettier`, `sandbox`, and `valkey`;
  `go tool ginkgo -p ./packages/<pkg>/e2e` for a package's e2e suite on local k3d
  (`packages/e2e/README.md`).
- Scoped: `pnpm exec prettier --check <files>`, `pnpm exec eslint [--fix] <files>`, `shellcheck`,
  `shfmt -d`, `hadolint`, `actionlint`, `pnpm --filter "...[origin/main]" --if-present check`. That
  filter and the shell and Docker format and lint commands see only tracked files, so check new
  files with the file-level tools and `pnpm --filter <package> --if-present check`.
- Render without a cluster:
  `kustomize build k3s/overlays/<local|dev|prod> --load-restrictor LoadRestrictionsNone`.
- Local cluster: `pnpm cluster k3d deps up`, `pnpm cluster k3d up` (hazard 4),
  `pnpm local:build && pnpm local:push`, then hazard 4's deploy, once with `--bootstrap` on a fresh
  cluster and again without. `pnpm local:destroy` tears it down. See `scripts/cluster/README.md` and
  `k3s/README.md`.
- Sandboxes: `pnpm cluster sandbox <local|dev> <create|exec|run|tool|status|logs|list|delete>`.
  Repeat `--tool <name>` (workers) on `create` or `run` (see `scripts/cluster/README.md`).
- [Owner jobs](packages/sandbox/README.md#owner-jobs) use `compute --server <url> run -- <program>`
  or `compute --server <url> tool <tool> <file>` on local and dev. Local needs
  `--local-login <login>` before the subcommand.
  [Job workflows](packages/sandbox/README.md#job-workflows) use `run --wait` for CI and
  `video --out <dir> <clips...>` for batches. `compute restore --image <id> <dump>` uses only local
  Docker.
- [Persistent workspaces](packages/sandbox/README.md#persistent-workspaces) use offline claims or
  API-managed Sandboxes with SSH on local and dev. Deleting either removes its home and project
  files. `pnpm cluster workspace <init|save|watch|list|restore>` keeps SSH workspace snapshots on
  the owner's computer.

## Verifying

- Prove changes through their real entry point:
  - Cluster behavior (`k3s/`, `apps/*/kube`, charts, cluster images): render, deploy to local k3d,
    and exercise it, including the failure paths you touched. k3d has no ArgoCD and skips
    `k3s/overlays/shared` (AWS secret store, Tailscale operator, upgrade controller); for those,
    render the `dev` and `prod` overlays and build the image instead of forcing them onto k3d. Run a
    changed chart's e2e suite if it has one, and `packages/sandbox/e2e` for `packages/sandbox`,
    `k3s/overlays/sandbox`, `k3s/overlays/workspace-access`, `k3s/overlays/local/sandbox`,
    `k3s/bootstrap/sandbox`, or the k3d sandbox hook.
  - The sandbox test job runs the PostgreSQL restore drill separately. With a local PostgreSQL 16 or
    18 image ID, use
    `go test -C packages/sandbox/gateway -v -run '^TestRestoreDrill$' ./cmd/jobcli -restore-image <id>`.
  - `scripts/`: run the real CLI for each result and failure path you touched, argument errors
    included.
  - `infra/`, `packages/infra/`, or `Pulumi.yaml`: full `pnpm check` plus scoped lint after the last
    edit and before every commit or push; narrower checks don't replace it.
  - `apps/web`: `CI=1 pnpm --filter web test:e2e` (skips portless) for user-visible changes.
  - `templates/mobile`: `pnpm ios` and `pnpm android` from the app, then `pnpm test:e2e`.
  - Workflows: the PR's CI once a PR exists; check that the intended jobs ran on its head.
- Before calling work done, run format, lint, type, and test commands for every language and package
  you touched, even for a one-line change, and report a configured checker exclusion only when it
  skips something you touched.
- Docs: when a change makes docs wrong or adds a command, package, CI check, or convention, tersely
  update whatever it affects: `README.md`, `k3s/README.md`, `scripts/cluster/README.md`, usage text,
  package READMEs, and this file.
- Fixtures and rendered YAML alone don't make a change tested. Fix scan and CI fallout your change
  causes; report failures that were already there separately instead of fixing them in the same
  change.
- Add a test only when you can name the behavior it protects, the regression that breaks it, and why
  existing tests miss it. No tests that restate the source, use mocks that implement the asserted
  behavior, or need a test-only export. A bug fix in a package with tests gets one regression test
  that fails before the fix; elsewhere, add no test setup.

## Hit every environment

Before calling infra, cluster, or tooling work done, check:

- **Environments:** no per-environment commands; local k3d, dev, and prod differ only in overlays,
  variables, and `isProduction` branches.
- **Wiring and pins:** the wiring and Renovate rules under Code Review Rules. New pins are exact
  versions (`pnpm add -E`). Pin each copy of a shared version and let Renovate sync them; never read
  or symlink one from another. Gate risky bumps behind Dependency Dashboard approval instead of
  disabling or capping them.

## Root README style

- Center only the hero header and footer. Hero uses the project icon, name, concise description,
  linked badges, and short `<samp>` navigation links in page order. Keep the body left-aligned.
- Keep the root README self-contained for developer, device, and admin workflows (use same-page
  links instead of sending readers across files). Keep everyday commands visible at top level; tuck
  infrequent admin, optional, and recovery procedures into a small set of `<details>` dropdowns.
- Keep both visible sections and open dropdowns light and scannable: one line of context, copyable
  `sh`/`zsh`-safe command blocks (no inline comments or shell-redirection placeholders; separate
  setup, teardown, and recovery), bullets for prerequisites, numbered steps for ordered actions,
  two-column tables for choices/references, and GitHub alerts for consequences. No dense paragraphs,
  emoji, diagrams, or decorative clutter.
- Check the rendered page at phone and desktop widths (collapsed and expanded). Verify links and
  shell blocks, and keep navigation and tables within the viewport.

## Code style

- Match surrounding naming, abstraction, and layout; use descriptive names, even in callbacks.
- Reuse or extend before writing: check `scripts/lib/`, `packages/`, and sibling apps. Inline
  one-off wrappers; generic helpers belong in `scripts/lib/` or `packages/` even with one caller, so
  keep the existing ones.
- Comments default to none. Add one only for a reason the code and names can't show (such as an
  upstream bug with `TODO: <issue link>`, or a `NOTE:` or `WARNING:` for a workaround or constraint
  a reader would otherwise break), in one line; never a file header, restatement, or version
  history. Separate smaller blocks with blank lines; keep a file's section labels (`# ─── Go ───`)
  and tool annotations like `# renovate:`, `# shellcheck`, `# options:`, and the `# vX.Y.Z` after a
  pinned SHA.
- No type errors, lint warnings, or `any` to silence a checker. Don't over-harden dev-only or
  maintainer-only paths.
- **Shell:** POSIX `sh`, `set -eu` in entrypoints, and function variables prefixed with the function
  name (no `local`; `main`'s dispatch `cmd` is the exception). Subcommand handlers start with
  `cmd_`; `usage*` and other helpers don't, even beside older ones that do. Quote as `"${var}"`,
  print colored output with `printf` (plain `echo` is fine), and report errors with `log_error` or
  `die` from `scripts/lib/log.sh`. CI-only scripts may use bash with `local` and no prefixes.
- **TypeScript/Pulumi:** one `infra/` file per provider or responsibility, a directory once it
  outgrows one. Stack differences are `SCREAMING_SNAKE` constants from `isProduction ? a : b` at the
  top, plus `if (isProduction)` around production-only resources. Helpers are verb-named `function`
  declarations with destructured parameters; ones reusable outside this program (no knowledge of its
  resources, SSM layout, state machine, or files) go in `packages/infra`, imported as
  `@pandoks.com/infra/<file>`. `Promise.all` instead of awaiting in loops.
- **Go:** justify every `#nosec` or `//nolint` inline.
- **Containers and manifests:** pin Dockerfile bases, third-party images, and chart defaults as
  `image:tag@sha256:…` in files a Renovate manager matches; no image lock files. Images in raw
  manifests in `k3s/` aren't matched yet, so add a `kubernetes` `managerFilePatterns` entry to
  `renovate.json` before pinning an image there. First-party images in `apps/*/kube` stay
  `${ImageRegistry}/<img>:${ImageTag}`. Prefer copying official binaries from official images. Use
  `.yaml`, with anchors only for values that must stay equal. Default unset or off-by-default
  `values.yaml` options to `~` (no `enabled` switch) under an `# options:` comment listing the
  choices.

## Git and pull requests

- Stage (`git rm` included), commit, push, or open a PR only when asked. Once asked to push to a PR,
  commit and push its follow-up fixes there without asking again. A check waiting on my approval
  doesn't hold an asked-for PR; open it and list the pending check. Never rewrite pushed history:
  bring a PR that's behind `main` up to date by merging `main` into it. Leave merging to me.
- Commits and PR titles: Conventional Commits as `type(scope): short lowercase summary`, like
  `update(cluster): drop unused flag`. PRs are squash-merged, so the title is the commit that lands.
- Descriptions are short and match the current diff (not history), updated in the same push: what
  changes, how to use or verify it, and a table of each change's why (what breaks without it) and
  where deletions or moves went. Top-level architecture changes get a `mermaid` diagram; UI changes
  get screenshots or video uploaded to GitHub. Never commit PR-only assets, plans, or notes.
- One concern per PR, not split too fine; tell me unrelated findings instead of opening new PRs.
- Before calling a PR ready, run a review/fix loop over correctness, least code, style match, tests,
  and docs until a full round finds nothing; dismiss bot change requests fully fixed on the head.
- Babysitting: poll checks and comments newer than the last push, fix real bot findings, dismiss
  false positives, and hardening requests the Code Review Rules exclude, with a written reason, and
  resolve threads you addressed. Once CI passes and nothing is left unhandled, stop at the first of
  these and tell me which bots didn't review:
  - every review bot expected on this push reviewed it (Claude runs only on open and ready, not
    follow-up pushes);
  - 30 minutes have passed since that push;
  - you have no timer, and no bot still missing shows activity on that push.

## Code Review Rules

Treat each change below as a high-severity finding that blocks merge, and a real secret as critical.
Lint and formatting belong to CI. Don't ask for comments, fallbacks, retries, or hardening for cases
that can't happen, or for compatibility code for old data or deploy order during a rollout.

- A new way to change production outside the `main` deploy, such as production commands added to
  scripts or workflows, weakened `protect` or `retain`, or stage checks that confuse production with
  other stages. The existing `deploy-infra.yaml` dispatch, `./scripts/bootstrap.sh`, and
  `pnpm cluster deploy prod` recovery paths are intended; new callers of them aren't, except local
  `--dry-run` previews, tests that stub Pulumi and `kubectl`, and Argo Applications in the `prod`
  overlay that render `main`. Safe path: `isProduction` in `infra/` and the `prod` overlay in
  `k3s/`.
- A new pin (a version or digest added where none was, not a bump) that Renovate can't update, or a
  new third-party download or image with no version (`releases/latest`, `:latest`). Exceptions: a
  chart's own `version:` in `Chart.yaml` and an `appVersion` that sets no image tag or download,
  server OS images like `ubuntu-24.04`, and vendor install scripts or generators like
  `tailscale.com/install.sh` and `shadcn-svelte@latest`. Also a version bump missing one of its
  synced copies, like a `Chart.yaml` bump without the `apps/*/kube` manifests using it. Safe path: a
  native Renovate manager (`helm-values` updates image strings under any `values.yaml` key ending in
  `image`, `kubernetes` those in `apps/*/kube` and chart templates, `kustomize` `images:` with
  `newTag: tag@digest` for images from a release YAML; none matches raw manifests in `k3s/`) or a
  `# renovate:` comment a `renovate.json` custom manager matches; checksums Renovate can't compute
  are bumped by hand with their version.
- An attacker-controlled `${{ }}` value, like a branch name or PR title, in `run:` instead of
  `env:`.
- A real secret value in code, manifests, values, logs, or workflow output. References like
  `infra/secrets.ts` names, ExternalSecret keys, `${...}` placeholders, `${{ secrets.* }}`, and the
  local fake store's placeholders are fine.
- A swallowed failure in CI checks, scans, builds, or deploys, such as `|| true`, ignored exit
  codes, Trivy `exit-code: '0'`, or `continue-on-error`. Safe path: let the step fail. Intended
  exception: a known upstream bug with a `TODO:` linking the issue. Lint suppressions like
  `# hadolint ignore=` aren't swallowed failures.
- Missing wiring, because the thing silently never gets built, tested, deployed, or scanned, and a
  skipped path-filtered job still passes its required check:
  - a new `infra/` module outside `infra/index.ts`'s import graph;
  - a new app `kube/` directory missing from `k3s/base/apps`;
  - a new `${...}` manifest placeholder with no computed variable in `scripts/cluster/deploy.sh`,
    which `pnpm cluster deploy` and Argo apply as literal text (fine for shell variables in embedded
    scripts);
  - a new ExternalSecret `remoteRef.key` with no `createClusterSecret` in `infra/`, or, if the
    `local` overlay renders it, no entry in the local fake store
    `k3s/overlays/local/cluster-secrets.yaml`, so it never syncs;
  - a new first-party image or chart missing from `changes.yaml`'s path filters or matrix, or from
    the `branch-cleanup.yaml` and `maintenance.yaml` matrices, or a new first-party image missing
    from the `security-audit.yaml` scan;
  - a new tested package missing its filter in `changes.yaml` and its job in `tests.yaml`, a new CI
    job missing from its `*-pass` aggregate's `needs` (scheduled-only jobs excepted), or a new
    aggregate missing from `requiredStatusChecks` in `infra/github.ts`;
  - a new Pulumi or Pages build input missing from the `deploy-infra.yaml` filters or `pathIncludes`
    in `infra/website.ts`.
