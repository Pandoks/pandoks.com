import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import {
  getRange,
  planCluster,
  type Cluster,
  type Hardware,
  type NetworkProvider,
  type Node
} from './cluster.ts';
import { approveRoute, configureRouting } from './routing.ts';
import { Release, type Inventory } from './state.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');

type InstallOptions = {
  dependsOn?: pulumi.CustomResource;
  installTimeoutSeconds?: number;
  setup?: string;
  gateway?: pulumi.Input<string>;
};

type PartialInstall = {
  resources: Set<string>;
  release: (install?: InstallOptions) => pulumi.CustomResource;
};

type AutomaticInstall = InstallOptions & { privateInterface?: never; netplan?: never };

type PrivateNetworkInstall = InstallOptions & {
  privateInterface: string;
  netplan: pulumi.Input<Record<string, unknown>>;
};

export type MachineArgs<P extends Hardware> = {
  partial?: PartialInstall;
  node: Node<P['machine'], P['site']>;
  options: pulumi.CustomResourceOptions;
} & (
  | {
      network: undefined;
      renderUserData: (install?: AutomaticInstall) => pulumi.Output<string>;
    }
  | ([NetworkProvider<P>] extends [never]
      ? never
      : {
          network: NetworkProvider<P>['resources'];
          renderUserData: (install: PrivateNetworkInstall) => pulumi.Output<string>;
        })
);

type MachineResult =
  pulumi.CustomResource | { machine: pulumi.CustomResource; privateIp: pulumi.Input<string> };

export type Providers<P extends Hardware> = {
  [K in P['machine']['provider']]: {
    createMachine: (args: MachineArgs<Extract<P, { machine: { provider: K } }>>) => MachineResult;
  };
} & {
  [K in NetworkProvider<P>['network']['provider']]: {
    createNetwork: (args: {
      name: string;
      network: NetworkProvider<P, K>['network'];
    }) => NetworkProvider<P, K>['resources'];
    createMachine: (args: {
      partial?: PartialInstall;
      node: Node<NetworkProvider<P, K>['machine'], NetworkProvider<P, K>['site']>;
      network: NetworkProvider<P, K>['resources'];
      renderUserData: (install: PrivateNetworkInstall) => pulumi.Output<string>;
      options: pulumi.CustomResourceOptions;
    }) => MachineResult;
  };
};

export function createClusters<P extends Hardware>({
  stage,
  tailnet,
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
  tailnet: string;
  clusters: Record<string, Cluster<P>>;
  inventory: Inventory<P['machine']>;
  providers: Providers<P>;
  k3sToken: pulumi.Input<string>;
  environment: Record<string, pulumi.Input<string> | undefined>;
  retirementHooks: pulumi.ResourceHookBinding;
  assignmentHooks: pulumi.ResourceHookBinding;
  dependsOn?: pulumi.Resource;
}) {
  const ranges = new Map<string, ReturnType<typeof getRange>>();
  const owners = new Map<string, string>();
  const names = new Set([...Object.keys(clusters), ...inventory.clusters.keys()]);
  const plans = [...names].map((name) => {
    const previous = inventory.clusters.get(name) ?? [];
    const cluster = clusters[name] ?? ({ network: previous[0].network, pools: {} } as Cluster<P>);
    const nodes = planCluster<P>({ stage, name, cluster, previous });
    if (
      cluster.network !== 'tailnet' &&
      !cluster.network.provider &&
      (nodes.length || previous.length)
    ) {
      const range = getRange(cluster.network.cidr);
      for (const [other, { start, end }] of ranges) {
        if (range.start <= end && range.end >= start) {
          throw new Error(`Cluster networks overlap for ${other} and ${name}`);
        }
      }
      ranges.set(name, range);
    }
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

    const networks = new Map<string, NetworkProvider<P>['resources']>();
    const serverToken = pulumi
      .output(k3sToken)
      .apply((token) => createHmac('sha256', token).update(name).digest('hex'));
    const agentToken = serverToken.apply((token) =>
      createHmac('sha256', token).update('k3s-agent-token').digest('hex')
    );

    const additions: pulumi.CustomResource[] = [];
    let bootstrap: pulumi.CustomResource | undefined;
    // NOTE: the first VM creates its shared firewall, so active VMs must precede retiring ones
    for (const node of nodes.toSorted(
      (left, right) =>
        Number(right.initialize) - Number(left.initialize) ||
        Number(left.retiring) - Number(right.retiring)
    )) {
      const site = node.site;
      const server = node.role === 'control-plane';
      const release = node.retiring ? new Release(node.name, additions) : undefined;
      if (release) pendingRetirements.push(node.name);
      const options = {
        protect: !node.retiring,
        retainOnDelete: !node.retiring,
        hooks: node.retiring ? { beforeCreate: retirementHooks.beforeCreate } : undefined
      };
      const provider: P['machine']['provider'] = node.machine.provider;
      const { physicalId } = node.machine;
      const assignmentOptions = {
        protect: false,
        retainOnDelete: false,
        hooks: { ...assignmentHooks, ...options.hooks }
      };
      const assignments = [
        new pulumi.Stash(
          `${name}-${node.number}`,
          { input: { name: node.name, machine: node.machine, role: node.role, network, site } },
          { ...assignmentOptions, deletedWith: release }
        )
      ];
      if (
        physicalId !== undefined &&
        (!release || inventory.resources.has(`${provider}:${physicalId}`))
      ) {
        assignments.push(
          new pulumi.Stash(
            `${provider}:${physicalId}`,
            { input: node.name },
            { ...assignmentOptions, dependsOn: assignments[0] }
          )
        );
      }

      const tags = [`tag:${provider}`, `tag:${stage}`, `tag:${node.role}`];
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
            tags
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
      const renderUserData = (install: AutomaticInstall | PrivateNetworkInstall = {}) => {
        const registrationTailnetAuthKey = createKey(install);
        return pulumi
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
            NODE_IP: node.privateIp ?? '',
            TOKEN_USER: server ? 'server' : 'node',
            ...configureRouting({ network, site, server, install }),
            K3S_NODE_ARGS: [
              ...Object.entries(node.labels).map(([key, value]) => `--node-label=${key}=${value}`),
              ...node.taints.map((taint) => `--node-taint=${taint}`)
            ].join(' '),
            TAILSCALE_HOSTNAME: node.hostname,
            REGISTRATION_TAILNET_AUTH_KEY: registrationTailnetAuthKey.key,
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
          .apply((environment) => renderCloudInit({ config: cloudInitConfig, environment }));
      };

      // NOTE: Pulumi runs beforeDelete before it checks protect, so only a retiring node gets hooks
      const machineOptions = {
        ...options,
        dependsOn: bootstrap ? [...assignments, bootstrap] : assignments,
        hooks: node.retiring ? retirementHooks : undefined
      };

      const local = site ?? (network !== 'tailnet' && network.provider ? network : undefined);
      const networkProvider: NetworkProvider<P>['network']['provider'] = provider;
      const args = { partial, node, options: machineOptions, renderUserData };
      let resource: MachineResult;
      if (local && 'createNetwork' in providers[networkProvider]) {
        let resources = networks.get(local.cidr);
        if (resources === undefined) {
          resources = providers[networkProvider].createNetwork({
            name: site ? `${name}-${site.cidr.split('/')[0]}` : name,
            network: local
          });
          networks.set(local.cidr, resources);
        }
        resource = providers[networkProvider].createMachine({ ...args, network: resources });
      } else {
        resource = providers[provider].createMachine({ ...args, network: undefined });
      }
      const machine = 'machine' in resource ? resource.machine : resource;
      if (site && !node.retiring) {
        if (!('privateIp' in resource)) throw new Error(`Missing private IP for ${node.name}`);
        const route = `${node.name}-tailnet-route`;
        const existing = inventory.resources.has(route);
        const approval = approveRoute({
          name: route,
          hostname: node.hostname,
          tailnet,
          tags,
          machine,
          privateIp: resource.privateIp,
          site,
          hooks: assignmentHooks
        });
        if (!existing) additions.push(approval);
      } else if (!node.retiring && !inventory.resources.has(node.name)) additions.push(machine);
      if (node.initialize) bootstrap = machine;
      release?.confirm(machine);
    }
  }
  return pendingRetirements;
}
