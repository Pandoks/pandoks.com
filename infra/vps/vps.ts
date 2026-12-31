import * as pulumi from '@pulumi/pulumi';
import { isProduction, STAGE_NAME } from '@pandoks.com/infra/stack';
import { externalSecretsAccessKey } from '../kubernetes.ts';
import { secrets } from '../secrets.ts';
import { backupBucket, s3Endpoint } from '../storage.ts';
import { kubernetesOperatorOauthClient, tailscaleAcl, TAILNET_DNS_NAME } from '../tailscale.ts';
import type { Cluster } from './cluster.ts';
import * as digitalocean from './digitalocean.ts';
import * as ec2 from './ec2.ts';
import * as hetzner from './hetzner.ts';
import { createClusters, type Providers } from './nodes.ts';
import * as ovh from './ovh.ts';
import { retireNode } from './retire.ts';
import { readInventory } from './state.ts';

type Provider = ovh.Ovh | hetzner.Hetzner | ec2.Ec2 | digitalocean.DigitalOcean;
const PROVIDERS: Providers<Provider> = { ovh, hetzner, ec2, digitalocean };

const PRIMARY_SITE = isProduction
  ? ovh.vrack({ cidr: '10.64.0.0/16', vlan: 10, region: 'US-WEST-OR-1' })
  : ovh.vrack({ cidr: '10.80.0.0/16', vlan: 11, region: 'US-EAST-VA-1' });

// NOTE: the first cluster is keyed `cluster`, so its API proxy stays <stage>-cluster for deploys
const CLUSTERS: Record<string, Cluster<Provider>> = isProduction
  ? {
      cluster: {
        network: { cidr: '10.64.0.0/12' },
        pools: {
          'control-plane': {
            role: 'control-plane',
            // NOTE: 3 servers tolerate 1 failure and 5 tolerate 2, regardless of worker count
            machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), site: PRIMARY_SITE, count: 0 }]
          },
          worker: {
            role: 'worker',
            machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), site: PRIMARY_SITE, count: 0 }]
          }
        }
      }
    }
  : {
      cluster: {
        network: { cidr: '10.80.0.0/12' },
        pools: {
          'control-plane': {
            role: 'control-plane',
            machines: [{ machine: ovh.vm({ flavor: 'd2-4' }), site: PRIMARY_SITE, count: 0 }]
          },
          worker: {
            role: 'worker',
            machines: [{ machine: ovh.vm({ flavor: 'd2-4' }), site: PRIMARY_SITE, count: 0 }]
          }
        }
      }
    };

const inventory = await readInventory<Provider['machine']>();

// NOTE: a delete finds its hooks by name after the node has left CLUSTERS, so these always register
const retirementHooks = {
  beforeCreate: [
    new pulumi.ResourceHook('vps-node-refuse-create', ({ name }) => {
      throw new Error(`Cannot create or replace retiring node ${name}`);
    })
  ],
  beforeDelete: [
    new pulumi.ResourceHook('vps-node-leave-cluster', ({ name }) =>
      retireNode({
        stage: STAGE_NAME,
        name,
        inventory,
        clusters: CLUSTERS,
        tailnet: TAILNET_DNS_NAME,
        clientId: secrets.tailscale.OauthClientId,
        clientSecret: secrets.tailscale.OauthClientSecret
      })
    )
  ]
};

const assignmentHooks = {
  beforeUpdate: [
    new pulumi.ResourceHook(
      'vps-node-refuse-reassign',
      ({ name }) => {
        throw new Error(`Cannot reassign ${name} until its node has been removed`);
      },
      { onDryRun: true }
    )
  ]
};

const pendingRetirements = createClusters({
  inventory,
  stage: STAGE_NAME,
  tailnet: TAILNET_DNS_NAME,
  clusters: CLUSTERS,
  providers: PROVIDERS,
  k3sToken: secrets.k8s.K3sToken,
  environment: {
    EXTERNAL_SECRETS_AWS_ACCESS_KEY_ID: externalSecretsAccessKey.id,
    EXTERNAL_SECRETS_AWS_SECRET_ACCESS_KEY: externalSecretsAccessKey.secret,
    KUBERNETES_TAILSCALE_OAUTH_CLIENT_ID: kubernetesOperatorOauthClient?.id,
    KUBERNETES_TAILSCALE_OAUTH_CLIENT_SECRET: kubernetesOperatorOauthClient?.key,
    S3_HOST: s3Endpoint,
    BACKUP_BUCKET: backupBucket.name,
    S3_ACCESS_KEY: secrets.cloudflare.BackupAccessKey,
    S3_SECRET_KEY: secrets.cloudflare.BackupSecretKey
  },
  retirementHooks,
  assignmentHooks,
  dependsOn: tailscaleAcl
});

export const outputs = { VpsPendingRetirements: pendingRetirements };
