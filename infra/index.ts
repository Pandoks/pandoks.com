import './providers.ts';
import { isCoreStack } from '@pandoks.com/infra/stack';
import { outputs as secretOutputs } from './secrets.ts';
import { outputs as awsOutputs } from './aws.ts';
import { outputs as apiOutputs } from './api.ts';
import { outputs as githubOutputs } from './github.ts';
import './website.ts';
import './dev.ts';

let coreOutputs: Record<string, unknown> = {};
if (isCoreStack) {
  const [kubernetes, vps] = await Promise.all([
    import('./kubernetes.ts'),
    import('./vps/vps.ts'),
    import('./cloudflare.ts'),
    import('./storage.ts'),
    import('./runner/runner.ts')
  ]);
  coreOutputs = { ...kubernetes.outputs, ...vps.outputs };
}

export default {
  ...secretOutputs,
  ...awsOutputs,
  ...apiOutputs,
  ...githubOutputs,
  ...coreOutputs
};
