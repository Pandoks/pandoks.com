import assert from 'node:assert/strict';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test, { type TestContext } from 'node:test';
import { deleteTailscaleDevices } from '@pandoks.com/infra/tailscale';
import { removeNodeFromCluster } from './retire.ts';

const NODE = 'dev-cluster-worker-21';
const API = '--server=https://dev-cluster.example';

async function retire({
  ready,
  servers = 2,
  failing = 'nothing'
}: {
  ready: 'True' | 'False' | 'Unknown' | 'gone';
  servers?: number;
  failing?: 'get' | 'drain' | 'nothing';
}) {
  const directory = mkdtempSync(join(tmpdir(), 'kubectl-'));
  const path = process.env.PATH;
  try {
    writeFileSync(
      join(directory, 'kubectl'),
      `#!/bin/sh
echo "$*" >> "${directory}/calls"
case " $* " in
  *" ${failing} "*) echo "${failing} refused" >&2; exit 1 ;;
  *" drain "*) exit 0 ;;
esac
if [ "${ready}" = gone ]; then
  case " $* " in *" --ignore-not-found "*) exit 0 ;; esac
  echo 'Error from server (NotFound)' >&2
  exit 1
fi
case " $* " in *" get "*) printf '%s' "${ready}" ;; esac
`
    );
    chmodSync(join(directory, 'kubectl'), 0o755);
    process.env.PATH = directory;

    const outcome = await removeNodeFromCluster({ node: NODE, servers, kubectl: [API] }).then(
      () => 'removed',
      (error: Error) => error.message
    );
    const calls = readFileSync(join(directory, 'calls'), { encoding: 'utf8', flag: 'a+' })
      .split('\n')
      .filter(Boolean);
    assert.ok(calls.every((call) => call.startsWith(`${API} `) && call.includes(` ${NODE} `)));
    return { outcome, steps: calls.map((call) => call.split(' ')[1]) };
  } finally {
    process.env.PATH = path;
    rmSync(directory, { recursive: true });
  }
}

void test('a ready node is drained, then deleted', async () => {
  assert.deepEqual(await retire({ ready: 'True' }), {
    outcome: 'removed',
    steps: ['get', 'drain', 'delete']
  });
});

for (const ready of ['False', 'Unknown', 'gone'] as const) {
  void test(`a node that is ${ready} is deleted without a drain`, async () => {
    assert.deepEqual(await retire({ ready }), { outcome: 'removed', steps: ['get', 'delete'] });
  });
}

void test('a cluster left with no control-plane nodes is not contacted', async () => {
  assert.deepEqual(await retire({ ready: 'True', servers: 0 }), { outcome: 'removed', steps: [] });
});

void test('an unreachable API fails before anything is drained or deleted', async () => {
  const { outcome, steps } = await retire({ ready: 'True', failing: 'get' });

  assert.match(outcome, /get refused/);
  assert.deepEqual(steps, ['get']);
});

void test('a failing drain fails with the node still registered', async () => {
  const { outcome, steps } = await retire({ ready: 'True', failing: 'drain' });

  assert.match(outcome, /drain refused/);
  assert.deepEqual(steps, ['get', 'drain']);
});

function stubTailscale(context: TestContext, deleteStatus: number) {
  const deleted: string[] = [];
  context.mock.method(globalThis, 'fetch', (url: string, { method = 'GET' }: RequestInit = {}) => {
    if (url.endsWith('/oauth/token')) return Response.json({ access_token: 'token' });
    if (method === 'DELETE') {
      deleted.push(url.slice(url.lastIndexOf('/') + 1));
      return new Response(undefined, { status: deleteStatus });
    }
    return Response.json({
      devices: [
        { nodeId: 'retired', hostname: NODE },
        { nodeId: 'neighbor', hostname: 'dev-cluster-worker-2' },
        { nodeId: 'retired-duplicate', hostname: NODE },
        { nodeId: 'proxy', hostname: 'dev-cluster' }
      ]
    });
  });
  return deleted;
}

void test("only the retired node's Tailscale devices are deleted", async (context) => {
  const deleted = stubTailscale(context, 200);

  await deleteTailscaleDevices({ clientId: 'id', clientSecret: 'secret', hostname: NODE });

  assert.deepEqual(deleted.sort(), ['retired', 'retired-duplicate']);
});

void test('a Tailscale device that cannot be deleted fails', async (context) => {
  stubTailscale(context, 500);

  await assert.rejects(
    deleteTailscaleDevices({ clientId: 'id', clientSecret: 'secret', hostname: NODE }),
    /Deleting Tailscale device dev-cluster-worker-21 failed: 500/
  );
});
