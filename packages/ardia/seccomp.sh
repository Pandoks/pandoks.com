#!/bin/sh

set -eu

root="$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)"
. "${root}/scripts/lib/font.sh"
. "${root}/scripts/lib/log.sh"

case "$*" in
  docker | kubernetes) ;;
  *) die "Usage: $0 docker|kubernetes" ;;
esac

# renovate: datasource=github-tags depName=moby/profiles
version=seccomp/v0.3.0
profile=$(mktemp)
trap 'rm -f "${profile}"' EXIT
curl -fsSL "https://raw.githubusercontent.com/moby/profiles/${version}/seccomp/default.json" -o "${profile}"
printf '%s  %s\n' '6416b47770785a41ac59073cdc77d9fe98517df2799dc83ef207e622de3053f6' "${profile}" | sha256sum -c - >&2

# OCI runtimes ignore Docker's conditional filters. Resolve them for an unprivileged container.
jq --arg runtime "$1" '
  .syscalls |= map(.names -= ["ptrace", "process_vm_readv", "process_vm_writev"] | select(.names != [])) |
  if $runtime == "kubernetes" then
    del(.archMap) |
    .syscalls |= map(
      select(.includes.caps == null) |
      select(.includes.arches == null or (.includes.arches | index("amd64"))) |
      select(.excludes.arches | index("amd64") | not) |
      del(.includes, .excludes)
    )
  else . end |
  .syscalls += [
    {names: ["chroot"], action: "SCMP_ACT_ALLOW"},
    {names: ["unshare"], action: "SCMP_ACT_ALLOW", args: [
      {index: 0, op: "SCMP_CMP_EQ", value: 268435456}
    ]},
    ([268435456, 536870912, 1879048192][] as $flags |
      {names: ["clone"], action: "SCMP_ACT_ALLOW", args: [
        {index: 0, op: "SCMP_CMP_MASKED_EQ", value: 2114060288, valueTwo: $flags}
      ]})
  ]
' "${profile}"
