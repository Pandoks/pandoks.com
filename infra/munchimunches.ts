import * as cloudflare from '@pulumi/cloudflare';
import { isProduction } from '@pandoks.com/infra/stack';

if (isProduction) {
  const { id: zoneId } = await cloudflare.getZone({ filter: { name: 'munchimunches.com' } });

  new cloudflare.UniversalSslSetting('MunchimunchesUniversalSsl', { zoneId, enabled: true });

  new cloudflare.ZoneSetting('MunchimunchesSslMode', {
    zoneId,
    settingId: 'ssl',
    value: 'strict'
  });

  new cloudflare.ZoneSetting('MunchimunchesAlwaysUseHttps', {
    zoneId,
    settingId: 'always_use_https',
    value: 'on'
  });

  new cloudflare.ZoneSetting('MunchimunchesMinTlsVersion', {
    zoneId,
    settingId: 'min_tls_version',
    value: '1.2'
  });
}
