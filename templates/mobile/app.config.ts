import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import type { ConfigContext } from 'expo/config';

const GOOGLE_SERVICES_FILE = './.expo/google-services.json';

// NOTE: set GOOGLE_SERVICES_JSON to the Firebase app's google-services.json contents to enable FCM
const googleServicesJson = process.env.GOOGLE_SERVICES_JSON;
const environment = process.env.MOBILE_UPDATES_ENVIRONMENT;
const updatesHost =
  environment && environment !== 'production'
    ? `mobile-updates-${environment}.pandoks.com`
    : 'mobile-updates.pandoks.com';

export default ({ config, projectRoot }: ConfigContext) => {
  const updatedConfig = {
    ...config,
    updates: {
      ...config.updates,
      url: `https://${updatesHost}/${config.slug}`
    }
  };
  if (!googleServicesJson) {
    return updatedConfig;
  }
  mkdirSync(join(projectRoot, '.expo'), { recursive: true });
  writeFileSync(join(projectRoot, GOOGLE_SERVICES_FILE), googleServicesJson);
  return {
    ...updatedConfig,
    android: { ...updatedConfig.android, googleServicesFile: GOOGLE_SERVICES_FILE }
  };
};
