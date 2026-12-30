import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import type { RegisterResourceRequest } from '@pulumi/pulumi/proto/resource_pb.js';
import { MockMonitor } from '@pulumi/pulumi/runtime/mocks.js';
import { parse } from 'yaml';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import type { Cluster } from './cluster.ts';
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
};

async function deploy<M = ovh.Ovh['machine']>(
  register: (inventory: Inventory<M>) => string[] | void,
  {
    failing,
    config = {},
    vnis,
    images,
    invokes,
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
  await pulumi.runtime.setMocks(
    {
      newResource: ({ name, inputs }) => {
        if (name === failing) throw new Error(`Failed to update ${name}`);
        return {
          id: `${name}-id`,
          state: { ...(inputs as Record<string, unknown>), key: `${name}-key` }
        };
      },
      call: ({ token, inputs }) => {
        assert.notEqual(token, 'pulumi:pulumi:readStackResourceOutputs');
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
  BACKUP_BUCKET: 'backup',
  S3_ACCESS_KEY: 'storage-access-key',
  S3_SECRET_KEY: 'storage-secret-key'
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
  k3sToken: pulumi.secret('stage-token'),
  environment: ENVIRONMENT,
  retirementHooks: RETIREMENT_HOOKS,
  assignmentHooks: ASSIGNMENT_HOOKS
};
const RELEASE = 'vps:index:Release';
const STASH = 'pulumi:index:Stash';
const SMALL = ovh.vm({ flavor: 'd2-4' });
const LARGE = ovh.vm({ flavor: 'b2-7' });
const METAL = ovh.metal({ serviceName: 'ns1.example.com' });
const OTHER_METAL = ovh.metal({ serviceName: 'ns2.example.com' });
const OVH_PROVIDERS: Providers<ovh.Ovh> = { ovh };
const OVH_PROJECT_CONFIG = { 'project:OvhCloudProjectId': 'p' };

function cluster({
  servers,
  workers = [],
  network = ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' })
}: {
  servers: number;
  workers?: Cluster<ovh.Ovh>['pools'][string]['machines'];
  network?: Cluster<ovh.Ovh>['network'];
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
  if (type === 'ovh:Dedicated/serverReinstallTask:ServerReinstallTask') {
    const { configDriveUserData } = inputs.customizations as Record<string, unknown>;
    return Buffer.from(secret(configDriveUserData), 'base64').toString();
  }
  if (type === 'ovh:index/cloudInstance:CloudInstance') {
    return Buffer.from(secret(inputs.userData), 'base64').toString();
  }
  return secret(inputs.userData);
}

function diffedInputs({ inputs, ignoreChanges }: Registration) {
  return Object.fromEntries(Object.entries(inputs).filter(([key]) => !ignoreChanges.includes(key)));
}

function assertUntouched(subset: Map<string, Registration>, superset: Map<string, Registration>) {
  for (const [name, registration] of subset) {
    const other = superset.get(name);
    assert.ok(other, name);
    assert.equal(other.type, registration.type, name);
    assert.deepEqual(diffedInputs(other), diffedInputs(registration), name);
  }
}

function addedNames(before: Map<string, Registration>, after: Map<string, Registration>) {
  return [...after.keys()].filter((name) => !before.has(name)).sort();
}

function deployCluster(config: Parameters<typeof cluster>[0], options: DeployOptions = {}) {
  return deployOvh({ cluster: cluster(config) }, options);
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
        outputs: {
          output: {
            name: 'east-worker-2',
            role: 'worker',
            network: cluster({ servers: 1 }).network
          }
        }
      }
    ])
  ]) {
    await assert.rejects(read(stdout), { message: 'Invalid Pulumi stack export' });
  }
});

void test('zero counts register nothing and need no OVHcloud project', async () => {
  const registrations = await deployCluster(
    { servers: 0, workers: [{ machine: SMALL, count: 0 }] },
    { config: {} }
  );
  assert.deepEqual([...registrations.keys()], []);
});

void test('protected machines and one-time keys depend on their assignments', async () => {
  const registrations = await deployCluster({
    servers: 2,
    workers: [{ machine: SMALL, count: 1 }]
  });
  for (const [number, pool] of [
    [2, 'control-plane'],
    [3, 'control-plane'],
    [4, 'worker']
  ] as const) {
    const name = `cluster-${pool}-${number}`;
    const assignment = `cluster-${number}`;
    const key = registrations.get(`${name}-tailnet-key`)!;
    assert.equal(registrations.get(assignment)!.type, STASH);
    assert.deepEqual(registrations.get(assignment)!.beforeUpdate, ['refuse-reassign']);
    assert.equal(key.inputs.expiry, 1800);
    assert.equal(key.inputs.reusable, false);
    const machine = registrations.get(name)!;
    assert.deepEqual(machine.replaceOnChanges, ['flavorId', 'networks']);
    for (const resource of [key, machine]) {
      assert.ok(resource.protect && resource.retainOnDelete, name);
      assert.ok(resource.dependencies.includes(assignment), name);
    }
  }
});

void test('adding a server leaves existing cloud resources and assignments untouched', async () => {
  const workers = [{ machine: SMALL, count: 1 }];
  const before = await deployCluster({ servers: 1, workers });
  const after = await deployCluster({ servers: 2, workers }, { previous: before });

  assert.deepEqual(addedNames(before, after), [
    'cluster-4',
    'cluster-control-plane-4',
    'cluster-control-plane-4-tailnet-key'
  ]);
  assertUntouched(before, after);
  assert.notEqual(
    userData(after.get('cluster-control-plane-2')!),
    userData(before.get('cluster-control-plane-2')!)
  );
});

void test('filling a gap in an existing row leaves its neighbors untouched', async () => {
  const config = { servers: 1, workers: [{ machine: SMALL, count: 3 }] };
  const previous = await deployCluster(config);
  previous.delete('cluster-4');
  previous.delete('cluster-worker-4');
  previous.delete('cluster-worker-4-tailnet-key');

  const grown = await deployCluster(config, { previous });
  assert.deepEqual(addedNames(previous, grown), [
    'cluster-4',
    'cluster-worker-4',
    'cluster-worker-4-tailnet-key'
  ]);
  assertUntouched(previous, grown);
});

void test('adding hardware in an earlier row keeps existing workers on their original machines', async () => {
  const small = { machine: SMALL, count: 2 };
  const large = { machine: LARGE, count: 1 };
  const before = await deployCluster({ servers: 1, workers: [small] });
  const added = await deployCluster({ servers: 1, workers: [large, small] }, { previous: before });
  assert.deepEqual(addedNames(before, added), [
    'cluster-5',
    'cluster-worker-5',
    'cluster-worker-5-tailnet-key'
  ]);
  assertUntouched(before, added);
  assert.equal(added.get('cluster-worker-5')!.inputs.flavorId, 'b2-7-id');
  const reordered = await deployCluster(
    { servers: 1, workers: [small, large] },
    { previous: added }
  );
  assert.deepEqual(addedNames(added, reordered), []);
  assertUntouched(added, reordered);
});

void test('retiring servers can leave independently and retry only incomplete releases', async () => {
  const before = await deployCluster({ servers: 3 });
  const { result: retiring, errors } = await captureRejections(() =>
    deployCluster({ servers: 1 }, { previous: before, failing: 'cluster-control-plane-3' })
  );
  assert.equal(errors.length, 1);
  assert.match(errors[0], /Failed to update cluster-control-plane-3/);

  const removals = ['cluster-control-plane-3', 'cluster-control-plane-4'];
  for (const name of removals) {
    const server = retiring.get(name)!;
    assert.deepEqual(
      server.dependencies.filter((dependency) => removals.includes(dependency)),
      [],
      name
    );
  }

  assert.equal(retiring.get('cluster-control-plane-3-release')!.outputs, undefined);
  const retry = await deployCluster({ servers: 1 }, { previous: retiring });
  assert.deepEqual(retry.get('cluster-control-plane-3')!.beforeDelete, ['leave-cluster']);
  assert.ok(retry.get('cluster-control-plane-2')!.protect);
  assert.equal(retry.has('cluster-control-plane-4'), false);
});

void test('removing an incomplete cluster releases only its surviving slots and keys', async () => {
  const before = await deployCluster({ servers: 2 });
  const previous = new Map(
    [...before].filter(([name]) =>
      ['cluster-2', 'cluster-3', 'cluster-control-plane-2-tailnet-key'].includes(name)
    )
  );
  const retiring = await deployOvh({}, { previous });
  assertUntouched(previous, retiring);
  assert.deepEqual(addedNames(previous, retiring), [
    'cluster-control-plane-2-release',
    'cluster-control-plane-3-release'
  ]);
  const key = retiring.get('cluster-control-plane-2-tailnet-key')!;
  assert.equal(key.protect, false);
  assert.equal(key.retainOnDelete, false);
  assert.deepEqual(key.beforeDelete, []);
  assert.equal((await deployOvh({}, { previous: retiring })).size, 0);
});

for (const [label, machine, options, expected] of [
  ['image', SMALL, { images: [] }, /No Ubuntu 24\.04 image in US-EAST-VA-1/],
  ['flavor', ovh.vm({ flavor: 'unknown' }), {}, /No unknown flavor in US-EAST-VA-1/]
] as [string, ovh.Ovh['machine'], DeployOptions, RegExp][]) {
  void test(`OVH VM rejects a missing ${label} without registering the instance`, async () => {
    const { result: resources, errors } = await captureRejections(() =>
      deployOvh({ east: cluster({ servers: 1, workers: [{ machine, count: 1 }] }) }, options)
    );

    assert.ok(errors.length > 0);
    for (const error of errors) assert.match(error, expected);
    assert.equal(resources.has('east-worker-3'), false);
    assert.equal(resources.has('east-control-plane-2'), label !== 'image');
  });
}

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

void test('metal-only OVH clusters skip VM catalog lookups', async () => {
  const invokes: Invoke[] = [];
  const resources = await deployOvh(
    {
      vrack: {
        network: ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' }),
        pools: {
          server: { role: 'control-plane', machines: [{ machine: METAL, count: 1 }] },
          worker: { role: 'worker', machines: [{ machine: OTHER_METAL, count: 1 }] }
        }
      }
    },
    { invokes }
  );

  assert.deepEqual(
    invokes.map(({ token, inputs }) => `${token} ${String(inputs.serviceName)}`).sort(),
    [
      'ovh:CloudProject/getVRack:getVRack p',
      'ovh:index/getServer:getServer ns1.example.com',
      'ovh:index/getServer:getServer ns2.example.com'
    ]
  );
  assert.ok(
    ![...resources.values()].some(
      ({ type }) => type === 'ovh:index/cloudSecurityGroup:CloudSecurityGroup'
    )
  );
  assert.ok(resources.has('vrack-server-2'));
  assert.ok(resources.has('vrack-worker-3'));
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
  const encoded = /encoding: b64\s+content: (\S+)/.exec(config)![1];
  assert.deepEqual(JSON.parse(Buffer.from(encoded, 'base64').toString()), {
    network: {
      version: 2,
      ethernets: { private: { match: { macaddress: '02:00:00:00:00:03' } } },
      vlans: { vrack: { id: 17, link: 'private', addresses: ['10.7.1.4/16'] } }
    }
  });

  const answering = 'https://10.7.1.2:6443/ping';
  const [vm, metal] = [
    installK3s(resources.get('east-worker-3')!, { answering }),
    installK3s(install, { answering })
  ];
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
  const west = {
    network: ovh.vrack({ cidr: '10.1.0.0/16', vlan: 12, region: 'US-EAST-VA-1' }),
    pools: { server: { role: 'control-plane' as const, machines: [{ machine: METAL, count: 1 }] } }
  };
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

void test('an interrupted metal install releases an existing attachment without starting another install', async () => {
  const previous = await deployCluster({
    servers: 1,
    workers: [
      { machine: METAL, count: 1 },
      { machine: OTHER_METAL, count: 1 }
    ]
  });
  for (const name of [
    'cluster-worker-3',
    'cluster-worker-4',
    'cluster-worker-4-tailnet-key',
    'cluster-worker-4-vrack',
    'ovh:ns2.example.com'
  ]) {
    assert.ok(previous.delete(name), name);
  }

  const retiring = await deployCluster({ servers: 1 }, { previous });
  assertUntouched(previous, retiring);
  assert.deepEqual(addedNames(previous, retiring), [
    'cluster-worker-3-release',
    'cluster-worker-4-release'
  ]);
  const key = retiring.get('cluster-worker-3-tailnet-key')!;
  assert.equal(key.inputs.expiry, 5400);
  assert.equal(key.protect, false);
  assert.ok(key.dependencies.includes('cluster-worker-3-vrack'));
  const attachment = retiring.get('cluster-worker-3-vrack')!;
  assert.equal(attachment.protect, false);
  assert.equal(attachment.retainOnDelete, false);
  assert.deepEqual(attachment.beforeDelete, []);
  assert.ok(previous.delete('cluster-worker-3-tailnet-key'));
  const withoutKey = await deployCluster({ servers: 1 }, { previous });
  assert.deepEqual(addedNames(withoutKey, retiring), ['cluster-worker-3-tailnet-key']);
  const after = await deployCluster({ servers: 1 }, { previous: retiring });
  assert.ok(
    [...after.keys()].every((name) => !name.includes('worker') && !name.startsWith('ovh:'))
  );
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

  const settings = (name: string, answering: string) => {
    const initializer = installK3s(
      (name === 'cluster' ? alone : both).get(`${name}-control-plane-2`)!
    );
    const joiningNode = grown.get(`${name}-control-plane-3`)!;
    const workerNode = grown.get(`${name}-worker-4`)!;
    const server = installK3s(joiningNode, { answering });
    const worker = installK3s(workerNode, { answering });

    for (const credential of [initializer.token, ...Object.values(ENVIRONMENT)]) {
      assert.ok(!userData(workerNode).includes(credential));
    }
    for (const credential of [
      ENVIRONMENT.EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID,
      ENVIRONMENT.EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY,
      ENVIRONMENT.KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
      ENVIRONMENT.KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET
    ]) {
      assert.ok(!userData(joiningNode).includes(credential));
    }
    assert.ok(initializer.token);
    assert.equal(server.token, initializer.token);
    assert.ok(initializer.agentToken);
    assert.notEqual(initializer.agentToken, initializer.token);
    assert.equal(server.agentToken, initializer.agentToken);
    assert.equal(worker.token, initializer.agentToken);
    assert.equal(worker.agentToken, '');
    for (const { k3sArguments } of [initializer, server]) {
      assert.ok(k3sArguments.includes('--flannel-iface=ens4'));
      assert.ok(k3sArguments.includes(`--etcd-s3-endpoint=${ENVIRONMENT.S3_HOST}`));
      assert.ok(k3sArguments.includes(`--etcd-s3-bucket=${ENVIRONMENT.BACKUP_BUCKET}`));
      assert.ok(k3sArguments.includes(`--etcd-s3-access-key=${ENVIRONMENT.S3_ACCESS_KEY}`));
      assert.ok(k3sArguments.includes(`--etcd-s3-secret-key=${ENVIRONMENT.S3_SECRET_KEY}`));
      assert.ok(k3sArguments.includes('--etcd-snapshot-schedule-cron=0 */6 * * *'));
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
  const primary = settings('cluster', 'https://10.0.1.2:6443/ping');
  const east = settings('east', 'https://10.1.1.2:6443/ping');
  assert.notEqual(primary.token, east.token);
  assert.notEqual(primary.agentToken, east.agentToken);
  assert.notEqual(primary.token, 'stage-token');
});

function cloudConfig(registration: Registration) {
  return parse(userData(registration), { version: '1.1' }) as {
    hostname: string;
    write_files: { path: string; content: string }[];
    runcmd: string[];
  };
}

function installK3s(
  registration: Registration,
  { answering = '', silentPings = 0, fail = '' } = {}
) {
  const { runcmd } = cloudConfig(registration);
  const directory = mkdtempSync(join(tmpdir(), 'k3s-install-'));
  try {
    const stubs = {
      netplan: '',
      systemctl: '',
      nft: fail === 'nft' ? 'exit 41' : '[ "$*" = "-f /etc/nftables.conf" ]',
      tailscale: fail === 'login' ? 'exit 44' : '',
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

    execFileSync('sh', ['-c', runcmd.join('\n')], {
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
      secret: readFileSync(join(directory, 'secret'), { encoding: 'utf8', flag: 'a+' }).split('\0'),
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

void test('a lone server bootstraps again only when the previous deployment stopped before VM creation', async () => {
  const initial = await deployCluster({ servers: 1 });
  const registrations = await deployCluster({ servers: 1 }, { previous: initial });
  assert.throws(() => installK3s(registrations.get('cluster-control-plane-2')!), { status: 42 });

  initial.delete('cluster-control-plane-2');
  const retry = await deployCluster({ servers: 1 }, { previous: initial });
  assert.ok(
    installK3s(retry.get('cluster-control-plane-2')!).k3sArguments.includes('--cluster-init')
  );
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
  const registrations = await deployCluster({ servers: 1 });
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

void test('a failed firewall or tailnet setup stops bootstrap before K3s', async () => {
  const registrations = await deployCluster({ servers: 1 });
  const server = registrations.get('cluster-control-plane-2')!;
  assert.throws(() => installK3s(server, { fail: 'nft' }), { status: 41 });
  assert.throws(() => installK3s(server, { fail: 'tailscale-download' }), { status: 22 });
  assert.throws(() => installK3s(server, { fail: 'login' }), { status: 44 });
});

void test('an incomplete K3s download fails cloud-init on every role', async () => {
  const initial = await deployCluster({ servers: 1 });
  const grown = await deployCluster(
    { servers: 2, workers: [{ machine: SMALL, count: 1 }] },
    { previous: initial }
  );
  for (const node of [
    initial.get('cluster-control-plane-2')!,
    grown.get('cluster-control-plane-3')!,
    grown.get('cluster-worker-4')!
  ]) {
    assert.throws(
      () => installK3s(node, { answering: 'https://10.0.1.2:6443/ping', fail: 'k3s-download' }),
      { status: 22 }
    );
  }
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
  const initializer = installK3s(resources.get('cluster-control-plane-2')!);
  assert.deepEqual(initializer.k3sArguments.slice(0, 2), ['server', '--cluster-init']);
  assert.ok(!initializer.k3sArguments.some((argument) => argument.startsWith('--server=')));

  const server = installK3s(resources.get('cluster-control-plane-4')!, {
    answering: 'https://10.0.1.3:6443/ping',
    silentPings: 2
  });
  assert.deepEqual(server.pings, [
    'https://10.0.1.2:6443/ping',
    'https://10.0.1.3:6443/ping',
    'https://10.0.1.2:6443/ping',
    'https://10.0.1.3:6443/ping'
  ]);
  assert.deepEqual(server.k3sArguments.slice(0, 2), ['server', '--server=https://10.0.1.3:6443']);
  assert.ok(!server.k3sArguments.includes('--cluster-init'));
  assert.ok(server.k3sArguments.includes('--node-ip=10.0.1.4'));

  const instance = resources.get('cluster-worker-5')!;
  const worker = installK3s(instance, {
    answering: 'https://10.0.1.2:6443/ping https://10.0.1.4:6443/ping'
  });
  assert.equal(instance.inputs.name, 'dev-cluster-worker-5');
  assert.equal(cloudConfig(instance).hostname, 'dev-cluster-worker-5');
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

void test('a provider outside this repository gets its nodes through the same cluster code', async () => {
  type Fake = {
    machine: { provider: 'fake'; size: string };
    network: { provider: 'fake'; cidr: string };
    resources: string;
  };

  class FakeMachineResource extends pulumi.CustomResource {
    constructor(name: string, args: pulumi.Inputs, options: pulumi.CustomResourceOptions) {
      super('fake:index:Machine', name, args, options);
    }
  }

  const providers: Providers<ovh.Ovh | Fake> = {
    ovh,
    fake: {
      createNetwork: ({ name, network }) => `${name} ${network.cidr}`,
      createMachine: ({ node, network, renderUserData, options }) => {
        return new FakeMachineResource(
          node.name,
          {
            network,
            size: node.machine.size,
            address: node.privateIp,
            userData: renderUserData({ privateInterface: 'eth1', netplan: {} })
          },
          options
        );
      }
    }
  };

  const registrations = await deploy<ovh.Ovh['machine'] | Fake['machine']>((inventory) =>
    createClusters({
      ...CLUSTER_DEFAULTS,
      inventory,
      clusters: {
        east: {
          network: { provider: 'fake', cidr: '10.9.0.0/16' },
          pools: {
            server: {
              role: 'control-plane',
              machines: [{ machine: { provider: 'fake', size: 'small' }, count: 1 }]
            }
          }
        }
      },
      providers
    })
  );

  assert.deepEqual(
    [...registrations].map(([name, { type, protect }]) => ({ name, type, protect })),
    [
      { name: 'east-2', type: STASH, protect: false },
      {
        name: 'east-server-2-tailnet-key',
        type: 'tailscale:index/tailnetKey:TailnetKey',
        protect: true
      },
      { name: 'east-server-2', type: 'fake:index:Machine', protect: true }
    ]
  );
  const { inputs } = registrations.get('east-server-2')!;
  assert.deepEqual(
    { network: inputs.network, size: inputs.size, address: inputs.address },
    { network: 'east 10.9.0.0/16', size: 'small', address: '10.9.1.2' }
  );
  assert.deepEqual(registrations.get('east-server-2-tailnet-key')!.inputs.tags, [
    'tag:fake',
    'tag:dev',
    'tag:control-plane'
  ]);
  assert.match(userData(registrations.get('east-server-2')!), /--flannel-iface="eth1"/);
});
