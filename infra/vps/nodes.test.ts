import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { createHash, randomUUID } from 'node:crypto';
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { promisify } from 'node:util';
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
import { readInventory, type Inventory } from './state.ts';

type Registration = {
  type: string;
  inputs: Record<string, unknown>;
  dependencies: string[];
  deletedWith: string;
  outputs?: Record<string, unknown>;
  protect: boolean | undefined;
  retainOnDelete: boolean | undefined;
  ignoreChanges: string[];
  replaceOnChanges: string[];
  beforeCreate: string[];
  beforeUpdate: string[];
  beforeDelete: string[];
};

const VRACK_INTERFACE = {
  enabled: true,
  mode: 'vrack',
  uuid: 'private',
  nics: ['02:00:00:00:00:03']
};

type Invoke = { token: string; inputs: Record<string, unknown> };

function stackResource(type: string, name: string) {
  return { urn: `urn:pulumi:dev::project::${type}::${name}`, type };
}

function checkpoint(resources?: unknown[]) {
  return JSON.stringify({
    version: resources ? 4 : 3,
    features: resources ? ['hooks'] : undefined,
    deployment: { manifest: { version: 'v3.276.0' }, resources }
  });
}

async function readCheckpoint<M>(stdout: string, exitCode: number) {
  const directory = mkdtempSync(join(tmpdir(), 'vps-checkpoint-'));
  const path = process.env.PATH;
  try {
    writeFileSync(join(directory, 'pulumi.json'), stdout);
    writeFileSync(
      join(directory, 'pulumi'),
      `#!/bin/sh
[ "$*" = 'stack export --stack dev --non-interactive' ] || exit 2
/bin/cat "$0.json"
[ ${exitCode} = 0 ] || echo "private diagnostic" >&2
exit ${exitCode}
`,
      { mode: 0o700 }
    );
    process.env.PATH = directory;
    return await readInventory<M>();
  } finally {
    process.env.PATH = path;
    rmSync(directory, { recursive: true });
  }
}

type DeployOptions = {
  stdout?: string;
  exitCode?: number;
  failing?: string;
  previous?: Map<string, Registration>;
  config?: Record<string, string>;
  vnis?: (typeof VRACK_INTERFACE)[];
  images?: { name: string; id: string }[];
  invokes?: Invoke[];
  device?: Partial<tailscale.GetDeviceResult>;
  outputs?: Record<string, Record<string, unknown>>;
};

async function deploy<M = ovh.Ovh['machine']>(
  register: (inventory: Inventory<M>) => string[] | void,
  {
    failing,
    config = {},
    vnis,
    images,
    invokes,
    device,
    outputs = {
      'mixed-worker-3': { privateIp: '10.67.9.39' },
      'mixed-worker-6': { privateIp: '10.67.9.12' }
    },
    previous = new Map<string, Registration>(),
    stdout = checkpoint(
      [...previous].map(([name, { type, inputs, outputs }]) => ({
        ...stackResource(type, name),
        outputs: type === STASH ? { input: inputs.input, output: inputs.input } : outputs
      }))
    ),
    exitCode = 0
  }: DeployOptions = {}
) {
  const imageId = randomUUID();
  let hcloudId = 0;
  await pulumi.runtime.setMocks(
    {
      newResource: ({ name, type, inputs }) => {
        if (name === failing) throw new Error(`Failed to update ${name}`);
        return {
          id: type === FIREWALL || type === HCLOUD_NETWORK ? String(++hcloudId) : `${name}-id`,
          state: { ...(inputs as Record<string, unknown>), key: `${name}-key`, ...outputs[name] }
        };
      },
      call: ({ token, inputs }) => {
        assert.notEqual(token, 'pulumi:pulumi:readStackResourceOutputs');
        invokes?.push({ token, inputs: inputs as Record<string, unknown> });
        if (token === GET_DEVICE) {
          const { name } = inputs as tailscale.GetDeviceArgs;
          const [hostname] = name!.split('.');
          const node = hostname.slice('dev-'.length);
          assert.ok(registrations.has(node), node);
          return {
            name,
            hostname,
            nodeId: `node-${hostname}`,
            authorized: true,
            tags: registrations.get(`${node}-tailnet-key`)!.inputs.tags,
            ...device
          };
        }
        if (token === 'hcloud:index/getLocation:getLocation') return { networkZone: 'eu-central' };
        if (token === 'aws:ec2/getVpc:getVpc') return { id: 'vpc-123', cidrBlock: '10.67.0.0/16' };
        if (token === 'aws:ec2/getSubnet:getSubnet') {
          return { vpcId: 'vpc-123', cidrBlock: '10.67.9.0/24' };
        }
        if (token === 'aws:ec2/getRouteTables:getRouteTables') return { ids: ['rtb-123'] };
        if (token === 'aws:ec2/getRoute:getRoute') return { gatewayId: 'local' };
        if (token === 'digitalocean:index/getVpc:getVpc') {
          if ((inputs as { id: string }).id === 'vpc-db') {
            return { id: 'vpc-db', region: 'nyc3', ipRange: '10.66.16.0/20' };
          }
          return { id: 'vpc-nyc', region: 'nyc3', ipRange: '10.66.0.0/20' };
        }
        if (token === 'ovh:CloudProject/getVRack:getVRack') {
          return { id: 'pn-123', serviceName: 'p' };
        }
        if (token === 'ovh:index/getCloudNetworkPrivateVracks:getCloudNetworkPrivateVracks') {
          return {
            networks: [
              { id: 'other', currentState: { vlanId: 99, location: { region: 'US-EAST-VA-1' } } },
              { id: 'existing', currentState: { vlanId: 11, location: { region: 'US-EAST-VA-1' } } }
            ]
          };
        }
        if (
          token === 'ovh:index/getCloudNetworkPrivateVrackSubnet:getCloudNetworkPrivateVrackSubnet'
        ) {
          return { currentState: { cidr: '10.0.0.0/16', location: { region: 'US-EAST-VA-1' } } };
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
    },
    'project',
    'dev'
  );
  pulumi.runtime.setAllConfig(config);
  const monitor: unknown = pulumi.runtime.getMonitor();
  assert.ok(monitor instanceof MockMonitor);
  const registrations = new Map<string, Registration>();
  const registerResource = monitor.registerResource.bind(monitor);
  monitor.registerResource = (request: RegisterResourceRequest, callback) => {
    assert.ok(!registrations.has(request.getName()), `duplicate ${request.getName()}`);
    registrations.set(request.getName(), {
      type: request.getType(),
      deletedWith: request.getDeletedwith().split('::').at(-1)!,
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
    return registerResource(request, callback);
  };

  let pending;
  try {
    pending = register(await readCheckpoint<M>(stdout, exitCode));
  } finally {
    await pulumi.runtime.disconnect();
  }
  const releases: string[] = [];
  for (const [urn, { state }] of monitor.getRegisteredResources()) {
    const name = urn.split('::').at(-1)!;
    const registration = registrations.get(name)!;
    if (registration.type !== RELEASE) continue;
    registration.outputs = (state as { toJavaScript?(): Record<string, unknown> }).toJavaScript?.();
    releases.push(name.slice(0, -'-release'.length));
  }
  if (pending) assert.deepEqual(pending.toSorted(), releases.sort());
  return registrations;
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
  tailnet: 'lab.invalid',
  stage: 'dev',
  k3sToken: pulumi.secret('stage-token'),
  environment: ENVIRONMENT,
  retirementHooks: RETIREMENT_HOOKS,
  assignmentHooks: ASSIGNMENT_HOOKS
};
const RELEASE = 'vps:index:Release';
const STASH = 'pulumi:index:Stash';
const SECURITY_GROUP = 'ovh:index/cloudSecurityGroup:CloudSecurityGroup';
const FIREWALL = 'hcloud:index/firewall:Firewall';
const HCLOUD_NETWORK = 'hcloud:index/network:Network';
const GET_DEVICE = 'tailscale:index/getDevice:getDevice';
const ROUTE = 'tailscale:index/deviceSubnetRoutes:DeviceSubnetRoutes';
const DIGITALOCEAN_TAG = 'digitalocean:index/tag:Tag';
const DIGITALOCEAN_FIREWALL = 'digitalocean:index/firewall:Firewall';
const NON_MACHINE_TYPES = [
  RELEASE,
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

type SingleNetworkCluster = Extract<Cluster<ovh.Ovh>, { network: 'tailnet' | ovh.Ovh['network'] }>;

function cluster({
  servers,
  workers = [],
  network = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' })
}: {
  servers: number;
  workers?: SingleNetworkCluster['pools'][string]['machines'];
  network?: SingleNetworkCluster['network'];
}): Cluster<ovh.Ovh> {
  return {
    network,
    pools: {
      'control-plane': {
        role: 'control-plane',
        labels: { role: 'server' },
        taints: ['role=server:NoSchedule'],
        machines: [{ machine: SMALL, count: servers }]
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
  return deploy(
    (inventory) =>
      createClusters({ ...CLUSTER_DEFAULTS, inventory, providers: OVH_PROVIDERS, clusters }),
    {
      config: OVH_PROJECT_CONFIG,
      ...options
    }
  );
}

function userData({ type, inputs }: Registration) {
  const secret = (data: unknown) => {
    assert.ok(pulumi.runtime.isRpcSecret(data), type);
    return pulumi.runtime.unwrapRpcSecret(data) as string;
  };
  if (type === 'linode:index/instance:Instance') {
    const [metadata] = inputs.metadatas as { userData: unknown }[];
    return Buffer.from(secret(metadata.userData), 'base64').toString();
  }
  if (type === 'ovh:Dedicated/serverReinstallTask:ServerReinstallTask') {
    const { configDriveUserData } = inputs.customizations as Record<string, unknown>;
    return Buffer.from(secret(configDriveUserData), 'base64').toString();
  }
  if (type === 'ovh:index/cloudInstance:CloudInstance' || type === 'latitudesh:index:UserData') {
    return Buffer.from(secret(inputs.content ?? inputs.userData), 'base64').toString();
  }
  return secret(inputs.userData);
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
  machines: SingleNetworkCluster['pools'][string]['machines'],
  network: SingleNetworkCluster['network'] = 'tailnet'
): Cluster<ovh.Ovh> {
  return { network, pools: { server: { role: 'control-plane', machines } } };
}

function deployCluster(config: Parameters<typeof cluster>[0], options: DeployOptions = {}) {
  return deployOvh({ cluster: cluster(config) }, options);
}

function deployFleet(
  clusters: Record<string, Cluster<Fleet>> = { fleet: fleet() },
  previous?: Map<string, Registration>,
  options: DeployOptions = {}
) {
  return deploy<Fleet['machine']>(
    (inventory) => createClusters({ ...CLUSTER_DEFAULTS, inventory, providers, clusters }),
    { config: OVH_PROJECT_CONFIG, previous, ...options }
  );
}

void test('inventory uses only live resources from the stack export', async () => {
  const slot = {
    name: 'east-server-2',
    role: 'control-plane',
    network: cluster({ servers: 1 }).network,
    machine: { provider: 'ovh', kind: 'vm', flavor: 'd2-4' }
  };
  const worker = { ...slot, name: 'east-worker-12', role: 'worker' };
  const machine = 'ovh:index/cloudInstance:CloudInstance';
  const stdout = checkpoint([
    {
      ...stackResource(STASH, 'east-2'),
      resourceHooks: { BeforeUpdate: ['vps-node-refuse-reassign'] },
      outputs: { input: worker, output: slot }
    },
    { ...stackResource(STASH, 'east-12'), outputs: { output: worker } },
    { ...stackResource(STASH, 'east-12'), delete: true },
    stackResource(STASH, 'dns-zone-2'),
    { ...stackResource(STASH, 'ovh:ns.example.com'), outputs: { output: worker.name } },
    {
      ...stackResource(machine, slot.name),
      outputs: { userData: { ciphertext: 'x'.repeat(1024 * 1024) } }
    },
    { ...stackResource(machine, worker.name), delete: true },
    { ...stackResource(RELEASE, 'east-server-2-release'), outputs: { ready: true }, delete: true },
    { ...stackResource(RELEASE, 'east-worker-12-release'), outputs: { ready: true } }
  ]);
  await deploy(
    ({ clusters, resources }) => {
      assert.deepEqual(clusters.get('east'), [
        { ...slot, number: 2, provisioned: true, released: false },
        { ...worker, number: 12, provisioned: false, released: true }
      ]);
      assert.deepEqual(
        resources,
        new Set([
          'east-2',
          'east-12',
          'dns-zone-2',
          'ovh:ns.example.com',
          slot.name,
          'east-worker-12-release'
        ])
      );
    },
    { stdout }
  );
});

void test('only a valid empty export counts as an empty stack', async () => {
  const read = (stdout: string, exitCode = 0) =>
    deploy(
      ({ clusters, resources }) => {
        assert.equal(clusters.size, 0);
        assert.equal(resources.size, 0);
      },
      { stdout, exitCode }
    );
  const worker = { name: 'east-worker-2', role: 'worker' };
  await read('{"version":3,"deployment":null}');
  await read(checkpoint());
  await assert.rejects(read(checkpoint(), 1), { message: 'Failed to export Pulumi stack' });
  for (const stdout of [
    'private output',
    '{"deployment":null}',
    '{"version":3}',
    checkpoint([{}]),
    checkpoint([
      { ...stackResource(RELEASE, 'east-worker-2-release'), outputs: { ready: 'true' } }
    ]),
    '{"version":3,"deployment":{}}',
    checkpoint([
      {
        ...stackResource(STASH, 'east-2'),
        outputs: { output: { ...worker, network: DEFAULT_VRACK } }
      }
    ]),
    checkpoint([
      {
        ...stackResource(STASH, 'east-2'),
        outputs: { output: { ...worker, machine: SMALL, network: 'vrack' } }
      }
    ])
  ]) {
    await assert.rejects(read(stdout), { message: 'Invalid Pulumi stack export' });
  }
});

void test('zero counts register nothing and need no OVHcloud project', async () => {
  const registrations = await deployCluster({ servers: 0 }, { config: {} });

  assert.deepEqual([...registrations.keys()], []);
});

void test('OVH VMs require a region on the tailnet and reject one on a vRack', async () => {
  await assert.rejects(
    deployCluster({ servers: 1, network: 'tailnet' }),
    /needs a region on the tailnet/
  );
  await assert.rejects(
    deployCluster({ servers: 1, workers: [{ machine: TAILNET_VM, count: 1 }] }),
    /takes its region from the vRack/
  );
});

void test('reused vRacks attach the requested subnet and refuse a mismatched VLAN before install', async () => {
  const network = { ...DEFAULT_VRACK, networkId: 'existing', subnetId: 'private' };
  const resources = await deployCluster({ servers: 1, network });
  assert.deepEqual(resources.get('cluster-control-plane-2')!.inputs.networks, [
    { autoAssignPublicIp: true },
    { networkId: 'existing', subnetId: 'private', ip: '10.0.1.2' }
  ]);
  assert.ok(!resources.has('cluster-us-east-va-1-network'));
  assert.ok(!resources.has('cluster-us-east-va-1-subnet'));

  const { result, errors } = await captureRejections(() =>
    deployCluster({ servers: 1, network: { ...network, vlan: 12 } })
  );
  assert.ok(errors.length > 0);
  for (const error of errors) assert.match(error, /Expected OVH vRack .* on VLAN 12/);
  assert.ok(!result.has('cluster-control-plane-2'));
});

void test('OVH VM catalog is looked up once per project and region in a deployment', async () => {
  const eastVm = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
  const firstInvokes: Invoke[] = [];
  const first = await deploy(
    (inventory) => {
      const register = (clusters: Record<string, Cluster<ovh.Ovh>>) =>
        createClusters({ ...CLUSTER_DEFAULTS, inventory, providers: OVH_PROVIDERS, clusters });
      register({
        primary: cluster({ servers: 2 }),
        east: cluster({
          servers: 2,
          network: ovh.vrack({ cidr: '10.1.0.0/16', vlan: 12, region: 'US-EAST-VA-1' })
        }),
        fleet: ovhServers([
          { machine: eastVm, count: 2 },
          { machine: TAILNET_VM, count: 2 }
        ])
      });
      pulumi.runtime.setAllConfig({ 'project:OvhCloudProjectId': 'p2' });
      register({ other: ovhServers([{ machine: eastVm, count: 2 }]) });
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
    first.get('primary-control-plane-2')!.inputs.imageId,
    first.get('fleet-server-2')!.inputs.imageId
  );

  for (const [region, nodes] of [
    ['US-EAST-VA-1', [2, 3]],
    ['US-WEST-OR-1', [4, 5]]
  ] as const) {
    const group = `fleet-${region.toLowerCase()}-security-group`;
    assert.equal(first.get(group)!.inputs.region, region);
    for (const node of nodes) {
      assert.deepEqual(first.get(`fleet-server-${node}`)!.inputs.securityGroupIds, [`${group}-id`]);
    }
  }

  const secondInvokes: Invoke[] = [];
  const second = await deployOvh({ primary: cluster({ servers: 1 }) }, { invokes: secondInvokes });
  assert.equal(secondInvokes.length, 2);
  assert.notEqual(
    second.get('primary-control-plane-2')!.inputs.imageId,
    first.get('primary-control-plane-2')!.inputs.imageId
  );
});

void test('cleaning up a partial OVH cluster skips VM lookups and missing vRack resources', async () => {
  const previous = await deployCluster({ servers: 1 });
  assert.ok(previous.delete('cluster-control-plane-2'));
  assert.ok(previous.delete('cluster-us-east-va-1-subnet'));

  for (const hasNetwork of [true, false]) {
    if (!hasNetwork) assert.ok(previous.delete('cluster-us-east-va-1-network'));
    const invokes: Invoke[] = [];
    const retiring = await deployOvh({}, { previous, invokes });
    assert.deepEqual(invokes, []);
    assertUntouched(previous, retiring);
    assert.deepEqual(addedNames(previous, retiring), ['cluster-control-plane-2-release']);
    assert.equal(retiring.get('cluster-us-east-va-1-security-group')!.protect, false);
    assert.equal((await deployOvh({}, { previous: retiring })).size, 0);
  }
});

void test('retiring servers can leave independently while occupied OVH regions stay protected', async () => {
  const east = ovh.vm({ flavor: 'd2-4', region: 'US-EAST-VA-1' });
  const before = await deployOvh({
    fleet: ovhServers([
      { machine: ovh.vm({ flavor: 'b2-7', region: 'US-EAST-VA-1' }), count: 1 },
      { machine: east, count: 1 },
      { machine: TAILNET_VM, count: 2 }
    ])
  });
  const desired = { fleet: ovhServers([{ machine: east, count: 1 }]) };
  const { result: retiring, errors } = await captureRejections(() =>
    deployOvh(desired, { previous: before, failing: 'fleet-server-2' })
  );
  assert.equal(errors.length, 1);
  assert.match(errors[0], /Failed to update fleet-server-2/);

  const removals = ['fleet-server-2', 'fleet-server-4', 'fleet-server-5'];
  for (const name of removals) {
    const server = retiring.get(name)!;
    assert.equal(server.protect, false);
    assert.deepEqual(
      server.dependencies.filter((dependency) => removals.includes(dependency)),
      [],
      name
    );
  }
  for (const [region, active] of [
    ['east-va', true],
    ['west-or', false]
  ] as const) {
    const group = retiring.get(`fleet-us-${region}-1-security-group`)!;
    assert.equal(group.protect, active);
    assert.equal(group.retainOnDelete, active);
  }

  assert.equal(retiring.get('fleet-server-2-release')!.outputs, undefined);
  const retry = await deployOvh(desired, { previous: retiring });
  assert.deepEqual(retry.get('fleet-server-2')!.beforeDelete, ['leave-cluster']);
  assert.ok(retry.get('fleet-server-3')!.protect);
  assert.equal(retry.has('fleet-server-4'), false);
  assert.equal(retry.has('fleet-server-5'), false);
  assert.equal(retry.has('fleet-us-west-or-1-security-group'), false);
});

void test('metal-only OVH clusters skip VM catalog lookups', async () => {
  const invokes: Invoke[] = [];
  const resources = await deployOvh(
    {
      vrack: {
        network: DEFAULT_VRACK,
        pools: {
          server: { role: 'control-plane', machines: [{ machine: METAL, count: 1 }] },
          worker: { role: 'worker', machines: [{ machine: OTHER_METAL, count: 1 }] }
        }
      },
      tailnet: ovhServers([{ machine: ovh.metal({ serviceName: 'ns3.example.com' }), count: 1 }])
    },
    { config: OVH_PROJECT_CONFIG, invokes }
  );

  assert.deepEqual(
    invokes.map(({ token, inputs }) => `${token} ${String(inputs.serviceName)}`).sort(),
    [
      'ovh:CloudProject/getVRack:getVRack p',
      'ovh:index/getServer:getServer ns1.example.com',
      'ovh:index/getServer:getServer ns2.example.com'
    ]
  );
  assert.ok(![...resources.values()].some(({ type }) => type === SECURITY_GROUP));
  assert.ok(resources.has('vrack-server-2'));
  assert.ok(resources.has('vrack-worker-3'));
  assert.ok(resources.has('tailnet-server-2'));
});

for (const [label, machine, options, expected] of [
  ['image', SMALL, { images: [] }, /No Ubuntu 24\.04 image in US-EAST-VA-1/],
  ['flavor', ovh.vm({ flavor: 'unknown' }), {}, /No unknown flavor in US-EAST-VA-1/]
] as [string, ovh.Ovh['machine'], DeployOptions, RegExp][]) {
  void test(`OVH VM rejects a missing ${label} without registering the instance`, async () => {
    const { result: resources, errors } = await captureRejections(() =>
      deployOvh({ east: ovhServers([{ machine, count: 1 }], DEFAULT_VRACK) }, options)
    );

    assert.ok(errors.length > 0);
    for (const error of errors) assert.match(error, expected);
    assert.equal(resources.has('east-server-2'), false);
  });
}

void test('every resource of a node is protected', async () => {
  const registrations = await deployCluster({
    servers: 1,
    workers: [{ machine: SMALL, count: 1 }]
  });
  const nodeResources = [...registrations].filter(
    ([name]) => name.startsWith('cluster-control-plane-2') || name.startsWith('cluster-worker-3')
  );

  assert.deepEqual(nodeResources.map(([name]) => name).sort(), [
    'cluster-control-plane-2',
    'cluster-control-plane-2-tailnet-key',
    'cluster-worker-3',
    'cluster-worker-3-tailnet-key'
  ]);
  assert.ok(nodeResources.every(([, { protect, retainOnDelete }]) => protect && retainOnDelete));
});

for (const [number, name, servers, workers] of [
  [5, 'cluster-worker-5', 2, 1],
  [3, 'cluster-control-plane-3', 1, 2]
] as const) {
  void test(`retiring ${name} only unprotects it and binds its retirement hooks`, async () => {
    const nodes = { servers: 2, workers: [{ machine: SMALL, count: 2 }] };
    const options = { images: [{ name: 'Ubuntu 24.04', id: 'image-id' }] };
    const initial = await deployCluster(nodes, options);
    const before = await deployCluster(nodes, { ...options, previous: initial });
    const after = await deployCluster(
      { servers, workers: [{ machine: SMALL, count: workers }] },
      { ...options, previous: before }
    );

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
      deletedWith: `${name}-release`,
      beforeCreate: ['refuse-create']
    });
    const receipt = after.get(`${name}-release`)!;
    assert.equal(receipt.type, RELEASE);
    assert.equal(receipt.protect, false);
    assert.equal(receipt.retainOnDelete, false);
    assert.deepEqual(receipt.outputs, { ready: true });
    after.delete(`${name}-release`);
    assert.deepEqual(after, expected);
  });
}

void test('adding a server registers only that server and changes nothing the engine diffs', async () => {
  const before = await deployCluster({ servers: 1 });
  const after = await deployCluster({ servers: 2 }, { previous: before });

  assert.deepEqual(addedNames(before, after), [
    'cluster-3',
    'cluster-control-plane-3',
    'cluster-control-plane-3-tailnet-key'
  ]);
  assertUntouched(before, after);
  assert.notEqual(
    userData(after.get('cluster-control-plane-2')!),
    userData(before.get('cluster-control-plane-2')!)
  );
});

void test('shrinking a row removes its highest number and preserves neighbors in other rows', async () => {
  const nodes = (count: number) => ({
    servers: 1,
    workers: [
      { machine: LARGE, count },
      { machine: SMALL, count: 1 }
    ]
  });
  const before = await deployCluster(nodes(2));
  const retiring = await deployCluster(nodes(1), { previous: before });
  assertUntouched(before, retiring);
  assert.deepEqual(addedNames(before, retiring), ['cluster-worker-4-release']);
  const after = await deployCluster(nodes(1), { previous: retiring });
  assert.deepEqual(addedNames(after, before), [
    'cluster-4',
    'cluster-worker-4',
    'cluster-worker-4-tailnet-key'
  ]);
  assertUntouched(after, before);
});

void test('a failed server replacement leaves the old server protected on every attempt', async () => {
  const desired = cluster({ servers: 1, workers: [{ machine: SMALL, count: 1 }] });
  const previous = await deployOvh({ cluster: desired });
  desired.pools['control-plane'].machines[0].machine = ovh.vm({ flavor: 'unknown' });

  for (let attempt = 0; attempt < 2; attempt++) {
    const { result, errors } = await captureRejections(() =>
      deploy(
        (inventory) => {
          createClusters({
            ...CLUSTER_DEFAULTS,
            inventory,
            providers: OVH_PROVIDERS,
            clusters: { cluster: desired }
          });
        },
        { previous, config: OVH_PROJECT_CONFIG }
      )
    );
    assert.ok(errors.length > 0);
    for (const error of errors) assert.match(error, /No unknown flavor in US-EAST-VA-1/);
    assert.ok(result.has('cluster-4'));
    assert.ok(result.has('cluster-control-plane-4-tailnet-key'));
    assert.equal(result.has('cluster-control-plane-4'), false);
    assert.equal(result.has('cluster-control-plane-2'), false);
    assert.equal(result.has('cluster-control-plane-2-tailnet-key'), false);
    assert.equal(result.has('cluster-control-plane-2-release'), false);
    const worker = result.get('cluster-worker-3')!;
    assert.ok(worker.protect);
    assert.deepEqual(diffedInputs(worker), diffedInputs(previous.get('cluster-worker-3')!));
    for (const [name, resource] of result) previous.set(name, resource);
  }
});

void test('editing a VM flavor provisions the same new hardware as adding a row', async () => {
  const before = await deployCluster({
    servers: 1,
    workers: [{ machine: SMALL, count: 1 }]
  });
  const added = await deployCluster(
    {
      servers: 1,
      workers: [
        { machine: SMALL, count: 1 },
        { machine: LARGE, count: 1 }
      ]
    },
    { previous: before }
  );
  const edited = await deployCluster(
    {
      servers: 1,
      workers: [{ machine: LARGE, count: 1 }]
    },
    { previous: before }
  );

  assert.deepEqual(addedNames(before, added), [
    'cluster-4',
    'cluster-worker-4',
    'cluster-worker-4-tailnet-key'
  ]);
  assertUntouched(before, added);
  assertUntouched(added, edited);
  assert.equal(edited.get('cluster-worker-3')!.inputs.flavorId, 'd2-4-id');
  assert.equal(edited.get('cluster-worker-3')!.protect, false);
  assert.ok(edited.get('cluster-worker-3-release')!.dependencies.includes('cluster-worker-4'));
  const replacement = edited.get('cluster-worker-4')!;
  assert.equal(replacement.inputs.flavorId, 'b2-7-id');
  assert.ok(replacement.protect);
  assert.deepEqual(replacement.replaceOnChanges, ['flavorId', 'networks']);
  assert.deepEqual(replacement.ignoreChanges, ['userData', 'imageId']);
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
        { east: cluster({ servers: 1, workers: [{ machine: METAL, count: 1 }] }) },
        { config: OVH_PROJECT_CONFIG, vnis }
      )
    );

    assert.ok(errors.length > 0);
    for (const error of errors) {
      assert.match(error, /Expected one enabled vRack interface with one NIC on east-worker-3/);
    }
    assert.deepEqual(
      [...resources.keys()].filter((name) => name.startsWith('east-worker-3')),
      []
    );
  });
}

void test('metal joins its VM pool on the same VLAN using the enabled private NIC', async () => {
  const network = ovh.vrack({ cidr: '10.7.0.0/16', vlan: 17, region: 'US-EAST-VA-1' });
  const resources = await deploy(
    (inventory) =>
      createClusters({
        ...CLUSTER_DEFAULTS,
        inventory,
        providers: OVH_PROVIDERS,
        dependsOn: new tailscale.Acl('acl', { acl: '{}' }),
        clusters: {
          east: cluster({
            network,
            servers: 1,
            workers: [
              { machine: SMALL, count: 1 },
              { machine: OTHER_METAL, count: 0 },
              { machine: METAL, count: 1 }
            ]
          })
        }
      }),
    { config: OVH_PROJECT_CONFIG }
  );

  const attachment = resources.get('east-worker-4-vrack')!;
  assert.equal(attachment.type, 'ovh:Vrack/dedicatedServerInterface:DedicatedServerInterface');
  assert.deepEqual(attachment.inputs, {
    serviceName: 'pn-123',
    interfaceId: 'ns1.example.com-private'
  });

  const install = resources.get('east-worker-4')!;
  assert.equal(install.type, 'ovh:Dedicated/serverReinstallTask:ServerReinstallTask');
  assert.equal(install.inputs.serviceName, 'ns1.example.com');
  assert.equal(install.inputs.os, 'byoi_64');
  const customizations = install.inputs.customizations as Record<string, string>;
  assert.equal(customizations.hostname, 'dev-east-worker-4');
  assert.match(customizations.imageUrl, /ubuntu-24\.04-server-cloudimg-amd64\.img$/);
  const config = userData(install);
  assert.match(config, /^hostname: dev-east-worker-4$/m);
  assert.match(config, /--authkey "east-worker-4-tailnet-key-key"/);
  assert.match(config, /iifname "vrack" ip saddr 10\.7\.0\.0\/16 accept/);
  const { content: encoded } = cloudConfig(install).write_files.find(
    ({ path }) => path === '/etc/netplan/60-private.yaml'
  )!;
  assert.deepEqual(JSON.parse(Buffer.from(encoded, 'base64').toString()), {
    network: {
      version: 2,
      ethernets: { private: { match: { macaddress: '02:00:00:00:00:03' } } },
      vlans: { vrack: { id: 17, link: 'private', addresses: ['10.7.1.4/16'] } }
    }
  });

  const answering = 'https://10.7.1.2:6443/ping';
  const [vm, metal] = await Promise.all([
    installK3s(resources.get('east-worker-3')!, { answering }),
    installK3s(install, { answering })
  ]);
  assert.equal(metal.token, vm.token);
  assert.deepEqual(metal.k3sArguments, [
    'agent',
    '--server=https://10.7.1.2:6443',
    '--node-ip=10.7.1.4',
    '--flannel-iface=vrack',
    '--node-label=role=db',
    '--node-taint=role=db:NoSchedule'
  ]);

  const vmKey = resources.get('east-worker-3-tailnet-key')!;
  assert.deepEqual(vmKey.dependencies, ['acl', 'east-3', 'east-control-plane-2']);
  assert.equal(vmKey.inputs.expiry, 1800);

  const metalKey = resources.get('east-worker-4-tailnet-key')!;
  assert.deepEqual(metalKey.dependencies, [
    'acl',
    'east-4',
    'east-control-plane-2',
    'east-worker-4-vrack',
    'ovh:ns1.example.com'
  ]);
  assert.equal(metalKey.inputs.reusable, false);
  assert.equal(metalKey.inputs.expiry, 5400);
});

void test('a dedicated server cannot have two owners until the first is removed', async () => {
  const east = cluster({ servers: 1, workers: [{ machine: METAL, count: 1 }] });
  const west = ovhServers([{ machine: ovh.metal({ serviceName: 'ns1.example.com' }), count: 1 }]);
  const before = await deployOvh({ east });
  const empty = { east: cluster({ servers: 1 }) };
  const retiring = await deployOvh(empty, { previous: before });

  for (const [clusters, previous] of [
    [{ east, west }, undefined],
    [{ ...empty, west }, before],
    [{ ...empty, west }, retiring]
  ] as const) {
    const resources = await deploy(
      (inventory) => {
        assert.throws(
          () =>
            createClusters({ ...CLUSTER_DEFAULTS, inventory, providers: OVH_PROVIDERS, clusters }),
          /ovh:ns1\.example\.com is assigned to both/
        );
      },
      { previous }
    );
    assert.equal(resources.size, 0);
  }

  const removed = await deployOvh(empty, { previous: retiring });
  const moved = await deployOvh({ ...empty, west }, { previous: removed });
  assert.equal(moved.get('ovh:ns1.example.com')!.inputs.input, 'west-server-2');
  assert.ok(moved.get('west-server-2')!.protect);
});

for (const [move, destination, replacement] of [
  ['another flavor', { servers: 1, workers: [{ machine: LARGE, count: 1 }] }, 'cluster-worker-4'],
  ['another pool', { servers: 2 }, 'cluster-control-plane-4']
] as [string, Parameters<typeof cluster>[0], string][]) {
  void test(`moving to ${move} never reassigns the old slot, even when the count rebounds`, async () => {
    const original = { servers: 1, workers: [{ machine: SMALL, count: 1 }] };
    const before = await deployCluster(original);
    const moving = await deployCluster(destination, { previous: before });
    assertUntouched(before, moving);
    assert.equal(moving.get('cluster-worker-3')!.protect, false);
    assert.ok(moving.get(replacement)!.protect);
    const rebound = await deployCluster(original, { previous: moving });
    assert.equal(rebound.has('cluster-3'), false);
    assert.ok(rebound.get('cluster-worker-5')!.protect);
    assert.equal(rebound.get(replacement)!.protect, false);
    for (const [resources, slot, owner, active] of [
      [before, 'cluster-3', 'cluster-worker-3', true],
      [moving, 'cluster-3', 'cluster-worker-3', false],
      [moving, 'cluster-4', replacement, true],
      [rebound, 'cluster-4', replacement, false],
      [rebound, 'cluster-5', 'cluster-worker-5', true]
    ] as const) {
      const assignment = resources.get(slot)!;
      assert.equal(assignment.type, STASH);
      assert.deepEqual(assignment.beforeCreate, active ? [] : ['refuse-create']);
      assert.deepEqual(assignment.beforeUpdate, ['refuse-reassign']);
      assert.deepEqual(assignment.replaceOnChanges, []);
      assert.deepEqual(assignment.ignoreChanges, []);
      assert.equal(assignment.protect, false);
      for (const name of [owner, `${owner}-tailnet-key`]) {
        const resource = resources.get(name)!;
        assert.equal(resource.protect, active, name);
        assert.deepEqual(resource.beforeUpdate, [], name);
        assert.ok(resource.dependencies.includes(slot), name);
      }
    }
  });
}

void test('assignments record only what makes a node the same machine in the same place', async () => {
  const network = ovh.vrack({ cidr: '10.7.0.0/16', vlan: 17, region: 'US-EAST-VA-1' });
  const nodes = { network, servers: 1, workers: [{ machine: METAL, count: 1 }] };
  const before = await deployOvh({ east: cluster(nodes) });
  const after = await deployOvh({ east: cluster({ network, servers: 2 }) }, { previous: before });

  assert.deepEqual(before.get('east-3')!.inputs, {
    input: { name: 'east-worker-3', machine: METAL, role: 'worker', network }
  });
  assert.deepEqual(before.get('ovh:ns1.example.com')!.inputs, { input: 'east-worker-3' });
  assert.deepEqual(before.get('ovh:ns1.example.com')!.dependencies, ['east-3']);
  assert.deepEqual(before.get('ovh:ns1.example.com')!.beforeUpdate, ['refuse-reassign']);
  for (const name of ['east-2', 'east-3', 'ovh:ns1.example.com']) {
    assert.deepEqual(after.get(name)!.inputs, before.get(name)!.inputs, name);
  }
  await assert.rejects(
    deployOvh(
      { east: cluster({ ...nodes, network: { ...network, vlan: 18 } }) },
      { previous: before }
    ),
    /network/
  );

  const mismatched = new Map(before);
  mismatched.set('east-9', before.get('east-3')!);
  mismatched.delete('east-3');
  await assert.rejects(
    deployOvh({ east: cluster(nodes) }, { previous: mismatched }),
    /east-worker-3.*number 9/
  );
});

void test('metal ignores install changes and provisions a changed service under a new number', async () => {
  const workers = [{ machine: METAL, count: 1 }];
  const before = await deployCluster({ servers: 1, workers });
  const grown = await deployCluster({ servers: 2, workers }, { previous: before });
  const install = before.get('cluster-worker-3')!;
  assert.notEqual(userData(install), userData(grown.get('cluster-worker-3')!));
  assertUntouched(before, grown);
  assert.deepEqual(install.ignoreChanges, ['os', 'customizations']);

  const edited = await deployCluster(
    { servers: 1, workers: [{ machine: OTHER_METAL, count: 1 }] },
    { previous: before }
  );
  assertUntouched(before, edited);
  assert.equal(edited.get('cluster-worker-4')!.inputs.serviceName, 'ns2.example.com');
  assert.equal(edited.get('cluster-worker-4-vrack')!.inputs.interfaceId, 'ns2.example.com-private');
  for (const suffix of ['', '-vrack', '-tailnet-key']) {
    const replacement = edited.get(`cluster-worker-4${suffix}`)!;
    assert.ok(replacement.protect);
    assert.ok(replacement.dependencies.includes('cluster-4'));
    assert.ok(replacement.dependencies.includes('ovh:ns2.example.com'));
  }
});

void test('retiring metal drains before removing its key and detaching the vRack', async () => {
  const before = await deployCluster({
    servers: 1,
    workers: [
      { machine: METAL, count: 1 },
      { machine: OTHER_METAL, count: 1 }
    ]
  });
  const resources = await deployCluster(
    { servers: 1, workers: [{ machine: OTHER_METAL, count: 1 }] },
    { previous: before }
  );
  const node = 'cluster-worker-3';
  for (const [name, resource] of resources) {
    if (name.startsWith('cluster-worker-') && resource.type !== RELEASE) {
      assert.equal(resource.protect, !name.startsWith(node), name);
      assert.equal(resource.retainOnDelete, !name.startsWith(node), name);
      assert.deepEqual(resource.beforeCreate, name.startsWith(node) ? ['refuse-create'] : [], name);
      for (const slot of name.startsWith(node)
        ? ['cluster-3', 'ovh:ns1.example.com']
        : ['cluster-4', 'ovh:ns2.example.com']) {
        assert.ok(resource.dependencies.includes(slot), name);
      }
    }
    assert.deepEqual(resource.beforeDelete, name === node ? ['leave-cluster'] : [], name);
    assert.equal(resource.deletedWith, name === 'cluster-3' ? `${node}-release` : '', name);
  }
  assert.ok(resources.get(node)!.dependencies.includes(`${node}-tailnet-key`));
  assert.ok(resources.get(`${node}-tailnet-key`)!.dependencies.includes(`${node}-vrack`));
});

void test('a second cluster gets its own network, addresses, tokens, snapshots and proxy', async () => {
  const first = cluster({ servers: 1 });
  const network = ovh.vrack({ cidr: '10.1.0.0/16', vlan: 12, region: 'US-EAST-VA-1' });
  const alone = await deployOvh({ cluster: first });
  const both = await deployOvh(
    {
      cluster: first,
      east: cluster({ servers: 1, network })
    },
    { previous: alone }
  );
  const workers = [{ machine: SMALL, count: 1 }];
  const grown = await deployOvh(
    {
      cluster: cluster({ servers: 2, workers }),
      east: cluster({ servers: 2, network, workers })
    },
    { previous: both }
  );

  assertUntouched(alone, both);
  const securityGroup = 'east-us-east-va-1-security-group';
  assert.deepEqual(both.get('east-control-plane-2')!.inputs.securityGroupIds, [
    securityGroup + '-id'
  ]);
  assert.deepEqual(grown.get('east-worker-4')!.inputs.securityGroupIds, [securityGroup + '-id']);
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
    'east-2',
    'east-control-plane-2',
    'east-control-plane-2-tailnet-key',
    'east-us-east-va-1-network',
    securityGroup,
    'east-us-east-va-1-subnet'
  ]);
  assert.equal(both.get('east-us-east-va-1-network')!.inputs.vlanId, 12);
  assert.deepEqual(both.get('east-control-plane-2')!.inputs.networks, [
    { autoAssignPublicIp: true },
    {
      networkId: 'east-us-east-va-1-network-id',
      subnetId: 'east-us-east-va-1-subnet-id',
      ip: '10.1.1.2'
    }
  ]);

  const settings = async (name: string, answering: string) => {
    const firstNode = (name === 'cluster' ? alone : both).get(`${name}-control-plane-2`)!;
    const joiningNode = grown.get(`${name}-control-plane-3`)!;
    const workerNode = grown.get(`${name}-worker-4`)!;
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
    settings('cluster', 'https://10.0.1.2:6443/ping'),
    settings('east', 'https://10.1.1.2:6443/ping')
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
    privateIp = '',
    answering = '',
    silentPings = 0,
    fail = '',
    firstPeerName = 'dev-fleet-server-2',
    secondPeerName = 'dev-fleet-server-4',
    firstPeerTags = ['tag:dev', 'tag:control-plane']
  } = {}
) {
  const { runcmd, write_files: files } = cloudConfig(registration);
  const directory = mkdtempSync(join(tmpdir(), 'k3s-install-'));
  try {
    const script = runcmd
      .join('\n')
      .replaceAll('/etc/', `${directory}/etc/`)
      .replaceAll('/run/', `${directory}/run/`)
      .replaceAll('/usr/lib/systemd/systemd-networkd-wait-online', 'systemd-networkd-wait-online');
    const firewall = join(directory, 'etc/nftables.conf');
    mkdirSync(join(directory, 'etc'));
    mkdirSync(join(directory, 'run'));
    writeFileSync(firewall, files.find(({ path }) => path === '/etc/nftables.conf')!.content);
    const stubs = {
      ip: `case "$*" in
  *"scope global") echo '[{"addr_info":[{"local":"${fail === 'secondary' ? '172.30.2.14' : privateIp}"}]}]' ;;
  *) echo '[{"ifname":"ens5","addr_info":[{"local":"${privateIp}"},{}]}]' ;;
esac`,
      networkctl: `echo '{"NetworkFile":"/run/systemd/network/10-ens5.network"}'`,
      'systemd-networkd-wait-online': fail === 'private' ? 'exit 51' : ':',
      sha256sum: 'openssl dgst -sha256 -r "$1"',
      netplan: `echo "netplan $*" >> "${directory}/setup"`,
      systemctl: `echo "systemctl $*" >> "${directory}/setup"`,
      nft: fail === 'nft' ? 'exit 41' : `[ "$*" = "-f ${firewall}" ]`,
      tailscale: `case "$*" in
  "up "*) ${fail === 'login' ? 'exit 44' : `echo "$*" > "${directory}/login"`} ;;
  wait) ${fail === 'wait' ? 'exit 43' : ':'} ;;
  "ip -4") echo 100.100.1.23 ;;
  "ip -4 dev-fleet-server-2"|"ip -4 dev-mixed-server-2") echo 100.85.4.7 ;;
  "ip -4 ${secondPeerName}")
    [ -f "${directory}/sleeps" ] || exit 1
    echo 100.90.3.1 ;;
  "whois --json 100.85.4.7")
    ${fail === 'whois' ? 'exit 45' : ':'}
    echo '{"Node":{"Name":${JSON.stringify(firstPeerName + '.lab.invalid.')},"PrimaryRoutes":${JSON.stringify(fail === 'route' ? [] : ['10.64.1.2/32'])},"Tags":${JSON.stringify(fail === 'malformed-tags' ? 'tag:dev tag:control-plane' : firstPeerTags)}},"UserProfile":{"DisplayName":"tag:control-plane"}}' ;;
  "whois --json 100.90.3.1")
    echo '{"Node":{"Name":"${secondPeerName}.lab.invalid.","Tags":["tag:control-plane","tag:ec2","tag:dev"]}}' ;;
  *) exit 1 ;;
esac`,
      curl: `case "$1" in -*f*) ;; *) exit 1 ;; esac
for argument in "$@"; do url="$argument"; done
case "$url" in
  https://tailscale.com/install.sh) ${fail === 'tailscale-download' ? 'exit 22' : ':'} ;;
  https://get.k3s.io)
    printf '%s\\n' 'printf "%s\\0" "$K3S_TOKEN" "$K3S_AGENT_TOKEN" "$@" > "${directory}/k3s-arguments"'
    ${fail === 'k3s-download' ? 'exit 22' : ':'} ;;
  https://100.85.4.7:6443/cacerts) ${fail === 'ca' ? 'exit 22' : `printf 'cluster root\\n' > "${directory}/run/k3s-ca.crt"`} ;;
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

    await execFileAsync('sh', ['-c', script], {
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
      firewall: readFileSync(firewall, 'utf8'),
      policies: privateIp
        ? readFileSync(join(directory, 'etc/systemd/network/01-k3s.network'), 'utf8')
        : '',
      routes: privateIp
        ? readFileSync(join(directory, 'etc/systemd/network/10-ens5.network.d/k3s.conf'), 'utf8')
        : '',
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

void test('an existing lone server waits for a peer instead of bootstrapping again', async () => {
  const clusters = {
    cluster: cluster({ servers: 1 }),
    fleet: ovhServers([{ machine: TAILNET_VM, count: 1 }])
  };
  const initial = await deployOvh(clusters);
  const registrations = await deployOvh(clusters, { previous: initial });

  for (const name of ['cluster-control-plane-2', 'fleet-server-2']) {
    const first = await installK3s(initial.get(name)!);
    assert.ok(first.k3sArguments.includes('--cluster-init'));
    await assert.rejects(installK3s(registrations.get(name)!), { code: 42 });
  }
});

void test('only a key left without its machine can be replaced on retry', async () => {
  const previous = await deployCluster({ servers: 1 });
  const name = 'cluster-control-plane-2';
  const key = name + '-tailnet-key';
  previous.delete(name);
  const retry = await deployCluster({ servers: 1 }, { previous });
  assert.equal(retry.get(key)!.inputs.recreateIfInvalid, 'always');
  assert.equal(retry.get(key)!.protect, false);
  assert.equal(retry.get(key)!.retainOnDelete, false);
  assert.equal(retry.get(name)!.protect, true);
  const settled = await deployCluster({ servers: 1 }, { previous: retry });
  assert.equal(settled.get(key)!.inputs.recreateIfInvalid, undefined);
  assert.equal(settled.get(key)!.protect, true);

  const cleanup = await deployCluster({ servers: 0 }, { previous });
  assert.equal(cleanup.get(key)!.inputs.recreateIfInvalid, undefined);
  assert.ok(!cleanup.has(name));
});

void test('only root on the host can reach IPv4 and IPv6 instance metadata', async () => {
  const registrations = await deployOvh({ cluster: cluster({ servers: 1 }) });
  const config = cloudConfig(registrations.get('cluster-control-plane-2')!);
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
  const registrations = await deployCluster({ servers: 1 });
  const server = registrations.get('cluster-control-plane-2')!;
  await Promise.all([
    assert.rejects(installK3s(server, { fail: 'nft' }), { code: 41 }),
    assert.rejects(installK3s(server, { fail: 'tailscale-download' }), { code: 22 }),
    assert.rejects(installK3s(server, { fail: 'login' }), { code: 44 })
  ]);
});

void test('a failed K3s download stops cloud-init on every role', async () => {
  const initial = await deployCluster({ servers: 1 });
  const grown = await deployCluster(
    {
      servers: 2,
      workers: [{ machine: SMALL, count: 1 }]
    },
    { previous: initial }
  );
  await Promise.all(
    [
      initial.get('cluster-control-plane-2')!,
      grown.get('cluster-control-plane-3')!,
      grown.get('cluster-worker-4')!
    ].map((node) =>
      assert.rejects(
        installK3s(node, { answering: 'https://10.0.1.2:6443/ping', fail: 'k3s-download' }),
        { code: 22 }
      )
    )
  );
});

void test('a reserved worker with a lower number waits for the bootstrap server', async () => {
  const config = cluster({ servers: 1, workers: [{ machine: SMALL, count: 1 }] });
  const worker = { name: 'east-worker-2', role: 'worker', machine: SMALL, network: config.network };
  const stdout = checkpoint([{ ...stackResource(STASH, 'east-2'), outputs: { output: worker } }]);
  const resources = await deployOvh({ east: config }, { stdout });

  for (const name of ['east-worker-2', 'east-worker-2-tailnet-key']) {
    assert.ok(resources.get(name)!.dependencies.includes('east-control-plane-3'), name);
  }
});

void test('only the initializing node starts a cluster; the rest join the first server to answer', async () => {
  const resources = await deployCluster({
    servers: 3,
    workers: [{ machine: SMALL, count: 1 }]
  });
  for (const name of ['cluster-control-plane-3', 'cluster-control-plane-4', 'cluster-worker-5']) {
    assert.ok(resources.get(name)!.dependencies.includes('cluster-control-plane-2'), name);
    assert.ok(
      resources.get(`${name}-tailnet-key`)!.dependencies.includes('cluster-control-plane-2'),
      name
    );
  }
  const instance = resources.get('cluster-worker-5')!;
  const [initializer, server, worker] = await Promise.all([
    installK3s(resources.get('cluster-control-plane-2')!),
    installK3s(resources.get('cluster-control-plane-4')!, {
      answering: 'https://10.0.1.3:6443/ping',
      silentPings: 2
    }),
    installK3s(instance, {
      answering: 'https://10.0.1.2:6443/ping https://10.0.1.4:6443/ping'
    })
  ]);

  assert.deepEqual(initializer.k3sArguments.slice(0, 2), ['server', '--cluster-init']);
  assert.ok(!initializer.k3sArguments.some((argument) => argument.startsWith('--server=')));

  assert.deepEqual(server.pings, [
    'https://10.0.1.2:6443/ping',
    'https://10.0.1.3:6443/ping',
    'https://10.0.1.2:6443/ping',
    'https://10.0.1.3:6443/ping'
  ]);
  assert.deepEqual(server.k3sArguments.slice(0, 2), ['server', '--server=https://10.0.1.3:6443']);
  assert.ok(!server.k3sArguments.includes('--cluster-init'));
  assert.ok(server.k3sArguments.includes('--node-ip=10.0.1.4'));

  assert.equal(instance.inputs.name, 'dev-cluster-worker-5');
  assert.match(userData(instance), /^hostname: dev-cluster-worker-5$/m);
  assert.deepEqual(resources.get('cluster-worker-5-tailnet-key')!.inputs.tags, [
    'tag:ovh',
    'tag:dev',
    'tag:worker'
  ]);
  assert.deepEqual(worker.k3sArguments, [
    'agent',
    '--server=https://10.0.1.2:6443',
    '--node-ip=10.0.1.5',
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
      return new StubResource(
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
      return new StubResource(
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
      return new StubResource(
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

const FLEET_COUNTS = {
  hetznerServers: 1,
  ovhServers: 1,
  ec2Servers: 1,
  metal: 1,
  latitude: 1,
  instances: 0,
  vultrMetal: 1,
  droplets: 1,
  vultrVms: 1,
  linodes: 1
};

function fleet(changes: Partial<typeof FLEET_COUNTS> = {}): Cluster<Fleet> {
  const counts = { ...FLEET_COUNTS, ...changes };
  return {
    network: 'tailnet',
    pools: {
      server: {
        role: 'control-plane',
        machines: [
          {
            machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }),
            count: counts.hetznerServers
          },
          { machine: TAILNET_VM, count: counts.ovhServers },
          { machine: INSTANCE, count: counts.ec2Servers }
        ]
      },
      database: {
        role: 'worker',
        labels: { role: 'db' },
        taints: ['role=db:NoSchedule'],
        machines: [
          { machine: METAL, count: counts.metal },
          {
            machine: { provider: 'latitude', plan: 'm4-metal-medium', site: 'ASH' },
            count: counts.latitude
          },
          { machine: INSTANCE, count: counts.instances },
          {
            machine: { provider: 'vultr', kind: 'metal', plan: 'vbm-4c-32gb', region: 'ewr' },
            count: counts.vultrMetal
          }
        ]
      },
      worker: {
        role: 'worker',
        machines: [
          { machine: DROPLET, count: counts.droplets },
          {
            machine: { provider: 'vultr', kind: 'vm', plan: 'vc2-1c-2gb', region: 'sea' },
            count: counts.vultrVms
          },
          {
            machine: { provider: 'linode', type: 'g6-standard-2', region: 'us-east' },
            count: counts.linodes
          }
        ]
      }
    }
  };
}

function mixed(workers = 1, servers = 1): Cluster<Fleet> {
  return {
    network: { cidr: '10.64.0.0/12' },
    pools: {
      server: {
        role: 'control-plane',
        machines: [
          {
            machine: SMALL,
            site: ovh.vrack({ ...DEFAULT_VRACK, cidr: '10.64.0.0/16' }),
            count: servers
          }
        ]
      },
      worker: {
        role: 'worker',
        machines: [
          {
            machine: INSTANCE,
            site: ec2.vpc({
              cidr: '10.67.0.0/16',
              vpcId: 'vpc-123',
              links: [{ cidr: '10.68.0.0/16', via: '10.67.9.1' }]
            }),
            count: workers
          },
          {
            machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }),
            site: hetzner.network({ cidr: '10.65.0.0/16', networkZone: 'eu-central' }),
            count: workers
          }
        ]
      }
    }
  };
}

void test('mixed sites share networks and approve one host route per verified device', async () => {
  const initial = await deployFleet({ mixed: mixed() });
  await assert.rejects(deployFleet({ other: mixed() }, initial), /overlap/);

  const invokes: Invoke[] = [];
  const grown = await deployFleet({ mixed: mixed(2, 2) }, initial, { invokes });
  assertUntouched(initial, grown);
  for (const provider of ['aws:', 'hcloud:']) {
    const calls = invokes
      .filter(({ token }) => token.startsWith(provider))
      .map(({ token }) => token);
    assert.equal(new Set(calls).size, calls.length);
  }
  for (const type of [
    SECURITY_GROUP,
    FIREWALL,
    HCLOUD_NETWORK,
    'hcloud:index/networkSubnet:NetworkSubnet',
    'ovh:index/cloudNetworkPrivateVrack:CloudNetworkPrivateVrack',
    'ovh:index/cloudNetworkPrivateVrackSubnet:CloudNetworkPrivateVrackSubnet'
  ]) {
    assert.equal([...grown.values()].filter((resource) => resource.type === type).length, 1, type);
  }
  for (const [name, ip] of [
    ['mixed-server-2', '10.64.1.2'],
    ['mixed-worker-3', '10.67.9.39'],
    ['mixed-worker-4', '10.65.1.4'],
    ['mixed-server-5', '10.64.1.5'],
    ['mixed-worker-6', '10.67.9.12'],
    ['mixed-worker-7', '10.65.1.7']
  ]) {
    const route = grown.get(`${name}-tailnet-route`)!;
    assert.equal(route.type, ROUTE);
    assert.deepEqual(route.inputs, { deviceId: `node-dev-${name}`, routes: [`${ip}/32`] });
    const owner = `${name}-tailnet-route-owner`;
    const assignment = grown.get(owner)!;
    assert.ok(assignment.dependencies.includes(name));
    assert.deepEqual(assignment.beforeUpdate, ['refuse-reassign']);
    assert.deepEqual(assignment.inputs.input, route.inputs);
    assert.ok(route.dependencies.includes(owner));
    assert.equal(route.retainOnDelete, true);
    assert.ok(
      invokes.some(
        ({ token, inputs }) => token === GET_DEVICE && inputs.name === `dev-${name}.lab.invalid`
      )
    );
    const machine = grown.get(name)!;
    if (machine.type === 'aws:ec2/instance:Instance') {
      assert.equal(machine.inputs.subnetId, INSTANCE.subnetId);
    } else {
      const networks = machine.inputs.networks as { ip: string }[];
      assert.equal(networks.at(-1)!.ip, ip);
      assert.ok(machine.dependencies.some((dependency) => dependency.endsWith('-subnet')));
    }
  }
  assert.ok(
    invokes.some(
      ({ token, inputs }) =>
        token === 'aws:ec2/getRoute:getRoute' &&
        inputs.routeTableId === 'rtb-123' &&
        inputs.destinationCidrBlock === '10.67.0.0/16' &&
        inputs.gatewayId === 'local'
    )
  );

  invokes.length = 0;
  const desired = { mixed: mixed(0, 3) };
  const released = await deployFleet(desired, grown, { invokes });
  assert.deepEqual(
    invokes
      .filter(({ token }) => token === GET_DEVICE)
      .map(({ inputs }) => inputs.name)
      .sort(),
    [
      'dev-mixed-server-2.lab.invalid',
      'dev-mixed-server-5.lab.invalid',
      'dev-mixed-server-8.lab.invalid'
    ]
  );
  assert.ok(!invokes.some(({ token }) => token.startsWith('aws:') || token.startsWith('hcloud:')));
  for (const number of [3, 4, 6, 7]) {
    const name = `mixed-worker-${number}`;
    assert.ok(!released.has(`${name}-tailnet-route`));
    assert.deepEqual(released.get(`${name}-release`)!.dependencies, [
      'mixed-server-8-tailnet-route'
    ]);
    assert.deepEqual(released.get(name)!.beforeDelete, ['leave-cluster']);
    const { networks, subnetId } = released.get(name)!.inputs;
    const before = grown.get(name)!.inputs;
    assert.deepEqual(networks ?? subnetId, before.networks ?? before.subnetId);
  }
  const removed = await deployFleet(desired, released);
  assert.ok(
    ![...removed.values()].some(({ type }) => type.startsWith('hcloud:') || type.startsWith('aws:'))
  );
});

void test('unverified devices and addresses outside the site cannot receive approvals', async () => {
  for (const device of [
    { authorized: false },
    { name: 'dev-mixed-server-2.other.invalid' },
    { hostname: 'dev-mixed-server-2-1' },
    { tags: ['tag:prod', 'tag:ovh', 'tag:control-plane'] },
    { tags: ['tag:dev', 'tag:ovh', 'tag:worker'] },
    { tags: ['tag:dev', 'tag:ec2', 'tag:control-plane'] }
  ]) {
    const { result, errors } = await captureRejections(() =>
      deployFleet({ mixed: mixed(0) }, undefined, { device })
    );
    assert.ok(errors.length);
    for (const error of errors) assert.match(error, /Unexpected Tailscale device/);
    assert.ok(!result.has('mixed-server-2-tailnet-route'));
  }
  const outputs = { 'mixed-worker-3': { privateIp: '10.65.1.4' } };
  const { result, errors } = await captureRejections(() =>
    deployFleet({ mixed: mixed() }, undefined, { outputs })
  );
  assert.ok(errors.length);
  for (const error of errors) assert.match(error, /outside site/);
  assert.ok(!result.has('mixed-worker-3-tailnet-route'));
});

void test('routed Droplets share one firewall per VPC and keep the VPC through drain', async () => {
  const servers = digitalocean.vpc({ cidr: '10.66.0.0/20', vpcUuid: 'vpc-nyc' });
  const database = digitalocean.vpc({ cidr: '10.66.16.0/20', vpcUuid: 'vpc-db' });
  const ocean: Cluster<Fleet> = {
    network: { cidr: '10.64.0.0/12' },
    pools: {
      server: { role: 'control-plane', machines: [{ machine: DROPLET, site: servers, count: 2 }] },
      database: { role: 'worker', machines: [{ machine: DROPLET, site: database, count: 1 }] }
    }
  };
  const outputs = {
    'ocean-server-2': { ipv4AddressPrivate: '10.66.2.44' },
    'ocean-server-3': { ipv4AddressPrivate: '10.66.5.83' },
    'ocean-database-4': { ipv4AddressPrivate: '10.66.16.84' }
  };
  const initial = await deployFleet({ ocean }, undefined, { outputs });
  const firewalls = [...initial].filter(([, { type }]) => type === DIGITALOCEAN_FIREWALL);
  assert.equal(firewalls.length, 2);
  assert.notDeepEqual(firewalls[0][1].inputs.tags, firewalls[1][1].inputs.tags);
  const invokes: Invoke[] = [];
  const released = await deployFleet({}, initial, { invokes });
  assert.deepEqual(invokes, []);
  for (const [name, { ipv4AddressPrivate }] of Object.entries(outputs)) {
    const site = name === 'ocean-database-4' ? database : servers;
    const droplet = initial.get(name)!;
    const [, { inputs }] = firewalls.find(([firewall]) => droplet.dependencies.includes(firewall))!;
    const rules = inputs.inboundRules as {
      protocol: string;
      portRange: string;
      sourceAddresses: string[];
    }[];
    for (const port of [2379, 2380, 2381, 6443, 9100, 10250, 30080, 30443, 51820]) {
      const rule = rules.find(({ protocol, portRange }) => {
        const [start, end = start] = portRange.split('-').map(Number);
        return protocol === (port === 51820 ? 'udp' : 'tcp') && start <= port && port <= end;
      });
      assert.deepEqual(rule?.sourceAddresses, [site.cidr], `port ${port}`);
    }
    assert.deepEqual(droplet.inputs.tags, inputs.tags);
    assert.equal(droplet.inputs.vpcUuid, site.vpcUuid);
    assert.deepEqual(initial.get(`${name}-tailnet-route`)!.inputs.routes, [
      `${ipv4AddressPrivate}/32`
    ]);
    assert.equal(released.get(name)!.inputs.vpcUuid, site.vpcUuid);
    assert.ok(!released.has(`${name}-tailnet-route`));
  }
});

void test('routed joins pin the server CA through Tailscale and dial the approved private IP', async () => {
  const initial = await deployFleet({ mixed: mixed() });
  const grown = await deployFleet({ mixed: mixed(1, 2) }, initial);
  const instance = grown.get('mixed-worker-3')!;
  const firstPeerName = 'dev-mixed-server-2';
  const answering = 'https://10.64.1.2:6443/ping';
  const peer = { firstPeerName, answering };
  const workerOptions = { ...peer, privateIp: '10.67.9.39' };
  const [bootstrap, server, worker] = await Promise.all([
    installK3s(initial.get('mixed-server-2')!, { privateIp: '10.64.1.2' }),
    installK3s(grown.get('mixed-server-5')!, { ...peer, privateIp: '10.64.1.5' }),
    installK3s(instance, workerOptions)
  ]);
  const hash = createHash('sha256').update('cluster root\n').digest('hex');
  assert.equal(server.token, `K10${hash}::server:${bootstrap.token}`);
  assert.equal(worker.token, `K10${hash}::node:${bootstrap.agentToken}`);
  assert.equal(worker.agentToken, '');
  for (const [install, ip] of [
    [server, '10.64.1.5'],
    [worker, workerOptions.privateIp]
  ] as const) {
    assert.deepEqual(install.pings, [answering]);
    assert.ok(install.login.includes(`--accept-routes --advertise-routes=${ip}/32`));
    assert.ok(install.k3sArguments.includes('--server=https://10.64.1.2:6443'));
    assert.ok(install.k3sArguments.includes(`--node-ip=${ip}`));
    assert.ok(install.k3sArguments.includes('--flannel-iface=ens5'));
    assert.ok(install.k3sArguments.some((arg) => arg.startsWith('--flannel-conf=')));
  }
  assert.match(worker.routes, /Destination=10\.67\.0\.0\/16\nGateway=10\.67\.9\.1/);
  assert.ok(worker.routes.includes('Destination=10.68.0.0/16\nGateway=10.67.9.1'));
  assert.ok(worker.firewall.includes('iifname "ens5" ip saddr { 10.67.0.0/16, 10.68.0.0/16 }'));
  assert.ok(worker.policies.includes('To=10.64.0.0/12\nPriority=5260\nTable=53'));
  assert.ok(worker.policies.includes('To=10.64.0.0/12\nPriority=5261\nType=unreachable'));
  for (const cidr of ['10.67.0.0/16', '10.68.0.0/16']) {
    assert.ok(worker.policies.includes(`To=${cidr}\nPriority=5100\nTable=main`));
    assert.ok(worker.policies.includes(`To=${cidr}\nPriority=5101\nType=unreachable`));
  }
  assert.ok(!worker.firewall.includes('"tailscale0", "ens5"'));
  await assert.rejects(
    installK3s(instance, { ...workerOptions, fail: 'secondary' }),
    /Flannel needs the primary private IP/
  );
  await Promise.all(
    ['private', 'route', 'ca'].map((fail) =>
      assert.rejects(installK3s(instance, { ...workerOptions, fail }), {
        code: fail === 'private' ? 51 : 42
      })
    )
  );
});

void test('tailnet joins require the requested server name, stage and control-plane role', async () => {
  const fleet = await deployFleet();
  const cases = [
    { firstPeerTags: ['tag:dev', 'tag:worker'] },
    { firstPeerTags: ['tag:dev', 'tag:control-plane-test'] },
    { firstPeerTags: ['tag:prod', 'tag:control-plane'] },
    { firstPeerTags: [] },
    { fail: 'malformed-tags' },
    { firstPeerName: 'dev-fleet-server-2-1' },
    { firstPeerName: 'dev-other-server-2' },
    { fail: 'whois' }
  ];
  await Promise.all(
    cases.map(async (options) => {
      const joining = await installK3s(fleet.get('fleet-worker-9')!, {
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
  const clusters = (count: number): Record<string, Cluster<Fleet>> => ({
    fleet: fleet(),
    other: {
      network: 'tailnet',
      pools: {
        server: {
          role: 'control-plane',
          machines: [
            { machine, count },
            { machine: INSTANCE, count: 1 }
          ]
        },
        worker: {
          role: 'worker',
          machines: [{ machine: hetzner.vm({ serverType: 'cx33', location: 'hel1' }), count: 1 }]
        }
      }
    },
    empty: {
      network: 'tailnet',
      pools: { server: { role: 'control-plane', machines: [{ machine, count: 0 }] } }
    }
  });
  const before = await deployFleet(clusters(1));
  const resources = await deployFleet(clusters(0), before);
  const firewalls = [...resources].filter(([, { type }]) => type === FIREWALL);
  assert.deepEqual(firewalls.map(([name]) => name).sort(), ['fleet-firewall', 'other-firewall']);
  for (const [, firewall] of firewalls) {
    assert.equal(firewall.protect, true);
    assert.equal(firewall.retainOnDelete, true);
    assert.deepEqual(firewall.inputs.rules, [
      { direction: 'in', protocol: 'udp', port: '41641', sourceIps: ['0.0.0.0/0', '::/0'] }
    ]);
  }
  const other = resources.get('other-server-3')!;
  const worker = resources.get('other-worker-4')!;
  const neighbor = resources.get('fleet-server-3')!;
  assert.equal(other.protect, false);
  assert.equal(worker.protect, true);
  assert.deepEqual(worker.inputs.firewallIds, other.inputs.firewallIds);
  assert.notDeepEqual(neighbor.inputs.firewallIds, other.inputs.firewallIds);
  assert.ok(other.dependencies.includes('other-firewall'));
  assert.ok(worker.dependencies.includes('other-firewall'));
  assert.ok(neighbor.dependencies.includes('fleet-firewall'));
});

void test('Droplets depend on one tagged Tailscale firewall per cluster across regions', async () => {
  const clusters = (count: number): Record<string, Cluster<Fleet>> => ({
    fleet: fleet(),
    other: {
      network: 'tailnet',
      pools: {
        server: {
          role: 'control-plane',
          machines: [
            { machine: DROPLET, count },
            { machine: digitalocean.vm({ size: 's-2vcpu-4gb', region: 'sfo3' }), count: 1 }
          ]
        }
      }
    }
  });
  const before = await deployFleet(clusters(1));
  assert.deepEqual(before.get('other-digitalocean-tag')!.dependencies, ['other-2']);
  assert.ok(before.get('other-server-3')!.dependencies.includes('other-server-2'));
  const resources = await deployFleet(clusters(0), before);
  assert.equal(resources.get('other-server-2')!.protect, false);
  assert.equal(resources.get('other-server-3')!.protect, true);
  for (const type of [DIGITALOCEAN_TAG, DIGITALOCEAN_FIREWALL]) {
    assert.equal([...resources.values()].filter((resource) => resource.type === type).length, 2);
  }

  const addresses = ['0.0.0.0/0', '::/0'];
  for (const [cluster, nodes] of [
    ['fleet', ['fleet-worker-8']],
    ['other', ['other-server-2', 'other-server-3']]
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
  const initial = await deployFleet({
    fleet: fleet({ instances: 1, ovhServers: 0, ec2Servers: 0 })
  });
  const grown = await deployFleet({ fleet: fleet({ instances: 1 }) }, initial);
  assert.deepEqual(addedNames(initial, grown), [
    'fleet-10',
    'fleet-11',
    'fleet-server-10',
    'fleet-server-10-tailnet-key',
    'fleet-server-11',
    'fleet-server-11-tailnet-key',
    'fleet-us-west-or-1-security-group'
  ]);
  assert.notEqual(
    userData(initial.get('fleet-database-3')!),
    userData(grown.get('fleet-database-3')!)
  );
  assertUntouched(initial, grown);
  assert.ok(![...initial.keys()].some((name) => name.endsWith('-vrack')));
  assert.ok(machineResources(grown).every(([, { protect }]) => protect));

  const first = initial.get('fleet-server-2')!;
  assert.equal(first.type, 'hcloud:index/server:Server');
  assert.equal(first.inputs.image, 'ubuntu-24.04');
  assert.deepEqual(diffedInputs(first), {
    deleteProtection: true,
    rebuildProtection: true,
    name: 'dev-fleet-server-2',
    serverType: 'cx33',
    location: 'fsn1',
    firewallIds: [1]
  });
  assert.deepEqual(first.replaceOnChanges, ['serverType']);
  assert.deepEqual(initial.get('fleet-firewall')!.dependencies, ['fleet-2']);
  assert.deepEqual(first.dependencies, ['fleet-2', 'fleet-firewall', 'fleet-server-2-tailnet-key']);
  const vm = grown.get('fleet-server-11')!;
  assert.equal(vm.inputs.region, 'US-WEST-OR-1');
  assert.deepEqual(vm.inputs.networks, [{ autoAssignPublicIp: true }]);
  const group = grown.get('fleet-us-west-or-1-security-group')!;
  assert.equal(group.type, SECURITY_GROUP);
  assert.deepEqual(group.dependencies, ['fleet-11']);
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
  const instance = grown.get('fleet-server-10')!;
  assert.equal(instance.type, 'aws:ec2/instance:Instance');
  assert.deepEqual(diffedInputs(instance), {
    disableApiTermination: true,
    tags: { Name: 'dev-fleet-server-10' },
    instanceType: 't3.medium',
    ami: 'ami-0123456789abcdef0',
    subnetId: 'subnet-123',
    vpcSecurityGroupIds: ['sg-123'],
    rootBlockDevice: { encrypted: true },
    metadataOptions: { httpTokens: 'required', httpPutResponseHopLimit: 1 }
  });
  assert.deepEqual(instance.replaceOnChanges, ['instanceType']);
  assert.deepEqual(instance.dependencies, ['fleet-10', 'fleet-server-10-tailnet-key']);
  const droplet = grown.get('fleet-worker-7')!;
  assert.equal(droplet.type, 'digitalocean:index/droplet:Droplet');
  assert.equal(droplet.inputs.image, 'ubuntu-24-04-x64');
  assert.deepEqual(diffedInputs(droplet), {
    name: 'dev-fleet-worker-7',
    size: 's-2vcpu-4gb',
    region: 'nyc3',
    tags: ['fleet-digitalocean-tag-id']
  });
  assert.match(userData(droplet), /^#cloud-config\n/);
  assert.deepEqual(new Set(droplet.ignoreChanges), new Set(['image', 'userData']));
  assert.deepEqual(droplet.replaceOnChanges, ['size']);
  assert.ok(droplet.dependencies.includes('fleet-7'));
  const hardware = 'ovh:ns1.example.com';
  const assignment = grown.get(hardware)!;
  assert.equal(assignment.type, STASH);
  assert.deepEqual(assignment.beforeUpdate, ['refuse-reassign']);
  assert.equal(assignment.inputs.input, 'fleet-database-5');
  assert.deepEqual(grown.get('fleet-database-5')!.dependencies, [
    'fleet-5',
    'fleet-database-5-tailnet-key',
    hardware
  ]);
  assert.deepEqual(grown.get('fleet-database-5-tailnet-key')!.dependencies, ['fleet-5', hardware]);

  assert.equal(grown.get('fleet-database-5-tailnet-key')!.inputs.expiry, 5400);
  const latitude = grown.get('fleet-database-4-user-data')!;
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
    const output = firewall.split(/\n\s*chain /).find((block) => block.includes('hook output '));
    assert.ok(
      output?.includes(
        'oifname "flannel-wg*" meta mark & 0xff0000 == 0x80000 meta l4proto udp counter drop'
      )
    );
    const dropIn = files.find(
      ({ path }) => path === `/etc/systemd/system/${service}.service.d/tailscale.conf`
    );
    assert.ok(dropIn, service);
    const unit = Buffer.from(dropIn.content, 'base64').toString();
    assert.match(unit, /^Requires=tailscale-online\.target$/m);
    assert.match(unit, /^After=tailscale-online\.target$/m);
  }

  const workers = [
    ['fleet-database-5', 'ovh'],
    ['fleet-database-4', 'latitude'],
    ['fleet-database-3', 'ec2'],
    ['fleet-database-6', 'vultr'],
    ['fleet-worker-7', 'digitalocean'],
    ['fleet-worker-9', 'vultr'],
    ['fleet-worker-8', 'linode']
  ] as const;
  const [, , initializer, vmJoin, instanceJoin, ...workerInstalls] = await Promise.all([
    assert.rejects(installK3s(first, { fail: 'wait' }), { code: 43 }),
    assert.rejects(installK3s(latitude), { code: 42 }),
    installK3s(first),
    installK3s(vm, { answering: 'https://100.85.4.7:6443/ping' }),
    installK3s(instance, { answering: 'https://100.85.4.7:6443/ping' }),
    ...workers.map(([node, provider]) =>
      installK3s(provider === 'latitude' ? latitude : grown.get(node)!, {
        secondPeerName: 'dev-fleet-server-10',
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

for (const [row, machine, ...released] of [
  ['ec2Servers', 'fleet-server-2'],
  ['hetznerServers', 'fleet-server-3', 'fleet-firewall'],
  ['ovhServers', 'fleet-server-4', 'fleet-us-west-or-1-security-group'],
  ['latitude', 'fleet-database-5'],
  ['metal', 'fleet-database-6'],
  ['vultrMetal', 'fleet-database-7'],
  ['droplets', 'fleet-worker-8', 'fleet-digitalocean-tag', 'fleet-digitalocean-firewall'],
  ['linodes', 'fleet-worker-9'],
  ['vultrVms', 'fleet-worker-10']
] as const) {
  void test(`retiring ${machine} releases its resources and any firewall it alone uses`, async () => {
    const before = await deployFleet();
    const resources = await deployFleet({ fleet: fleet({ [row]: 0 }) }, before);
    assert.deepEqual(addedNames(before, resources), [`${machine}-release`]);
    assert.deepEqual(addedNames(resources, before), []);
    const hetzner = resources.get('fleet-server-3')!.inputs;
    assert.equal(hetzner.deleteProtection, row !== 'hetznerServers');
    assert.equal(hetzner.rebuildProtection, row !== 'hetznerServers');
    assert.equal(
      resources.get('fleet-server-2')!.inputs.disableApiTermination,
      row !== 'ec2Servers'
    );
    const slot = `fleet-${machine.split('-').at(-1)}`;
    for (const [name, resource] of resources) {
      assert.equal(resource.deletedWith, name === slot ? `${machine}-release` : '', name);
      if (resource.type === RELEASE) {
        assert.deepEqual(resource.outputs, { ready: true });
        continue;
      }
      const retired =
        name.startsWith(machine) ||
        name === slot ||
        (row === 'metal' && name === 'ovh:ns1.example.com');
      const protectedResource =
        resource.type !== STASH && !retired && !released.some((filter) => name === filter);
      assert.equal(resource.retainOnDelete, protectedResource, name);
      assert.equal(resource.protect, protectedResource, name);
      assert.deepEqual(resource.beforeCreate, retired ? ['refuse-create'] : [], name);
      assert.deepEqual(resource.beforeDelete, name === machine ? ['leave-cluster'] : [], name);
      if (resource.type === STASH) {
        assert.deepEqual(resource.inputs, before.get(name)!.inputs, name);
        assert.deepEqual(resource.beforeUpdate, ['refuse-reassign'], name);
      }
    }
  });
}

void test('removing partially created nodes releases only the resources that exist', async () => {
  const server = { role: 'control-plane' as const, machines: [{ machine: INSTANCE, count: 1 }] };
  const previous = await deployFleet({
    east: ovhServers(
      [
        { machine: METAL, count: 1 },
        { machine: OTHER_METAL, count: 1 }
      ],
      DEFAULT_VRACK
    ),
    fleet: {
      network: 'tailnet',
      pools: {
        server,
        worker: {
          role: 'worker',
          machines: [
            { machine: DROPLET, count: 2 },
            { machine: INSTANCE, count: 1 },
            { machine: hetzner.vm({ serverType: 'cx33', location: 'fsn1' }), count: 1 },
            { machine: TAILNET_VM, count: 1 }
          ]
        }
      }
    }
  });
  for (const name of [
    'east-server-2',
    'east-server-3',
    'east-server-3-tailnet-key',
    'east-server-3-vrack',
    'ovh:ns2.example.com',
    'fleet-worker-3',
    'fleet-worker-4',
    'fleet-worker-4-tailnet-key',
    'fleet-worker-5',
    'fleet-worker-6',
    'fleet-worker-7'
  ]) {
    assert.ok(previous.delete(name), name);
  }

  const desired = { fleet: { network: 'tailnet' as const, pools: { server } } };
  const retiring = await deployFleet(desired, previous);
  const releases = [
    'east-server-2-release',
    'east-server-3-release',
    'fleet-worker-3-release',
    'fleet-worker-4-release',
    'fleet-worker-5-release',
    'fleet-worker-6-release',
    'fleet-worker-7-release'
  ];
  assert.deepEqual(addedNames(previous, retiring), releases);
  assert.equal(retiring.get('east-server-2-tailnet-key')!.inputs.expiry, 5400);
  assertUntouched(previous, retiring);
  for (const [name, resource] of retiring) {
    assert.deepEqual(resource.beforeDelete, [], name);
    if (resource.type === RELEASE) assert.deepEqual(resource.outputs, { ready: true }, name);
    if (previous.get(name)?.protect) {
      assert.equal(resource.protect, name.startsWith('fleet-server-2'), name);
      assert.equal(resource.retainOnDelete, name.startsWith('fleet-server-2'), name);
    }
  }
  const after = await deployFleet(desired, retiring);
  assert.deepEqual([...after.keys()].sort(), [
    'fleet-2',
    'fleet-server-2',
    'fleet-server-2-tailnet-key'
  ]);

  for (const [key, dependency] of [
    ['east-server-2-tailnet-key', 'east-server-2-vrack'],
    ['fleet-worker-6-tailnet-key', 'fleet-firewall'],
    ['fleet-worker-7-tailnet-key', 'fleet-us-west-or-1-security-group'],
    ['fleet-worker-3-tailnet-key', 'fleet-digitalocean-firewall']
  ] as const) {
    assert.ok(retiring.get(key)!.dependencies.includes(dependency), key);
    assert.ok(previous.delete(key), key);
    assert.ok(previous.delete(dependency), dependency);
  }
  assert.deepEqual(addedNames(previous, await deployFleet(desired, previous)), releases);

  assert.ok(previous.delete('fleet-digitalocean-tag'));
  assert.deepEqual(addedNames(previous, await deployFleet(desired, previous)), releases);
});

void test('replacing Latitude with EC2 leaves other nodes and a neighboring vRack alone', async () => {
  const neighbor = cluster({ servers: 1 });
  const alone = await deployOvh({ cluster: neighbor });
  const before = await deployFleet({ fleet: fleet(), cluster: neighbor }, alone);
  const added = await deployFleet({ fleet: fleet({ instances: 1 }), cluster: neighbor }, before);
  const desired = { fleet: fleet({ instances: 1, latitude: 0 }), cluster: neighbor };
  const retiring = await deployFleet(desired, added);
  const after = await deployFleet(desired, retiring);

  assertUntouched(alone, before);
  const [vrackServer, tailnetServer] = await Promise.all([
    installK3s(alone.get('cluster-control-plane-2')!),
    installK3s(before.get('fleet-server-2')!)
  ]);
  assert.notEqual(vrackServer.token, tailnetServer.token);
  assert.deepEqual(addedNames(before, added), [
    'fleet-11',
    'fleet-database-11',
    'fleet-database-11-tailnet-key'
  ]);
  assert.equal(added.get('fleet-database-11')!.type, 'aws:ec2/instance:Instance');
  assertUntouched(before, added);
  assertUntouched(added, retiring);
  assertUntouched(after, retiring);
  assert.deepEqual(addedNames(after, retiring), [
    'fleet-5',
    'fleet-database-5',
    'fleet-database-5-release',
    'fleet-database-5-tailnet-key',
    'fleet-database-5-user-data'
  ]);
});

void test('scaling Linode to replace a Droplet preserves the rest of the fleet', async () => {
  const before = await deployFleet();
  const added = await deployFleet({ fleet: fleet({ linodes: 2 }) }, before);
  const desired = { fleet: fleet({ linodes: 2, droplets: 0 }) };
  const retiring = await deployFleet(desired, before);
  const after = await deployFleet(desired, retiring);

  assert.deepEqual(addedNames(before, added), [
    'fleet-11',
    'fleet-worker-11',
    'fleet-worker-11-tailnet-key'
  ]);
  assertUntouched(before, added);
  assertUntouched(added, retiring);
  assertUntouched(after, retiring);
  assert.deepEqual(addedNames(after, retiring), [
    'fleet-8',
    'fleet-digitalocean-firewall',
    'fleet-digitalocean-tag',
    'fleet-worker-8',
    'fleet-worker-8-release',
    'fleet-worker-8-tailnet-key'
  ]);
  assert.ok(machineResources(after).every(([, { protect }]) => protect));
  for (const [name, resource] of machineResources(retiring)) {
    assert.equal(resource.protect, !name.startsWith('fleet-worker-8'), name);
  }
  assert.equal(retiring.get('fleet-worker-11')!.type, 'linode:index/instance:Instance');
  for (const name of ['fleet-worker-11', 'fleet-worker-11-tailnet-key']) {
    assert.ok(retiring.get(name)!.dependencies.includes('fleet-11'));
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
        return new StubResource(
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
      machines: [{ machine: { provider: 'fake', size: 'small' }, count: 1 }]
    }
  };
  const registrations = await deploy<ovh.Ovh['machine'] | Fake['machine']>((inventory) =>
    createClusters({
      ...CLUSTER_DEFAULTS,
      inventory,
      clusters: {
        east: { network: { provider: 'fake', cidr: '10.9.0.0/16' }, pools },
        west: { network: 'tailnet', pools }
      },
      providers
    })
  );

  for (const cluster of ['east', 'west']) {
    const name = `${cluster}-server-2`;
    const machine = registrations.get(name)!;
    assert.equal(machine.type, 'fake:index:Machine');
    assert.ok(machine.protect);
    assert.equal(machine.inputs.size, 'small');
    const assignment = registrations.get(`${cluster}-2`)!;
    assert.equal(assignment.type, STASH);
    assert.equal(assignment.protect, false);
    const key = registrations.get(`${name}-tailnet-key`)!;
    assert.equal(key.type, 'tailscale:index/tailnetKey:TailnetKey');
    assert.ok(key.protect);
    assert.deepEqual(key.inputs.tags, ['tag:fake', 'tag:dev', 'tag:control-plane']);
  }

  const east = registrations.get('east-server-2')!;
  const west = registrations.get('west-server-2')!;
  const [eastInstall, westInstall] = await Promise.all([installK3s(east), installK3s(west)]);
  assert.equal(east.inputs.network, 'east 10.9.0.0/16');
  assert.equal(east.inputs.address, '10.9.1.2');
  assert.ok(eastInstall.k3sArguments.includes('--flannel-iface=eth1'));

  assert.equal(west.inputs.network, undefined);
  assert.equal(west.inputs.address, undefined);
  assert.ok(westInstall.k3sArguments.includes('--flannel-iface=tailscale0'));
});
