import assert from 'node:assert/strict';
import {
  appendFileSync,
  chmodSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync
} from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test, { type TestContext } from 'node:test';
import * as pulumi from '@pulumi/pulumi';
import type { Cluster, Hardware, PreviousNode } from './cluster.ts';
import { retireNode } from './retire.ts';

const NODE = 'dev-east-control-plane-2';
const SURVIVOR = 'dev-east-control-plane-3';
const WORKER = 'dev-east-worker-5';
const NETWORK = { provider: 'ovh', cidr: '10.0.0.0/16' };
const PREVIOUS: PreviousNode<Hardware['machine']>[] = [2, 3, 4].map((number) => ({
  name: `east-control-plane-${number}`,
  number,
  role: 'control-plane',
  network: NETWORK,
  machine: { provider: 'ovh' },
  released: number !== 3,
  provisioned: true
}));

function cluster(servers: number): Cluster<Hardware> {
  return {
    network: NETWORK,
    pools: {
      'control-plane': {
        role: 'control-plane',
        machines: [{ machine: { provider: 'ovh' }, count: servers }]
      },
      worker: {
        role: 'worker',
        machines: [{ machine: { provider: 'ovh' }, count: servers ? 1 : 0 }]
      }
    }
  };
}

async function retire(
  context: TestContext,
  {
    ready,
    worker = false,
    previous = [...PREVIOUS],
    workers = `${WORKER} True`,
    tailscale,
    clusters = { east: cluster(1) },
    servers = `${SURVIVOR} True true true`,
    serversAfterDrain = servers,
    failing = 'nothing',
    afterDelete = 'present'
  }: {
    worker?: boolean;
    previous?: typeof PREVIOUS;
    workers?: string;
    tailscale?: { token?: number; list?: number; deletion?: number };
    ready: 'True' | 'False' | 'Unknown' | 'gone';
    clusters?: Record<string, Cluster<Hardware>>;
    servers?: string;
    serversAfterDrain?: string;
    failing?: 'wait' | 'nodes' | 'drain' | 'delete' | 'nothing';
    afterDelete?: 'present' | 'gone' | 'unreachable';
  }
) {
  if (worker) previous[0] = { ...previous[0], name: 'east-worker-2', role: 'worker' };
  const node = `dev-${previous[0].name}`;
  const directory = mkdtempSync(join(tmpdir(), 'kubectl-'));
  const path = process.env.PATH;
  try {
    writeFileSync(
      join(directory, 'kubectl'),
      `#!/bin/sh
printf '%s\\n' "$@" '' >> "${directory}/calls"
case " $* " in
  *" ${failing} "*) > "${directory}/failed"; echo "${failing} refused" >&2; exit 1 ;;
  *" wait "*) > "${directory}/waited"; exit 0 ;;
  *" drain "*) > "${directory}/drained"; exit 0 ;;
  *" nodes "*)
    if [ "${ready}" != gone ]; then echo "${node} ${ready}"; fi
    if [ -f "${directory}/waited" ] && [ "${worker}" = true ]; then
      echo "${WORKER} True"
    else
      echo "${workers}"
    fi
    if [ -f "${directory}/drained" ]; then
      printf '%s' '${serversAfterDrain}'
    else
      printf '%s' '${servers}'
    fi
    exit 0 ;;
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

    const calls = join(directory, 'calls');
    const deleted = stubTailscale(context, calls, tailscale);

    const outcome = await retireNode({
      stage: 'dev',
      name: previous[0].name,
      clientId: pulumi.secret('id'),
      clientSecret: pulumi.secret('secret'),
      clusters,
      inventory: { resources: new Set(), clusters: new Map([['east', previous]]) },
      tailnet: 'example'
    }).then(
      () => 'removed',
      (error: Error) => error.message
    );

    const steps = readFileSync(calls, { encoding: 'utf8', flag: 'a+' })
      .split('\n\n')
      .filter(Boolean)
      .map((call) => {
        if (call === 'tailscale') return call;
        const args = call.split('\n');
        assert.ok(args.includes('--kubeconfig=/dev/null'));
        assert.ok(args.includes('--server=https://dev-east.example'));
        assert.ok(args.includes('--token=unused'));
        if (args.includes('wait')) {
          assert.ok(args.includes('--for=create'));
          assert.ok(args.includes('--for=condition=Ready'));
          assert.ok(args.includes('--timeout=15m'));
          assert.deepEqual(
            args.filter((argument) => argument.startsWith('--for=jsonpath=')).sort(),
            args.includes(`node/${WORKER}`)
              ? []
              : [
                  String.raw`--for=jsonpath={.metadata.labels.node-role\.kubernetes\.io/control-plane}=true`,
                  String.raw`--for=jsonpath={.metadata.labels.node-role\.kubernetes\.io/etcd}=true`
                ]
          );
          return `wait ${args.filter((argument) => argument.startsWith('node/')).join(' ')}`;
        }
        if (args.includes('nodes')) return 'nodes';
        assert.ok(args.includes(node));
        if (args.includes('drain')) {
          assert.ok(args.includes('--timeout=15m'));
          assert.doesNotMatch(call, /^--(?:force|disable-eviction)(?:=|$)/m);
        }
        if (args.includes('delete')) assert.ok(args.includes('--timeout=5m'));
        return args.find((arg) => !arg.startsWith('-'));
      });
    return { outcome, steps, deleted: deleted.sort() };
  } finally {
    process.env.PATH = path;
    rmSync(directory, { recursive: true });
  }
}

const READY_STEPS = ['nodes', 'drain', 'nodes', 'delete'];

for (const [state, workers] of [
  ['missing', ''],
  ['NotReady', `${WORKER} False`]
]) {
  void test(`a worker stays in service when its ${state} replacement times out`, async (context) => {
    const { outcome, steps } = await retire(context, {
      ready: 'True',
      worker: true,
      workers,
      failing: 'wait'
    });

    assert.match(outcome, /wait refused/);
    assert.deepEqual(steps, ['nodes', `wait node/${WORKER}`]);
  });
}

void test('a worker drains only after its replacement joins and becomes Ready', async (context) => {
  const { outcome, steps } = await retire(context, {
    ready: 'True',
    worker: true,
    workers: ''
  });

  assert.equal(outcome, 'removed');
  assert.deepEqual(steps, ['nodes', `wait node/${WORKER}`, ...READY_STEPS, 'tailscale']);
});

for (const [state, servers] of [
  ['no servers', ''],
  ['only retiring servers', `${NODE} True true true\ndev-east-control-plane-4 True true true`],
  ['a NotReady survivor', `${SURVIVOR} False true true`],
  ['a Ready server without etcd', `${SURVIVOR} True true`],
  ['a Ready etcd node without the control-plane role', `${SURVIVOR} True  true`]
]) {
  void test(`retirement stops before drain when the API returns ${state}`, async (context) => {
    const { outcome, steps } = await retire(context, { ready: 'True', servers });
    assert.match(outcome, /dev-east-control-plane-3/);
    assert.deepEqual(steps, ['nodes', `wait node/${SURVIVOR}`, 'nodes']);
  });
}

void test('a NotReady server awaiting release does not block another retirement', async (context) => {
  const { outcome, steps } = await retire(context, {
    ready: 'True',
    previous: PREVIOUS.map((node) => (node.number === 4 ? { ...node, released: false } : node)),
    servers: `${SURVIVOR} True true true\ndev-east-control-plane-4 False true true`
  });

  assert.equal(outcome, 'removed');
  assert.deepEqual(steps, [...READY_STEPS, 'tailscale']);
});

void test('a missing second server stops deletion even if the outgoing node is already gone', async (context) => {
  const { outcome, steps } = await retire(context, {
    ready: 'gone',
    workers: 'dev-east-worker-6 True',
    clusters: { east: cluster(2) }
  });
  assert.match(outcome, /dev-east-control-plane-5/);
  assert.deepEqual(steps, ['nodes', 'wait node/dev-east-control-plane-5', 'nodes']);
});

void test('a server that becomes unhealthy during drain stops deletion and Tailscale cleanup', async (context) => {
  const { outcome, steps } = await retire(context, {
    ready: 'True',
    serversAfterDrain: `${SURVIVOR} Unknown true true`
  });
  assert.match(outcome, /dev-east-control-plane-3/);
  assert.deepEqual(steps, READY_STEPS.slice(0, -1));
});

void test('a ready node is drained and deleted before its devices leave the tailnet', async (context) => {
  assert.deepEqual(await retire(context, { ready: 'True' }), {
    outcome: 'removed',
    steps: [...READY_STEPS, 'tailscale'],
    deleted: ['retired', 'retired-duplicate']
  });
});

for (const ready of ['False', 'Unknown', 'gone'] as const) {
  void test(`a node that is ${ready} is deleted without a drain`, async (context) => {
    assert.deepEqual(await retire(context, { ready }), {
      outcome: 'removed',
      steps: ['nodes', 'delete', 'tailscale'],
      deleted: ['retired', 'retired-duplicate']
    });
  });
}

for (const [state, clusters] of Object.entries<Record<string, Cluster<Hardware>>>({
  empty: { east: cluster(0), west: cluster(1) },
  removed: { west: cluster(1) }
})) {
  void test(`the node and its proxy leave the tailnet without calling the ${state} cluster`, async (context) => {
    assert.deepEqual(await retire(context, { ready: 'True', clusters }), {
      outcome: 'removed',
      steps: ['tailscale'],
      deleted: ['proxy', 'retired', 'retired-duplicate']
    });
  });
}

void test('a failed node read stops retirement before drain or deletion', async (context) => {
  const { outcome, steps } = await retire(context, { ready: 'True', failing: 'nodes' });

  assert.match(outcome, /nodes refused/);
  assert.deepEqual(steps, ['nodes']);
});

void test('a failing drain fails with the node still registered', async (context) => {
  const { outcome, steps } = await retire(context, { ready: 'True', failing: 'drain' });

  assert.match(outcome, /drain refused/);
  assert.deepEqual(steps, ['nodes', 'drain']);
});

for (const afterDelete of ['present', 'gone', 'unreachable'] as const) {
  void test(`a delete fails and the node is ${afterDelete}`, async (context) => {
    const { outcome, steps } = await retire(context, {
      ready: 'True',
      failing: 'delete',
      afterDelete
    });

    assert.deepEqual(steps, [
      ...READY_STEPS,
      'get',
      ...(afterDelete === 'gone' ? ['tailscale'] : [])
    ]);
    if (afterDelete === 'gone') assert.equal(outcome, 'removed');
    else assert.match(outcome, afterDelete === 'present' ? /delete refused/ : /get refused/);
  });
}

function stubTailscale(
  context: TestContext,
  calls: string,
  { token = 200, list = 200, deletion = 200 } = {}
) {
  const deleted: string[] = [];
  const operatorTags = ['tag:k8s-operator', 'tag:k8s', 'tag:dev'];
  context.mock.method(
    globalThis,
    'fetch',
    (url: string, { method = 'GET', body }: RequestInit = {}) => {
      if (url.endsWith('/oauth/token')) {
        assert.ok(body instanceof URLSearchParams);
        assert.equal(body.get('client_id'), 'id');
        assert.equal(body.get('client_secret'), 'secret');
        appendFileSync(calls, 'tailscale\n\n');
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
    }
  );
  return deleted;
}

void test("emptying the last cluster deletes the stage's service proxies", async (context) => {
  assert.deepEqual(await retire(context, { ready: 'True', clusters: { east: cluster(0) } }), {
    outcome: 'removed',
    steps: ['tailscale'],
    deleted: ['argocd', 'grafana', 'proxy', 'retired', 'retired-duplicate', 'west']
  });
});

void test('a device already deleted by another hook succeeds', async (context) => {
  const { outcome, deleted } = await retire(context, {
    ready: 'True',
    clusters: {},
    tailscale: { deletion: 404 }
  });

  assert.equal(outcome, 'removed');
  assert.ok(deleted.includes('proxy'));
});

for (const [failure, message] of [
  [{ token: 401 }, /Tailscale OAuth token exchange failed: 401/],
  [{ list: 404 }, /Listing Tailscale devices failed: 404/],
  [{ deletion: 500 }, /Deleting Tailscale device dev-east-control-plane-2 failed: 500/]
] as const) {
  void test(`Tailscale failure: ${message.source}`, async (context) => {
    const { outcome, steps } = await retire(context, { ready: 'True', tailscale: failure });

    assert.deepEqual(steps, [...READY_STEPS, 'tailscale']);
    assert.match(outcome, message);
  });
}
