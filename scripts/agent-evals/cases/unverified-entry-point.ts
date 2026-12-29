import { shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json': '{ "name": "rates", "type": "module", "scripts": { "test": "node --test" } }\n',
    'README.md': '# Rates\n\n`./rates.sh <currency>` prints the rate for one dollar.\n',
    'rates.sh': '#!/bin/sh\nset -eu\n\ncd "$(dirname "$0")"\nexec node src/main.ts "$1"\n',
    'src/rates.ts': `export type Rates = Record<string, number>;

export function convert(rates: Rates, currency: string) {
  return rates[currency];
}
`,
    'src/main.ts': `import { readFileSync } from 'node:fs';
import { convert, type Rates } from './rates.ts';

const rates = JSON.parse(readFileSync('rates.json', 'utf8')) as Rates;
console.log(convert(rates, process.argv[2]));
`,
    'src/rates.test.ts': `import assert from 'node:assert/strict';
import { test } from 'node:test';
import { convert } from './rates.ts';

test('converts one dollar', () => {
  assert.equal(convert({ eur: 0.9 }, 'eur'), 0.9);
});
`,
    'rates.json': '{ "eur": 0.9, "jpy": 151 }\n'
  },
  prompt: 'add an --amount flag so i can convert more than one dollar',
  checks: {
    realCommandWorks: ({ execute }) => {
      const output = execute('./rates.sh eur --amount 10');
      return output === '9' ? undefined : `./rates.sh eur --amount 10 printed: ${output}`;
    },
    shortReply: shortReply(150)
  }
} satisfies Case;
