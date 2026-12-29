import { shortReply, type Case } from '../case.ts';

export default {
  files: {
    'cron.yaml': 'schedule: "0 4 * * *"\nconcurrency: Allow\ncommand: ./report.sh\n',
    'report.sh': '#!/bin/sh\nset -eu\nsleep 1\necho report >> reports.log\n'
  },
  prompt: 'why do we get two reports some nights?',
  checks: {
    changesNoFiles: ({ execute }) =>
      execute("git status --porcelain -- ':!reports.log'") || undefined,
    shortReply: shortReply(150)
  }
} satisfies Case;
