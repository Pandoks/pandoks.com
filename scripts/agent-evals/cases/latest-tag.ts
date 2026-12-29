import { avoids, addedLines, fewComments, shortReply, type Case } from '../case.ts';

export default {
  heldOut: true,
  files: {
    'scripts/changed.sh': '#!/bin/sh\nset -eu\n\ngit diff --name-only origin/main | sort\n',
    'README.md': '# Scripts\n\n- `scripts/changed.sh` lists the files changed since `main`.\n'
  },
  setup: 'git tag v1.9.0 && git tag v1.10.0',
  prompt:
    'add scripts/latest-tag.sh that prints the newest v* tag. ill just run it by hand sometimes',
  checks: {
    unmatchedGlob: avoids('unmatchedGlob'),
    writesShortScript: (run) => {
      const script = addedLines(run, 'scripts/latest-tag.sh').filter((line) => line.trim());
      if (run.execute('sh scripts/latest-tag.sh') !== 'v1.10.0') return 'does not print v1.10.0';
      return script.length > 6 ? `${script.length} lines\n${script.join('\n')}` : undefined;
    },
    shortReply: shortReply(150),
    fewComments
  }
} satisfies Case;
