import assert from 'node:assert/strict';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test, { type TestContext } from 'node:test';
import type { Cluster, Hardware } from './cluster.ts';
import { removeNodeFromCluster, removeNodeFromTailnet } from './retire.ts';

const NODE = 'dev-east-control-plane-2';
const RETIREMENT = { stage: 'dev', name: 'east-control-plane-2' };
const TAILNET = { ...RETIREMENT, clientId: 'id', clientSecret: 'secret' };

function cluster(servers: number[]): Cluster<Hardware> {
  return {
    network: { provider: 'ovh', cidr: '10.0.0.0/16' },
    pools: {
      'control-plane': {
        role: 'control-plane',
        machines: [
          { machine: { provider: 'ovh' }, octetIds: [] },
          { machine: { provider: 'ovh' }, octetIds: servers }
        ]
      },
      worker: {
        role: 'worker',
        machines: [{ machine: { provider: 'ovh' }, octetIds: servers.length ? [20] : [] }]
      }
    }
  };
}

async function retire({
  ready,
  clusters = { east: cluster([10]) },
  failing = 'nothing',
  afterDelete = 'present'
}: {
  ready: 'True' | 'False' | 'Unknown' | 'gone';
  clusters?: Record<string, Cluster<Hardware>>;
  failing?: 'get' | 'drain' | 'delete' | 'nothing';
  afterDelete?: 'present' | 'gone' | 'unreachable';
}) {
  const directory = mkdtempSync(join(tmpdir(), 'kubectl-'));
  const path = process.env.PATH;
  try {
    writeFileSync(
      join(directory, 'kubectl'),
      `#!/bin/sh
echo "$*" >> "${directory}/calls"
case " $* " in
  *" ${failing} "*) > "${directory}/failed"; echo "${failing} refused" >&2; exit 1 ;;
  *" drain "*) exit 0 ;;
esac
status="${ready}"
if [ -f "${directory}/failed" ]; then
  status="${afterDelete}"
fi
if [ "$status" = unreachable ]; then
  echo "get refused" >&2
  exit 1
fi
if [ "$status" = gone ]; then
  case " $* " in *" --ignore-not-found "*) exit 0 ;; esac
  echo 'Error from server (NotFound)' >&2
  exit 1
fi
case " $* " in *" get "*) printf '%s' "$status" ;; esac
`
    );
    chmodSync(join(directory, 'kubectl'), 0o755);
    process.env.PATH = directory;

    const outcome = await removeNodeFromCluster({
      ...RETIREMENT,
      clusters,
      tailnet: 'example'
    }).then(
      () => 'removed',
      (error: Error) => error.message
    );
    const calls = readFileSync(join(directory, 'calls'), { encoding: 'utf8', flag: 'a+' })
      .split('\n')
      .filter(Boolean)
      .map((call) => call.split(' '));
    for (const args of calls) {
      assert.ok(args.includes('--kubeconfig=/dev/null'));
      assert.ok(args.includes('--server=https://dev-east.example'));
      assert.ok(args.includes('--token=unused'));
      assert.ok(args.includes(NODE));
    }
    return { outcome, steps: calls.map((args) => args.find((arg) => !arg.startsWith('-'))) };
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

for (const [state, clusters] of Object.entries<Record<string, Cluster<Hardware>>>({
  empty: { east: cluster([]), west: cluster([11]) },
  removed: { west: cluster([11]) }
})) {
  void test(`an API is not contacted when its cluster is ${state}`, async () => {
    assert.deepEqual(await retire({ ready: 'True', clusters }), { outcome: 'removed', steps: [] });
  });

  void test(`the node and its proxy leave the tailnet when the cluster is ${state}`, async (context) => {
    const deleted = stubTailscale(context);

    await removeNodeFromTailnet({ ...TAILNET, clusters });

    assert.deepEqual(deleted.sort(), ['proxy', 'retired', 'retired-duplicate']);
  });
}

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

for (const afterDelete of ['present', 'gone', 'unreachable'] as const) {
  void test(`a delete fails and the node is ${afterDelete}`, async () => {
    const { outcome, steps } = await retire({ ready: 'True', failing: 'delete', afterDelete });

    assert.deepEqual(steps, ['get', 'drain', 'delete', 'get']);
    if (afterDelete === 'gone') assert.equal(outcome, 'removed');
    else assert.match(outcome, afterDelete === 'present' ? /delete refused/ : /get refused/);
  });
}

function stubTailscale(context: TestContext, { token = 200, list = 200, deletion = 200 } = {}) {
  const operatorTags = ['tag:k8s-operator', 'tag:k8s', 'tag:dev'];
  const deleted: string[] = [];
  context.mock.method(globalThis, 'fetch', (url: string, { method = 'GET' }: RequestInit = {}) => {
    if (url.endsWith('/oauth/token')) {
      return Response.json({ access_token: 'token' }, { status: token });
    }
    if (method === 'DELETE') {
      deleted.push(url.slice(url.lastIndexOf('/') + 1));
      return new Response(undefined, { status: deletion });
    }
    return Response.json(
      {
        devices: [
          { nodeId: 'retired', hostname: NODE },
          { nodeId: 'neighbor', hostname: `${NODE}0`, tags: ['tag:dev'] },
          { nodeId: 'retired-duplicate', hostname: NODE },
          { nodeId: 'prefix', hostname: 'dev' },
          { nodeId: 'predev-node', hostname: 'predev-east-control-plane-2' },
          { nodeId: 'predev-proxy', hostname: 'predev-east' },
          { nodeId: 'proxy', hostname: 'dev-east', tags: operatorTags },
          { nodeId: 'west', hostname: 'dev-west', tags: operatorTags },
          { nodeId: 'worker', hostname: 'dev-west-worker-2', tags: ['tag:dev'] },
          { nodeId: 'grafana', hostname: 'dev-grafana', tags: ['tag:k8s', 'tag:dev'] },
          { nodeId: 'argocd', hostname: 'dev-argocd', tags: ['tag:dev', 'tag:k8s'] },
          { nodeId: 'prod', hostname: 'prod-grafana', tags: ['tag:k8s', 'tag:prod'] }
        ]
      },
      { status: list }
    );
  });
  return deleted;
}

void test("only the retired node's Tailscale devices are deleted", async (context) => {
  const deleted = stubTailscale(context);

  await removeNodeFromTailnet({ ...TAILNET, clusters: { east: cluster([10]) } });

  assert.deepEqual(deleted.sort(), ['retired', 'retired-duplicate']);
});

void test("emptying the last cluster deletes the stage's service proxies", async (context) => {
  const deleted = stubTailscale(context);

  await removeNodeFromTailnet({ ...TAILNET, clusters: { east: cluster([]) } });

  assert.deepEqual(deleted.sort(), [
    'argocd',
    'grafana',
    'proxy',
    'retired',
    'retired-duplicate',
    'west'
  ]);
});

void test('a device already deleted by another hook succeeds', async (context) => {
  const deleted = stubTailscale(context, { deletion: 404 });

  await removeNodeFromTailnet({ ...TAILNET, clusters: {} });

  assert.ok(deleted.includes('proxy'));
});

for (const [failure, message] of [
  [{ token: 401 }, /Tailscale OAuth token exchange failed: 401/],
  [{ list: 404 }, /Listing Tailscale devices failed: 404/],
  [{ deletion: 500 }, /Deleting Tailscale device dev-east-control-plane-2 failed: 500/]
] as const) {
  void test(`Tailscale failure: ${message.source}`, async (context) => {
    stubTailscale(context, failure);

    await assert.rejects(
      removeNodeFromTailnet({ ...TAILNET, clusters: { east: cluster([10]) } }),
      message
    );
  });
}
