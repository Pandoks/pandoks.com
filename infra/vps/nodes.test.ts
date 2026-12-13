import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { isDeepStrictEqual } from 'node:util';
import * as pulumi from '@pulumi/pulumi';
import type { RegisterResourceRequest } from '@pulumi/pulumi/proto/resource_pb.js';
import { MockMonitor } from '@pulumi/pulumi/runtime/mocks.js';
import type { Cluster } from './cluster.ts';
import { createCluster, type Provider } from './nodes.ts';
import * as ovh from './ovh.ts';

type Registration = {
  type: string;
  inputs: Record<string, unknown>;
  protect: boolean;
  ignoreChanges: string[];
  replaceOnChanges: string[];
};

class RecordingMonitor extends MockMonitor {
  readonly registrations = new Map<string, Registration>();

  override registerResource(
    request: RegisterResourceRequest,
    callback: (error: unknown, response: unknown) => void
  ) {
    this.registrations.set(request.getName(), {
      type: request.getType(),
      inputs: request.getObject()?.toJavaScript() ?? {},
      protect: request.getProtect() === true,
      ignoreChanges: request.getIgnorechangesList(),
      replaceOnChanges: request.getReplaceonchangesList()
    });
    return super.registerResource(request, callback);
  }
}

async function deploy(createClusters: () => void, config: Record<string, string> = {}) {
  const monitor = new RecordingMonitor({
    newResource: ({ name, inputs }) => ({
      id: `${name}-id`,
      state: { ...(inputs as Record<string, unknown>), key: `${name}-key` }
    }),
    call: () => ({
      flavors: ['d2-4', 'b2-7'].map((name) => ({ name, id: `${name}-id` })),
      images: [{ name: 'Ubuntu 24.04', id: 'ubuntu-id' }]
    })
  });
  pulumi.runtime.setMockOptions(monitor, 'project', 'dev');
  pulumi.runtime.setAllConfig(config);

  createClusters();
  await pulumi.runtime.disconnect();
  return monitor.registrations;
}

const SMALL = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
const LARGE = ovh.vm({ flavor: 'b2-7', region: 'US-EAST-VA-1' });

function cluster({
  servers,
  workers = [],
  initialize,
  network = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11 })
}: {
  servers: number[];
  workers?: Cluster['pools'][string]['machines'];
  initialize?: number;
  network?: Cluster['network'];
}): Cluster {
  return {
    network,
    initialize,
    pools: {
      'control-plane': { role: 'control-plane', machines: [{ machine: SMALL, nodes: servers }] },
      worker: {
        role: 'worker',
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule'],
        machines: workers
      }
    }
  };
}

function deployOvh(
  clusters: Record<string, Cluster>,
  config: Record<string, string> = { 'project:OvhCloudProjectId': 'p' }
) {
  return deploy(() => {
    for (const [name, cluster] of Object.entries(clusters)) {
      createCluster({
        stage: 'dev',
        name,
        cluster,
        provider: ovh,
        k3sToken: 'stage-token',
        environment: {}
      });
    }
  }, config);
}

function userData(registration: Registration) {
  return Buffer.from(registration.inputs.userData as string, 'base64').toString();
}

function diffedInputs({ inputs, ignoreChanges }: Registration) {
  return Object.fromEntries(Object.entries(inputs).filter(([key]) => !ignoreChanges.includes(key)));
}

function assertUntouched(before: Map<string, Registration>, after: Map<string, Registration>) {
  for (const [name, registration] of before) {
    if (after.has(name)) {
      assert.deepEqual(diffedInputs(after.get(name)!), diffedInputs(registration), name);
    }
  }
}

function addedNames(before: Map<string, Registration>, after: Map<string, Registration>) {
  return [...after.keys()].filter((name) => !before.has(name)).sort();
}

await test('empty node lists register nothing and need no OVHcloud project', async () => {
  const registrations = await deployOvh({ cluster: cluster({ servers: [] }) }, {});

  assert.deepEqual([...registrations.keys()], []);
});

await test('every resource of a node is protected', async () => {
  const registrations = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, nodes: [20] }] })
  });
  const nodeResources = [...registrations].filter(([name]) => /-\d+(-tailnet-key)?$/.test(name));

  assert.deepEqual(nodeResources.map(([name]) => name).sort(), [
    'cluster-control-plane-10',
    'cluster-control-plane-10-tailnet-key',
    'cluster-worker-20',
    'cluster-worker-20-tailnet-key'
  ]);
  assert.ok(nodeResources.every(([, { protect }]) => protect));
});

await test('adding a server registers only that server and changes nothing the engine diffs', async () => {
  const before = await deployOvh({ cluster: cluster({ servers: [10], initialize: 10 }) });
  const after = await deployOvh({ cluster: cluster({ servers: [10, 11] }) });

  assert.deepEqual(addedNames(before, after), [
    'cluster-control-plane-11',
    'cluster-control-plane-11-tailnet-key'
  ]);
  assertUntouched(before, after);
  assert.notEqual(
    userData(after.get('cluster-control-plane-10')!),
    userData(before.get('cluster-control-plane-10')!)
  );
});

await test('removing a node from the middle of a row leaves its neighbors untouched', async () => {
  const before = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, nodes: [20, 21, 22] }] })
  });
  const after = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, nodes: [20, 22] }] })
  });

  assert.deepEqual([...before.keys()].filter((name) => !after.has(name)).sort(), [
    'cluster-worker-21',
    'cluster-worker-21-tailnet-key'
  ]);
  assert.deepEqual(addedNames(before, after), []);
  assertUntouched(before, after);
});

await test('new hardware is a new row; editing a row in place is a replacement', async () => {
  const before = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, nodes: [20] }] })
  });
  const added = await deployOvh({
    cluster: cluster({
      servers: [10],
      workers: [
        { machine: SMALL, nodes: [20] },
        { machine: LARGE, nodes: [21] }
      ]
    })
  });
  const edited = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: LARGE, nodes: [20] }] })
  });

  assert.deepEqual(addedNames(before, added), [
    'cluster-worker-21',
    'cluster-worker-21-tailnet-key'
  ]);
  assertUntouched(before, added);
  assert.equal(added.get('cluster-worker-21')!.inputs.flavorId, 'b2-7-id');

  const oldNode = before.get('cluster-worker-20')!;
  const editedNode = edited.get('cluster-worker-20')!;
  const changed = Object.keys(diffedInputs(editedNode)).filter(
    (key) => !isDeepStrictEqual(editedNode.inputs[key], oldNode.inputs[key])
  );
  assert.deepEqual(changed, ['flavorId']);
  assert.ok(editedNode.protect && editedNode.replaceOnChanges.includes('flavorId'));
});

await test('a second cluster gets its own network, addresses, token, snapshots and proxy', async () => {
  const first = cluster({ servers: [10], initialize: 10 });
  const alone = await deployOvh({ cluster: first });
  const both = await deployOvh({
    cluster: first,
    east: cluster({
      servers: [10],
      initialize: 10,
      network: ovh.vrack({ cidr: '10.1.0.0/16', vlan: 12 })
    })
  });

  assertUntouched(alone, both);
  assert.deepEqual(
    addedNames(alone, both).map((name) => name.split('-')[0]),
    ['east', 'east', 'east', 'east']
  );
  assert.equal(both.get('east-us-east-va-1-network')!.inputs.vlanId, 12);
  assert.deepEqual(both.get('east-control-plane-10')!.inputs.networks, [
    { autoAssignPublicIp: true },
    {
      networkId: 'east-us-east-va-1-network-id',
      subnetId: 'east-us-east-va-1-subnet-id',
      ip: '10.1.1.10'
    }
  ]);

  const settings = (name: string) => {
    const script = userData(both.get(`${name}-control-plane-10`)!);
    return [
      /K3S_TOKEN="(\w+)"/,
      /--etcd-s3-folder="(\S+)"/,
      /hostname: "(\S+)"\n {6}defaultTags/
    ].map((pattern) => pattern.exec(script)![1]);
  };
  const [token, snapshots, proxy] = settings('cluster');
  const [eastToken, eastSnapshots, eastProxy] = settings('east');
  assert.notEqual(token, eastToken);
  assert.notEqual(token, 'stage-token');
  assert.deepEqual([snapshots, proxy], ['kubernetes/cluster/etcd', 'dev-cluster']);
  assert.deepEqual([eastSnapshots, eastProxy], ['kubernetes/east/etcd', 'dev-east']);
});

function installK3s(registration: Registration, { answering = '', silentPings = 0 } = {}) {
  const script = userData(registration);
  const directory = mkdtempSync(join(tmpdir(), 'k3s-install-'));
  const stubs = {
    curl: `for argument in "$@"; do url="$argument"; done
case "$url" in
  https://get.k3s.io) echo 'echo "$@" > "${directory}/k3s-arguments"' ;;
  */ping)
    echo "$url" >> "${directory}/pings"
    [ "$(wc -l < "${directory}/pings")" -gt ${silentPings} ] || exit 7
    case " ${answering} " in *" $url "*) ;; *) exit 7 ;; esac ;;
esac`,
    kubectl: '',
    sleep: ''
  };
  for (const [command, body] of Object.entries(stubs)) {
    writeFileSync(join(directory, command), `#!/bin/sh\n${body}\n`);
    chmodSync(join(directory, command), 0o755);
  }

  execFileSync(
    'sh',
    ['-c', script.slice(script.lastIndexOf('\n  - |\n') + 7).replace(/^ {4}/gm, '')],
    { env: { PATH: `${directory}:/usr/bin:/bin` } }
  );
  const install = {
    k3sArguments: readFileSync(join(directory, 'k3s-arguments'), 'utf8').trim().split(' '),
    pings: readFileSync(join(directory, 'pings'), { encoding: 'utf8', flag: 'a+' })
      .trim()
      .split('\n')
  };
  rmSync(directory, { recursive: true });
  return install;
}

await test('only the initializing node starts a cluster; the rest join the first server to answer', async () => {
  const initial = await deployOvh({ cluster: cluster({ servers: [10], initialize: 10 }) });
  const grown = await deployOvh({
    cluster: cluster({ servers: [10, 11, 12], workers: [{ machine: SMALL, nodes: [20] }] })
  });

  const initializer = installK3s(initial.get('cluster-control-plane-10')!);
  assert.deepEqual(initializer.k3sArguments.slice(0, 2), ['server', '--cluster-init']);
  assert.ok(!initializer.k3sArguments.some((argument) => argument.startsWith('--server=')));

  const server = installK3s(grown.get('cluster-control-plane-12')!, {
    answering: 'https://10.0.1.11:6443/ping',
    silentPings: 2
  });
  assert.deepEqual(server.pings, [
    'https://10.0.1.10:6443/ping',
    'https://10.0.1.11:6443/ping',
    'https://10.0.1.10:6443/ping',
    'https://10.0.1.11:6443/ping'
  ]);
  assert.deepEqual(server.k3sArguments.slice(0, 2), ['server', '--server=https://10.0.1.11:6443']);
  assert.ok(!server.k3sArguments.includes('--cluster-init'));
  assert.ok(server.k3sArguments.includes('--node-ip=10.0.1.12'));

  const worker = installK3s(grown.get('cluster-worker-20')!, {
    answering: 'https://10.0.1.10:6443/ping https://10.0.1.12:6443/ping'
  });
  assert.deepEqual(worker.k3sArguments, [
    'agent',
    '--server=https://10.0.1.10:6443',
    '--node-ip=10.0.1.20',
    '--flannel-iface=ens4',
    '--node-label=role=db',
    '--node-taint=role=db:NoSchedule'
  ]);
});

await test('a provider outside this repository gets its nodes through the same cluster code', async () => {
  type FakeMachine = { provider: 'fake'; size: string };
  type FakeNetwork = { provider: 'fake'; cidr: string };
  class FakeMachineResource extends pulumi.CustomResource {
    constructor(name: string, args: pulumi.Inputs, options: pulumi.CustomResourceOptions) {
      super('fake:index:Machine', name, args, options);
    }
  }
  const fake: Provider<FakeMachine, FakeNetwork, string> = {
    createNetwork: ({ name, network }) => `${name} ${network.cidr}`,
    createMachine: ({ node, network, renderUserData, options }) => {
      new FakeMachineResource(
        node.name,
        {
          network,
          size: node.machine.size,
          address: node.privateIp,
          userData: renderUserData({ name: 'eth1', netplan: {} })
        },
        options
      );
    }
  };

  const registrations = await deploy(() =>
    createCluster({
      stage: 'dev',
      name: 'east',
      cluster: {
        network: { provider: 'fake', cidr: '10.9.0.0/16' },
        initialize: 10,
        pools: {
          server: {
            role: 'control-plane',
            machines: [{ machine: { provider: 'fake', size: 'small' }, nodes: [10] }]
          }
        }
      },
      provider: fake,
      k3sToken: 'stage-token',
      environment: {}
    })
  );

  assert.deepEqual(
    [...registrations].map(([name, { type, protect }]) => ({ name, type, protect })),
    [
      {
        name: 'east-server-10-tailnet-key',
        type: 'tailscale:index/tailnetKey:TailnetKey',
        protect: true
      },
      { name: 'east-server-10', type: 'fake:index:Machine', protect: true }
    ]
  );
  const { inputs } = registrations.get('east-server-10')!;
  assert.deepEqual(
    { network: inputs.network, size: inputs.size, address: inputs.address },
    { network: 'east 10.9.0.0/16', size: 'small', address: '10.9.1.10' }
  );
  assert.deepEqual(registrations.get('east-server-10-tailnet-key')!.inputs.tags, [
    'tag:fake',
    'tag:dev',
    'tag:control-plane'
  ]);
  assert.match(inputs.userData as string, /--flannel-iface="eth1"/);
});
