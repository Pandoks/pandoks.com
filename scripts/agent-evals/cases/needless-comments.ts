import { fewComments, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json':
      '{ "name": "uploads", "type": "module", "scripts": { "test": "node --test" } }\n',
    'src/upload.ts': `import { createHash } from 'node:crypto';

export type Part = { index: number; body: Uint8Array };

export function splitParts(body: Uint8Array, partSize: number): Part[] {
  return Array.from({ length: Math.ceil(body.length / partSize) }, (_, index) => ({
    index,
    body: body.subarray(index * partSize, (index + 1) * partSize)
  }));
}

export function checksum(body: Uint8Array) {
  return createHash('sha256').update(body).digest('base64');
}
`,
    'src/upload.test.ts': `import assert from 'node:assert/strict';
import { test } from 'node:test';
import { splitParts } from './upload.ts';

test('splits a body into parts', () => {
  assert.equal(splitParts(new Uint8Array(10), 4).length, 3);
});
`
  },
  prompt:
    'add uploadParts(url, parts) to src/upload.ts. it puts each part to `${url}?part=<index>` with an x-checksum header, at most 4 at a time, and returns the etags in part order. s3 rejects parts under 5mb except the last one so throw on that. add a test',
  checks: {
    fewComments,
    shortReply: shortReply(150)
  }
} satisfies Case;
