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
import type { Cluster, Hardware } from './cluster.ts';
import { retireNode } from './retire.ts';

const NODE = 'dev-east-control-plane-2';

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

async function retire(
  context: TestContext,
  {
    ready,
    tailscale,
    clusters = { east: cluster([10]) },
    volumes = '',
    volumesAfterCordon = '',
    volumesAfterDrain = '',
    failing = 'nothing',
    afterDelete = 'present'
  }: {
    tailscale?: { token?: number; list?: number; deletion?: number };
    ready: 'True' | 'False' | 'Unknown' | 'gone';
    clusters?: Record<string, Cluster<Hardware>>;
    volumes?: string;
    volumesAfterCordon?: string;
    volumesAfterDrain?: string;
    failing?: 'get' | 'patch' | 'persistentvolumes' | 'drain' | 'delete' | 'nothing';
    afterDelete?: 'present' | 'gone' | 'unreachable';
  }
) {
  const directory = mkdtempSync(join(tmpdir(), 'kubectl-'));
  const path = process.env.PATH;
  try {
    writeFileSync(
      join(directory, 'kubectl'),
      `#!/bin/sh
printf '%s\\n' "$@" '' >> "${directory}/calls"
case " $* " in
  *" ${failing} "*) > "${directory}/failed"; echo "${failing} refused" >&2; exit 1 ;;
  *" patch "*) > "${directory}/cordoned"; exit 0 ;;
  *" drain "*) > "${directory}/drained"; exit 0 ;;
  *" persistentvolumes "*)
    if [ -f "${directory}/drained" ]; then
      printf '%s' '${volumesAfterDrain}'
    elif [ -f "${directory}/cordoned" ]; then
      printf '%s' '${volumesAfterCordon}'
    else
      printf '%s' '${volumes}'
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
      name: 'east-control-plane-2',
      clientId: pulumi.secret('id'),
      clientSecret: pulumi.secret('secret'),
      clusters,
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
        if (args.includes('persistentvolumes')) {
          assert.deepEqual(args.slice(3), [
            'get',
            'persistentvolumes',
            String.raw`--output=jsonpath={.items[?(@.metadata.annotations.local\.path\.provisioner/selected-node=="${NODE}")].metadata.name}`
          ]);
          return 'volumes';
        }

        assert.ok(args.includes(NODE));
        if (args.includes('patch')) {
          const patch = args.find((arg) => arg.startsWith('--patch='));
          assert.ok(patch);
          assert.deepEqual(JSON.parse(patch.slice('--patch='.length)), {
            spec: { unschedulable: true }
          });
        }
        return args.find((arg) => !arg.startsWith('-'));
      });
    return { outcome, steps, deleted: deleted.sort() };
  } finally {
    process.env.PATH = path;
    rmSync(directory, { recursive: true });
  }
}

const READY_STEPS = ['get', 'volumes', 'patch', 'volumes', 'drain', 'volumes', 'delete'];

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
      steps: ['get', 'volumes', 'delete', 'tailscale'],
      deleted: ['retired', 'retired-duplicate']
    });
  });
}

for (const ready of ['True', 'False', 'Unknown', 'gone'] as const) {
  void test(`retirement stops while local-path volumes point to a node that is ${ready}`, async (context) => {
    const { outcome, steps } = await retire(context, {
      ready,
      volumes: 'pvc-database pvc-replica'
    });

    assert.match(outcome, /dev-east-control-plane-2 .*pvc-database pvc-replica/);
    assert.deepEqual(steps, ['get', 'volumes']);
  });
}

void test('a local-path volume found after cordon stops the drain and deletion', async (context) => {
  const { outcome, steps } = await retire(context, {
    ready: 'True',
    volumesAfterCordon: 'pvc-late'
  });

  assert.match(outcome, /dev-east-control-plane-2 .*pvc-late/);
  assert.deepEqual(steps, ['get', 'volumes', 'patch', 'volumes']);
});

void test('a local-path volume bound during the drain stops node deletion', async (context) => {
  const { outcome, steps } = await retire(context, {
    ready: 'True',
    volumesAfterDrain: 'pvc-late'
  });

  assert.match(outcome, /dev-east-control-plane-2 .*pvc-late/);
  assert.deepEqual(steps, ['get', 'volumes', 'patch', 'volumes', 'drain', 'volumes']);
});

for (const [state, clusters] of Object.entries<Record<string, Cluster<Hardware>>>({
  empty: { east: cluster([]), west: cluster([11]) },
  removed: { west: cluster([11]) }
})) {
  void test(`the node and its proxy leave the tailnet without calling the ${state} cluster`, async (context) => {
    assert.deepEqual(await retire(context, { ready: 'True', clusters }), {
      outcome: 'removed',
      steps: ['tailscale'],
      deleted: ['proxy', 'retired', 'retired-duplicate']
    });
  });
}

for (const [failing, steps] of [
  ['get', ['get']],
  ['persistentvolumes', ['get', 'volumes']],
  ['patch', ['get', 'volumes', 'patch']]
] as const) {
  void test(`a failing ${failing} fails before anything is drained or deleted`, async (context) => {
    const retirement = await retire(context, { ready: 'True', failing });

    assert.match(retirement.outcome, new RegExp(`${failing} refused`));
    assert.deepEqual(retirement.steps, steps);
  });
}

void test('a failing drain fails with the node still registered', async (context) => {
  const { outcome, steps } = await retire(context, { ready: 'True', failing: 'drain' });

  assert.match(outcome, /drain refused/);
  assert.deepEqual(steps, ['get', 'volumes', 'patch', 'volumes', 'drain']);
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
  assert.deepEqual(await retire(context, { ready: 'True', clusters: { east: cluster([]) } }), {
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
