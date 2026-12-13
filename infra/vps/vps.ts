import * as pulumi from '@pulumi/pulumi';
import { isProduction, STAGE_NAME } from '@pandoks.com/infra/stack';
import { deleteTailscaleDevices } from '@pandoks.com/infra/tailscale';
import { secrets } from '../secrets.ts';
import { backupBucket, s3Endpoint } from '../storage.ts';
import { kubernetesOperatorOauthClient, tailscaleAcl, TAILNET_DNS_NAME } from '../tailscale.ts';
import { planCluster, type Cluster } from './cluster.ts';
import { createCluster, type Providers } from './nodes.ts';
import * as ovh from './ovh.ts';
import { removeNodeFromCluster } from './retire.ts';

type Provider = ovh.Ovh;
const PROVIDERS: Providers<Provider> = { ovh };

// NOTE: the first cluster is keyed `cluster`, so its API proxy stays <stage>-cluster for deploys
const CLUSTERS: Record<string, Cluster<Provider>> = isProduction
  ? {
      cluster: {
        network: ovh.vrack({ cidr: '10.0.0.0/16', vlan: 10, region: 'US-WEST-OR-1' }),
        pools: {
          'control-plane': {
            role: 'control-plane',
            machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), nodes: [] }]
          },
          worker: {
            role: 'worker',
            machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), nodes: [] }]
          }
        }
      }
    }
  : {
      cluster: {
        network: ovh.vrack({ cidr: '10.0.0.0/16', vlan: 11, region: 'US-EAST-VA-1' }),
        pools: {
          'control-plane': {
            role: 'control-plane',
            machines: [{ machine: ovh.vm({ flavor: 'd2-4' }), nodes: [] }]
          },
          worker: {
            role: 'worker',
            machines: [{ machine: ovh.vm({ flavor: 'd2-4' }), nodes: [] }]
          }
        }
      }
    };

// NOTE: a delete finds its hooks by name after the node has left CLUSTERS, so these always register
const retirementHooks = {
  beforeDelete: [
    new pulumi.ResourceHook('vps-node-leave-cluster', ({ name }) => {
      const clusterName = name.slice(0, name.indexOf('-'));
      const cluster = CLUSTERS[clusterName];
      return removeNodeFromCluster({
        node: `${STAGE_NAME}-${name}`,
        servers: cluster
          ? planCluster({ stage: STAGE_NAME, name: clusterName, cluster }).filter(
              ({ role }) => role === 'control-plane'
            ).length
          : 0,
        // NOTE: names the API proxy outright, so the default kubeconfig and its context stay unread
        kubectl: [
          '--kubeconfig=/dev/null',
          `--server=https://${STAGE_NAME}-${clusterName}.${TAILNET_DNS_NAME}`,
          '--token=unused'
        ]
      });
    })
  ],
  afterDelete: [
    new pulumi.ResourceHook(
      'vps-node-leave-tailnet',
      ({ name }) =>
        new Promise<void>((resolve, reject) => {
          pulumi
            .all([secrets.tailscale.OauthClientId, secrets.tailscale.OauthClientSecret])
            .apply(([clientId, clientSecret]) =>
              deleteTailscaleDevices({
                clientId,
                clientSecret,
                hostname: `${STAGE_NAME}-${name}`
              }).then(resolve, reject)
            );
        })
    )
  ]
};

for (const [name, cluster] of Object.entries(CLUSTERS)) {
  createCluster({
    stage: STAGE_NAME,
    name,
    cluster,
    providers: PROVIDERS,
    k3sToken: secrets.hetzner.K3sToken,
    environment: {
      KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID: kubernetesOperatorOauthClient?.id,
      KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET: kubernetesOperatorOauthClient?.key,
      S3_HOST: s3Endpoint,
      BACKUP_BUCKET: backupBucket.name,
      S3_ACCESS_KEY: secrets.cloudflare.BackupAccessKey,
      S3_SECRET_KEY: secrets.cloudflare.BackupSecretKey
    },
    retirementHooks,
    dependsOn: tailscaleAcl
  });
}
