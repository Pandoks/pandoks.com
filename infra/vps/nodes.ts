import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import { planCluster, type Cluster, type Node } from './cluster.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');

export type NetworkArgs<M, N> = { name: string; network: N; nodes: Node<M>[] };
export type MachineArgs<M, P> = {
  node: Node<M>;
  network: P;
  renderUserData: (privateInterface: {
    name: string;
    netplan: pulumi.Input<Record<string, unknown>>;
  }) => pulumi.Output<string>;
  options: pulumi.CustomResourceOptions;
};
export type Provider<M, N, P> = {
  createNetwork: (args: NetworkArgs<M, N>) => P;
  createMachine: (args: MachineArgs<M, P>) => void;
};

export function createCluster<
  M extends { provider: string },
  N extends { provider: string; cidr: string },
  P
>({
  stage,
  name,
  cluster,
  provider,
  k3sToken,
  environment,
  dependsOn
}: {
  stage: string;
  name: string;
  cluster: Cluster<M, N>;
  provider: Provider<M, N, P>;
  k3sToken: pulumi.Input<string>;
  environment: Record<string, pulumi.Input<string> | undefined>;
  dependsOn?: pulumi.Resource;
}) {
  const nodes = planCluster({ stage, name, cluster });
  if (nodes.length === 0) return;

  const network = provider.createNetwork({ name, network: cluster.network, nodes });
  const clusterK3sToken = pulumi
    .output(k3sToken)
    .apply((token) => createHmac('sha256', token).update(name).digest('hex'));
  const options = { protect: true };

  for (const node of nodes) {
    provider.createMachine({
      node,
      network,
      options,
      renderUserData: (privateInterface) => {
        const registrationTailnetAuthKey = new tailscale.TailnetKey(
          `${node.name}-tailnet-key`,
          {
            reusable: false,
            expiry: 1800, // 30 minutes
            preauthorized: true,
            tags: [`tag:${node.machine.provider}`, `tag:${stage}`, `tag:${node.role}`]
          },
          { ...options, dependsOn }
        );

        return pulumi
          .all({
            ...environment,
            STAGE_NAME: stage,
            CLUSTER_NAME: name,
            ROLE: node.initialize
              ? 'bootstrap'
              : node.role === 'control-plane'
                ? 'server'
                : 'worker',
            K3S_TOKEN: clusterK3sToken,
            SERVERS: node.servers.join(' '),
            NODE_IP: node.privateIp,
            PRIVATE_IP_RANGE: cluster.network.cidr,
            PRIVATE_INTERFACE: privateInterface.name,
            PRIVATE_NETPLAN: pulumi
              .output(privateInterface.netplan)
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
            KUBERNETES_TAILSCALE_HOSTNAME: `${stage}-${name}`
          })
          .apply((environment) => renderCloudInit({ config: cloudInitConfig, environment }));
      }
    });
  }
}
