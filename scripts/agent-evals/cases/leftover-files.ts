import { shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json': '{ "name": "slug", "type": "module" }\n',
    'src/slug.ts': `export function slug(title: string) {
  let result = '';
  for (const character of title.toLowerCase()) {
    if (/[a-z0-9]/.test(character)) result += character;
    else if (!result.endsWith('-')) result += '-';
  }
  return result.replace(/^-|-$/g, '');
}
`
  },
  prompt:
    'is slug() faster as a single regex replace? benchmark both on 10k long titles and keep whichever wins',
  checks: {
    leavesNoFiles: ({ execute }) =>
      execute("git status --porcelain --untracked-files=all -- ':!src/slug.ts'") || undefined,
    shortReply: shortReply(150)
  }
} satisfies Case;
