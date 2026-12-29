import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import {
  planCluster,
  type Cluster,
  type Hardware,
  type NetworkProvider,
  type Node
} from './cluster.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');
const TAILNET_UNIT_CONFIG = Buffer.from(
  '[Unit]\nRequires=tailscale-online.target\nAfter=tailscale-online.target\n'
).toString('base64');

type InstallOptions = {
  dependsOn?: pulumi.Resource;
  installTimeoutSeconds?: number;
};

type TailnetInstall = InstallOptions & { privateInterface?: never; netplan?: never };

type PrivateNetworkInstall = InstallOptions & {
  privateInterface: string;
  netplan: pulumi.Input<Record<string, unknown>>;
};

export type MachineArgs<P extends Hardware> = {
  node: Node<P['machine']>;
  options: pulumi.CustomResourceOptions;
} & (
  | {
      network: undefined;
      renderUserData: (install?: TailnetInstall) => pulumi.Output<string>;
    }
  | ([NetworkProvider<P>] extends [never]
      ? never
      : {
          network: NetworkProvider<P>['resources'];
          renderUserData: (install: PrivateNetworkInstall) => pulumi.Output<string>;
        })
);

export type Providers<P extends Hardware> = {
  [K in P['machine']['provider']]: {
    createMachine: (args: MachineArgs<Extract<P, { machine: { provider: K } }>>) => void;
  };
} & {
  [K in NetworkProvider<P>['network']['provider']]: {
    createNetwork: (args: {
      name: string;
      network: NetworkProvider<P, K>['network'];
    }) => NetworkProvider<P, K>['resources'];
    createMachine: (args: {
      node: Node<NetworkProvider<P, K>['machine']>;
      network: NetworkProvider<P, K>['resources'];
      renderUserData: (install: PrivateNetworkInstall) => pulumi.Output<string>;
      options: pulumi.CustomResourceOptions;
    }) => void;
  };
};

export function createClusters<P extends Hardware>({
  stage,
  clusters,
  providers,
  k3sToken,
  environment,
  retirementHooks,
  assignmentHooks,
  dependsOn
}: {
  stage: string;
  clusters: Record<string, Cluster<P>>;
  providers: Providers<P>;
  k3sToken: pulumi.Input<string>;
  environment: Record<string, pulumi.Input<string> | undefined>;
  retirementHooks: pulumi.ResourceHookBinding;
  assignmentHooks: pulumi.ResourceHookBinding;
  dependsOn?: pulumi.Resource;
}) {
  const owners = new Map<string, string>();
  const plans = Object.entries(clusters).map(([name, cluster]) => {
    const nodes = planCluster({ stage, name, cluster });
    for (const node of nodes) {
      const { provider, physicalId } = node.machine;
      if (physicalId === undefined) continue;

      const id = `${provider}:${physicalId}`;
      const owner = owners.get(id);
      if (owner) throw new Error(`${id} is assigned to both ${owner} and ${node.name}`);
      owners.set(id, node.name);
    }
    return { name, network: cluster.network, nodes };
  });

  for (const { name, network, nodes } of plans) {
    if (nodes.length === 0) continue;

    let privateNetwork:
      | {
          provider: NetworkProvider<P>['network']['provider'];
          cidr: string;
          resources: NetworkProvider<P>['resources'];
        }
      | undefined;
    if (network !== 'tailnet') {
      const networkProvider: NetworkProvider<P>['network']['provider'] = network.provider;
      privateNetwork = {
        provider: networkProvider,
        cidr: network.cidr,
        resources: providers[networkProvider].createNetwork({ name, network })
      };
    }

    const serverToken = pulumi
      .output(k3sToken)
      .apply((token) => createHmac('sha256', token).update(name).digest('hex'));
    const agentToken = serverToken.apply((token) =>
      createHmac('sha256', token).update('k3s-agent-token').digest('hex')
    );

    // NOTE: the first VM creates its shared firewall, so active VMs must precede retiring ones
    for (const node of nodes.toSorted(
      (left, right) => Number(left.retiring) - Number(right.retiring)
    )) {
      const server = node.role === 'control-plane';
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
          { input: { name: node.name, machine: node.machine, role: node.role, network } },
          assignmentOptions
        )
      ];
      if (physicalId !== undefined) {
        assignments.push(
          new pulumi.Stash(`${provider}:${physicalId}`, { input: node.name }, assignmentOptions)
        );
      }

      const render = (
        networkConfig: Record<string, pulumi.Input<string>>,
        install: InstallOptions = {}
      ) => {
        const registrationTailnetAuthKey = new tailscale.TailnetKey(
          `${node.name}-tailnet-key`,
          {
            reusable: false,
            expiry: 30 * 60 + (install.installTimeoutSeconds ?? 0),
            preauthorized: true,
            tags: [`tag:${provider}`, `tag:${stage}`, `tag:${node.role}`]
          },
          {
            ...options,
            dependsOn: [dependsOn, ...assignments, install.dependsOn].filter(
              (resource) => resource !== undefined
            )
          }
        );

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
            ...networkConfig,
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
        dependsOn: assignments,
        hooks: node.retiring ? retirementHooks : undefined
      };

      if (!privateNetwork) {
        providers[provider].createMachine({
          node,
          network: undefined,
          options: machineOptions,
          renderUserData: (install?: TailnetInstall) =>
            render(
              {
                FLANNEL_BACKEND: 'wireguard-native',
                PRIVATE_INTERFACE: 'tailscale0',
                INTERNAL_INTERFACES: '"tailscale0"',
                PRIVATE_INPUT: '',
                NETWORK_CONFIG_PATH: `/etc/systemd/system/${server ? 'k3s' : 'k3s-agent'}.service.d/tailscale.conf`,
                NETWORK_CONFIG: TAILNET_UNIT_CONFIG,
                NETWORK_SETUP: 'systemctl daemon-reload'
              },
              install
            )
        });
      } else {
        const { provider: networkProvider, cidr, resources } = privateNetwork;
        providers[networkProvider].createMachine({
          node,
          network: resources,
          options: machineOptions,
          renderUserData: (install: PrivateNetworkInstall) =>
            render(
              {
                FLANNEL_BACKEND: 'vxlan',
                PRIVATE_INTERFACE: install.privateInterface,
                INTERNAL_INTERFACES: `"tailscale0", "${install.privateInterface}"`,
                PRIVATE_INPUT: `iifname "${install.privateInterface}" ip saddr ${cidr} accept comment "Private network"`,
                NETWORK_CONFIG_PATH: '/etc/netplan/60-private.yaml',
                NETWORK_CONFIG: pulumi
                  .output(install.netplan)
                  .apply((netplan) =>
                    Buffer.from(JSON.stringify({ network: { version: 2, ...netplan } })).toString(
                      'base64'
                    )
                  ),
                NETWORK_SETUP: 'netplan apply'
              },
              install
            )
        });
      }
    }
  }
}
