import assert from 'node:assert/strict';
import test from 'node:test';
import { isDeepStrictEqual } from 'node:util';
import {
  planCluster,
  type Cluster,
  type Hardware,
  type PreviousNode,
  type Site
} from './cluster.ts';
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
    cluster: { network, pools } as Cluster<Hardware>,
    previous
  });
}

function checkpoint(
  nodes: ReturnType<typeof plan>,
  network: Previous['network'] = NETWORK
): Previous[] {
  return nodes.map(({ name, number, role, machine, site, retiring }) => ({
    name,
    number,
    role,
    machine,
    site,
    network,
    provisioned: true,
    released: retiring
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

void test('tailnet peers exclude self and use hostnames in numeric order across providers', () => {
  const machine = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
  const previous: Previous[] = [12, 3].map((number) => ({
    name: `cluster-server-${number}`,
    number,
    role: 'control-plane',
    machine,
    network: 'tailnet',
    provisioned: true,
    released: false
  }));
  const nodes = plan(
    {
      server: { role: 'control-plane', machines: [{ machine, count: 2 }] },
      worker: {
        role: 'worker',
        machines: [
          { machine, count: 1 },
          { machine: { provider: 'other' }, count: 1 }
        ]
      }
    },
    previous,
    'tailnet'
  );

  assert.ok(nodes.every((node) => node.privateIp === undefined && !node.initialize));
  const peers = ['dev-cluster-server-3', 'dev-cluster-server-12'];
  assert.deepEqual(
    nodes.map(({ number, machine, servers }) => [number, machine.provider, servers]),
    [
      [2, 'other', peers],
      [3, 'ovh', [peers[1]]],
      [4, 'ovh', peers],
      [12, 'ovh', [peers[0]]]
    ]
  );
});

const ROUTED = { cidr: '10.64.0.0/12' };
const EAST = { ...NETWORK, cidr: '10.64.0.0/16' };
const WEST = { ...NETWORK, cidr: '10.65.0.0/16', vlan: 12 };
const OTHER = { provider: 'other', cidr: '10.66.16.0/20' };

function routedServers(...sites: Site[]) {
  return {
    role: 'control-plane' as const,
    machines: sites.map((site) => ({
      machine: site.provider === 'ovh' ? SMALL : { provider: site.provider },
      site,
      count: 1
    }))
  };
}

void test('routed peers use hostnames across linked, unlinked and shared sites', () => {
  const east = { ...EAST, links: [{ cidr: OTHER.cidr, via: '10.64.0.1' }] };
  const other = { ...OTHER, links: [{ cidr: EAST.cidr, via: '10.66.16.1' }] };
  const pools = {
    server: routedServers(east, other, WEST),
    worker: { role: 'worker' as const, machines: [{ machine: LARGE, site: east, count: 1 }] }
  };
  const nodes = plan(pools, [], ROUTED);
  assert.deepEqual(
    nodes.map((node) => node.site),
    [other, east, WEST, east]
  );
  assert.ok(nodes.every((node) => node.privateIp === undefined));
  assert.deepEqual(nodes[1].servers, ['dev-cluster-server-2', 'dev-cluster-server-4']);
  assert.deepEqual(nodes[3].servers, [
    'dev-cluster-server-2',
    'dev-cluster-server-3',
    'dev-cluster-server-4'
  ]);
  assert.deepEqual(plan({ ...pools, server: routedServers(WEST, other, east) }, [], ROUTED), nodes);
});

void test('moving a row reserves the original site through retirement and release', () => {
  const original = plan({ server: routedServers(EAST) }, [], ROUTED);
  const previous = checkpoint(original, ROUTED);
  const pools = { server: routedServers(WEST) };
  const replacing = plan(pools, previous, ROUTED);
  assert.deepEqual(
    replacing.map(({ number, site, retiring }) => [number, site, retiring]),
    [
      [2, EAST, true],
      [3, WEST, false]
    ]
  );
  const released = checkpoint(replacing, ROUTED);
  const [remaining] = plan(pools, released, ROUTED);
  assert.deepEqual(remaining.servers, ['dev-cluster-server-2']);
  const conflicting = { ...EAST, vlan: 13 };
  assert.throws(
    () => plan({ server: routedServers(conflicting) }, released, ROUTED),
    /Conflicting sites/
  );
  assert.throws(
    () => plan({ server: routedServers({ ...EAST, cidr: '10.64.16.0/20' }) }, previous, ROUTED),
    /overlaps/
  );
});

void test('routed networks require a matching site per row and legacy modes reject sites', () => {
  assert.throws(() => plan({ server: servers(1) }, [], ROUTED), /requires a site from ovh/);
  const server = {
    role: 'control-plane' as const,
    machines: [{ machine: SMALL, site: OTHER, count: 1 }]
  };
  assert.throws(() => plan({ server }, [], ROUTED), /requires a site from ovh/);
  const standalone = { ...NETWORK, links: [{ cidr: WEST.cidr, via: '10.0.0.1' }] };
  assert.throws(
    () => plan({ server: servers(1) }, [], standalone),
    /links require a routed network/
  );
  for (const network of [NETWORK, 'tailnet'] as const) {
    assert.throws(
      () => plan({ server: routedServers(EAST) }, [], network),
      /requires a routed network/
    );
  }
});

void test('routed networks and site allocations must be aligned, private, disjoint and contained', () => {
  for (const cidr of [
    '10.65.0.0/12',
    '172.0.0.0/11',
    '192.168.0.0/15',
    '10.64.0.0/33',
    '10.64.0.0/12/12'
  ]) {
    assert.throws(() => plan({}, [], { cidr }), /private IPv4 network/);
  }
  for (const cidr of ['10.40.0.0/13', '10.43.2.0/24']) {
    assert.throws(() => plan({}, [], { cidr }), /overlaps the K3s/);
  }
  const withSite = (site: Site) => plan({ server: routedServers(EAST, site) }, [], ROUTED);
  assert.throws(() => withSite({ ...OTHER, cidr: '10.80.0.0/16' }), /inside/);
  assert.throws(() => withSite({ ...OTHER, cidr: '10.66.17.0/20' }), /aligned/);
  assert.throws(() => withSite({ ...OTHER, cidr: '10.64.16.0/20' }), /overlaps/);
  assert.throws(() => withSite({ ...OTHER, cidr: EAST.cidr }), /Conflicting sites/);
});

void test('links need a local gateway, a distinct allocation and a return route when both sites are in use', () => {
  const link = { cidr: WEST.cidr, via: '10.64.0.1' };
  const linked = (links: (typeof link)[], count = 0) =>
    plan(
      {
        server: routedServers({ ...EAST, links }),
        worker: { role: 'worker', machines: [{ machine: SMALL, site: WEST, count }] }
      },
      [],
      ROUTED
    );
  assert.equal(linked([link]).length, 1);
  assert.throws(() => linked([link], 1), /return link/);
  for (const via of ['10.64.0.0', '10.64.255.255', '10.65.0.1', '10.64.0.300']) {
    assert.throws(() => linked([{ ...link, via }]), /Gateway/);
  }
  assert.throws(() => linked([link, link]), /Duplicate route/);
  assert.throws(() => linked([{ ...link, cidr: EAST.cidr }]), /Duplicate route/);
  assert.throws(() => linked([{ ...link, cidr: '10.65.0.0/24' }]), /overlaps/);
  assert.throws(() => linked([{ ...link, cidr: '10.80.0.0/16' }]), /inside/);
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
  assert.ok(next.every((node) => !node.retiring && !node.initialize));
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

  const replacement = plan({ replacement: servers(1) }, previous);
  assert.deepEqual(
    replacement.filter((node) => node.initialize).map((node) => node.name),
    ['cluster-replacement-5']
  );
  assert.deepEqual(replacement.at(-1)?.servers, []);

  previous[1].provisioned = true;
  const shrinking = plan({ server: servers(1) }, previous);
  assert.ok(shrinking.every((node) => !node.initialize));
  assert.deepEqual(shrinking[0].servers, ['10.0.1.3']);
  assert.ok(shrinking[0].retiring);
  assert.ok(!shrinking[1].retiring);
  assert.deepEqual(shrinking[1].servers, []);
});

void test('released tailnet servers are last-choice join peers only while provisioned', () => {
  const machine = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
  const previous: Previous[] = [12, 9, 11, 3, 5, 2].map((number) => ({
    name: `cluster-pool-${number}`,
    number,
    role: number === 5 ? 'worker' : 'control-plane',
    machine,
    network: 'tailnet',
    provisioned: number !== 9,
    released: number !== 12 && number !== 3
  }));
  const nodes = plan(
    {
      pool: { role: 'control-plane', machines: [{ machine, count: 2 }] },
      worker: workers(1, machine)
    },
    previous,
    'tailnet'
  );
  assert.deepEqual(
    nodes.map((node) => node.number),
    [3, 4, 12]
  );
  assert.deepEqual(nodes[1].servers, [
    'dev-cluster-pool-3',
    'dev-cluster-pool-12',
    'dev-cluster-pool-2',
    'dev-cluster-pool-11'
  ]);
});

void test('a failed server replacement can retry or roll back through the released server', () => {
  const original = { server: servers(1) };
  const replacement = {
    server: { role: 'control-plane' as const, machines: [{ machine: LARGE, count: 1 }] }
  };
  const pending = checkpoint(plan(replacement, checkpoint(plan(original))));
  const retry = plan(replacement, pending);
  assert.deepEqual(
    retry.map(({ number, initialize, servers }) => [number, initialize, servers]),
    [[3, false, ['10.0.1.2']]]
  );
  const rollback = plan(original, pending);
  assert.deepEqual(
    rollback.map(({ number, retiring, initialize, servers }) => [
      number,
      retiring,
      initialize,
      servers
    ]),
    [
      [3, true, false, ['10.0.1.4', '10.0.1.2']],
      [4, false, false, ['10.0.1.3', '10.0.1.2']]
    ]
  );

  pending[1].provisioned = false;
  assert.deepEqual(plan(replacement, pending), retry);
  assert.deepEqual(plan(original, pending)[1].servers, ['10.0.1.2']);
  assert.deepEqual(plan(replacement, checkpoint(retry)), [{ ...retry[0], servers: [] }]);
});

void test('cancelling failed growth into a lower slot keeps the existing worker', () => {
  const pools = { server: servers(1), worker: workers(1) };
  const initial = plan({ ...pools, cache: workers(1) });
  const retiring = plan(pools, checkpoint(initial));
  const current = plan(pools, checkpoint(retiring));
  const growing = checkpoint(plan({ ...pools, worker: workers(2) }, checkpoint(current)));
  growing[1].provisioned = false;

  const rollback = plan(pools, growing.toReversed());
  assert.deepEqual(
    rollback.map(({ name, retiring }) => [name, retiring]),
    [
      ['cluster-server-2', false],
      ['cluster-worker-3', true],
      ['cluster-worker-4', false]
    ]
  );
});

void test('changing a role or machine retires the old assignment in place before freeing its slot', () => {
  const original = { server: servers(1), cache: workers(1), database: workers(1) };
  const changed = { server: servers(1), cache: servers(1), database: workers(1, LARGE) };
  const retiring = plan(changed, checkpoint(plan(original)));
  assert.deepEqual(
    retiring.map(({ name, role, machine, retiring }) => [name, role, machine, retiring]),
    [
      ['cluster-server-2', 'control-plane', SMALL, false],
      ['cluster-cache-3', 'worker', SMALL, true],
      ['cluster-database-4', 'worker', SMALL, true],
      ['cluster-cache-5', 'control-plane', SMALL, false],
      ['cluster-database-6', 'worker', LARGE, false]
    ]
  );
  const interrupted = checkpoint(retiring).map((node) => ({ ...node, released: false }));
  assert.deepEqual(plan(changed, interrupted), retiring);

  const deleting = plan(original, checkpoint(retiring));
  assert.deepEqual(
    deleting.map((node) => node.name),
    [
      'cluster-server-2',
      'cluster-cache-5',
      'cluster-database-6',
      'cluster-cache-7',
      'cluster-database-8'
    ]
  );
  const growing = plan({ ...original, cache: workers(2) }, checkpoint(deleting));
  assert.deepEqual(
    growing.map((node) => node.name),
    ['cluster-server-2', 'cluster-cache-3', 'cluster-cache-7', 'cluster-database-8']
  );
});

void test('repeated mixed scale changes preserve the lowest matches and reserve every pending deletion', () => {
  let previous: Previous[] = [];
  for (const small of [3, 1, 0, 2]) {
    for (const large of [0, 3, 1, 2]) {
      const machines = [
        { machine: SMALL, count: small },
        { machine: LARGE, count: large }
      ];
      const nodes = plan(
        { server: servers(1), database: { role: 'worker', machines } },
        previous.toReversed()
      );
      const reserved = new Set(previous.map((node) => node.number));
      const additions = nodes.filter((node) => !reserved.has(node.number));
      let next = 2;
      for (const node of additions) {
        while (reserved.has(next)) next++;
        assert.equal(node.number, next++);
      }
      const numbers = new Set(nodes.map((node) => node.number));
      assert.equal(numbers.size, nodes.length);
      for (const node of previous) {
        assert.equal(numbers.has(node.number), !node.released);
      }
      for (const { machine, count } of machines) {
        const matches = previous.filter(
          (node) =>
            !node.released && node.role === 'worker' && isDeepStrictEqual(node.machine, machine)
        );
        const active = nodes.filter(
          (node) =>
            !node.retiring && node.role === 'worker' && isDeepStrictEqual(node.machine, machine)
        );
        assert.equal(active.length, count);
        for (const [index, match] of matches.entries()) {
          const node = nodes.find((node) => node.number === match.number);
          assert.deepEqual(node?.machine, machine);
          assert.equal(node?.retiring, index >= count);
        }
      }
      previous = checkpoint(nodes);
    }
  }
});

void test('scaling to zero retires the last server before a fresh cluster can reuse its number', () => {
  const empty = { server: servers(0), worker: workers(0) };
  assert.deepEqual(plan(empty), []);
  const single = { server: servers(1) };
  const fresh = plan(single);
  assert.equal(fresh[0].initialize, true);
  assert.deepEqual(fresh[0].servers, []);
  const retiring = plan(empty, checkpoint(fresh));
  assert.deepEqual(retiring, [{ ...fresh[0], initialize: false, retiring: true }]);
  const pending = checkpoint(retiring);
  assert.throws(() => plan(single, pending), /Finish removing.*before.*new cluster/);
  const deleted = plan(empty, pending);
  assert.deepEqual(deleted, []);
  assert.deepEqual(plan(single, checkpoint(deleted)), fresh);
});

void test('a full cluster cannot swap into a retiring or released slot', () => {
  const full = { server: servers(1), worker: workers(97) };
  const nodes = plan(full);
  assert.deepEqual(
    nodes.map((node) => node.number),
    Array.from({ length: 98 }, (_, index) => index + 2)
  );
  const previous = checkpoint(nodes);
  const replacement = { server: servers(1), worker: workers(96), cache: workers(1) };
  assert.throws(() => plan(replacement, previous), /at capacity.*Finish removing nodes/);
  const shrinking = plan({ server: servers(1), worker: workers(96) }, previous);
  assert.throws(
    () => plan(replacement, checkpoint(shrinking)),
    /at capacity.*Finish removing nodes/
  );
  const deleted = plan({ server: servers(1), worker: workers(96) }, checkpoint(shrinking));
  assert.equal(plan(replacement, checkpoint(deleted)).at(-1)?.name, 'cluster-cache-99');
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
    () => plan({}, [server, { ...worker, number: 2, name: 'cluster-worker-2' }]),
    /2 is used twice/
  );
});

const refusals: [string, () => unknown, RegExp][] = [
  [
    'two copies of a physical machine',
    () =>
      plan({
        server: servers(1),
        worker: workers(2, ovh.metal({ serviceName: 'ns1.example.com' }))
      }),
    /count at most 1/
  ],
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
    () => plan({}, checkpoint(plan({ server: servers(1) })), 'tailnet'),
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
