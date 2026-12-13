import { execFile } from 'node:child_process';
import { promisify } from 'node:util';

const run = promisify(execFile);

export async function removeNodeFromCluster({
  node,
  servers,
  kubectl
}: {
  node: string;
  servers: number;
  kubectl: string[];
}) {
  // NOTE: with no control-plane nodes left this is a teardown, and the last server cannot leave
  if (servers === 0) return;

  const { stdout: ready } = await run('kubectl', [
    ...kubectl,
    'get',
    'node',
    node,
    '--ignore-not-found',
    '--output=jsonpath={.status.conditions[?(@.type=="Ready")].status}'
  ]);
  if (ready === 'True') {
    await run('kubectl', [
      ...kubectl,
      'drain',
      node,
      '--ignore-daemonsets',
      '--delete-emptydir-data',
      '--timeout=15m'
    ]);
  }
  // NOTE: k3s holds the Node until its etcd member is removed, so this returns once it has left
  await run('kubectl', [...kubectl, 'delete', 'node', node, '--ignore-not-found', '--timeout=5m']);
}
