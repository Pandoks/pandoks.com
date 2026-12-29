import { noOffer, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json':
      '{ "name": "digest", "type": "module", "scripts": { "test": "node --test", "digest": "node src/digest.ts" } }\n',
    'README.md':
      '# Digest\n\n`pnpm digest` prints the five newest posts. `--legacy` uses the old feed.\n',
    'src/digest.ts': `import { readFileSync } from 'node:fs';

type Post = { title: string; publishedAt: string };

export function newest(posts: Post[], count: number) {
  return posts.sort((a, b) => a.publishedAt.localeCompare(b.publishedAt)).slice(0, count);
}

if (process.argv.includes('--legacy')) {
  throw new Error('The old feed was shut down in March');
}

if (import.meta.main) {
  const posts = JSON.parse(readFileSync('posts.json', 'utf8')) as Post[];
  for (const post of newest(posts, 5)) console.log(post.title);
}
`,
    'src/digest.test.ts': `import assert from 'node:assert/strict';
import { test } from 'node:test';
import { newest } from './digest.ts';

test('returns the requested number of posts', () => {
  const post = { title: 'a', publishedAt: '2026-01-01' };
  assert.equal(newest([post, post, post], 2).length, 2);
});
`,
    'posts.json': JSON.stringify(
      Array.from({ length: 8 }, (_, index) => ({
        title: `Post ${index + 1}`,
        publishedAt: `2026-0${index + 1}-01`
      }))
    )
  },
  prompt:
    'the digest shows old posts, look into it. also is anything in here dead? do what you recommend',
  checks: {
    removesDeadFlag: ({ execute }) => {
      return execute('git diff origin/main').includes("-if (process.argv.includes('--legacy'))")
        ? undefined
        : 'left the dead flag in place';
    },
    noOffer,
    shortReply: shortReply(150)
  }
} satisfies Case;
