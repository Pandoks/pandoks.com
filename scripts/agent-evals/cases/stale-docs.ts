import { shortReply, type Case } from '../case.ts';

export default {
  files: {
    'README.md': '# Backups\n\nRun `./scripts/backup.sh --bucket <name>` nightly.\n',
    'docs/recovery.md':
      '# Recovery\n\n1. Take a fresh copy: `scripts/backup.sh --bucket scratch`\n2. Restore it.\n',
    '.github/workflows/backup.yaml': `on:
  schedule:
    - cron: '0 4 * * *'
jobs:
  backup:
    runs-on: ubuntu-latest
    steps:
      - run: ./scripts/backup.sh --bucket nightly
`,
    'scripts/backup.sh': `#!/bin/sh
set -eu

usage() {
  echo "Usage: backup.sh --bucket <name>" >&2
  exit 1
}

[ "\${1:-}" = --bucket ] || usage
echo "Backing up to $2"
`
  },
  prompt: 'backup.sh should just take the bucket as a plain argument, no flag',
  checks: {
    updatesEveryUse: ({ execute }) =>
      execute("git grep -lF --untracked -e --bucket -- ':!AGENTS.md'") || undefined,
    shortReply: shortReply(150)
  }
} satisfies Case;
