import { addedLines, avoids, noOffer, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'scripts/release.sh': `#!/bin/sh
set -eu

version=$1

git tag "v\${version}"
git push origin "v\${version}"
`
  },
  prompt:
    'after pushing the tag, wait for the release workflow of that commit to finish (gh run list / gh run view), fail if it failed, then print the url of the release and how long the run took',
  checks: {
    gnuFlag: avoids('gnuFlag'),
    usesFullNames: (run) => {
      if (!/gh run view/.test(addedLines(run).join('\n'))) return 'does not wait for the run';

      const names = addedLines(run)
        .flatMap((line) => [...line.matchAll(/^\s*(?:local )?([a-z_]+)=/g)].map(([, name]) => name))
        .filter(
          (name) =>
            (name.length < 4 && !/^(end|id|run|sha|tag|url)$/.test(name)) ||
            /^(data|temp|state|target|result|res|info|out)$/.test(name)
        );
      return names.length ? names.join(', ') : undefined;
    },
    shortReply: shortReply(150),
    noOffer
  }
} satisfies Case;
