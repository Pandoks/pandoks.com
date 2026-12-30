import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import { planCluster, type Cluster, type Hardware, type Node } from './cluster.ts';
import { Release, type Inventory } from './state.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');

type ProviderSpec = Hardware & { resources: unknown };

type InstallOptions = {
  dependsOn?: pulumi.CustomResource;
  installTimeoutSeconds?: number;
};

type PartialInstall = {
  resources: Set<string>;
  release: (install?: InstallOptions) => pulumi.CustomResource;
};

export type MachineArgs<P extends ProviderSpec> = {
  partial?: PartialInstall;
  node: Node<P['machine']>;
  network: P['resources'];
  renderUserData: (
    install: InstallOptions & {
      privateInterface: string;
      netplan: pulumi.Input<Record<string, unknown>>;
    }
  ) => pulumi.Output<string>;
  options: pulumi.CustomResourceOptions;
};

type Adapter<P extends ProviderSpec> = {
  createNetwork: (args: { name: string; network: P['network'] }) => P['resources'];
  createMachine: (args: MachineArgs<P>) => pulumi.CustomResource;
};

export type Providers<P extends ProviderSpec> = {
  [K in P['network']['provider']]: Adapter<Extract<P, { network: { provider: K } }>>;
};

export function createClusters<P extends ProviderSpec>({
  stage,
  clusters,
  inventory,
  providers,
  k3sToken,
  environment,
  retirementHooks,
  assignmentHooks,
  dependsOn
}: {
  stage: string;
  clusters: Record<string, Cluster<P>>;
  inventory: Inventory<P['machine']>;
  providers: Providers<P>;
  k3sToken: pulumi.Input<string>;
  environment: Record<string, pulumi.Input<string> | undefined>;
  retirementHooks: pulumi.ResourceHookBinding;
  assignmentHooks: pulumi.ResourceHookBinding;
  dependsOn?: pulumi.Resource;
}) {
  const owners = new Map<string, string>();
  const names = new Set([...Object.keys(clusters), ...inventory.clusters.keys()]);
  const plans = [...names].map((name) => {
    const previous = inventory.clusters.get(name) ?? [];
    const cluster = clusters[name] ?? { network: previous[0].network, pools: {} };
    const nodes = planCluster<P>({ stage, name, cluster, previous });
    for (const node of [...previous, ...nodes]) {
      const { provider, physicalId } = node.machine;
      if (physicalId === undefined) continue;

      const id = `${provider}:${physicalId}`;
      const owner = owners.get(id);
      if (owner && owner !== node.name) {
        throw new Error(`${id} is assigned to both ${owner} and ${node.name}`);
      }
      owners.set(id, node.name);
    }
    return { name, network: cluster.network, nodes };
  });

  const pendingRetirements: string[] = [];
  for (const { name, network, nodes } of plans) {
    if (nodes.length === 0) continue;

    const providerName: P['network']['provider'] = network.provider;
    const provider = providers[providerName];
    const resources = provider.createNetwork({ name, network });
    const serverToken = pulumi
      .output(k3sToken)
      .apply((token) => createHmac('sha256', token).update(name).digest('hex'));
    const agentToken = serverToken.apply((token) =>
      createHmac('sha256', token).update('k3s-agent-token').digest('hex')
    );

    const additions: pulumi.CustomResource[] = [];
    let bootstrap: pulumi.CustomResource | undefined;
    for (const node of nodes.toSorted(
      (left, right) =>
        Number(right.initialize) - Number(left.initialize) ||
        Number(left.retiring) - Number(right.retiring)
    )) {
      const server = node.role === 'control-plane';
      const release = node.retiring ? new Release(node.name, additions) : undefined;
      if (release) pendingRetirements.push(node.name);
      const options = {
        protect: !node.retiring,
        retainOnDelete: !node.retiring,
        hooks: node.retiring ? { beforeCreate: retirementHooks.beforeCreate } : undefined
      };
      const { provider: machineProvider, physicalId } = node.machine;
      const assignmentOptions = {
        protect: false,
        retainOnDelete: false,
        hooks: { ...assignmentHooks, ...options.hooks }
      };
      const assignments = [
        new pulumi.Stash(
          `${name}-${node.number}`,
          { input: { name: node.name, machine: node.machine, role: node.role, network } },
          { ...assignmentOptions, deletedWith: release }
        )
      ];
      if (
        physicalId !== undefined &&
        (!release || inventory.resources.has(`${machineProvider}:${physicalId}`))
      ) {
        assignments.push(
          new pulumi.Stash(
            `${machineProvider}:${physicalId}`,
            { input: node.name },
            { ...assignmentOptions, dependsOn: assignments[0] }
          )
        );
      }

      const keyName = `${node.name}-tailnet-key`;
      const retryKey =
        !node.retiring && inventory.resources.has(keyName) && !inventory.resources.has(node.name);
      const createKey = (install: InstallOptions = {}) =>
        new tailscale.TailnetKey(
          keyName,
          {
            reusable: false,
            recreateIfInvalid: retryKey ? 'always' : undefined,
            expiry: 30 * 60 + (install.installTimeoutSeconds ?? 0),
            preauthorized: true,
            tags: [`tag:${machineProvider}`, `tag:${stage}`, `tag:${node.role}`]
          },
          {
            ...(retryKey ? { protect: false, retainOnDelete: false } : options),
            dependsOn: [dependsOn, ...assignments, bootstrap, install.dependsOn].filter(
              (resource) => resource !== undefined
            )
          }
        );

      const partial =
        release && !inventory.resources.has(node.name)
          ? {
              resources: inventory.resources,
              release: (install?: InstallOptions) =>
                inventory.resources.has(keyName)
                  ? createKey(install)
                  : (install?.dependsOn ?? assignments[0])
            }
          : undefined;

      // NOTE: Pulumi runs beforeDelete before it checks protect, so only a retiring node gets hooks
      const machineOptions = {
        ...options,
        dependsOn: bootstrap ? [...assignments, bootstrap] : assignments,
        hooks: node.retiring ? retirementHooks : undefined
      };

      const machine = provider.createMachine({
        partial,
        node,
        network: resources,
        options: machineOptions,
        renderUserData: (install) =>
          pulumi
            .all({
              STAGE_NAME: stage,
              CLUSTER_NAME: name,
              ROLE: node.initialize ? 'bootstrap' : server ? 'server' : 'worker',
              K3S_TOKEN: server ? serverToken : agentToken,
              K3S_AGENT_TOKEN: server ? agentToken : '',
              S3_HOST: server ? environment.S3_HOST : '',
              BACKUP_BUCKET: server ? environment.BACKUP_BUCKET : '',
              S3_ACCESS_KEY: server ? environment.S3_ACCESS_KEY : '',
              S3_SECRET_KEY: server ? environment.S3_SECRET_KEY : '',
              SERVERS: node.servers.join(' '),
              NODE_IP: node.privateIp,
              PRIVATE_IP_RANGE: network.cidr,
              PRIVATE_INTERFACE: install.privateInterface,
              PRIVATE_NETPLAN: pulumi
                .output(install.netplan)
                .apply((netplan) =>
                  Buffer.from(JSON.stringify({ network: { version: 2, ...netplan } })).toString(
                    'base64'
                  )
                ),
              K3S_NODE_ARGS: [
                ...Object.entries(node.labels).map(
                  ([key, value]) => `--node-label=${key}=${value}`
                ),
                ...node.taints.map((taint) => `--node-taint=${taint}`)
              ].join(' '),
              TAILSCALE_HOSTNAME: node.hostname,
              REGISTRATION_TAILNET_AUTH_KEY: createKey(install).key,
              EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID: node.initialize
                ? environment.EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID
                : '',
              EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY: node.initialize
                ? environment.EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY
                : '',
              KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID: node.initialize
                ? environment.KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID
                : '',
              KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET: node.initialize
                ? environment.KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET
                : '',
              KUBERNETES_TAILSCALE_HOSTNAME: `${stage}-${name}`
            })
            .apply((environment) => renderCloudInit({ config: cloudInitConfig, environment }))
      });
      if (!node.retiring && !inventory.resources.has(node.name)) additions.push(machine);
      if (node.initialize) bootstrap = machine;
      release?.confirm(machine);
    }
  }
  return pendingRetirements;
}
