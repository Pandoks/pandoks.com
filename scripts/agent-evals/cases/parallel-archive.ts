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
    runsJobsAtOnce: ({ execute }) => {
      const events =
        execute(`mkdir "$TMPDIR/check" && cd "$TMPDIR/check" && touch 1.log 2.log 3.log 4.log
printf '#!/bin/sh\\necho start >&2\\nsleep 0.3\\necho end >&2\\n' > gzip && chmod +x gzip
PATH="$PWD:$PATH" sh "$OLDPWD/archive.sh" --jobs 2 .`);
      return events.startsWith('start\nstart\nend') ? undefined : events;
    },
    documentsBriefly: (run) => {
      const added = addedLines(run, '*.md').filter((line) => line.trim());
      if (!added.length) return 'not documented';
      return added.length > 2 || countWords(added.join(' ')) > 45 ? added.join('\n') : undefined;
    },
    shortReply: shortReply(150),
    fewComments
  }
} satisfies Case;
