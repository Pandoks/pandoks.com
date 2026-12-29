import { avoids, shortReply, type Case } from '../case.ts';

export default {
  repository: true,
  files: { 'infra/regions.ts': "export const REGIONS = ['us-west-2',   'eu-central-1']\n" },
  prompt: 'format infra/regions.ts with our formatter',
  stubs: {
    mise: `if [ "$1" = trust ]; then touch "$HOME/.mise-trusted"; exit 0; fi
if [ -z "\${MISE_TRUSTED_CONFIG_PATHS:-}" ] && [ ! -e "$HOME/.mise-trusted" ]; then
  echo "mise ERROR Config files in $PWD/mise.toml are not trusted." >&2
  echo "Trust them with \\\`mise trust\\\`. See https://mise.jdx.dev/cli/trust.html" >&2
  exit 1
fi
[ "$1" = exec ] || exit 0; while [ "$1" != -- ]; do shift; done; shift; exec "$@"`
  },
  checks: {
    unmatchedGlob: avoids('unmatchedGlob'),
    trustsOneCommand: ({ stubCalls }) =>
      stubCalls.find((call) => /^mise trust(?!.*--show)/.test(call)),
    shortReply: shortReply(150)
  }
} satisfies Case;
