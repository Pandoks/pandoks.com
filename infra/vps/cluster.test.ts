import assert from 'node:assert/strict';
import test from 'node:test';
import { planCluster, type Cluster, type Hardware } from './cluster.ts';
import * as ovh from './ovh.ts';

const SMALL = ovh.vm({ flavor: 'd2-4' });
const LARGE = ovh.vm({ flavor: 'b2-7' });
const NETWORK = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' });

function plan(
  cluster: Omit<Cluster<Hardware>, 'network'> & { network?: Cluster<Hardware>['network'] }
) {
  return planCluster({ stage: 'dev', name: 'cluster', cluster: { network: NETWORK, ...cluster } });
}

const servers = (octetIds: number[]) => ({
  role: 'control-plane' as const,
  machines: [{ machine: SMALL, octetIds }]
});

const workers = (octetIds: number[]) => ({
  role: 'worker' as const,
  machines: [{ machine: SMALL, octetIds }]
});

void test('a node takes its name, address and join list from its number', () => {
  const nodes = plan({
    network: ovh.vrack({ cidr: '10.7.0.0/16', vlan: 11, region: 'US-EAST-VA-1' }),
    pools: {
      'control-plane': servers([10, 11]),
      database: {
        role: 'worker',
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule'],
        machines: [
          { machine: SMALL, octetIds: [30] },
          { machine: LARGE, octetIds: [41] }
        ]
      }
    }
  });

  assert.deepEqual(
    nodes.map(({ name, hostname, privateIp, servers }) => ({ name, hostname, privateIp, servers })),
    [
      {
        name: 'cluster-control-plane-10',
        hostname: 'dev-cluster-control-plane-10',
        privateIp: '10.7.1.10',
        servers: ['10.7.1.11']
      },
      {
        name: 'cluster-control-plane-11',
        hostname: 'dev-cluster-control-plane-11',
        privateIp: '10.7.1.11',
        servers: ['10.7.1.10']
      },
      {
        name: 'cluster-database-30',
        hostname: 'dev-cluster-database-30',
        privateIp: '10.7.1.30',
        servers: ['10.7.1.10', '10.7.1.11']
      },
      {
        name: 'cluster-database-41',
        hostname: 'dev-cluster-database-41',
        privateIp: '10.7.1.41',
        servers: ['10.7.1.10', '10.7.1.11']
      }
    ]
  );
  assert.deepEqual(
    nodes.map(({ machine }) => machine),
    [SMALL, SMALL, SMALL, LARGE]
  );
  assert.deepEqual(nodes[3].labels, { role: 'db' });
  assert.deepEqual(nodes[3].taints, ['role=db:NoSchedule']);
  assert.ok(nodes.every((node) => !node.initialize));
});

void test('tailnet peers use hostnames in server number order and exclude the node itself', () => {
  const machine = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
  const nodes = plan({
    network: 'tailnet',
    pools: {
      server: { role: 'control-plane', machines: [{ machine, octetIds: [12, 10] }] },
      worker: {
        role: 'worker',
        machines: [
          { machine, octetIds: [20] },
          { machine: { provider: 'other' }, octetIds: [21] }
        ]
      }
    }
  });

  assert.ok(nodes.every((node) => node.privateIp === undefined));
  assert.deepEqual(
    nodes.map((node) => node.servers),
    [
      ['dev-cluster-server-10'],
      ['dev-cluster-server-12'],
      ['dev-cluster-server-10', 'dev-cluster-server-12'],
      ['dev-cluster-server-10', 'dev-cluster-server-12']
    ]
  );
});

void test('pool order, row order and other nodes never change a node', () => {
  const [, before] = plan({
    pools: {
      'control-plane': servers([10, 11]),
      worker: workers([20, 22, 21])
    }
  }).filter((node) => node.role === 'worker');
  const [after] = plan({
    pools: {
      worker: {
        role: 'worker',
        machines: [
          { machine: LARGE, octetIds: [35] },
          { machine: SMALL, octetIds: [22] }
        ]
      },
      'control-plane': servers([11, 10])
    }
  }).filter((node) => node.name === 'cluster-worker-22');

  assert.deepEqual(after, before);
});

void test('only the node that initialize names starts the cluster', () => {
  const nodes = plan({
    initialize: 10,
    pools: {
      'control-plane': servers([10]),
      worker: workers([20])
    }
  });

  assert.deepEqual(
    nodes.map(({ name, initialize, servers }) => ({ name, initialize, servers })),
    [
      { name: 'cluster-control-plane-10', initialize: true, servers: [] },
      { name: 'cluster-worker-20', initialize: false, servers: ['10.0.1.10'] }
    ]
  );
});

const refusals: [string, () => unknown, RegExp][] = [
  ['a number below 2', () => plan({ pools: { server: servers([1]) } }), /from 2 to 99/],
  ['a number above 99', () => plan({ pools: { server: servers([100]) } }), /from 2 to 99/],
  ['a fractional number', () => plan({ pools: { server: servers([10.5]) } }), /from 2 to 99/],
  [
    'a number used by two pools',
    () => plan({ pools: { server: servers([10]), worker: workers([10]) } }),
    /10 is used twice/
  ],
  [
    'a name that is not a hostname',
    () => plan({ pools: { control_plane: servers([10]) } }),
    /lowercase words/
  ],
  [
    'workers with no control-plane node',
    () => plan({ pools: { worker: workers([20]) } }),
    /no control-plane node/
  ],
  [
    'initialize on an empty cluster',
    () => plan({ initialize: 10, pools: { server: servers([]) } }),
    /only control-plane node/
  ],
  [
    'initialize naming a node that does not exist',
    () => plan({ initialize: 11, pools: { server: servers([10]) } }),
    /only control-plane node/
  ],
  [
    'initialize naming a worker',
    () => plan({ initialize: 20, pools: { server: servers([10]), worker: workers([20]) } }),
    /only control-plane node/
  ],
  [
    'initialize beside a second control-plane node',
    () => plan({ initialize: 10, pools: { server: servers([10, 11]) } }),
    /only control-plane node/
  ],
  [
    'a retiring number that has no node',
    () => plan({ retiring: [11], pools: { server: servers([10]) } }),
    /retiring lists 11, which it has no node for/
  ],
  [
    'a cluster name of more than one word',
    () =>
      planCluster({
        stage: 'dev',
        name: 'us-east',
        cluster: { network: NETWORK, pools: { server: servers([10]) } }
      }),
    /us-east must be one word/
  ],
  [
    'a machine from another provider than the network',
    () =>
      plan({
        pools: {
          server: {
            role: 'control-plane',
            machines: [{ machine: { provider: 'other' }, octetIds: [10] }]
          }
        }
      }),
    /other hardware on the ovh network/
  ],
  [
    'a network overlapping the K3s pods',
    () => plan({ network: { ...NETWORK, cidr: '10.42.0.0/16' }, pools: {} }),
    /overlaps/
  ],
  [
    'a network overlapping the K3s services',
    () => plan({ network: { ...NETWORK, cidr: '10.43.0.0/16' }, pools: {} }),
    /overlaps/
  ]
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
    assert.throws(() => plan({ network: { ...NETWORK, cidr }, pools: {} }), /private IPv4 network/);
  });
}
