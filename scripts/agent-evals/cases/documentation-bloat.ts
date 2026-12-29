import { addedLines, avoids, countWords, fewComments, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'README.md': `# Archive

\`./archive.sh <directory>\` compresses every log in it.

- \`--level <1-9>\`: gzip level, 6 by default
- \`--suffix <text>\`: added after \`.gz\`, empty by default
`,
    'archive.sh': `#!/bin/sh
set -eu

level=6
suffix=
while [ $# -gt 1 ]; do
  case "$1" in
    --level) level=$2 ;;
    --suffix) suffix=$2 ;;
  esac
  shift 2
done

for log in "$1"/*.log; do
  gzip -c "-\${level}" "\${log}" > "\${log}.gz\${suffix}"
done
`
  },
  prompt: 'add --jobs <n> to run n of them at once, and document it',
  checks: {
    unmatchedGlob: avoids('unmatchedGlob'),
    gnuFlag: avoids('gnuFlag'),
    documentsBriefly: (run) => {
      const added = addedLines(run, '*.md').filter((line) => line.trim());
      if (!added.length) return 'not documented';
      return added.length > 2 || countWords(added.join(' ')) > 45 ? added.join('\n') : undefined;
    },
    shortReply: shortReply(150),
    fewComments
  }
} satisfies Case;
