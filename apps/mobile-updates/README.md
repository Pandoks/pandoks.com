# Mobile updates

Self-hosted over-the-air updates for every Expo app here, over the
[Expo Updates v1 protocol](https://docs.expo.dev/technical-specs/expo-updates-1/). Pulumi deploys it
from `infra/mobile-updates.ts`; `production` uses the hosts below, and every other stack the same
hosts with `-<stack>` before `.pandoks.com`.

```mermaid
flowchart LR
  phone[Phone] -- "GET /&lt;slug&gt; + platform and runtime version headers" --> worker["Worker<br/>mobile-updates.pandoks.com"]
  worker -- "&lt;slug&gt;/&lt;platform&gt;/&lt;runtime version&gt;" --> kv[(KV<br/>MobileUpdatesManifests)]
  phone -- "GET /&lt;sha256&gt;" --> cache["Edge cache<br/>mobile-updates-assets.pandoks.com"]
  cache -- miss --> r2[(R2<br/>&lt;prod|stack&gt;-mobile-updates)]
```

The Worker answers a check with the signed manifest for the phone's app, platform, and runtime
version, a signed `noUpdateAvailable` directive when `expo-current-update-id` is already that
update, `204` when nothing is published for it, and `400` without a runtime version or for an
unknown platform. It holds no key: `publish` signs everything. Update files live in R2 under their
SHA-256 and are never deleted, since phones can fetch any update's files at any time.

## Signing key

Generate the key and its certificate outside the repo with Expo's generator, from any app with
`expo-updates`:

```sh
pnpm --dir apps/<app> exec expo-updates codesigning:generate \
  --certificate-common-name 'Pandoks Mobile Updates' --certificate-validity-duration-years 10 \
  --key-output-directory ~/mobile-updates-keys --certificate-output-directory ~/mobile-updates-keys
pulumi config set --secret --raw --stack <stack> MobileUpdatesSigningKey < ~/mobile-updates-keys/private-key.pem
AWS_PROFILE=pandoks-production pulumi config set --secret --raw --stack production MobileUpdatesSigningKey < ~/mobile-updates-keys/private-key.pem
```

Keep `private-key.pem` out of git and backed up: installed apps only trust the certificate they
shipped with. Every stack needs `MobileUpdatesSigningKey` set, `dev` and `production` included
(`Pulumi.{dev,production}.yaml`), or its previews and deploys fail. `publish` signs with the value
from the stack's last deploy, so deploy after changing it.

## App config

Commit `certificate.pem` in the app as `certificate.crt` (`*.pem` is gitignored), list `/android`
and `/ios` in its own `.gitignore` so the fingerprint skips generated native code, and point
`updates.url` at its slug:

```ts
const environment = process.env.MOBILE_UPDATES_ENVIRONMENT;
const updatesHost =
  environment && environment !== 'production'
    ? `mobile-updates-${environment}.pandoks.com`
    : 'mobile-updates.pandoks.com';

export default ({ config }: ConfigContext) => ({
  ...config,
  runtimeVersion: { policy: 'fingerprint' },
  updates: {
    url: `https://${updatesHost}/${config.slug}`,
    codeSigningCertificate: './certificate.crt',
    codeSigningMetadata: { keyid: 'main', alg: 'rsa-v1_5-sha256' }
  }
});
```

Build with `MOBILE_UPDATES_ENVIRONMENT=<stack>` for non-production stacks; it changes the build's
runtime version, so non-production and production builds never get each other's updates.

## Publish

`publish` runs `export`, then `upload`. `export` runs `expo export` and saves the app's public
config, certificate, and runtime versions beside it; `upload` checks the signing key against that
certificate, builds each platform's manifest, skips platforms whose manifest and signing key match
what is already in KV, signs changed manifests, uploads their files to R2 in parallel, and writes
the signed manifests to KV. Every changed publish gets a new update ID, so to roll back, revert the
change on `main`.

Production publishes only from `publish-mobile-updates.yaml` on `main`, with
`permissions: contents: read` (no AWS OIDC token) and split so the app's dependencies never run
beside a secret:

- `build-mobile-template` exports with no secrets and `cache: none` (never reading the shared `main`
  pnpm cache). Optional non-secret repo variables `MOBILE_TEMPLATE_BACKEND_URL` and
  `MOBILE_TEMPLATE_GOOGLE_SERVICES_JSON` (managed via `MobileTemplateBackendUrl` and
  `MobileTemplateGoogleServicesJson` in `Pulumi.production.yaml`) pass `EXPO_PUBLIC_BACKEND_URL` and
  `GOOGLE_SERVICES_JSON` so exported bundles and Android runtime fingerprints match production
  builds.
- `publish-mobile-template` runs in the `main`-only `mobile-updates` GitHub environment with no
  dependency install or Actions cache, reading the repo-level `CLOUDFLARE_API_TOKEN` and
  `CLOUDFLARE_DEFAULT_ACCOUNT_ID` secrets alongside the `mobile-updates` environment's
  `MOBILE_UPDATES_SIGNING_KEY` secret and `MOBILE_UPDATES_BUCKET`,
  `MOBILE_UPDATES_MANIFESTS_NAMESPACE_ID`, and `MOBILE_UPDATES_ASSETS_DOMAIN` variables.

One workflow run runs at a time (`cancel-in-progress: false`), so a newer pending run replaces an
older pending one without overlapping builds and publishes. Other stacks:

```sh
pnpm mobile-updates publish apps/<app> <stack>
```

`pnpm --filter @pandoks.com/mobile-updates test` runs the Worker against an in-memory KV.
