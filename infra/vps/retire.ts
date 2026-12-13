import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { deleteTailscaleDevices } from '@pandoks.com/infra/tailscale';
import type { Cluster } from './cluster.ts';

const run = promisify(execFile);

type Retirement = {
  stage: string;
  name: string;
  clusters: Record<string, Cluster>;
};

function hasServers(cluster: Cluster | undefined) {
  return (
    cluster &&
    Object.values(cluster.pools).some(
      ({ role, machines }) =>
        role === 'control-plane' && machines.some(({ nodes }) => nodes.length > 0)
    )
  );
}

export async function removeNodeFromCluster({
  stage,
  name,
  clusters,
  tailnet
}: Retirement & { tailnet: string }) {
  const [cluster] = name.split('-');
  // NOTE: with no control-plane nodes left this is a teardown, and the last server cannot leave
  if (!hasServers(clusters[cluster])) return;

  const node = `${stage}-${name}`;
  const target = ['node', node, '--ignore-not-found'];
  const kubectl = [
    '--kubeconfig=/dev/null',
    `--server=https://${stage}-${cluster}.${tailnet}`,
    '--token=unused'
  ];
  const { stdout: ready } = await run('kubectl', [
    ...kubectl,
    'get',
    ...target,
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

  try {
    await run('kubectl', [...kubectl, 'delete', ...target, '--timeout=5m']);
  } catch (error) {
    // NOTE: the retiring server's API can lose the delete event when k3s removes its etcd member
    const { stdout } = await run('kubectl', [...kubectl, 'get', ...target, '--output=name']);
    if (stdout) throw error;
  }
}

export function removeNodeFromTailnet({
  stage,
  name,
  clusters,
  clientId,
  clientSecret
}: Retirement & { clientId: string; clientSecret: string }) {
  const [cluster] = name.split('-');
  const removeProxy = !hasServers(clusters[cluster]);
  const removeServices = !Object.values(clusters).some(hasServers);

  return deleteTailscaleDevices({
    clientId,
    clientSecret,
    matches: ({ hostname, tags }) =>
      hostname === `${stage}-${name}` ||
      (removeProxy && hostname === `${stage}-${cluster}`) ||
      (removeServices && tags?.includes('tag:k8s') && tags.includes(`tag:${stage}`))
  });
}
