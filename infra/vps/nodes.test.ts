import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { isDeepStrictEqual } from 'node:util';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import type { RegisterResourceRequest } from '@pulumi/pulumi/proto/resource_pb.js';
import { MockMonitor } from '@pulumi/pulumi/runtime/mocks.js';
import { parse } from 'yaml';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import type { Cluster } from './cluster.ts';
import { createCluster, type Providers } from './nodes.ts';
import * as ovh from './ovh.ts';

type Registration = {
  type: string;
  inputs: Record<string, unknown>;
  dependencies: string[];
  protect: boolean | undefined;
  retainOnDelete: boolean | undefined;
  ignoreChanges: string[];
  replaceOnChanges: string[];
  beforeDelete: string[];
  afterDelete: string[];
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
      dependencies: request
        .getDependenciesList()
        .map((urn) => urn.split('::').at(-1)!)
        .sort(),
      protect: request.hasProtect() ? request.getProtect() : undefined,
      retainOnDelete: request.hasRetainondelete() ? request.getRetainondelete() : undefined,
      ignoreChanges: request.getIgnorechangesList(),
      replaceOnChanges: request.getReplaceonchangesList(),
      beforeDelete: request.getHooks()?.getBeforeDeleteList() ?? [],
      afterDelete: request.getHooks()?.getAfterDeleteList() ?? []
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

async function deploy(
  createClusters: () => void,
  config: Record<string, string> = {},
  vnis?: (typeof VRACK_INTERFACE)[]
) {
  const imageId = randomUUID();
  const monitor = new RecordingMonitor({
    newResource: ({ name, inputs }) => ({
      id: `${name}-id`,
      state: { ...(inputs as Record<string, unknown>), key: `${name}-key` }
    }),
    call: ({ token, inputs }) => {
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
        images: [{ name: 'Ubuntu 24.04', id: imageId }]
      };
    }
  });
  pulumi.runtime.setMockOptions(monitor, 'project', 'dev');
  pulumi.runtime.setAllConfig(config);

  createClusters();
  await pulumi.runtime.disconnect();
  return monitor.registrations;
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
  beforeDelete: [{ name: 'leave-cluster', __pulumiResourceHook: true }],
  afterDelete: [{ name: 'leave-tailnet', __pulumiResourceHook: true }]
} as unknown as pulumi.ResourceHookBinding;

const OVH_CLUSTER = {
  stage: 'dev',
  providers: { ovh },
  k3sToken: 'stage-token',
  environment: ENVIRONMENT,
  retirementHooks: RETIREMENT_HOOKS
};
const SMALL = ovh.vm({ flavor: 'd2-4' });
const LARGE = ovh.vm({ flavor: 'b2-7' });
const METAL = ovh.metal({ serviceName: 'ns1.example.com' });
const OTHER_METAL = ovh.metal({ serviceName: 'ns2.example.com' });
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

function deployOvh(
  clusters: Record<string, Cluster<ovh.Ovh>>,
  config: Record<string, string> = OVH_PROJECT_CONFIG
) {
  return deploy(() => {
    for (const [name, cluster] of Object.entries(clusters)) {
      createCluster({ ...OVH_CLUSTER, name, cluster });
    }
  }, config);
}

function userData({ inputs }: Registration) {
  const customizations = inputs.customizations as { configDriveUserData: string } | undefined;
  return Buffer.from(
    customizations?.configDriveUserData ?? (inputs.userData as string),
    'base64'
  ).toString();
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

void test('empty node lists register nothing and need no OVHcloud project', async () => {
  const registrations = await deployOvh({ cluster: cluster({ servers: [] }) }, {});

  assert.deepEqual([...registrations.keys()], []);
});

void test('every resource of a node is protected', async () => {
  const registrations = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, octetIds: [20] }] })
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
  [11, 'cluster-control-plane-11']
] as const) {
  void test(`retiring ${name} only unprotects it and binds its delete hooks`, async () => {
    const nodes = { servers: [10, 11], workers: [{ machine: SMALL, octetIds: [20, 21] }] };
    const before = await deployOvh({ cluster: cluster(nodes) });
    const after = await deployOvh({ cluster: cluster({ ...nodes, retiring: [number] }) });
    const comparable = (registrations: Map<string, Registration>) =>
      new Map(
        [...registrations].map(([name, registration]) => [
          name,
          { ...registration, inputs: { ...registration.inputs, imageId: undefined } }
        ])
      );

    assert.ok(
      [...before.values()].every(
        ({ beforeDelete, afterDelete }) => beforeDelete.length + afterDelete.length === 0
      )
    );
    const expected = comparable(before);
    expected.set(`${name}-tailnet-key`, {
      ...expected.get(`${name}-tailnet-key`)!,
      retainOnDelete: false,
      protect: false
    });
    expected.set(name, {
      ...expected.get(name)!,
      retainOnDelete: false,
      protect: false,
      beforeDelete: ['leave-cluster'],
      afterDelete: ['leave-tailnet']
    });
    assert.deepEqual(comparable(after), expected);
  });
}

void test('adding a server registers only that server and changes nothing the engine diffs', async () => {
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

void test('removing a node from the middle of a row leaves its neighbors untouched', async () => {
  const before = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, octetIds: [20, 21, 22] }] })
  });
  const after = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, octetIds: [20, 22] }] })
  });

  assert.deepEqual([...before.keys()].filter((name) => !after.has(name)).sort(), [
    'cluster-worker-21',
    'cluster-worker-21-tailnet-key'
  ]);
  assert.deepEqual(addedNames(before, after), []);
  assertUntouched(after, before);
});

void test('new hardware is a new row; editing a row in place is a replacement', async () => {
  const before = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: SMALL, octetIds: [20] }] })
  });
  const added = await deployOvh({
    cluster: cluster({
      servers: [10],
      workers: [
        { machine: SMALL, octetIds: [20] },
        { machine: LARGE, octetIds: [21] }
      ]
    })
  });
  const edited = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: LARGE, octetIds: [20] }] })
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
    const listeners = process.rawListeners('unhandledRejection');
    const errors = new Set<string>();
    process.removeAllListeners('unhandledRejection');
    process.on('unhandledRejection', (error) => errors.add(String(error)));
    try {
      const resources = await deploy(
        () =>
          createCluster({
            ...OVH_CLUSTER,
            name: 'east',
            cluster: cluster({ servers: [10], workers: [{ machine: METAL, octetIds: [40] }] })
          }),
        OVH_PROJECT_CONFIG,
        vnis
      );
      await setImmediate();

      assert.ok(errors.size);
      for (const error of errors) {
        assert.match(error, /Expected one enabled vRack interface with one NIC on east-worker-40/);
      }
      assert.deepEqual(
        [...resources.keys()].filter((name) => name.startsWith('east-worker-40')),
        []
      );
    } finally {
      process.removeAllListeners('unhandledRejection');
      for (const listener of listeners) process.on('unhandledRejection', listener);
    }
  });
}

void test('metal joins its VM pool on the same VLAN using the enabled private NIC', async () => {
  const network = ovh.vrack({ cidr: '10.7.0.0/16', vlan: 17, region: 'US-EAST-VA-1' });
  const resources = await deploy(
    () =>
      createCluster({
        ...OVH_CLUSTER,
        name: 'east',
        dependsOn: new tailscale.Acl('acl', { acl: '{}' }),
        cluster: cluster({
          network,
          servers: [10],
          workers: [
            { machine: SMALL, octetIds: [30] },
            { machine: METAL, octetIds: [40] }
          ]
        })
      }),
    OVH_PROJECT_CONFIG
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
  const vm = installK3s(resources.get('east-worker-30')!, { answering });
  const metal = installK3s(install, { answering });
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
  assert.deepEqual(vmKey.dependencies, ['acl']);
  assert.equal(vmKey.inputs.expiry, 1800);

  const metalKey = resources.get('east-worker-40-tailnet-key')!;
  assert.deepEqual(metalKey.dependencies, ['acl', 'east-worker-40-vrack']);
  assert.equal(metalKey.inputs.reusable, false);
  assert.equal(metalKey.inputs.expiry, 5400);
});

void test('metal ignores install changes and refuses a service name change', async () => {
  const workers = [{ machine: METAL, octetIds: [40] }];
  const before = await deployOvh({ cluster: cluster({ servers: [10], workers }) });
  const grown = await deployOvh({ cluster: cluster({ servers: [10, 11], workers }) });
  const install = before.get('cluster-worker-40')!;
  assert.notEqual(userData(install), userData(grown.get('cluster-worker-40')!));
  assertUntouched(before, grown);
  assert.ok(install.ignoreChanges.includes('os'));
  assert.ok(install.ignoreChanges.includes('customizations'));

  const edited = await deployOvh({
    cluster: cluster({ servers: [10], workers: [{ machine: OTHER_METAL, octetIds: [40] }] })
  });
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
  const resources = await deployOvh({
    cluster: cluster({
      servers: [10],
      workers: [
        { machine: METAL, octetIds: [40] },
        { machine: OTHER_METAL, octetIds: [41] }
      ],
      retiring: [40]
    })
  });
  const node = 'cluster-worker-40';
  for (const [name, resource] of resources) {
    if (name.startsWith('cluster-worker-')) {
      assert.equal(resource.protect, !name.startsWith(node), name);
      assert.equal(resource.retainOnDelete, !name.startsWith(node), name);
    }
    assert.deepEqual(resource.beforeDelete, name === node ? ['leave-cluster'] : [], name);
    assert.deepEqual(resource.afterDelete, name === node ? ['leave-tailnet'] : [], name);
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

  const settings = (name: string, answering: string) => {
    const initializer = installK3s(both.get(`${name}-control-plane-10`)!);
    const joiningNode = grown.get(`${name}-control-plane-11`)!;
    const workerNode = grown.get(`${name}-worker-20`)!;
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
  const primary = settings('cluster', 'https://10.0.1.10:6443/ping');
  const east = settings('east', 'https://10.1.1.10:6443/ping');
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

void test('a lone server without initialize waits instead of starting a cluster', async () => {
  const registrations = await deployOvh({ cluster: cluster({ servers: [10] }) });

  assert.throws(() => installK3s(registrations.get('cluster-control-plane-10')!), { status: 42 });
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

void test('a failed firewall or tailnet setup stops bootstrap before K3s', async () => {
  const registrations = await deployOvh({ cluster: cluster({ servers: [10], initialize: 10 }) });
  const server = registrations.get('cluster-control-plane-10')!;
  assert.throws(() => installK3s(server, { fail: 'nft' }), { status: 41 });
  assert.throws(() => installK3s(server, { fail: 'tailscale-download' }), { status: 22 });
  assert.throws(() => installK3s(server, { fail: 'login' }), { status: 44 });
});

void test('an incomplete K3s download fails cloud-init on every role', async () => {
  const initial = await deployOvh({ cluster: cluster({ servers: [10], initialize: 10 }) });
  const grown = await deployOvh({
    cluster: cluster({ servers: [10, 11], workers: [{ machine: SMALL, octetIds: [20] }] })
  });
  for (const node of [
    initial.get('cluster-control-plane-10')!,
    grown.get('cluster-control-plane-11')!,
    grown.get('cluster-worker-20')!
  ]) {
    assert.throws(
      () => installK3s(node, { answering: 'https://10.0.1.10:6443/ping', fail: 'k3s-download' }),
      { status: 22 }
    );
  }
});

void test('only the initializing node starts a cluster; the rest join the first server to answer', async () => {
  const initial = await deployOvh({ cluster: cluster({ servers: [10], initialize: 10 }) });
  const grown = await deployOvh({
    cluster: cluster({ servers: [10, 11, 12], workers: [{ machine: SMALL, octetIds: [20] }] })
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

  const instance = grown.get('cluster-worker-20')!;
  assert.equal(instance.inputs.name, 'dev-cluster-worker-20');
  assert.equal(cloudConfig(instance).hostname, 'dev-cluster-worker-20');
  assert.deepEqual(grown.get('cluster-worker-20-tailnet-key')!.inputs.tags, [
    'tag:ovh',
    'tag:dev',
    'tag:worker'
  ]);
  const worker = installK3s(instance, {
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
        new FakeMachineResource(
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
            machines: [{ machine: { provider: 'fake', size: 'small' }, octetIds: [10] }]
          }
        }
      },
      providers,
      k3sToken: 'stage-token',
      environment: ENVIRONMENT,
      retirementHooks: RETIREMENT_HOOKS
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
