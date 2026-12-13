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

type ServerType = 'control-plane' | 'worker' | 'sandbox';

const nodeResourceNames: Record<ServerType, string> = {
  'control-plane': 'ControlPlane',
  worker: 'Worker',
  sandbox: 'Sandbox'
};

export const deleteServerFromTailnet = new pulumi.ResourceHook(
  'DeleteServerFromTailnet',
  async (serverOutput) => {
    const outputs = serverOutput.oldOutputs as {
      labels: pulumi.Unwrap<hcloud.Server['labels']>;
    };
    const tailscaleName = outputs.labels?.['tailscale'];
    if (!tailscaleName) {
      return;
    }

    const { devices = [] } = await tailscale.getDevices({
      namePrefix: tailscaleName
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

function getSandboxAgentToken(): pulumi.Output<string> {
  if (!secrets.hetzner.K3sAgentToken) {
    throw new Error('HetznerK3sAgentToken must be configured before creating sandbox servers');
  }
  return secrets.hetzner.K3sAgentToken;
}

function renderSandboxUserData({
  ipRange,
  agentToken,
  nodeIp,
  bootstrapIp
}: {
  ipRange: pulumi.Input<string>;
  agentToken: pulumi.Input<string>;
  nodeIp: pulumi.Input<string>;
  bootstrapIp: pulumi.Input<string> | undefined;
}): pulumi.Output<string> {
  return pulumi
    .all([ipRange, agentToken, nodeIp, bootstrapIp])
    .apply(([PRIVATE_IP_RANGE, K3S_AGENT_TOKEN, NODE_IP, resolvedBootstrapIp]) =>
      renderCloudInit({
        config: sandboxCloudInitConfig,
        environment: {
          PRIVATE_IP_RANGE,
          K3S_AGENT_TOKEN,
          SERVER_API: `https://${resolvedBootstrapIp}:6443`,
          NODE_IP
        }
      })
    );
}

function renderClusterUserData({
  serverType,
  serverRole,
  ipRange,
  nodeIp,
  bootstrapIp,
  tailscaleHostname,
  registrationTailnetAuthKey
}: {
  serverType: 'control-plane' | 'worker';
  serverRole: 'bootstrap' | 'server' | 'worker';
  ipRange: pulumi.Input<string>;
  nodeIp: pulumi.Input<string>;
  bootstrapIp: pulumi.Input<string> | undefined;
  tailscaleHostname: string;
  registrationTailnetAuthKey: pulumi.Input<string>;
}): pulumi.Output<string> {
  return pulumi
    .all([
      ipRange,
      secrets.hetzner.K3sToken,
      secrets.hetzner.K3sAgentToken,
      nodeIp,
      bootstrapIp,
      registrationTailnetAuthKey,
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
        resolvedBootstrapIp,
        REGISTRATION_TAILNET_AUTH_KEY,
        KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
        KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET,
        S3_HOST,
        BACKUP_BUCKET,
        S3_ACCESS_KEY,
        S3_SECRET_KEY
      ]) =>
        renderCloudInit({
          config: cloudInitConfig,
          environment: {
            STAGE_NAME,
            PRIVATE_IP_RANGE,
            // NOTE: once servers set K3S_AGENT_TOKEN, k3s authenticates all agents against it.
            K3S_TOKEN: serverType === 'worker' && K3S_AGENT_TOKEN ? K3S_AGENT_TOKEN : K3S_TOKEN,
            K3S_AGENT_TOKEN: serverType === 'control-plane' ? (K3S_AGENT_TOKEN ?? '') : '',
            SERVER_API: `https://${resolvedBootstrapIp}:6443`,
            NODE_IP,
            ROLE: serverRole,
            TAILSCALE_HOSTNAME: tailscaleHostname,
            REGISTRATION_TAILNET_AUTH_KEY,
            KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID,
            KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET,
            KUBERNETES_TAILSCALE_HOSTNAME: `${STAGE_NAME}-cluster`,
            S3_HOST,
            BACKUP_BUCKET,
            S3_ACCESS_KEY,
            S3_SECRET_KEY
          }
        })
    );
}

export function createServers(
  serverArgs: {
    type: ServerType;
    serverCount: number;
    network: { network: hcloud.Network; subnet: hcloud.NetworkSubnet };
    startingOctet: number;
    loadBalancersPerNode: number;
    loadBalancers: { loadbalancer: hcloud.LoadBalancer; network: hcloud.LoadBalancerNetwork }[];
  },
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
  if (isSandbox) {
    getSandboxAgentToken();
  }

  const servers: hcloud.Server[] = [];

  const nodeResourceName = nodeResourceNames[serverArgs.type];
  const placementGroupPrefix = serverArgs.type === 'worker' ? 'workers' : serverArgs.type;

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
            name: `${placementGroupPrefix}-${i}`,
            type: 'spread'
          });
        });

  for (let i = 0; i < serverArgs.serverCount; i++) {
    const ip = serverArgs.network.subnet.ipRange.apply(
      (ipRange) => `${ipRange.split('.').slice(0, 3).join('.')}.${serverArgs.startingOctet + i}`
    );

    let userData: pulumi.Output<string>;
    let tailscaleHostname: string | undefined;

    if (serverArgs.type === 'sandbox') {
      userData = renderSandboxUserData({
        ipRange: serverArgs.network.subnet.ipRange,
        agentToken: getSandboxAgentToken(),
        nodeIp: ip,
        bootstrapIp: bootstrap.ip
      });
    } else {
      const serverRole: 'bootstrap' | 'server' | 'worker' =
        serverArgs.type === 'control-plane' ? (i === 0 ? 'bootstrap' : 'server') : 'worker';

      if (serverRole === 'bootstrap') {
        bootstrap.ip = ip;
      }

      const registrationTailnetAuthKey = new tailscale.TailnetKey(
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

      tailscaleHostname = `${STAGE_NAME}-hetzner-${serverArgs.type}-server-${i}`;

      userData = renderClusterUserData({
        serverType: serverArgs.type,
        serverRole,
        ipRange: serverArgs.network.subnet.ipRange,
        nodeIp: ip,
        bootstrapIp: bootstrap.ip,
        tailscaleHostname,
        registrationTailnetAuthKey: registrationTailnetAuthKey.key
      });
    }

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
    if (!isSandbox) {
      bootstrap.server = bootstrap.server ?? server;
    }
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
