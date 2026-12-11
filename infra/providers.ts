import * as pulumi from '@pulumi/pulumi';
import * as cloudflare from '@pulumi/cloudflare';
import * as gcp from '@pulumi/gcp';
import * as github from '@pulumi/github';
import * as hcloud from '@pulumi/hcloud';
import * as ovh from '@ovhcloud/pulumi-ovh';
import * as tailscale from '@pulumi/tailscale';
import { isCoreStack, isProduction } from '@pandoks.com/infra/stack';
import { secrets } from './secrets.ts';

// NOTE: created by hand, since a service account can't create projects without a GCP organization
export const GCP_PROJECT = isProduction ? 'pandoks-prod' : 'pandoks-dev';

// NOTE: explicit providers so no ambient token is used; disabled defaults fail anything missed
const providers: Record<string, pulumi.ProviderResource> = {
  cloudflare: new cloudflare.Provider('Cloudflare', { apiToken: secrets.cloudflare.ApiKey }),
  github: new github.Provider('Github', { token: secrets.github.PersonalAccessToken }),
  hcloud: new hcloud.Provider('Hetzner', { token: secrets.hetzner.ApiKey }),
  ovh: new ovh.Provider('Ovh', {
    endpoint: 'ovh-us',
    applicationKey: 'edf9a4672d28e3c7',
    applicationSecret: secrets.ovh.ApplicationSecret,
    consumerKey: secrets.ovh.ConsumerKey
  }),
  tailscale: new tailscale.Provider('Tailscale', {
    oauthClientId: secrets.tailscale.OauthClientId,
    oauthClientSecret: secrets.tailscale.OauthClientSecret
  }),
  // NOTE: core stacks only so personal stacks don't need GCP ADC; userProjectOverride sets quota project for Firebase APIs
  ...(isCoreStack
    ? {
        gcp: new gcp.Provider('Gcp', {
          project: GCP_PROJECT,
          billingProject: GCP_PROJECT,
          userProjectOverride: true
        })
      }
    : {})
};

pulumi.runtime.registerResourceTransform(({ type, props, opts }) => ({
  props,
  opts: {
    ...opts,
    protect: opts.protect ?? (isProduction ? true : undefined),
    retainOnDelete: opts.retainOnDelete ?? (isProduction ? true : undefined),
    provider: opts.provider ?? providers[type.split(':')[0]]
  }
}));
pulumi.runtime.registerInvokeTransform(({ token, args, opts }) => ({
  args,
  opts: { ...opts, provider: opts.provider ?? providers[token.split(':')[0]] }
}));
