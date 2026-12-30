import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import { planCluster, type Cluster, type Hardware, type Node } from './cluster.ts';
import type { Inventory } from './state.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');

type ProviderSpec = Hardware & { resources: unknown };

export type MachineArgs<P extends ProviderSpec> = {
  node: Node<P['machine']>;
  network: P['resources'];
  renderUserData: (install: {
    privateInterface: string;
    netplan: pulumi.Input<Record<string, unknown>>;
  }) => pulumi.Output<string>;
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
  dependsOn
}: {
  stage: string;
  clusters: Record<string, Cluster<P>>;
  inventory: Inventory<P['machine']>;
  providers: Providers<P>;
  k3sToken: pulumi.Input<string>;
  environment: Record<string, pulumi.Input<string> | undefined>;
  dependsOn?: pulumi.Resource;
}) {
  const names = new Set([...Object.keys(clusters), ...inventory.clusters.keys()]);
  const plans = [...names].map((name) => {
    const previous = inventory.clusters.get(name) ?? [];
    const cluster = clusters[name];
    if (!cluster) throw new Error(`Cannot remove protected cluster ${name}`);
    const nodes = planCluster<P>({ stage, name, cluster, previous });
    return { name, network: cluster.network, nodes };
  });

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
    const options = { protect: true };

    let bootstrap: pulumi.CustomResource | undefined;
    for (const node of nodes.toSorted(
      (left, right) => Number(right.initialize) - Number(left.initialize)
    )) {
      const assignment = new pulumi.Stash(
        `${name}-${node.number}`,
        { input: { name: node.name, machine: node.machine, role: node.role, network } },
        options
      );
      const server = node.role === 'control-plane';
      const keyName = `${node.name}-tailnet-key`;
      const retryKey = inventory.resources.has(keyName) && !inventory.resources.has(node.name);
      const registrationTailnetAuthKey = new tailscale.TailnetKey(
        keyName,
        {
          reusable: false,
          recreateIfInvalid: retryKey ? 'always' : undefined,
          expiry: 30 * 60,
          preauthorized: true,
          tags: [`tag:${node.machine.provider}`, `tag:${stage}`, `tag:${node.role}`]
        },
        {
          protect: !retryKey,
          dependsOn: [dependsOn, assignment, bootstrap].filter((resource) => resource !== undefined)
        }
      );

      const machine = provider.createMachine({
        node,
        network: resources,
        options: { ...options, dependsOn: bootstrap ? [assignment, bootstrap] : [assignment] },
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
            .apply((environment) => renderCloudInit({ config: cloudInitConfig, environment }))
      });
      if (node.initialize) bootstrap = machine;
    }
  }
}
