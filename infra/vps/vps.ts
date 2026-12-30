import { isProduction, STAGE_NAME } from '@pandoks.com/infra/stack';
import { externalSecretsAccessKey } from '../kubernetes.ts';
import { secrets } from '../secrets.ts';
import { backupBucket, s3Endpoint } from '../storage.ts';
import { kubernetesOperatorOauthClient, tailscaleAcl } from '../tailscale.ts';
import type { Cluster } from './cluster.ts';
import { createClusters, type Providers } from './nodes.ts';
import * as ovh from './ovh.ts';
import { readInventory } from './state.ts';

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
            // NOTE: 3 servers tolerate 1 failure and 5 tolerate 2, regardless of worker count
            machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), count: 0 }]
          },
          worker: {
            role: 'worker',
            machines: [{ machine: ovh.vm({ flavor: 'b2-7' }), count: 0 }]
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
            machines: [{ machine: ovh.vm({ flavor: 'd2-4' }), count: 0 }]
          },
          worker: {
            role: 'worker',
            machines: [{ machine: ovh.vm({ flavor: 'd2-4' }), count: 0 }]
          }
        }
      }
    };

createClusters({
  inventory: await readInventory<Provider['machine']>(),
  stage: STAGE_NAME,
  clusters: CLUSTERS,
  providers: PROVIDERS,
  k3sToken: secrets.hetzner.K3sToken,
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
  dependsOn: tailscaleAcl
});
