import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import { planCluster, type Cluster, type Hardware, type Node } from './cluster.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');

type ProviderSpec = Hardware & { resources: unknown };

export type MachineArgs<P extends ProviderSpec> = {
  node: Node<P['machine']>;
  network: P['resources'];
  renderUserData: (install: {
    privateInterface: string;
    netplan: pulumi.Input<Record<string, unknown>>;
    dependsOn?: pulumi.Resource;
    installTimeoutSeconds?: number;
  }) => pulumi.Output<string>;
  options: pulumi.CustomResourceOptions;
};

type Adapter<P extends ProviderSpec> = {
  createNetwork: (args: { name: string; network: P['network'] }) => P['resources'];
  createMachine: (args: MachineArgs<P>) => void;
};

export type Providers<P extends ProviderSpec> = {
  [K in P['network']['provider']]: Adapter<Extract<P, { network: { provider: K } }>>;
};

export function createCluster<P extends ProviderSpec>({
  stage,
  name,
  cluster,
  providers,
  k3sToken,
  environment,
  retirementHooks,
  dependsOn
}: {
  stage: string;
  name: string;
  cluster: Cluster<P>;
  providers: Providers<P>;
  k3sToken: pulumi.Input<string>;
  environment: Record<string, pulumi.Input<string> | undefined>;
  retirementHooks: pulumi.ResourceHookBinding;
  dependsOn?: pulumi.Resource;
}) {
  const nodes = planCluster({ stage, name, cluster });
  if (nodes.length === 0) return;

  const providerName: P['network']['provider'] = cluster.network.provider;
  const provider = providers[providerName];
  const network = provider.createNetwork({ name, network: cluster.network });
  const serverToken = pulumi
    .output(k3sToken)
    .apply((token) => createHmac('sha256', token).update(name).digest('hex'));
  const agentToken = serverToken.apply((token) =>
    createHmac('sha256', token).update('k3s-agent-token').digest('hex')
  );

  for (const node of nodes) {
    const server = node.role === 'control-plane';
    const options = { protect: !node.retiring, retainOnDelete: !node.retiring };
    provider.createMachine({
      node,
      network,
      // NOTE: Pulumi runs beforeDelete before it checks protect, so only a retiring node gets hooks
      options: node.retiring ? { ...options, hooks: retirementHooks } : options,
      renderUserData: (install) => {
        const registrationTailnetAuthKey = new tailscale.TailnetKey(
          `${node.name}-tailnet-key`,
          {
            reusable: false,
            expiry: 30 * 60 + (install.installTimeoutSeconds ?? 0),
            preauthorized: true,
            tags: [`tag:${node.machine.provider}`, `tag:${stage}`, `tag:${node.role}`]
          },
          {
            ...options,
            dependsOn: [dependsOn, install.dependsOn].filter((resource) => resource !== undefined)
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
            NODE_IP: node.privateIp,
            PRIVATE_IP_RANGE: cluster.network.cidr,
            PRIVATE_INTERFACE: install.privateInterface,
            PRIVATE_NETPLAN: pulumi
              .output(install.netplan)
              .apply((netplan) =>
                Buffer.from(JSON.stringify({ network: { version: 2, ...netplan } })).toString(
                  'base64'
                )
              ),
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
      }
    });
  }
}
