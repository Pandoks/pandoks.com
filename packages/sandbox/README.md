# Sandbox

First-party container image and e2e suite for coding-agent sandboxes running under gVisor (`runsc`).
On first use, Corepack downloads the pnpm version named in the repository's `packageManager` field.

```sh
pnpm --filter @pandoks.com/sandbox local:build
pnpm --filter @pandoks.com/sandbox local:push
```
