import assert from 'node:assert/strict';
import test from 'node:test';
import { planCluster, type Cluster, type Pool } from './cluster.ts';
import * as ovh from './ovh.ts';

const SMALL = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
const LARGE = ovh.vm({ flavor: 'b2-7', region: 'US-EAST-VA-1' });
const NETWORK = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11 });

function plan(cluster: Cluster) {
  return planCluster({ stage: 'dev', name: 'cluster', cluster });
}

await test('a node takes its name, address and join list from its number', () => {
  const nodes = plan({
    network: ovh.vrack({ cidr: '10.7.0.0/16', vlan: 11 }),
    pools: {
      'control-plane': { role: 'control-plane', machines: [{ machine: SMALL, nodes: [10, 11] }] },
      database: {
        role: 'worker',
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule'],
        machines: [
          { machine: SMALL, nodes: [30] },
          { machine: LARGE, nodes: [41] }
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

await test('pool order, row order and other nodes never change a node', () => {
  const server: Pool = { role: 'control-plane', machines: [{ machine: SMALL, nodes: [10] }] };
  const [, before] = plan({
    network: NETWORK,
    pools: {
      'control-plane': server,
      worker: { role: 'worker', machines: [{ machine: SMALL, nodes: [20, 22, 21] }] }
    }
  }).filter((node) => node.role === 'worker');
  const [after] = plan({
    network: NETWORK,
    pools: {
      worker: {
        role: 'worker',
        machines: [
          { machine: LARGE, nodes: [35] },
          { machine: SMALL, nodes: [22] }
        ]
      },
      'control-plane': server
    }
  }).filter((node) => node.name === 'cluster-worker-22');

  assert.deepEqual(after, before);
});

await test('only the node that initialize names starts the cluster', () => {
  const nodes = plan({
    network: NETWORK,
    initialize: 10,
    pools: {
      'control-plane': { role: 'control-plane', machines: [{ machine: SMALL, nodes: [10] }] },
      worker: { role: 'worker', machines: [{ machine: SMALL, nodes: [20] }] }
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

await test('empty node lists plan nothing', () => {
  assert.deepEqual(
    plan({
      network: NETWORK,
      pools: {
        'control-plane': { role: 'control-plane', machines: [{ machine: SMALL, nodes: [] }] },
        worker: { role: 'worker', machines: [] }
      }
    }),
    []
  );
});

const servers = (nodes: number[]): Cluster['pools'][string] => ({
  role: 'control-plane',
  machines: [{ machine: SMALL, nodes }]
});
const workers = (nodes: number[]): Cluster['pools'][string] => ({
  role: 'worker',
  machines: [{ machine: SMALL, nodes }]
});
const refusals: [string, () => unknown, RegExp][] = [
  [
    'a number below 2',
    () => plan({ network: NETWORK, pools: { server: servers([1]) } }),
    /from 2 to 99/
  ],
  [
    'a number above 99',
    () => plan({ network: NETWORK, pools: { server: servers([100]) } }),
    /from 2 to 99/
  ],
  [
    'a fractional number',
    () => plan({ network: NETWORK, pools: { server: servers([10.5]) } }),
    /from 2 to 99/
  ],
  [
    'a number used by two pools',
    () => plan({ network: NETWORK, pools: { server: servers([10]), worker: workers([10]) } }),
    /10 is used twice/
  ],
  [
    'a name that is not a hostname',
    () => plan({ network: NETWORK, pools: { control_plane: servers([10]) } }),
    /lowercase words/
  ],
  [
    'workers with no control-plane node',
    () => plan({ network: NETWORK, pools: { worker: workers([20]) } }),
    /no control-plane node/
  ],
  [
    'initialize naming a node that does not exist',
    () => plan({ network: NETWORK, initialize: 11, pools: { server: servers([10]) } }),
    /only control-plane node/
  ],
  [
    'initialize naming a worker',
    () =>
      plan({
        network: NETWORK,
        initialize: 20,
        pools: { server: servers([10]), worker: workers([20]) }
      }),
    /only control-plane node/
  ],
  [
    'initialize beside a second control-plane node',
    () => plan({ network: NETWORK, initialize: 10, pools: { server: servers([10, 11]) } }),
    /only control-plane node/
  ],
  [
    'a machine from another provider than the network',
    () =>
      planCluster({
        stage: 'dev',
        name: 'cluster',
        cluster: {
          network: NETWORK,
          pools: {
            server: {
              role: 'control-plane',
              machines: [{ machine: { provider: 'other' }, nodes: [10] }]
            }
          }
        }
      }),
    /other machine on a ovh network/
  ],
  [
    'a vRack range that is not a /16',
    () => ovh.vrack({ cidr: '10.0.1.0/24', vlan: 11 }),
    /must be a \/16/
  ]
];

for (const [name, planInvalid, message] of refusals) {
  await test(`planning refuses ${name}`, () => {
    assert.throws(planInvalid, message);
  });
}
