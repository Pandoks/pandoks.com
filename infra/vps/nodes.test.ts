import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { isDeepStrictEqual, promisify } from 'node:util';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import type { RegisterResourceRequest } from '@pulumi/pulumi/proto/resource_pb.js';
import { MockMonitor } from '@pulumi/pulumi/runtime/mocks.js';
import { parse } from 'yaml';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import type { Cluster } from './cluster.ts';
import * as digitalocean from './digitalocean.ts';
import * as ec2 from './ec2.ts';
import * as hetzner from './hetzner.ts';
import { createClusters, type Providers } from './nodes.ts';
import * as ovh from './ovh.ts';

type Registration = {
  type: string;
  inputs: Record<string, unknown>;
  dependencies: string[];
  protect: boolean | undefined;
  retainOnDelete: boolean | undefined;
  ignoreChanges: string[];
  replaceOnChanges: string[];
  beforeCreate: string[];
  beforeUpdate: string[];
  beforeDelete: string[];
};

class RecordingMonitor extends MockMonitor {
  readonly registrations = new Map<string, Registration>();

  override registerResource(
    request: RegisterResourceRequest,
    callback: (error: unknown, response: unknown) => void
  ) {
    assert.ok(!this.registrations.has(request.getName()), `duplicate ${request.getName()}`);
    this.registrations.set(request.getName(), {
      type: request.getType(),
      inputs: request.getObject()?.toJavaScript() ?? {},
      dependencies: request
        .getDependenciesList()
        .map((urn) => urn.split('::').at(-1)!)
        .sort(),
      protect: request.hasProtect() ? request.getProtect() : undefined,
      retainOnDelete: request.hasRetainondelete() ? request.getRetainondelete() : undefined,
      ignoreChanges: request.getIgnorechangesList(),
      replaceOnChanges: request.getReplaceonchangesList(),
      beforeCreate: request.getHooks()?.getBeforeCreateList() ?? [],
      beforeUpdate: request.getHooks()?.getBeforeUpdateList() ?? [],
      beforeDelete: request.getHooks()?.getBeforeDeleteList() ?? []
    });
    return super.registerResource(request, callback);
  }
}

const VRACK_INTERFACE = {
  enabled: true,
  mode: 'vrack',
  uuid: 'private',
  nics: ['02:00:00:00:00:03']
};

type Invoke = { token: string; inputs: Record<string, unknown> };

type DeployOptions = {
  config?: Record<string, string>;
  vnis?: (typeof VRACK_INTERFACE)[];
  images?: { name: string; id: string }[];
  invokes?: Invoke[];
};

async function deploy(
  register: () => void,
  { config = {}, vnis, images, invokes }: DeployOptions = {}
) {
  const imageId = randomUUID();
  let firewallId = 0;
  const monitor = new RecordingMonitor({
    newResource: ({ name, type, inputs }) => ({
      id: type === FIREWALL ? String(++firewallId) : `${name}-id`,
      state: { ...(inputs as Record<string, unknown>), key: `${name}-key` }
    }),
    call: ({ token, inputs }) => {
      invokes?.push({ token, inputs: inputs as Record<string, unknown> });
      if (token === 'ovh:CloudProject/getVRack:getVRack') {
        return { id: 'pn-123', serviceName: 'p' };
      }
      if (token === 'ovh:index/getServer:getServer') {
        const { serviceName } = inputs as { serviceName: string };
        return {
          vnis: vnis ?? [
            { enabled: true, mode: 'public', uuid: 'public', nics: ['02:00:00:00:00:01'] },
            { enabled: false, mode: 'vrack', uuid: 'unused', nics: ['02:00:00:00:00:02'] },
            { ...VRACK_INTERFACE, uuid: `${serviceName}-private` }
          ]
        };
      }
      return {
        flavors: ['d2-4', 'b2-7'].map((name) => ({ name, id: `${name}-id` })),
        images: images ?? [{ name: 'Ubuntu 24.04', id: imageId }]
      };
    }
  });
  pulumi.runtime.setMockOptions(monitor, 'project', 'dev');
  pulumi.runtime.setAllConfig(config);

  try {
    register();
  } finally {
    await pulumi.runtime.disconnect();
  }
  return monitor.registrations;
}

async function captureRejections<T>(run: () => Promise<T>) {
  const listeners = process.rawListeners('unhandledRejection');
  const errors = new Set<string>();
  process.removeAllListeners('unhandledRejection');
  process.on('unhandledRejection', (error) => errors.add(String(error)));
  try {
    const result = await run();
    await setImmediate();
    return { result, errors: [...errors] };
  } finally {
    process.removeAllListeners('unhandledRejection');
    for (const listener of listeners) process.on('unhandledRejection', listener);
  }
}

const ENVIRONMENT = {
  EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID: 'external-access-key',
  EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY: 'external-secret-key',
  KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID: 'client-id',
  KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET: 'client-secret',
  S3_HOST: 's3.example.com',
  BACKUP_BUCKET: 'backup-bucket',
  S3_ACCESS_KEY: 'backup-access-key',
  S3_SECRET_KEY: 'backup-secret-key'
};

// NOTE: Pulumi mocks cannot register a ResourceHook, so these carry the SDK's mark of a registered one
const RETIREMENT_HOOKS = {
  beforeCreate: [{ name: 'refuse-create', __pulumiResourceHook: true }],
  beforeDelete: [{ name: 'leave-cluster', __pulumiResourceHook: true }]
} as unknown as pulumi.ResourceHookBinding;
const ASSIGNMENT_HOOKS = {
  beforeUpdate: [{ name: 'refuse-reassign', __pulumiResourceHook: true }]
} as unknown as pulumi.ResourceHookBinding;

const CLUSTER_DEFAULTS = {
  stage: 'dev',
  k3sToken: 'stage-token',
  environment: ENVIRONMENT,
  retirementHooks: RETIREMENT_HOOKS,
  assignmentHooks: ASSIGNMENT_HOOKS
};
const STASH = 'pulumi:index:Stash';
const SECURITY_GROUP = 'ovh:index/cloudSecurityGroup:CloudSecurityGroup';
const FIREWALL = 'hcloud:index/firewall:Firewall';
const DIGITALOCEAN_TAG = 'digitalocean:index/tag:Tag';
const DIGITALOCEAN_FIREWALL = 'digitalocean:index/firewall:Firewall';
const NON_MACHINE_TYPES = [
  STASH,
  SECURITY_GROUP,
  FIREWALL,
  DIGITALOCEAN_TAG,
  DIGITALOCEAN_FIREWALL
];
const SMALL = ovh.vm({ flavor: 'd2-4' });
const LARGE = ovh.vm({ flavor: 'b2-7' });
const TAILNET_VM = ovh.vm({ flavor: 'd2-4', region: 'US-WEST-OR-1' });
const METAL = ovh.metal({ serviceName: 'ns1.example.com' });
const OTHER_METAL = ovh.metal({ serviceName: 'ns2.example.com' });
const OVH_PROVIDERS: Providers<ovh.Ovh> = { ovh };
const OVH_PROJECT_CONFIG = { 'project:OvhCloudProjectId': 'p' };

function cluster({
  servers,
  workers = [],
  initialize,
  retiring,
  network = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' })
}: {
  servers: number[];
  workers?: Cluster<ovh.Ovh>['pools'][string]['machines'];
  initialize?: number;
  retiring?: number[];
  network?: Cluster<ovh.Ovh>['network'];
}): Cluster<ovh.Ovh> {
  return {
    network,
    initialize,
    retiring,
    pools: {
      'control-plane': {
        role: 'control-plane',
        labels: { role: 'server' },
        taints: ['role=server:NoSchedule'],
        machines: [{ machine: SMALL, octetIds: servers }]
      },
      worker: {
        role: 'worker',
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule'],
        machines: workers
      }
    }
  };
}

function deployOvh(clusters: Record<string, Cluster<ovh.Ovh>>, options: DeployOptions = {}) {
  return deploy(() => createClusters({ ...CLUSTER_DEFAULTS, providers: OVH_PROVIDERS, clusters }), {
    config: OVH_PROJECT_CONFIG,
    ...options
  });
}

function userData({ type, inputs }: Registration) {
  if (type === 'linode:index/instance:Instance') {
    const [metadata] = inputs.metadatas as { userData: string }[];
    return Buffer.from(metadata.userData, 'base64').toString();
  }
  if (type === 'ovh:Dedicated/serverReinstallTask:ServerReinstallTask') {
    const { configDriveUserData } = inputs.customizations as { configDriveUserData: string };
    return Buffer.from(configDriveUserData, 'base64').toString();
  }
  if (type === 'ovh:index/cloudInstance:CloudInstance' || type === 'latitudesh:index:UserData') {
    return Buffer.from((inputs.content ?? inputs.userData) as string, 'base64').toString();
  }
  return inputs.userData as string;
}

function diffedInputs({ inputs, ignoreChanges }: Registration) {
  return Object.fromEntries(Object.entries(inputs).filter(([key]) => !ignoreChanges.includes(key)));
}

function assertUntouched(subset: Map<string, Registration>, superset: Map<string, Registration>) {
  for (const [name, registration] of subset) {
    assert.equal(superset.get(name)?.type, registration.type, name);
    assert.deepEqual(diffedInputs(superset.get(name)!), diffedInputs(registration), name);
  }
}

function addedNames(before: Map<string, Registration>, after: Map<string, Registration>) {
  return [...after.keys()].filter((name) => !before.has(name)).sort();
}

function machineResources(registrations: Map<string, Registration>) {
  return [...registrations].filter(([, { type }]) => !NON_MACHINE_TYPES.includes(type));
}

const DEFAULT_VRACK = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' });

function ovhServers(
  machines: Cluster<ovh.Ovh>['pools'][string]['machines'],
  network: Cluster<ovh.Ovh>['network'] = 'tailnet'
): Cluster<ovh.Ovh> {
  return { network, pools: { server: { role: 'control-plane', machines } } };
}

function deployCluster(config: Parameters<typeof cluster>[0], options: DeployOptions = {}) {
  return deployOvh({ cluster: cluster(config) }, options);
}

function deployFleet(fleet: Parameters<typeof createFleet>[0] = {}, options: DeployOptions = {}) {
  return deploy(() => createFleet(fleet), { config: OVH_PROJECT_CONFIG, ...options });
}

void test('empty node lists register nothing and need no OVHcloud project', async () => {
  const registrations = await deployCluster({ servers: [] }, { config: {} });

  assert.deepEqual([...registrations.keys()], []);
});

void test('OVH VMs require a region on the tailnet and inherit it on a vRack', async () => {
  await assert.rejects(
    deployCluster({ servers: [10], network: 'tailnet' }),
    /needs a region on the tailnet/
  );
  await assert.rejects(
    deployCluster({ servers: [10], workers: [{ machine: TAILNET_VM, octetIds: [20] }] }),
    /takes its region from the vRack/
  );
});

void test('OVH VM catalog is looked up once per project and region in a deployment', async () => {
  const eastVm = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
  const firstInvokes: Invoke[] = [];
  const first = await deploy(
    () => {
      const register = (clusters: Record<string, Cluster<ovh.Ovh>>) =>
        createClusters({ ...CLUSTER_DEFAULTS, providers: OVH_PROVIDERS, clusters });
      register({
        primary: cluster({ servers: [10, 11] }),
        east: cluster({
          servers: [10, 11],
          network: ovh.vrack({ cidr: '10.1.0.0/16', vlan: 12, region: 'US-EAST-VA-1' })
        }),
        fleet: ovhServers([
          { machine: eastVm, octetIds: [10, 11] },
          { machine: TAILNET_VM, octetIds: [12, 13] }
        ])
      });
      pulumi.runtime.setAllConfig({ 'project:OvhCloudProjectId': 'p2' });
      register({ other: ovhServers([{ machine: eastVm, octetIds: [10, 11] }]) });
    },
    { config: OVH_PROJECT_CONFIG, invokes: firstInvokes }
  );

  const expectedKeys = [
    { serviceName: 'p', region: 'US-EAST-VA-1' },
    { serviceName: 'p', region: 'US-WEST-OR-1' },
    { serviceName: 'p2', region: 'US-EAST-VA-1' }
  ];
  for (const token of [
    'ovh:index/getCloudInstanceImages:getCloudInstanceImages',
    'ovh:index/getCloudInstanceFlavors:getCloudInstanceFlavors'
  ]) {
    assert.deepEqual(
      firstInvokes
        .filter((invoke) => invoke.token === token)
        .map(({ inputs }) => ({ serviceName: inputs.serviceName, region: inputs.region })),
      expectedKeys,
      token
    );
  }
  assert.equal(
    first.get('primary-control-plane-10')!.inputs.imageId,
    first.get('fleet-server-10')!.inputs.imageId
  );

  for (const [region, nodes] of [
    ['US-EAST-VA-1', [10, 11]],
    ['US-WEST-OR-1', [12, 13]]
  ] as const) {
    const group = `fleet-${region.toLowerCase()}-security-group`;
    assert.equal(first.get(group)!.inputs.region, region);
    for (const node of nodes) {
      assert.deepEqual(first.get(`fleet-server-${node}`)!.inputs.securityGroupIds, [`${group}-id`]);
    }
  }

  const secondInvokes: Invoke[] = [];
  const second = await deployOvh(
    { primary: cluster({ servers: [10] }) },
    { invokes: secondInvokes }
  );
  assert.equal(secondInvokes.length, 2);
  assert.notEqual(
    second.get('primary-control-plane-10')!.inputs.imageId,
    first.get('primary-control-plane-10')!.inputs.imageId
  );
});

void test('metal-only OVH clusters skip VM catalog lookups', async () => {
  const invokes: Invoke[] = [];
  const resources = await deployOvh(
    {
      vrack: {
        network: DEFAULT_VRACK,
        pools: {
          server: { role: 'control-plane', machines: [{ machine: METAL, octetIds: [10] }] },
          worker: { role: 'worker', machines: [{ machine: OTHER_METAL, octetIds: [20] }] }
        }
      },
      tailnet: ovhServers([
        { machine: ovh.metal({ serviceName: 'ns3.example.com' }), octetIds: [10] }
      ])
    },
    { config: OVH_PROJECT_CONFIG, invokes }
  );

  assert.deepEqual(
    invokes.map(({ token, inputs }) => ({ token, serviceName: inputs.serviceName })),
    [
      { token: 'ovh:index/getServer:getServer', serviceName: 'ns1.example.com' },
      { token: 'ovh:CloudProject/getVRack:getVRack', serviceName: 'p' },
      { token: 'ovh:index/getServer:getServer', serviceName: 'ns2.example.com' }
    ]
  );
  assert.ok(![...resources.values()].some(({ type }) => type === SECURITY_GROUP));
  assert.ok(resources.has('vrack-server-10'));
  assert.ok(resources.has('vrack-worker-20'));
  assert.ok(resources.has('tailnet-server-10'));
});

for (const [label, machine, options, expected] of [
  ['image', SMALL, { images: [] }, /No Ubuntu 24\.04 image in US-EAST-VA-1/],
  ['flavor', ovh.vm({ flavor: 'unknown' }), {}, /No unknown flavor in US-EAST-VA-1/]
] as [string, ovh.Ovh['machine'], DeployOptions, RegExp][]) {
  void test(`OVH VM rejects a missing ${label} without registering the instance`, async () => {
    const { result: resources, errors } = await captureRejections(() =>
      deployOvh({ east: ovhServers([{ machine, octetIds: [10] }], DEFAULT_VRACK) }, options)
    );

    assert.ok(errors.length > 0);
    for (const error of errors) assert.match(error, expected);
    assert.equal(resources.has('east-server-10'), false);
  });
}

void test('every resource of a node is protected', async () => {
  const registrations = await deployCluster({
    servers: [10],
    workers: [{ machine: SMALL, octetIds: [20] }]
  });
  const nodeResources = [...registrations].filter(
    ([name]) => name.startsWith('cluster-control-plane-10') || name.startsWith('cluster-worker-20')
  );

  assert.deepEqual(nodeResources.map(([name]) => name).sort(), [
    'cluster-control-plane-10',
    'cluster-control-plane-10-tailnet-key',
    'cluster-worker-20',
    'cluster-worker-20-tailnet-key'
  ]);
  assert.ok(nodeResources.every(([, { protect, retainOnDelete }]) => protect && retainOnDelete));
});

for (const [number, name] of [
  [21, 'cluster-worker-21'],
  [10, 'cluster-control-plane-10']
] as const) {
  void test(`retiring ${name} only unprotects it and binds its retirement hooks`, async () => {
    const nodes = { servers: [10, 11], workers: [{ machine: SMALL, octetIds: [20, 21] }] };
    const options = { images: [{ name: 'Ubuntu 24.04', id: 'image-id' }] };
    const before = await deployCluster(nodes, options);
    const after = await deployCluster({ ...nodes, retiring: [number] }, options);

    assert.ok([...before.values()].every(({ beforeDelete }) => beforeDelete.length === 0));
    const expected = new Map(before);
    expected.set(`${name}-tailnet-key`, {
      ...before.get(`${name}-tailnet-key`)!,
      protect: false,
      retainOnDelete: false,
      beforeCreate: ['refuse-create']
    });
    expected.set(name, {
      ...before.get(name)!,
      protect: false,
      retainOnDelete: false,
      beforeCreate: ['refuse-create'],
      beforeDelete: ['leave-cluster']
    });
    expected.set(`cluster-${number}`, {
      ...before.get(`cluster-${number}`)!,
      beforeCreate: ['refuse-create']
    });
    assert.deepEqual(after, expected);
  });
}

void test('adding a server registers only that server and changes nothing the engine diffs', async () => {
  const before = await deployCluster({ servers: [10], initialize: 10 });
  const after = await deployCluster({ servers: [10, 11] });

  assert.deepEqual(addedNames(before, after), [
    'cluster-11',
    'cluster-control-plane-11',
    'cluster-control-plane-11-tailnet-key'
  ]);
  assertUntouched(before, after);
  assert.notEqual(
    userData(after.get('cluster-control-plane-10')!),
    userData(before.get('cluster-control-plane-10')!)
  );
});

void test('removing a node from the middle of a row leaves its neighbors untouched', async () => {
  const before = await deployCluster({
    servers: [10],
    workers: [{ machine: SMALL, octetIds: [20, 21, 22] }]
  });
  const after = await deployCluster({
    servers: [10],
    workers: [{ machine: SMALL, octetIds: [20, 22] }]
  });

  assert.deepEqual(addedNames(after, before), [
    'cluster-21',
    'cluster-worker-21',
    'cluster-worker-21-tailnet-key'
  ]);
  assertUntouched(after, before);
});

void test('new hardware is a new row; editing a row in place is a replacement', async () => {
  const before = await deployCluster({
    servers: [10],
    workers: [{ machine: SMALL, octetIds: [20] }]
  });
  const added = await deployCluster({
    servers: [10],
    workers: [
      { machine: SMALL, octetIds: [20] },
      { machine: LARGE, octetIds: [21] }
    ]
  });
  const edited = await deployCluster({
    servers: [10],
    workers: [{ machine: LARGE, octetIds: [20] }]
  });

  assert.deepEqual(addedNames(before, added), [
    'cluster-21',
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
  assert.ok(editedNode.protect);
  assert.ok(editedNode.replaceOnChanges.includes('flavorId'));
  assert.ok(editedNode.replaceOnChanges.includes('networks'));
});

for (const [reason, vnis] of Object.entries({
  'an aggregated vRack interface': [{ ...VRACK_INTERFACE, mode: 'vrack_aggregation' }],
  'no enabled vRack interface': [{ ...VRACK_INTERFACE, enabled: false }],
  'multiple enabled vRack interfaces': [VRACK_INTERFACE, { ...VRACK_INTERFACE, uuid: 'other' }],
  'no NICs': [{ ...VRACK_INTERFACE, nics: [] }],
  'multiple NICs': [{ ...VRACK_INTERFACE, nics: ['02:00:00:00:00:01', '02:00:00:00:00:02'] }]
})) {
  void test(`metal refuses a server with ${reason}`, async () => {
    const { result: resources, errors } = await captureRejections(() =>
      deployOvh(
        { east: cluster({ servers: [10], workers: [{ machine: METAL, octetIds: [40] }] }) },
        { config: OVH_PROJECT_CONFIG, vnis }
      )
    );

    assert.ok(errors.length > 0);
    for (const error of errors) {
      assert.match(error, /Expected one enabled vRack interface with one NIC on east-worker-40/);
    }
    assert.deepEqual(
      [...resources.keys()].filter((name) => name.startsWith('east-worker-40')),
      []
    );
  });
}

void test('metal joins its VM pool on the same VLAN using the enabled private NIC', async () => {
  const network = ovh.vrack({ cidr: '10.7.0.0/16', vlan: 17, region: 'US-EAST-VA-1' });
  const resources = await deploy(
    () =>
      createClusters({
        ...CLUSTER_DEFAULTS,
        providers: OVH_PROVIDERS,
        dependsOn: new tailscale.Acl('acl', { acl: '{}' }),
        clusters: {
          east: cluster({
            network,
            servers: [10],
            workers: [
              { machine: SMALL, octetIds: [30] },
              { machine: METAL, octetIds: [] },
              { machine: METAL, octetIds: [40] }
            ]
          })
        }
      }),
    { config: OVH_PROJECT_CONFIG }
  );

  const attachment = resources.get('east-worker-40-vrack')!;
  assert.equal(attachment.type, 'ovh:Vrack/dedicatedServerInterface:DedicatedServerInterface');
  assert.deepEqual(attachment.inputs, {
    serviceName: 'pn-123',
    interfaceId: 'ns1.example.com-private'
  });

  const install = resources.get('east-worker-40')!;
  assert.equal(install.type, 'ovh:Dedicated/serverReinstallTask:ServerReinstallTask');
  assert.equal(install.inputs.serviceName, 'ns1.example.com');
  assert.equal(install.inputs.os, 'byoi_64');
  const customizations = install.inputs.customizations as Record<string, string>;
  assert.equal(customizations.hostname, 'dev-east-worker-40');
  assert.match(customizations.imageUrl, /ubuntu-24\.04-server-cloudimg-amd64\.img$/);
  const config = userData(install);
  assert.match(config, /^hostname: dev-east-worker-40$/m);
  assert.match(config, /--authkey "east-worker-40-tailnet-key-key"/);
  assert.match(config, /iifname "vrack" ip saddr 10\.7\.0\.0\/16 accept/);
  const encoded = /encoding: b64\s+content: (\S+)/.exec(config)![1];
  assert.deepEqual(JSON.parse(Buffer.from(encoded, 'base64').toString()), {
    network: {
      version: 2,
      ethernets: { private: { match: { macaddress: '02:00:00:00:00:03' } } },
      vlans: { vrack: { id: 17, link: 'private', addresses: ['10.7.1.40/16'] } }
    }
  });

  const answering = 'https://10.7.1.10:6443/ping';
  const [vm, metal] = await Promise.all([
    installK3s(resources.get('east-worker-30')!, { answering }),
    installK3s(install, { answering })
  ]);
  assert.equal(metal.token, vm.token);
  assert.deepEqual(metal.k3sArguments, [
    'agent',
    '--server=https://10.7.1.10:6443',
    '--node-ip=10.7.1.40',
    '--flannel-iface=vrack',
    '--node-label=role=db',
    '--node-taint=role=db:NoSchedule'
  ]);

  const vmKey = resources.get('east-worker-30-tailnet-key')!;
  assert.deepEqual(vmKey.dependencies, ['acl', 'east-30']);
  assert.equal(vmKey.inputs.expiry, 1800);

  const metalKey = resources.get('east-worker-40-tailnet-key')!;
  assert.deepEqual(metalKey.dependencies, [
    'acl',
    'east-40',
    'east-worker-40-vrack',
    'ovh:ns1.example.com'
  ]);
  assert.equal(metalKey.inputs.reusable, false);
  assert.equal(metalKey.inputs.expiry, 5400);
});

for (const [scenario, clusters] of Object.entries<Record<string, Cluster<ovh.Ovh>>>({
  'one row': {
    east: cluster({ servers: [10], workers: [{ machine: METAL, octetIds: [20, 21] }] })
  },
  'two clusters during retirement': {
    east: cluster({
      servers: [10],
      workers: [{ machine: METAL, octetIds: [20] }],
      retiring: [20]
    }),
    west: cluster({
      servers: [10],
      workers: [{ machine: ovh.metal({ serviceName: 'ns1.example.com' }), octetIds: [21] }]
    })
  }
})) {
  void test(`assigning the same dedicated server twice in ${scenario} registers nothing`, async () => {
    const resources = await deploy(() => {
      assert.throws(
        () => createClusters({ ...CLUSTER_DEFAULTS, providers: OVH_PROVIDERS, clusters }),
        /ns1\.example\.com/
      );
    });

    assert.equal(resources.size, 0);
  });
}

for (const [move, deployMove, assignment, owner, assignments] of [
  [
    'a number to another flavor',
    (moved: boolean, retiring: boolean) =>
      deployCluster({
        servers: [10],
        workers: [{ machine: moved ? LARGE : SMALL, octetIds: [20] }],
        retiring: retiring ? [20] : []
      }),
    'cluster-20',
    'cluster-worker-20',
    ['cluster-20']
  ],
  [
    'a number to another provider',
    (moved: boolean, retiring: boolean) =>
      deployFleet({
        droplets: moved ? [] : [30],
        linodes: moved ? [32, 30] : [32],
        retiring: retiring ? [30] : []
      }),
    'fleet-30',
    'fleet-worker-30',
    ['fleet-30']
  ],
  [
    'a number to another pool',
    (moved: boolean, retiring: boolean) =>
      deployCluster({
        servers: moved ? [10, 20] : [10],
        workers: [{ machine: SMALL, octetIds: moved ? [] : [20] }],
        retiring: retiring ? [20] : []
      }),
    'cluster-20',
    'cluster-control-plane-20',
    ['cluster-20']
  ],
  [
    'a dedicated server to another number',
    (moved: boolean, retiring: boolean) =>
      deployCluster(
        {
          servers: [10],
          workers: [{ machine: METAL, octetIds: [moved ? 41 : 40] }],
          retiring: retiring ? [moved ? 41 : 40] : []
        },
        { config: OVH_PROJECT_CONFIG }
      ),
    'ovh:ns1.example.com',
    'cluster-worker-41',
    ['cluster-41', 'ovh:ns1.example.com']
  ]
] as const) {
  void test(`moving ${move} refuses assignment updates while active, retiring, or reactivated`, async () => {
    const beforeActive = await deployMove(false, false);
    const beforeRetiring = await deployMove(false, true);
    const afterActive = await deployMove(true, false);
    const afterRetiring = await deployMove(true, true);

    for (const [retiring, previous, next] of [
      [false, beforeActive, afterActive],
      [true, beforeRetiring, afterRetiring]
    ] as const) {
      const oldAssignment = previous.get(assignment)!;
      const moved = next.get(assignment)!;
      assert.equal(oldAssignment.type, STASH);
      assert.deepEqual(oldAssignment.beforeCreate, retiring ? ['refuse-create'] : []);
      assert.equal(moved.type, STASH);
      assert.notDeepEqual(moved.inputs, oldAssignment.inputs);
      assert.deepEqual(moved.beforeUpdate, ['refuse-reassign']);
      assert.deepEqual(moved.replaceOnChanges, []);
      assert.deepEqual(moved.ignoreChanges, []);
      assert.equal(moved.protect, false);
      assert.deepEqual(moved.beforeCreate, retiring ? ['refuse-create'] : []);

      const provisioned = machineResources(next).filter(([name]) => name.startsWith(owner));
      assert.ok(provisioned.length >= 2);
      for (const [name, resource] of provisioned) {
        assert.equal(resource.protect, !retiring, name);
        assert.deepEqual(resource.beforeUpdate, [], name);
        for (const dependency of assignments) {
          assert.ok(resource.dependencies.includes(dependency), `${name} on ${dependency}`);
        }
      }
    }
    assert.notDeepEqual(
      afterActive.get(assignment)!.inputs,
      beforeRetiring.get(assignment)!.inputs,
      'reactivated'
    );
  });
}

void test('assignments record only what makes a node the same machine in the same place', async () => {
  const network = ovh.vrack({ cidr: '10.7.0.0/16', vlan: 17, region: 'US-EAST-VA-1' });
  const nodes = { network, servers: [10], workers: [{ machine: METAL, octetIds: [40] }] };
  const before = await deployOvh(
    { east: cluster({ ...nodes, initialize: 10 }) },
    { config: OVH_PROJECT_CONFIG }
  );
  const after = await deployOvh(
    { east: cluster({ ...nodes, servers: [10, 11], retiring: [40] }) },
    { config: OVH_PROJECT_CONFIG }
  );

  assert.deepEqual(before.get('east-40')!.inputs, {
    input: { name: 'east-worker-40', machine: METAL, role: 'worker', network }
  });
  assert.deepEqual(before.get('ovh:ns1.example.com')!.inputs, { input: 'east-worker-40' });
  for (const name of ['east-10', 'east-40', 'ovh:ns1.example.com']) {
    assert.deepEqual(after.get(name)!.inputs, before.get(name)!.inputs, name);
  }
});

void test('metal ignores install changes and refuses a service name change', async () => {
  const workers = [{ machine: METAL, octetIds: [40] }];
  const before = await deployCluster({ servers: [10], workers }, { config: OVH_PROJECT_CONFIG });
  const grown = await deployCluster({ servers: [10, 11], workers }, { config: OVH_PROJECT_CONFIG });
  const install = before.get('cluster-worker-40')!;
  assert.notEqual(userData(install), userData(grown.get('cluster-worker-40')!));
  assertUntouched(before, grown);
  assert.ok(install.ignoreChanges.includes('os'));
  assert.ok(install.ignoreChanges.includes('customizations'));

  const edited = await deployCluster(
    { servers: [10], workers: [{ machine: OTHER_METAL, octetIds: [40] }] },
    { config: OVH_PROJECT_CONFIG }
  );
  for (const [name, input] of [
    ['cluster-worker-40', 'serviceName'],
    ['cluster-worker-40-vrack', 'interfaceId']
  ]) {
    const changed = edited.get(name)!;
    assert.notDeepEqual(diffedInputs(before.get(name)!)[input], diffedInputs(changed)[input]);
    assert.ok(changed.protect);
  }
});

void test('retiring metal drains before removing its key and detaching the vRack', async () => {
  const resources = await deployCluster(
    {
      servers: [10],
      workers: [
        { machine: METAL, octetIds: [40] },
        { machine: OTHER_METAL, octetIds: [41] }
      ],
      retiring: [40]
    },
    { config: OVH_PROJECT_CONFIG }
  );
  const node = 'cluster-worker-40';
  for (const [name, resource] of resources) {
    if (name.startsWith('cluster-worker-')) {
      assert.equal(resource.protect, !name.startsWith(node), name);
      assert.equal(resource.retainOnDelete, !name.startsWith(node), name);
      assert.deepEqual(resource.beforeCreate, name.startsWith(node) ? ['refuse-create'] : [], name);
    }
    assert.deepEqual(resource.beforeDelete, name === node ? ['leave-cluster'] : [], name);
  }
  assert.ok(resources.get(node)!.dependencies.includes(`${node}-tailnet-key`));
  assert.ok(resources.get(`${node}-tailnet-key`)!.dependencies.includes(`${node}-vrack`));
});

void test('a second cluster gets its own network, addresses, tokens, snapshots and proxy', async () => {
  const first = cluster({ servers: [10], initialize: 10 });
  const network = ovh.vrack({ cidr: '10.1.0.0/16', vlan: 12, region: 'US-EAST-VA-1' });
  const alone = await deployOvh({ cluster: first });
  const both = await deployOvh({
    cluster: first,
    east: cluster({ servers: [10], initialize: 10, network })
  });
  const workers = [{ machine: SMALL, octetIds: [20] }];
  const grown = await deployOvh({
    cluster: cluster({ servers: [10, 11], workers }),
    east: cluster({ servers: [10, 11], network, workers })
  });

  assertUntouched(alone, both);
  const securityGroup = 'east-us-east-va-1-security-group';
  assert.deepEqual(both.get('east-control-plane-10')!.inputs.securityGroupIds, [
    securityGroup + '-id'
  ]);
  assert.deepEqual(grown.get('east-worker-20')!.inputs.securityGroupIds, [securityGroup + '-id']);
  assert.deepEqual(both.get(securityGroup)!.inputs.rules, [
    {
      direction: 'INGRESS',
      ethernetType: 'IPV4',
      protocol: 'UDP',
      portRangeMin: 41641,
      portRangeMax: 41641,
      remoteIpPrefix: '0.0.0.0/0'
    },
    {
      direction: 'INGRESS',
      ethernetType: 'IPV6',
      protocol: 'UDP',
      portRangeMin: 41641,
      portRangeMax: 41641,
      remoteIpPrefix: '::/0'
    },
    { direction: 'INGRESS', ethernetType: 'IPV4', remoteIpPrefix: network.cidr }
  ]);
  assert.deepEqual(addedNames(alone, both), [
    'east-10',
    'east-control-plane-10',
    'east-control-plane-10-tailnet-key',
    'east-us-east-va-1-network',
    securityGroup,
    'east-us-east-va-1-subnet'
  ]);
  assert.equal(both.get('east-us-east-va-1-network')!.inputs.vlanId, 12);
  assert.deepEqual(both.get('east-control-plane-10')!.inputs.networks, [
    { autoAssignPublicIp: true },
    {
      networkId: 'east-us-east-va-1-network-id',
      subnetId: 'east-us-east-va-1-subnet-id',
      ip: '10.1.1.10'
    }
  ]);

  const settings = async (name: string, answering: string) => {
    const firstNode = both.get(`${name}-control-plane-10`)!;
    const joiningNode = grown.get(`${name}-control-plane-11`)!;
    const workerNode = grown.get(`${name}-worker-20`)!;
    const [initializer, server, worker] = await Promise.all([
      installK3s(firstNode),
      installK3s(joiningNode, { answering }),
      installK3s(workerNode, { answering })
    ]);
    assert.match(userData(firstNode), /iifname { "lo", "cni0", "tailscale0", "ens4" } accept/);
    const data = userData(workerNode);
    for (const credential of [initializer.token, ...Object.values(ENVIRONMENT)]) {
      assert.ok(!data.includes(credential));
    }
    for (const credential of [
      ENVIRONMENT.EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID,
      ENVIRONMENT.EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY,
      ENVIRONMENT.KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
      ENVIRONMENT.KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET
    ]) {
      assert.ok(!userData(joiningNode).includes(credential));
    }
    assert.ok(initializer.setup.includes('netplan apply'));
    assert.ok(initializer.token);
    assert.equal(server.token, initializer.token);
    assert.ok(initializer.agentToken);
    assert.notEqual(initializer.agentToken, initializer.token);
    assert.equal(server.agentToken, initializer.agentToken);
    assert.equal(worker.token, initializer.agentToken);
    assert.equal(worker.agentToken, '');
    for (const { k3sArguments } of [initializer, server]) {
      assert.ok(k3sArguments.includes('--flannel-backend=vxlan'));
      assert.ok(k3sArguments.includes('--flannel-iface=ens4'));
      assert.ok(k3sArguments.includes('--etcd-snapshot-schedule-cron=0 */6 * * *'));
      assert.ok(k3sArguments.includes(`--etcd-s3-access-key=${ENVIRONMENT.S3_ACCESS_KEY}`));
      assert.ok(k3sArguments.includes(`--etcd-s3-secret-key=${ENVIRONMENT.S3_SECRET_KEY}`));
      assert.ok(k3sArguments.includes(`--etcd-s3-folder=kubernetes/${name}/etcd`));
      assert.ok(k3sArguments.includes('--node-label=role=server'));
      assert.ok(k3sArguments.includes('--node-taint=role=server:NoSchedule'));
    }
    const literal = (key: string): unknown => {
      const prefix = `--from-literal=${key}=`;
      const argument = initializer.secret.find((value) => value.startsWith(prefix));
      assert.ok(argument, key);
      return parse(argument.slice(prefix.length));
    };
    assert.ok(initializer.secret.includes('external-secrets-aws'));
    assert.equal(literal('access-key-id'), ENVIRONMENT.EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID);
    assert.equal(literal('secret-access-key'), ENVIRONMENT.EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY);
    assert.deepEqual(literal('tailscale-oauth'), {
      oauth: {
        clientId: ENVIRONMENT.KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
        clientSecret: ENVIRONMENT.KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET
      }
    });
    assert.partialDeepStrictEqual(literal('operator-config'), {
      operatorConfig: { hostname: `dev-${name}` }
    });
    return initializer;
  };
  const [primary, east] = await Promise.all([
    settings('cluster', 'https://10.0.1.10:6443/ping'),
    settings('east', 'https://10.1.1.10:6443/ping')
  ]);
  assert.notEqual(primary.token, east.token);
  assert.notEqual(primary.agentToken, east.agentToken);
  assert.notEqual(primary.token, 'stage-token');
});

function cloudConfig(registration: Registration) {
  return parse(userData(registration), { version: '1.1' }) as {
    hostname: string;
    packages: string[];
    write_files: { path: string; content: string }[];
    runcmd: string[];
  };
}

const execFileAsync = promisify(execFile);

async function installK3s(
  registration: Registration,
  {
    answering = '',
    silentPings = 0,
    fail = '',
    firstPeerName = 'dev-fleet-server-10',
    firstPeerTags = ['tag:dev', 'tag:control-plane']
  } = {}
) {
  const { runcmd } = cloudConfig(registration);
  const directory = mkdtempSync(join(tmpdir(), 'k3s-install-'));
  try {
    const stubs = {
      netplan: `echo "netplan $*" >> "${directory}/setup"`,
      systemctl: `echo "systemctl $*" >> "${directory}/setup"`,
      nft: fail === 'nft' ? 'exit 41' : '[ "$*" = "-f /etc/nftables.conf" ]',
      tailscale: `case "$*" in
  "up "*) ${fail === 'login' ? 'exit 44' : `echo "$*" > "${directory}/login"`} ;;
  wait) ${fail === 'wait' ? 'exit 43' : ':'} ;;
  "ip -4") echo 100.100.1.23 ;;
  "ip -4 dev-fleet-server-10") echo 100.85.4.7 ;;
  "ip -4 dev-fleet-server-12")
    [ -f "${directory}/sleeps" ] || exit 1
    echo 100.90.3.1 ;;
  "whois --json 100.85.4.7")
    ${fail === 'whois' ? 'exit 45' : ':'}
    echo '{"Node":{"Name":${JSON.stringify(firstPeerName + '.lab.invalid.')},"Tags":${JSON.stringify(fail === 'malformed-tags' ? 'tag:dev tag:control-plane' : firstPeerTags)}},"UserProfile":{"DisplayName":"tag:control-plane"}}' ;;
  "whois --json 100.90.3.1")
    echo '{"Node":{"Name":"dev-fleet-server-12.lab.invalid.","Tags":["tag:control-plane","tag:ec2","tag:dev"]}}' ;;
  *) exit 1 ;;
esac`,
      curl: `case "$1" in -*f*) ;; *) exit 1 ;; esac
for argument in "$@"; do url="$argument"; done
case "$url" in
  https://tailscale.com/install.sh) ${fail === 'tailscale-download' ? 'exit 22' : ':'} ;;
  https://get.k3s.io)
    printf '%s\\n' 'printf "%s\\0" "$K3S_TOKEN" "$K3S_AGENT_TOKEN" "$@" > "${directory}/k3s-arguments"'
    ${fail === 'k3s-download' ? 'exit 22' : ':'} ;;
  https://*:6443/ping)
    echo "$url" >> "${directory}/pings"
    [ "$(wc -l < "${directory}/pings")" -gt ${silentPings} ] || exit 7
    case " ${answering} " in *" $url "*) ;; *) exit 7 ;; esac ;;
  *) exit 1 ;;
esac`,
      kubectl: `if [ "$1 $2" = "create secret" ]; then printf '%s\\0' "$@" >> "${directory}/secret"; fi`,
      sleep: `echo >> "${directory}/sleeps"
[ "$(wc -l < "${directory}/sleeps")" -lt 3 ] || exit 42`
    };
    for (const [command, body] of Object.entries(stubs)) {
      writeFileSync(join(directory, command), `#!/bin/sh\n${body}\n`);
      chmodSync(join(directory, command), 0o755);
    }

    await execFileAsync('sh', ['-c', runcmd.join('\n')], {
      env: { PATH: `${directory}:/usr/bin:/bin` },
      timeout: 10_000
    });
    const [token, agentToken, ...k3sArguments] = readFileSync(
      join(directory, 'k3s-arguments'),
      'utf8'
    )
      .split('\0')
      .slice(0, -1);
    return {
      token,
      agentToken,
      k3sArguments,
      setup: readFileSync(join(directory, 'setup'), 'utf8').trim().split('\n'),
      secret: readFileSync(join(directory, 'secret'), { encoding: 'utf8', flag: 'a+' }).split('\0'),
      login: readFileSync(join(directory, 'login'), 'utf8').trim(),
      pings: readFileSync(join(directory, 'pings'), { encoding: 'utf8', flag: 'a+' })
        .trim()
        .split('\n')
    };
  } finally {
    rmSync(directory, { recursive: true });
  }
}

void test('cloud-init rejects a missing template variable', () => {
  assert.throws(
    () => renderCloudInit({ config: 'ip saddr ${PRIVATE_IP_RANGE} accept', environment: {} }),
    /PRIVATE_IP_RANGE/
  );
});

void test('a lone server without initialize waits instead of starting a cluster', async () => {
  const registrations = await deployOvh({
    cluster: cluster({ servers: [10] }),
    fleet: ovhServers([{ machine: TAILNET_VM, octetIds: [10] }])
  });

  await Promise.all([
    assert.rejects(installK3s(registrations.get('cluster-control-plane-10')!), { code: 42 }),
    assert.rejects(installK3s(registrations.get('fleet-server-10')!), { code: 42 })
  ]);
});

void test('only root on the host can reach IPv4 and IPv6 instance metadata', async () => {
  const registrations = await deployOvh({ cluster: cluster({ servers: [10], initialize: 10 }) });
  const config = cloudConfig(registrations.get('cluster-control-plane-10')!);
  const rules = config.write_files.find(({ path }) => path === '/etc/nftables.conf')!.content;

  for (const hook of ['forward', 'output']) {
    const chain = rules.split(/\n\s*chain /).find((block) => block.includes(`hook ${hook} `));
    assert.ok(chain, hook);
    const restriction = hook === 'output' ? 'meta skuid != 0 ' : '';
    assert.ok(chain.includes(`ip daddr 169.254.169.254 ${restriction}drop`));
    assert.ok(chain.includes(`ip6 daddr { fe80::a9fe:a9fe, fd00:ec2::254 } ${restriction}drop`));
  }
});

void test('a failed firewall or tailnet setup stops the bootstrap before K3s', async () => {
  const registrations = await deployCluster({ servers: [10], initialize: 10 });
  const server = registrations.get('cluster-control-plane-10')!;
  await Promise.all([
    assert.rejects(installK3s(server, { fail: 'nft' }), { code: 41 }),
    assert.rejects(installK3s(server, { fail: 'tailscale-download' }), { code: 22 }),
    assert.rejects(installK3s(server, { fail: 'login' }), { code: 44 })
  ]);
});

void test('a failed K3s download stops cloud-init on every role', async () => {
  const initial = await deployCluster({ servers: [10], initialize: 10 });
  const grown = await deployCluster({
    servers: [10, 11],
    workers: [{ machine: SMALL, octetIds: [20] }]
  });
  await Promise.all(
    [
      initial.get('cluster-control-plane-10')!,
      grown.get('cluster-control-plane-11')!,
      grown.get('cluster-worker-20')!
    ].map((node) =>
      assert.rejects(
        installK3s(node, { answering: 'https://10.0.1.10:6443/ping', fail: 'k3s-download' }),
        { code: 22 }
      )
    )
  );
});

void test('only the initializing node starts a cluster; the rest join the first server to answer', async () => {
  const initial = await deployCluster({ servers: [10], initialize: 10 });
  const grown = await deployCluster({
    servers: [10, 11, 12],
    workers: [{ machine: SMALL, octetIds: [20] }]
  });
  const instance = grown.get('cluster-worker-20')!;
  const [initializer, server, worker] = await Promise.all([
    installK3s(initial.get('cluster-control-plane-10')!),
    installK3s(grown.get('cluster-control-plane-12')!, {
      answering: 'https://10.0.1.11:6443/ping',
      silentPings: 2
    }),
    installK3s(instance, {
      answering: 'https://10.0.1.10:6443/ping https://10.0.1.12:6443/ping'
    })
  ]);

  assert.deepEqual(initializer.k3sArguments.slice(0, 2), ['server', '--cluster-init']);
  assert.ok(!initializer.k3sArguments.some((argument) => argument.startsWith('--server=')));

  assert.deepEqual(server.pings, [
    'https://10.0.1.10:6443/ping',
    'https://10.0.1.11:6443/ping',
    'https://10.0.1.10:6443/ping',
    'https://10.0.1.11:6443/ping'
  ]);
  assert.deepEqual(server.k3sArguments.slice(0, 2), ['server', '--server=https://10.0.1.11:6443']);
  assert.ok(!server.k3sArguments.includes('--cluster-init'));
  assert.ok(server.k3sArguments.includes('--node-ip=10.0.1.12'));

  assert.equal(instance.inputs.name, 'dev-cluster-worker-20');
  assert.match(userData(instance), /^hostname: dev-cluster-worker-20$/m);
  assert.deepEqual(grown.get('cluster-worker-20-tailnet-key')!.inputs.tags, [
    'tag:ovh',
    'tag:dev',
    'tag:worker'
  ]);
  assert.deepEqual(worker.k3sArguments, [
    'agent',
    '--server=https://10.0.1.10:6443',
    '--node-ip=10.0.1.20',
    '--flannel-iface=ens4',
    '--node-label=role=db',
    '--node-taint=role=db:NoSchedule'
  ]);
});

class StubResource extends pulumi.CustomResource {}

type Latitude = { machine: { provider: 'latitude'; plan: string; site: string } };
type Vultr = { machine: { provider: 'vultr'; kind: 'vm' | 'metal'; plan: string; region: string } };
type Linode = { machine: { provider: 'linode'; type: string; region: string } };
type Fleet =
  ovh.Ovh | hetzner.Hetzner | ec2.Ec2 | digitalocean.DigitalOcean | Latitude | Vultr | Linode;
const providers: Providers<Fleet> = {
  ovh,
  hetzner,
  ec2,
  digitalocean,
  vultr: {
    createMachine({ node, renderUserData, options }) {
      const { kind, plan, region } = node.machine;
      new StubResource(
        kind === 'metal'
          ? 'vultr:index/bareMetalServer:BareMetalServer'
          : 'vultr:index/instance:Instance',
        node.name,
        { hostname: node.hostname, osId: 2284, plan, region, userData: renderUserData() },
        { ...options, ignoreChanges: ['userData', 'osId'], replaceOnChanges: ['plan'] }
      );
    }
  },
  linode: {
    createMachine({ node, renderUserData, options }) {
      const { type, region } = node.machine;
      const userData = renderUserData().apply((data) => Buffer.from(data).toString('base64'));
      new StubResource(
        'linode:index/instance:Instance',
        node.name,
        {
          label: node.hostname,
          image: 'linode/ubuntu24.04',
          authorizedUsers: ['example'],
          type,
          region,
          metadatas: [{ userData }]
        },
        { ...options, ignoreChanges: ['metadatas', 'image'], replaceOnChanges: ['type', 'region'] }
      );
    }
  },
  latitude: {
    createMachine({ node, renderUserData, options }) {
      const data = new StubResource(
        'latitudesh:index:UserData',
        `${node.name}-user-data`,
        {
          description: node.hostname,
          content: renderUserData().apply((data) => Buffer.from(data).toString('base64'))
        },
        {
          protect: options.protect,
          retainOnDelete: options.retainOnDelete,
          hooks: { beforeCreate: options.hooks?.beforeCreate },
          ignoreChanges: ['content']
        }
      );
      new StubResource(
        'latitudesh:index:Server',
        node.name,
        {
          project: 'proj_example',
          billing: 'hourly',
          hostname: node.hostname,
          plan: node.machine.plan,
          site: node.machine.site,
          operating_system: 'ubuntu_24_04_x64_lts',
          user_data: data.id
        },
        options
      );
    }
  }
};

const INSTANCE = ec2.vm({
  instanceType: 't3.medium',
  ami: 'ami-0123456789abcdef0',
  subnetId: 'subnet-123',
  securityGroupIds: ['sg-123']
});
const DROPLET = digitalocean.vm({ size: 's-2vcpu-4gb', region: 'nyc3' });

function createFleet({
  initialize,
  retiring,
  latitude = [21],
  instances = [],
  droplets = [30],
  linodes = [32],
  neighbors = {}
}: {
  initialize?: number;
  retiring?: number[];
  latitude?: number[];
  instances?: number[];
  droplets?: number[];
  linodes?: number[];
  neighbors?: Record<string, Cluster<Fleet>>;
} = {}) {
  const cluster: Cluster<Fleet> = {
    network: 'tailnet',
    initialize,
    retiring,
    pools: {
      server: {
        role: 'control-plane',
        machines: [
          { machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }), octetIds: [10] },
          { machine: TAILNET_VM, octetIds: initialize ? [] : [11] },
          { machine: INSTANCE, octetIds: initialize ? [] : [12] }
        ]
      },
      database: {
        role: 'worker',
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule'],
        machines: [
          { machine: METAL, octetIds: [20] },
          {
            machine: { provider: 'latitude', plan: 'm4-metal-medium', site: 'ASH' },
            octetIds: latitude
          },
          { machine: INSTANCE, octetIds: instances },
          {
            machine: { provider: 'vultr', kind: 'metal', plan: 'vbm-4c-32gb', region: 'ewr' },
            octetIds: [23]
          }
        ]
      },
      worker: {
        role: 'worker',
        machines: [
          { machine: DROPLET, octetIds: droplets },
          {
            machine: { provider: 'vultr', kind: 'vm', plan: 'vc2-1c-2gb', region: 'sea' },
            octetIds: [31]
          },
          {
            machine: { provider: 'linode', type: 'g6-standard-2', region: 'us-east' },
            octetIds: linodes
          }
        ]
      }
    }
  };
  createClusters({ ...CLUSTER_DEFAULTS, providers, clusters: { ...neighbors, fleet: cluster } });
}

void test('tailnet joins require the requested server name, stage and control-plane role', async () => {
  const fleet = await deployFleet();
  const cases = [
    { firstPeerTags: ['tag:dev', 'tag:worker'] },
    { firstPeerTags: ['tag:dev', 'tag:control-plane-test'] },
    { firstPeerTags: ['tag:prod', 'tag:control-plane'] },
    { firstPeerTags: [] },
    { fail: 'malformed-tags' },
    { firstPeerName: 'dev-fleet-server-10-1' },
    { firstPeerName: 'dev-other-server-10' },
    { fail: 'whois' }
  ];
  await Promise.all(
    cases.map(async (options) => {
      const joining = await installK3s(fleet.get('fleet-worker-32')!, {
        ...options,
        answering: 'https://100.85.4.7:6443/ping https://100.90.3.1:6443/ping'
      });
      assert.deepEqual(joining.pings, ['https://100.90.3.1:6443/ping']);
      assert.deepEqual(joining.k3sArguments.slice(0, 2), [
        'agent',
        '--server=https://100.90.3.1:6443'
      ]);
    })
  );
});

void test('Hetzner VMs share one Tailscale firewall per cluster across locations', async () => {
  const machine = hetzner.vm({ serverType: 'cx33', location: 'fsn1' });
  const resources = await deployFleet({
    neighbors: {
      other: {
        network: 'tailnet',
        retiring: [10],
        pools: {
          server: { role: 'control-plane', machines: [{ machine, octetIds: [10] }] },
          worker: {
            role: 'worker',
            machines: [
              { machine: hetzner.vm({ serverType: 'cx33', location: 'hel1' }), octetIds: [20] }
            ]
          }
        }
      },
      empty: {
        network: 'tailnet',
        pools: { server: { role: 'control-plane', machines: [{ machine, octetIds: [] }] } }
      }
    }
  });
  const firewalls = [...resources].filter(([, { type }]) => type === FIREWALL);
  assert.deepEqual(firewalls.map(([name]) => name).sort(), ['fleet-firewall', 'other-firewall']);
  for (const [, firewall] of firewalls) {
    assert.equal(firewall.protect, true);
    assert.equal(firewall.retainOnDelete, true);
    assert.deepEqual(firewall.inputs.rules, [
      { direction: 'in', protocol: 'udp', port: '41641', sourceIps: ['0.0.0.0/0', '::/0'] }
    ]);
  }
  const other = resources.get('other-server-10')!;
  const worker = resources.get('other-worker-20')!;
  const fleet = resources.get('fleet-server-10')!;
  assert.deepEqual(worker.inputs.firewallIds, other.inputs.firewallIds);
  assert.notDeepEqual(fleet.inputs.firewallIds, other.inputs.firewallIds);
  assert.ok(other.dependencies.includes('other-firewall'));
  assert.ok(worker.dependencies.includes('other-firewall'));
  assert.ok(fleet.dependencies.includes('fleet-firewall'));
});

void test('Droplets depend on one tagged Tailscale firewall per cluster across regions', async () => {
  const resources = await deployFleet({
    neighbors: {
      other: {
        network: 'tailnet',
        retiring: [10],
        pools: {
          server: {
            role: 'control-plane',
            machines: [
              { machine: DROPLET, octetIds: [10] },
              { machine: digitalocean.vm({ size: 's-2vcpu-4gb', region: 'sfo3' }), octetIds: [11] }
            ]
          }
        }
      }
    }
  });
  for (const type of [DIGITALOCEAN_TAG, DIGITALOCEAN_FIREWALL]) {
    assert.equal([...resources.values()].filter((resource) => resource.type === type).length, 2);
  }

  const addresses = ['0.0.0.0/0', '::/0'];
  for (const [cluster, nodes] of [
    ['fleet', ['fleet-worker-30']],
    ['other', ['other-server-10', 'other-server-11']]
  ] as const) {
    const tag = `${cluster}-digitalocean-tag`;
    const name = `${cluster}-digitalocean-firewall`;
    const firewall = resources.get(name)!;
    for (const resource of [resources.get(tag)!, firewall]) {
      assert.equal(resource.protect, true);
      assert.equal(resource.retainOnDelete, true);
    }
    assert.equal(resources.get(tag)!.type, DIGITALOCEAN_TAG);
    assert.equal(firewall.type, DIGITALOCEAN_FIREWALL);
    assert.deepEqual(firewall.dependencies, [tag]);
    assert.deepEqual(firewall.inputs.tags, [`${tag}-id`]);
    assert.deepEqual(firewall.inputs.inboundRules, [
      { protocol: 'udp', portRange: '41641', sourceAddresses: addresses }
    ]);
    assert.deepEqual(firewall.inputs.outboundRules, [
      { protocol: 'tcp', portRange: '1-65535', destinationAddresses: addresses },
      { protocol: 'udp', portRange: '1-65535', destinationAddresses: addresses },
      { protocol: 'icmp', destinationAddresses: addresses }
    ]);
    for (const node of nodes) {
      const droplet = resources.get(node)!;
      assert.deepEqual(droplet.inputs.tags, firewall.inputs.tags);
      assert.ok(droplet.dependencies.includes(name), node);
      assert.ok(resources.get(`${node}-tailnet-key`)!.dependencies.includes(name), node);
    }
  }
});

void test('VMs and bare metal join one tailnet cluster across providers', async () => {
  const instances = [22];
  const initial = await deploy(() => createFleet({ initialize: 10, instances }));
  const grown = await deployFleet({ instances });
  assert.deepEqual(addedNames(initial, grown), [
    'fleet-11',
    'fleet-12',
    'fleet-server-11',
    'fleet-server-11-tailnet-key',
    'fleet-server-12',
    'fleet-server-12-tailnet-key',
    'fleet-us-west-or-1-security-group'
  ]);
  assert.notEqual(
    userData(initial.get('fleet-database-22')!),
    userData(grown.get('fleet-database-22')!)
  );
  assertUntouched(initial, grown);
  assert.ok(![...initial.keys()].some((name) => name.endsWith('-vrack')));
  assert.ok(machineResources(grown).every(([, { protect }]) => protect));

  const first = initial.get('fleet-server-10')!;
  assert.equal(first.type, 'hcloud:index/server:Server');
  assert.equal(first.inputs.image, 'ubuntu-24.04');
  assert.deepEqual(diffedInputs(first), {
    deleteProtection: true,
    rebuildProtection: true,
    name: 'dev-fleet-server-10',
    serverType: 'cx33',
    location: 'fsn1',
    firewallIds: [1]
  });
  assert.deepEqual(first.replaceOnChanges, ['serverType']);
  assert.deepEqual(first.dependencies, [
    'fleet-10',
    'fleet-firewall',
    'fleet-server-10-tailnet-key'
  ]);
  const vm = grown.get('fleet-server-11')!;
  assert.equal(vm.inputs.region, 'US-WEST-OR-1');
  assert.deepEqual(vm.inputs.networks, [{ autoAssignPublicIp: true }]);
  const group = grown.get('fleet-us-west-or-1-security-group')!;
  assert.equal(group.type, SECURITY_GROUP);
  assert.deepEqual(vm.inputs.securityGroupIds, ['fleet-us-west-or-1-security-group-id']);
  assert.deepEqual(group.inputs.rules, [
    {
      direction: 'INGRESS',
      ethernetType: 'IPV4',
      protocol: 'UDP',
      portRangeMin: 41641,
      portRangeMax: 41641,
      remoteIpPrefix: '0.0.0.0/0'
    },
    {
      direction: 'INGRESS',
      ethernetType: 'IPV6',
      protocol: 'UDP',
      portRangeMin: 41641,
      portRangeMax: 41641,
      remoteIpPrefix: '::/0'
    }
  ]);
  const instance = grown.get('fleet-server-12')!;
  assert.equal(instance.type, 'aws:ec2/instance:Instance');
  assert.deepEqual(diffedInputs(instance), {
    disableApiTermination: true,
    tags: { Name: 'dev-fleet-server-12' },
    instanceType: 't3.medium',
    ami: 'ami-0123456789abcdef0',
    subnetId: 'subnet-123',
    vpcSecurityGroupIds: ['sg-123'],
    rootBlockDevice: { encrypted: true },
    metadataOptions: { httpTokens: 'required', httpPutResponseHopLimit: 1 }
  });
  assert.deepEqual(instance.replaceOnChanges, ['instanceType']);
  assert.deepEqual(instance.dependencies, ['fleet-12', 'fleet-server-12-tailnet-key']);
  const droplet = grown.get('fleet-worker-30')!;
  assert.equal(droplet.type, 'digitalocean:index/droplet:Droplet');
  assert.equal(droplet.inputs.name, 'dev-fleet-worker-30');
  assert.equal(droplet.inputs.image, 'ubuntu-24-04-x64');
  assert.equal(droplet.inputs.size, 's-2vcpu-4gb');
  assert.equal(droplet.inputs.region, 'nyc3');
  assert.match(userData(droplet), /^#cloud-config\n/);
  assert.deepEqual(new Set(droplet.ignoreChanges), new Set(['image', 'userData']));
  assert.deepEqual(droplet.replaceOnChanges, ['size']);
  assert.ok(droplet.dependencies.includes('fleet-30'));
  const hardware = 'ovh:ns1.example.com';
  const assignment = grown.get(hardware)!;
  assert.equal(assignment.type, STASH);
  assert.deepEqual(assignment.beforeUpdate, ['refuse-reassign']);
  assert.equal(assignment.inputs.input, 'fleet-database-20');
  assert.deepEqual(grown.get('fleet-database-20')!.dependencies, [
    'fleet-20',
    'fleet-database-20-tailnet-key',
    hardware
  ]);
  assert.deepEqual(grown.get('fleet-database-20-tailnet-key')!.dependencies, [
    'fleet-20',
    hardware
  ]);

  assert.equal(grown.get('fleet-database-20-tailnet-key')!.inputs.expiry, 5400);
  const latitude = grown.get('fleet-database-21-user-data')!;
  for (const [node, service] of [
    [first, 'k3s'],
    [latitude, 'k3s-agent']
  ] as const) {
    const { packages, write_files: files } = cloudConfig(node);
    assert.ok(packages.includes('jq'));
    const firewall = files.find(({ path }) => path === '/etc/nftables.conf')!.content;
    assert.match(firewall, /iifname { "lo", "cni0", "tailscale0" } accept/);
    assert.doesNotMatch(firewall, /iifname .* ip saddr/);
    for (const hook of ['prerouting', 'input']) {
      const chain = firewall.split(/\n\s*chain /).find((block) => block.includes(`hook ${hook} `));
      assert.ok(chain?.includes('iifname "flannel*" accept'), hook);
    }
    const dropIn = files.find(
      ({ path }) => path === `/etc/systemd/system/${service}.service.d/tailscale.conf`
    );
    assert.ok(dropIn, service);
    const unit = Buffer.from(dropIn.content, 'base64').toString();
    assert.match(unit, /^Requires=tailscale-online\.target$/m);
    assert.match(unit, /^After=tailscale-online\.target$/m);
  }

  const workers = [
    ['fleet-database-20', 'ovh'],
    ['fleet-database-21', 'latitude'],
    ['fleet-database-22', 'ec2'],
    ['fleet-database-23', 'vultr'],
    ['fleet-worker-30', 'digitalocean'],
    ['fleet-worker-31', 'vultr'],
    ['fleet-worker-32', 'linode']
  ] as const;
  const [, , initializer, vmJoin, instanceJoin, ...workerInstalls] = await Promise.all([
    assert.rejects(installK3s(first, { fail: 'wait' }), { code: 43 }),
    assert.rejects(installK3s(latitude), { code: 42 }),
    installK3s(first),
    installK3s(vm, { answering: 'https://100.85.4.7:6443/ping' }),
    installK3s(instance, { answering: 'https://100.85.4.7:6443/ping' }),
    ...workers.map(([node, provider]) =>
      installK3s(provider === 'latitude' ? latitude : grown.get(node)!, {
        answering: 'https://100.90.3.1:6443/ping'
      })
    )
  ]);

  assert.deepEqual(initializer.k3sArguments.slice(0, 2), ['server', '--cluster-init']);
  assert.ok(initializer.setup.includes('systemctl daemon-reload'));
  for (const { token, k3sArguments } of [vmJoin, instanceJoin]) {
    assert.equal(token, initializer.token);
    assert.deepEqual(k3sArguments.slice(0, 2), ['server', '--server=https://100.85.4.7:6443']);
  }
  for (const { k3sArguments } of [initializer, vmJoin, instanceJoin]) {
    assert.ok(k3sArguments.includes('--node-ip=100.100.1.23'));
    assert.ok(k3sArguments.includes('--advertise-address=100.100.1.23'));
    assert.ok(k3sArguments.includes('--tls-san=100.100.1.23'));
    assert.ok(k3sArguments.includes('--flannel-backend=wireguard-native'));
    assert.ok(k3sArguments.includes('--flannel-iface=tailscale0'));
  }

  for (const [index, [node, provider]] of workers.entries()) {
    const data = provider === 'latitude' ? latitude : grown.get(node)!;
    const database = node.startsWith('fleet-database-');
    assert.deepEqual(grown.get(`${node}-tailnet-key`)!.inputs.tags, [
      `tag:${provider}`,
      'tag:dev',
      'tag:worker'
    ]);
    const worker = workerInstalls[index];
    assert.equal(worker.token, initializer.agentToken);
    assert.ok(!userData(data).includes(initializer.token));
    assert.equal(
      worker.login,
      `up --ssh --authkey ${node}-tailnet-key-key --hostname dev-${node} --accept-dns=false`
    );
    assert.deepEqual(worker.pings, [
      'https://100.85.4.7:6443/ping',
      'https://100.85.4.7:6443/ping',
      'https://100.90.3.1:6443/ping'
    ]);
    assert.deepEqual(worker.k3sArguments, [
      'agent',
      '--server=https://100.90.3.1:6443',
      '--node-ip=100.100.1.23',
      '--flannel-iface=tailscale0',
      ...(database ? ['--node-label=role=db', '--node-taint=role=db:NoSchedule'] : [])
    ]);
  }
});

for (const [retiring, machine, ...released] of [
  [10, 'fleet-server-10', 'fleet-firewall'],
  [11, 'fleet-server-11', 'fleet-us-west-or-1-security-group'],
  [12, 'fleet-server-12'],
  [20, 'fleet-database-20'],
  [21, 'fleet-database-21'],
  [23, 'fleet-database-23'],
  [30, 'fleet-worker-30', 'fleet-digitalocean-tag', 'fleet-digitalocean-firewall'],
  [31, 'fleet-worker-31'],
  [32, 'fleet-worker-32']
] as const) {
  void test(`retiring ${machine} releases its resources and any firewall it alone uses`, async () => {
    const resources = await deployFleet({ retiring: [retiring] });
    const hetzner = resources.get('fleet-server-10')!.inputs;
    assert.equal(hetzner.deleteProtection, retiring !== 10);
    assert.equal(hetzner.rebuildProtection, retiring !== 10);
    assert.equal(resources.get('fleet-server-12')!.inputs.disableApiTermination, retiring !== 12);
    for (const [name, resource] of resources) {
      const retired =
        name.startsWith(machine) ||
        name === `fleet-${retiring}` ||
        (retiring === 20 && name === 'ovh:ns1.example.com');
      const protectedResource =
        resource.type !== STASH && !retired && !released.some((filter) => name === filter);
      assert.equal(resource.retainOnDelete, protectedResource, name);
      assert.equal(resource.protect, protectedResource, name);
      assert.deepEqual(resource.beforeCreate, retired ? ['refuse-create'] : [], name);
      assert.deepEqual(resource.beforeDelete, name === machine ? ['leave-cluster'] : [], name);
    }
  });
}

void test('replacing Latitude with EC2 leaves other nodes and a neighboring vRack alone', async () => {
  const neighbor = cluster({ servers: [10], initialize: 10 });
  const alone = await deployOvh({ cluster: neighbor });
  const together = (fleet: Parameters<typeof createFleet>[0]) =>
    deployFleet({ ...fleet, neighbors: { cluster: neighbor } });
  const before = await together({});
  const added = await together({ instances: [22] });
  const retiring = await together({ instances: [22], retiring: [21] });
  const after = await together({ instances: [22], latitude: [] });

  assertUntouched(alone, before);
  const [vrackServer, tailnetServer] = await Promise.all([
    installK3s(alone.get('cluster-control-plane-10')!),
    installK3s(before.get('fleet-server-10')!, { answering: 'https://100.90.3.1:6443/ping' })
  ]);
  assert.notEqual(vrackServer.token, tailnetServer.token);
  assert.deepEqual(addedNames(before, added), [
    'fleet-22',
    'fleet-database-22',
    'fleet-database-22-tailnet-key'
  ]);
  assert.equal(added.get('fleet-database-22')!.type, 'aws:ec2/instance:Instance');
  assertUntouched(before, added);
  assertUntouched(added, retiring);
  assertUntouched(after, retiring);
  assert.deepEqual(addedNames(after, retiring), [
    'fleet-21',
    'fleet-database-21',
    'fleet-database-21-tailnet-key',
    'fleet-database-21-user-data'
  ]);
});

void test('scaling Linode to replace a Droplet preserves the rest of the fleet', async () => {
  const before = await deployFleet();
  const linodes = [32, 33];
  const added = await deployFleet({ linodes });
  const retiring = await deployFleet({ linodes, retiring: [30] });
  const after = await deployFleet({ linodes, droplets: [] });

  assert.deepEqual(addedNames(before, added), [
    'fleet-33',
    'fleet-worker-33',
    'fleet-worker-33-tailnet-key'
  ]);
  assertUntouched(before, added);
  assertUntouched(added, retiring);
  assertUntouched(after, retiring);
  assert.deepEqual(addedNames(after, retiring), [
    'fleet-30',
    'fleet-digitalocean-firewall',
    'fleet-digitalocean-tag',
    'fleet-worker-30',
    'fleet-worker-30-tailnet-key'
  ]);
  assert.ok(machineResources(after).every(([, { protect }]) => protect));
  for (const [name, resource] of machineResources(retiring)) {
    assert.equal(resource.protect, !name.startsWith('fleet-worker-30'), name);
  }
});

void test('a provider outside this repository gets its nodes through the same cluster code', async () => {
  type Fake = {
    machine: { provider: 'fake'; size: string };
    network: { provider: 'fake'; cidr: string };
    resources: string;
  };

  const providers: Providers<ovh.Ovh | Fake> = {
    ovh,
    fake: {
      createNetwork: ({ name, network }) => `${name} ${network.cidr}`,
      createMachine: ({ node, network, renderUserData, options }) => {
        new StubResource(
          'fake:index:Machine',
          node.name,
          {
            network,
            size: node.machine.size,
            address: node.privateIp,
            userData:
              network !== undefined
                ? renderUserData({ privateInterface: 'eth1', netplan: {} })
                : renderUserData()
          },
          options
        );
      }
    }
  };

  const pools: Cluster<Fake>['pools'] = {
    server: {
      role: 'control-plane',
      machines: [{ machine: { provider: 'fake', size: 'small' }, octetIds: [10] }]
    }
  };
  const registrations = await deploy(() =>
    createClusters({
      ...CLUSTER_DEFAULTS,
      clusters: {
        east: { network: { provider: 'fake', cidr: '10.9.0.0/16' }, initialize: 10, pools },
        west: { network: 'tailnet', initialize: 10, pools }
      },
      providers
    })
  );

  for (const cluster of ['east', 'west']) {
    const name = `${cluster}-server-10`;
    const machine = registrations.get(name)!;
    assert.equal(machine.type, 'fake:index:Machine');
    assert.ok(machine.protect);
    assert.equal(machine.inputs.size, 'small');
    const assignment = registrations.get(`${cluster}-10`)!;
    assert.equal(assignment.type, STASH);
    assert.equal(assignment.protect, false);
    const key = registrations.get(`${name}-tailnet-key`)!;
    assert.equal(key.type, 'tailscale:index/tailnetKey:TailnetKey');
    assert.ok(key.protect);
    assert.deepEqual(key.inputs.tags, ['tag:fake', 'tag:dev', 'tag:control-plane']);
  }

  const east = registrations.get('east-server-10')!;
  const west = registrations.get('west-server-10')!;
  const [eastInstall, westInstall] = await Promise.all([installK3s(east), installK3s(west)]);
  assert.equal(east.inputs.network, 'east 10.9.0.0/16');
  assert.equal(east.inputs.address, '10.9.1.10');
  assert.ok(eastInstall.k3sArguments.includes('--flannel-iface=eth1'));

  assert.equal(west.inputs.network, undefined);
  assert.equal(west.inputs.address, undefined);
  assert.ok(westInstall.k3sArguments.includes('--flannel-iface=tailscale0'));
});
