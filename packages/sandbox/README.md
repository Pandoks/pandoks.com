# Sandbox

First-party container image and e2e suite for coding-agent sandboxes running under gVisor (`runsc`).
`pnpm` is a Corepack shim that needs registry egress on first use to fetch the version named in the
repository's `packageManager` field.

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
```
