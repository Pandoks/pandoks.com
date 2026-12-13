import { createHmac } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as hcloud from '@pulumi/hcloud';
import * as tailscale from '@pulumi/tailscale';
import { renderCloudInit } from '@pandoks.com/infra/cloud-init';
import { isProduction, STAGE_NAME } from '@pandoks.com/infra/stack';
import { deleteTailscaleDevices } from '@pandoks.com/infra/tailscale';
import { kubernetesOperatorOauthClient, tailscaleAcl } from '../tailscale.ts';
import { secrets } from '../secrets.ts';
import { backupBucket, s3Endpoint } from '../storage.ts';

const cloudInitConfig = readFileSync(join(import.meta.dirname, 'cloud-config.yaml'), 'utf8');
const sandboxCloudInitConfig = readFileSync(
  join(import.meta.dirname, 'cloud-config-sandbox.yaml'),
  'utf8'
);

const k3sAgentToken = secrets.hetzner.K3sToken.apply((token) =>
  createHmac('sha256', token).update('k3s-agent-token').digest('hex')
);

export const deleteServerFromTailnet = new pulumi.ResourceHook(
  'DeleteServerFromTailnet',
  async (serverOutput) => {
    const outputs = serverOutput.oldOutputs as {
      labels: pulumi.Unwrap<hcloud.Server['labels']>;
    };
    const serverLabels = outputs.labels ?? {};

    const { devices = [] } = await tailscale.getDevices({
      namePrefix: `${serverLabels['tailscale'] ?? ''}`
    });
    const serverHetznerDevices = devices.filter(
      (device) => device.tags.includes('tag:hetzner') && device.tags.includes(`tag:${STAGE_NAME}`)
    );
    if (serverHetznerDevices.length > 0) {
      deleteTailscaleDevices({
        clientId: secrets.tailscale.OauthClientId,
        clientSecret: secrets.tailscale.OauthClientSecret,
        devices: serverHetznerDevices
      });
    }
  }
);

export function createServers(
  serverArgs: {
    serverCount: number;
    network: { network: hcloud.Network; subnet: hcloud.NetworkSubnet };
    sandboxIpRange: string;
    loadBalancersPerNode: number;
    loadBalancers: { loadbalancer: hcloud.LoadBalancer; network: hcloud.LoadBalancerNetwork }[];
  } & ({ type: 'control-plane' | 'worker'; startingOctet: number } | { type: 'sandbox' }),
  hcloudServerArgs: {
    type: string;
    image: string;
    location: string;
    firewalls: hcloud.Firewall[];
  },
  bootstrap: { ip: pulumi.Input<string> | undefined; server: hcloud.Server | undefined }
): hcloud.Server[] {
  if (serverArgs.serverCount < 1) {
    return [];
  } else if (serverArgs.type === 'control-plane' && serverArgs.serverCount > 10) {
    throw new Error(
      `You can only have 10 control plane nodes. Please reduce the number of control plane nodes. Currently: ${serverArgs.serverCount}`
    );
  }

  const isSandbox = serverArgs.type === 'sandbox';
  const [sandboxBaseIp, sandboxPrefix] = serverArgs.sandboxIpRange.split('/');
  const sandboxOctets = sandboxBaseIp.split('.');
  const sandboxSubnetPrefix = sandboxOctets.slice(0, 3).join('.');
  const sandboxStartOctet = Number(sandboxOctets[3]);
  const sandboxCapacity = 2 ** (32 - Number(sandboxPrefix));
  if (isSandbox && serverArgs.serverCount > sandboxCapacity) {
    throw new Error(
      `You can only have ${sandboxCapacity} sandbox nodes in ${serverArgs.sandboxIpRange}. Currently: ${serverArgs.serverCount}`
    );
  }

  const servers: hcloud.Server[] = [];

  const nodeResourceName = {
    'control-plane': 'ControlPlane',
    worker: 'Worker',
    sandbox: 'Sandbox'
  }[serverArgs.type];

  const placementGroups =
    serverArgs.type === 'control-plane'
      ? [
          new hcloud.PlacementGroup('HetznerControlPlanePlacementGroup', {
            name: 'control-plane',
            type: 'spread'
          })
        ]
      : Array.from({ length: Math.ceil(serverArgs.serverCount / 10) }).map((_, i) => {
          return new hcloud.PlacementGroup(`Hetzner${nodeResourceName}PlacementGroup${i}`, {
            name: `${serverArgs.type === 'worker' ? 'workers' : serverArgs.type}-${i}`,
            type: 'spread'
          });
        });

  for (let i = 0; i < serverArgs.serverCount; i++) {
    const serverRole: 'bootstrap' | 'server' | 'worker' =
      serverArgs.type === 'control-plane' ? (i === 0 ? 'bootstrap' : 'server') : 'worker';

    const ip = isSandbox
      ? `${sandboxSubnetPrefix}.${sandboxStartOctet + i}`
      : serverArgs.network.subnet.ipRange.apply(
          (ipRange) => `${ipRange.split('.').slice(0, 3).join('.')}.${serverArgs.startingOctet + i}`
        );
    const clusterTailscaleHostname = `${STAGE_NAME}-cluster`;
    if (serverRole === 'bootstrap') {
      bootstrap.ip = ip;
    }

    const registrationTailnetAuthKey = isSandbox
      ? undefined
      : new tailscale.TailnetKey(
          `Hetzner${nodeResourceName}Server${i}TailnetRegistrationAuthKey`,
          {
            description: `hcloud ${serverArgs.type} ${i} node reg`,
            reusable: false,
            expiry: 1800, // 30 minutes
            preauthorized: true,
            tags: ['tag:hetzner', `tag:${STAGE_NAME}`, `tag:${serverArgs.type}`]
          },
          { dependsOn: tailscaleAcl }
        );

    const tailscaleHostname = isSandbox
      ? undefined
      : `${STAGE_NAME}-hetzner-${serverArgs.type}-server-${i}`;

    const userData = pulumi
      .all([
        serverArgs.network.subnet.ipRange,
        serverRole === 'worker' ? undefined : secrets.hetzner.K3sToken,
        k3sAgentToken,
        ip,
        bootstrap.ip,
        registrationTailnetAuthKey?.key,
        kubernetesOperatorOauthClient?.id,
        kubernetesOperatorOauthClient?.key,
        s3Endpoint,
        backupBucket.name,
        secrets.cloudflare.BackupAccessKey,
        secrets.cloudflare.BackupSecretKey
      ])
      .apply(
        ([
          PRIVATE_IP_RANGE,
          K3S_TOKEN,
          K3S_AGENT_TOKEN,
          NODE_IP,
          bootstrapIp,
          REGISTRATION_TAILNET_AUTH_KEY,
          KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
          KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET,
          S3_HOST,
          BACKUP_BUCKET,
          S3_ACCESS_KEY,
          S3_SECRET_KEY
        ]) => {
          const environments = {
            STAGE_NAME,
            PRIVATE_IP_RANGE,
            SANDBOX_IP_RANGE: serverArgs.sandboxIpRange,
            K3S_TOKEN,
            K3S_AGENT_TOKEN,
            SERVER_API: `https://${bootstrapIp}:6443`,
            NODE_IP,
            ROLE: serverRole,
            TAILSCALE_HOSTNAME: tailscaleHostname,
            REGISTRATION_TAILNET_AUTH_KEY,
            KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
            KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET,
            KUBERNETES_TAILSCALE_HOSTNAME: clusterTailscaleHostname,
            S3_HOST,
            BACKUP_BUCKET,
            S3_ACCESS_KEY,
            S3_SECRET_KEY
          };
          return renderCloudInit({
            config: isSandbox ? sandboxCloudInitConfig : cloudInitConfig,
            environment: environments
          });
        }
      );

    const dependencies = [bootstrap.server, servers.at(-1)].filter(
      (resource) => resource !== undefined
    );

    const server = new hcloud.Server(
      `Hetzner${nodeResourceName}Server${i}`,
      {
        name: `${STAGE_NAME}-${serverArgs.type}-server-${i}`,
        serverType: hcloudServerArgs.type,
        image: hcloudServerArgs.image,
        location: hcloudServerArgs.location,
        placementGroupId: placementGroups[Math.floor(i / 10)].id.apply((id) => parseInt(id)),
        deleteProtection: isProduction,
        rebuildProtection: isProduction,
        firewallIds: hcloudServerArgs.firewalls.map((firewall) =>
          firewall.id.apply((id) => parseInt(id))
        ),
        networks: [{ networkId: serverArgs.network.network.id.apply((id) => parseInt(id)), ip }],
        publicNets: [{ ipv4Enabled: true, ipv6Enabled: true }],
        shutdownBeforeDeletion: true,
        ...(tailscaleHostname ? { labels: { tailscale: tailscaleHostname } } : {}),
        userData
      },
      {
        dependsOn: dependencies,
        ignoreChanges: isProduction ? ['userData'] : [],
        protect: isProduction,
        ...(isSandbox ? {} : { hooks: { afterDelete: [deleteServerFromTailnet] } })
      }
    );
    bootstrap.server = bootstrap.server ?? server;
    servers.push(server);
  }

  for (const [index, server] of servers.entries()) {
    const groupIndex = Math.floor(index / 25);
    for (let j = 0; j < serverArgs.loadBalancersPerNode; j++) {
      const loadBalancerIndex = groupIndex * serverArgs.loadBalancersPerNode + j;
      const { loadbalancer, network } = serverArgs.loadBalancers[loadBalancerIndex];
      new hcloud.LoadBalancerTarget(
        `HetznerK3s${nodeResourceName}LoadBalancer${loadBalancerIndex}Target${index}`,
        {
          loadBalancerId: loadbalancer.id.apply((id) => parseInt(id)),
          type: 'server',
          serverId: server.id.apply((id) => parseInt(id)),
          usePrivateIp: true
        },
        { dependsOn: [network] }
      );
    }
  }

  return servers;
}
