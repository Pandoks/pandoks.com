import assert from 'node:assert/strict';
import test from 'node:test';
import { planCluster, type Cluster, type Hardware, type PreviousNode } from './cluster.ts';
import * as ovh from './ovh.ts';

const SMALL = ovh.vm({ flavor: 'd2-4' });
const LARGE = ovh.vm({ flavor: 'b2-7' });
const NETWORK = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' });

type Previous = PreviousNode<Hardware['machine']>;

function plan(
  pools: Cluster<Hardware>['pools'],
  previous: Previous[] = [],
  network: Cluster<Hardware>['network'] = NETWORK
) {
  return planCluster<Hardware>({
    stage: 'dev',
    name: 'cluster',
    cluster: { network, pools },
    previous
  });
}

function checkpoint(nodes: ReturnType<typeof plan>): Previous[] {
  return nodes.map(({ name, number, role, machine }) => ({
    name,
    number,
    role,
    machine,
    network: NETWORK,
    provisioned: true
  }));
}

const servers = (count: number) => ({
  role: 'control-plane' as const,
  machines: [{ machine: SMALL, count }]
});

const workers = (count: number, machine: Hardware['machine'] = SMALL) => ({
  role: 'worker' as const,
  machines: [{ machine, count }]
});

void test('a fresh cluster bootstraps one server and assigns addresses and peers by number', () => {
  const nodes = plan(
    {
      database: {
        ...workers(1),
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule']
      },
      'control-plane': servers(2)
    },
    [],
    { ...NETWORK, cidr: '10.7.0.0/16' }
  );

  assert.deepEqual(
    nodes.map(({ name, hostname, privateIp, initialize, servers }) => [
      name,
      hostname,
      privateIp,
      initialize,
      servers
    ]),
    [
      ['cluster-control-plane-2', 'dev-cluster-control-plane-2', '10.7.1.2', true, ['10.7.1.3']],
      ['cluster-control-plane-3', 'dev-cluster-control-plane-3', '10.7.1.3', false, ['10.7.1.2']],
      ['cluster-database-4', 'dev-cluster-database-4', '10.7.1.4', false, ['10.7.1.2', '10.7.1.3']]
    ]
  );
  assert.deepEqual(nodes[2].labels, { role: 'db' });
  assert.deepEqual(nodes[2].taints, ['role=db:NoSchedule']);
});

void test('sparse assignments survive reordered pools, rows, checkpoint keys and label changes', () => {
  const database = {
    role: 'worker' as const,
    machines: [
      { machine: SMALL, count: 1 },
      { machine: LARGE, count: 1 }
    ]
  };
  const pools = { database, server: servers(1), cache: workers(1) };
  const reordered = {
    cache: workers(1),
    server: servers(1),
    database: { ...database, machines: database.machines.toReversed() }
  };
  const fresh = plan(pools);
  assert.deepEqual(plan(reordered), fresh);
  assert.deepEqual(
    fresh.map(({ name, machine }) => [name, machine]),
    [
      ['cluster-server-2', SMALL],
      ['cluster-cache-3', SMALL],
      ['cluster-database-4', LARGE],
      ['cluster-database-5', SMALL]
    ]
  );

  const previous = checkpoint(fresh).map((node, index) => {
    const number = [10, 41, 33, 20][index];
    return {
      ...node,
      name: node.name.replace(/\d+$/, String(number)),
      number,
      machine: { flavor: index === 2 ? 'b2-7' : 'd2-4', kind: 'vm', provider: 'ovh' }
    };
  });
  const updated = { ...reordered, database: { ...reordered.database, labels: { role: 'sql' } } };
  const next = plan(updated, previous.toReversed());
  assert.deepEqual(
    next.map(({ name, machine, labels }) => [name, machine, labels]),
    [
      ['cluster-server-10', SMALL, {}],
      ['cluster-database-20', SMALL, { role: 'sql' }],
      ['cluster-database-33', LARGE, { role: 'sql' }],
      ['cluster-cache-41', SMALL, {}]
    ]
  );
  assert.ok(next.every((node) => !node.initialize));
  assert.deepEqual(plan(updated, checkpoint(next)), next);
});

void test('partial creation retries bootstrap only while no server exists', () => {
  const pools = { server: servers(2), worker: workers(1) };
  const previous = checkpoint(plan(pools));
  previous[0].provisioned = false;
  previous[1].provisioned = false;
  assert.deepEqual(
    plan(pools, previous)
      .filter((node) => node.initialize)
      .map((node) => node.number),
    [2]
  );

  previous[1].provisioned = true;
  assert.ok(plan(pools, previous).every((node) => !node.initialize));
});

void test('new servers and workers take the lowest vacant numbers without moving existing nodes', () => {
  const pools = { server: servers(2), worker: workers(2) };
  const previous = checkpoint(plan(pools)).map((node, index) => {
    const number = [12, 3, 5, 20][index];
    return { ...node, name: node.name.replace(/\d+$/, String(number)), number };
  });
  const nodes = plan({ server: servers(3), worker: workers(4) }, previous);
  assert.deepEqual(
    nodes.map(({ name }) => name),
    [
      'cluster-server-2',
      'cluster-server-3',
      'cluster-worker-4',
      'cluster-worker-5',
      'cluster-worker-6',
      'cluster-server-12',
      'cluster-worker-20'
    ]
  );
  assert.ok(nodes.every((node) => !node.initialize));
  assert.deepEqual(nodes[2].servers, ['10.0.1.2', '10.0.1.3', '10.0.1.12']);
});

void test('every number from 2 through 99 fits in a single cluster', () => {
  const nodes = plan({ server: servers(1), worker: workers(97) });
  assert.deepEqual(
    nodes.map((node) => node.number),
    Array.from({ length: 98 }, (_, index) => index + 2)
  );
});

for (const count of [-1, 0.5, NaN, Infinity, -Infinity, 99, Number.MAX_SAFE_INTEGER + 1]) {
  void test(`planning refuses count ${count}`, () => {
    assert.throws(
      () => plan({ server: servers(count) }),
      Number.isInteger(count) && count > 98 ? /capacity of 98 nodes/ : /non-negative whole number/
    );
  });
}

for (const number of [1, 100, 10.5]) {
  void test(`planning refuses stored node number ${number}`, () => {
    const [server] = checkpoint(plan({ server: servers(1) }));
    assert.throws(
      () => plan({}, [{ ...server, number, name: `cluster-server-${number}` }]),
      /from 2 to 99/
    );
  });
}

void test('two pools cannot own the same stored number', () => {
  const [server, worker] = checkpoint(plan({ server: servers(1), worker: workers(1) }));
  assert.throws(
    () =>
      plan({ server: servers(1), worker: workers(1) }, [
        server,
        { ...worker, number: 2, name: 'cluster-worker-2' }
      ]),
    /2 is used twice/
  );
});

const refusals: [string, () => unknown, RegExp][] = [
  [
    'combined counts above capacity',
    () => plan({ server: servers(1), worker: workers(98) }),
    /capacity of 98 nodes/
  ],
  [
    'duplicate machine rows',
    () =>
      plan({
        server: servers(1),
        worker: {
          role: 'worker',
          machines: [
            { machine: SMALL, count: 1 },
            { machine: { ...SMALL }, count: 1 }
          ]
        }
      }),
    /Duplicate machine row/
  ],
  ['a name that is not a hostname', () => plan({ control_plane: servers(1) }), /lowercase words/],
  [
    'workers with no control-plane node',
    () => plan({ server: servers(0), worker: workers(1) }),
    /no control-plane node/
  ],
  [
    'a cluster name of more than one word',
    () =>
      planCluster({
        stage: 'dev',
        name: 'us-east',
        previous: [],
        cluster: { network: NETWORK, pools: { server: servers(1) } }
      }),
    /us-east must be one word/
  ],
  [
    'a machine from another provider than the network',
    () => plan({ server: servers(1), worker: workers(1, { provider: 'other' }) }),
    /other hardware on the ovh network/
  ],
  [
    'a network changed under existing slots',
    () =>
      plan(
        {},
        checkpoint(plan({ server: servers(1) })),
        ovh.vrack({ cidr: NETWORK.cidr, vlan: 12, region: NETWORK.region })
      ),
    /Cannot change .*network/
  ],
  ...['10.42.0.0/16', '10.43.0.0/16'].map((cidr): [string, () => unknown, RegExp] => [
    `a network overlapping K3s at ${cidr}`,
    () => plan({}, [], { ...NETWORK, cidr }),
    /overlaps/
  ])
];

for (const [name, planInvalid, message] of refusals) {
  void test(`planning refuses ${name}`, () => {
    assert.throws(planInvalid, message);
  });
}

for (const cidr of [
  '10.0.1.0/24',
  '10.256.0.0/16',
  '203.0.0.0/16',
  '172.15.0.0/16',
  '172.32.0.0/16'
]) {
  void test(`planning refuses ${cidr} outside private IPv4 /16 networks`, () => {
    assert.throws(() => plan({}, [], { ...NETWORK, cidr }), /private IPv4 network/);
  });
}
