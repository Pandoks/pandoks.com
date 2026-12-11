import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as cloudflare from '@pulumi/cloudflare';
import { createWorker } from '@pandoks.com/infra/cloudflare';
import { isProduction, STAGE_NAME } from '@pandoks.com/infra/stack';
import {
  MOBILE_UPDATES_ASSETS_DOMAIN,
  MOBILE_UPDATES_DOMAIN,
  cloudflareAccountId,
  cloudflareZoneId
} from './dns.ts';

const mobileUpdatesDirectory = join(import.meta.dirname, '../apps/mobile-updates');
const wranglerConfig = JSON.parse(
  readFileSync(join(mobileUpdatesDirectory, 'wrangler.json'), 'utf8')
) as { main: string; compatibility_date: string };

export const mobileUpdatesBucket = new cloudflare.R2Bucket('MobileUpdatesBucket', {
  name: `${STAGE_NAME}-mobile-updates`,
  accountId: cloudflareAccountId,
  jurisdiction: 'default',
  location: 'wnam',
  storageClass: 'Standard'
});

new cloudflare.R2CustomDomain('MobileUpdatesBucketDomain', {
  accountId: cloudflareAccountId,
  bucketName: mobileUpdatesBucket.name,
  domain: MOBILE_UPDATES_ASSETS_DOMAIN,
  zoneId: cloudflareZoneId,
  enabled: true
});

if (isProduction) {
  // NOTE: a zone has one cache ruleset and every stack shares this zone, so production's caches non-prod files too
  new cloudflare.Ruleset('MobileUpdatesAssetsCacheRuleset', {
    zoneId: cloudflareZoneId,
    kind: 'zone',
    phase: 'http_request_cache_settings',
    name: 'default',
    rules: [
      {
        description: 'Cache mobile update files, which never change, at the edge',
        action: 'set_cache_settings',
        actionParameters: {
          cache: true,
          edgeTtl: {
            mode: 'respect_origin',
            statusCodeTtls: [
              { statusCodeRange: { to: 299 }, value: 31536000 },
              { statusCodeRange: { from: 400 }, value: -1 }
            ]
          }
        },
        expression:
          'http.host eq "mobile-updates-assets.pandoks.com" or starts_with(http.host, "mobile-updates-assets-")',
        enabled: true
      }
    ]
  });
}

export const mobileUpdatesManifests = new cloudflare.WorkersKvNamespace('MobileUpdatesManifests', {
  accountId: cloudflareAccountId,
  title: `${STAGE_NAME}-mobile-updates-manifests`
});

createWorker({
  id: 'MobileUpdates',
  name: `${STAGE_NAME}-mobile-updates`,
  accountId: cloudflareAccountId,
  zoneId: cloudflareZoneId,
  hostname: MOBILE_UPDATES_DOMAIN,
  entryPoint: join(mobileUpdatesDirectory, wranglerConfig.main),
  compatibilityDate: wranglerConfig.compatibility_date,
  bindings: [
    {
      type: 'kv_namespace',
      name: 'MOBILE_UPDATES_MANIFESTS',
      namespaceId: mobileUpdatesManifests.id
    }
  ]
});

export const outputs = {
  MobileUpdatesBucket: mobileUpdatesBucket.name,
  MobileUpdatesManifestsNamespaceId: mobileUpdatesManifests.id,
  MobileUpdatesAssetsDomain: MOBILE_UPDATES_ASSETS_DOMAIN
};
