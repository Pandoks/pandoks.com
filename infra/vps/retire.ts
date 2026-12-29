import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import * as pulumi from '@pulumi/pulumi';
import { deleteTailscaleDevices } from '@pandoks.com/infra/tailscale';
import type { Cluster, Hardware } from './cluster.ts';

const run = promisify(execFile);

function hasServers(cluster?: Cluster<Hardware>) {
  return Object.values(cluster?.pools ?? {}).some(
    ({ role, machines }) =>
      role === 'control-plane' && machines.some(({ octetIds }) => octetIds.length > 0)
  );
}

async function removeNodeFromCluster({ node, server }: { node: string; server: string }) {
  const target = ['node', node, '--ignore-not-found'];
  const kubectl = (...args: string[]) =>
    run('kubectl', [
      '--kubeconfig=/dev/null',
      `--server=https://${server}`,
      '--token=unused',
      ...args
    ]);
  const refuseLocalPathVolumes = async () => {
    const { stdout: volumes } = await kubectl(
      'get',
      'persistentvolumes',
      `--output=jsonpath={.items[?(@.metadata.annotations.local\\.path\\.provisioner/selected-node=="${node}")].metadata.name}`
    );
    if (volumes) throw new Error(`${node} still holds local-path volumes: ${volumes}`);
  };

  const { stdout: ready } = await kubectl(
    'get',
    ...target,
    '--output=jsonpath={.status.conditions[?(@.type=="Ready")].status}'
  );
  await refuseLocalPathVolumes();
  if (ready === 'True') {
    await kubectl('patch', 'node', node, '--type=merge', '--patch={"spec":{"unschedulable":true}}');
    await refuseLocalPathVolumes();
    await kubectl('drain', node, '--ignore-daemonsets', '--delete-emptydir-data', '--timeout=15m');
    await refuseLocalPathVolumes();
  }

  try {
    await kubectl('delete', ...target, '--timeout=5m');
  } catch (error) {
    // NOTE: the retiring server's API can lose the delete event when k3s removes its etcd member
    const { stdout } = await kubectl('get', ...target, '--output=name');
    if (stdout) throw error;
  }
}

export async function retireNode({
  stage,
  name,
  clusters,
  tailnet,
  clientId,
  clientSecret
}: {
  stage: string;
  name: string;
  clusters: Record<string, Cluster<Hardware>>;
  tailnet: string;
  clientId: pulumi.Output<string>;
  clientSecret: pulumi.Output<string>;
}) {
  const [cluster] = name.split('-');
  const node = `${stage}-${name}`;
  const proxy = `${stage}-${cluster}`;
  const removeProxy = !hasServers(clusters[cluster]);
  const removeServices = !Object.values(clusters).some(hasServers);

  // NOTE: with no control-plane nodes left this is a teardown, and the last server cannot leave
  if (!removeProxy) await removeNodeFromCluster({ node, server: `${proxy}.${tailnet}` });

  const cleanup = Promise.withResolvers<void>();
  pulumi.output({ clientId, clientSecret }).apply((credentials) =>
    cleanup.resolve(
      deleteTailscaleDevices({
        ...credentials,
        matches: ({ hostname, tags }) =>
          hostname === node ||
          (removeProxy && hostname === proxy) ||
          (removeServices && tags?.includes('tag:k8s') && tags.includes(`tag:${stage}`))
      })
    )
  );
  return cleanup.promise;
}
