import * as ovh from '@ovhcloud/pulumi-ovh';
import * as tailscale from '@pulumi/tailscale';
import { isProduction } from '@pandoks.com/infra/stack';
import { hubTailscaleServices, tailscaleAcl } from './tailscale.ts';

if (isProduction) {
  new ovh.vps.Vps(
    'OvhDevVps',
    {
      displayName: 'pandoks-dev-box',
      doNotSendPassword: false,
      ovhSubsidiary: 'US',
      plans: [
        {
          duration: 'P1M',
          planCode: 'vps-2027-model4',
          pricingMode: 'upfront12',
          quantity: 1,
          configurations: [
            { label: 'vps_datacenter', value: 'US-WEST-OR' },
            { label: 'vps_os', value: 'Ubuntu 26.04' }
          ]
        }
      ],
      planOptions: [
        {
          duration: 'P1M',
          planCode: 'option-linux',
          pricingMode: 'upfront12',
          quantity: 1
        },
        {
          duration: 'P1M',
          planCode: 'option-auto-backup-2027-1-model4',
          pricingMode: 'upfront12',
          quantity: 1
        },
        {
          duration: 'P1M',
          planCode: 'option-storage-local-2027-model4',
          pricingMode: 'upfront12',
          quantity: 1
        },
        {
          duration: 'P1M',
          planCode: 'option-additional-disk-2027-200g',
          pricingMode: 'default',
          quantity: 1
        }
      ]
    },
    {
      protect: true,
      retainOnDelete: true,
      import: 'vps-54c42746.vps.ovh.us',
      ignoreChanges: ['plans', 'ovhSubsidiary', 'planOptions']
    }
  );

  // NOTE: a machine that rejoins the tailnet gets a new device ID, which replaces its tags
  const devTailscaleDevice = tailscale.getDeviceOutput({ hostname: 'pandoks-dev-box' });
  new tailscale.DeviceTags(
    'OvhDevVpsTailscaleTags',
    {
      deviceId: devTailscaleDevice.nodeId,
      tags: ['tag:funnel', 'tag:ovh', 'tag:ssh']
    },
    { dependsOn: tailscaleAcl, protect: false }
  );

  const hubTailscaleDevice = tailscale.getDeviceOutput({ hostname: 'thinkpad-t470' });
  new tailscale.DeviceTags(
    'HubTailscaleTags',
    {
      deviceId: hubTailscaleDevice.nodeId,
      tags: ['tag:hub', 'tag:ssh']
    },
    { dependsOn: tailscaleAcl, protect: false }
  );

  for (const { name, comment, ports } of hubTailscaleServices) {
    new tailscale.Service(
      `${name.replace(/(?:^|-)(.)/g, (_, char: string) => char.toUpperCase())}TailscaleService`,
      { name: `svc:${name}`, comment, ports, tags: ['tag:hub'] },
      { dependsOn: tailscaleAcl }
    );
  }
}
