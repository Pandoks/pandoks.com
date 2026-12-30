import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempDisposableSync, readFileSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';

const UPDATE = 'up --refresh --run-program --stack dev';
const PASS = [UPDATE, 'stack output --stack dev --json VpsPendingRetirements'];
const PENDING = '["east-worker-5"]';

function scale(
  expectedCalls: string[],
  { args = ['dev'], first = '[]', second = '[]', fail = '' } = {}
) {
  using directory = mkdtempDisposableSync(join(tmpdir(), 'scale-'));
  const home = directory.path;
  for (const tool of ['sh', 'dirname', 'jq']) {
    symlinkSync(execFileSync('which', [tool], { encoding: 'utf8' }).trim(), join(home, tool));
  }

  const log = join(home, 'calls');
  writeFileSync(log, '');
  writeFileSync(
    join(home, 'pulumi'),
    `#!/bin/sh
printf '%s\\n' "$*" >> "$HOME/calls"
if [ "$1" = stack ]; then
  if [ -f "$HOME/read" ]; then echo "$SECOND"; else echo "$FIRST"; fi
  > "$HOME/read"
fi
[ "$1" != "$FAIL" ]
`,
    { mode: 0o755 }
  );

  const result = spawnSync('./scripts/cluster/main.sh', ['scale', ...args], {
    env: { HOME: home, PATH: home, FIRST: first, SECOND: second, FAIL: fail },
    encoding: 'utf8'
  });
  assert.ifError(result.error);
  assert.equal(result.signal, null);
  assert.deepEqual(readFileSync(log, 'utf8').split('\n').slice(0, -1), expectedCalls);
  return result;
}

void test('scale dev stops after one update without retirements', () => {
  assert.equal(scale(PASS).status, 0);
});

void test('scale dev finishes pending retirements with one more update', () => {
  assert.equal(scale([...PASS, ...PASS], { first: PENDING }).status, 0);
});

void test('scale dev reports unresolved retirements after two updates', () => {
  const result = scale([...PASS, ...PASS], { first: PENDING, second: PENDING });
  assert.notEqual(result.status, 0);
  assert.match(result.stderr, /still pending/);
});

void test('scale dev stops on a failed update or output read even with pending nodes', () => {
  assert.notEqual(scale([UPDATE], { first: PENDING, fail: 'up' }).status, 0);
  assert.notEqual(scale(PASS, { first: PENDING, fail: 'stack' }).status, 0);
});

for (const first of ['', '[', '{}', '[""]', '[1]', '[] []']) {
  void test(`scale dev rejects invalid output '${first}' before another update`, () => {
    assert.notEqual(scale(PASS, { first }).status, 0);
  });
}

for (const args of [[], ['prod'], ['production'], ['dev', '--yes']]) {
  void test(`scale rejects [${args.join(' ')}] before invoking Pulumi`, () => {
    assert.notEqual(scale([], { args }).status, 0);
  });
}
