import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import * as pulumi from '@pulumi/pulumi';
import { deleteTailscaleDevices } from '@pandoks.com/infra/tailscale';
import { planCluster, type Cluster, type Hardware, type Node } from './cluster.ts';
import type { Inventory } from './state.ts';

const run = promisify(execFile);
const CONTROL_PLANE = String.raw`{.metadata.labels.node-role\.kubernetes\.io/control-plane}`;
const ETCD = String.raw`{.metadata.labels.node-role\.kubernetes\.io/etcd}`;
const joining = new Map<string, Promise<unknown>>();

function hasServers(cluster?: Cluster<Hardware>) {
  return Object.values<Cluster<Hardware>['pools'][string]>(cluster?.pools ?? {}).some(
    ({ role, machines }) => role === 'control-plane' && machines.some(({ count }) => count > 0)
  );
}

async function removeNodeFromCluster({
  node,
  server,
  survivors
}: {
  node: string;
  server: string;
  survivors: Node<Hardware['machine']>[];
}) {
  const target = ['node', node, '--ignore-not-found'];
  const kubectl = (...args: string[]) =>
    run('kubectl', [
      '--kubeconfig=/dev/null',
      `--server=https://${server}`,
      '--token=unused',
      ...args
    ]);
  const readNodes = async () => {
    const { stdout } = await kubectl(
      'get',
      'nodes',
      `--output=jsonpath={range .items[*]}{.metadata.name}{" "}{.status.conditions[?(@.type=="Ready")].status}{" "}${CONTROL_PLANE}{" "}${ETCD}{"\\n"}{end}`
    );
    const ready = new Set<string>();
    const servers = new Set<string>();
    for (const line of stdout.split('\n')) {
      const [hostname, status, controlPlane, etcd] = line.split(' ');
      if (status !== 'True') continue;
      ready.add(hostname);
      if (controlPlane === 'true' && etcd === 'true') servers.add(hostname);
    }
    const pending = survivors.filter(({ hostname, role }) =>
      role === 'control-plane' ? !servers.has(hostname) : !ready.has(hostname)
    );
    return { drain: ready.has(node), pending };
  };
  const requireReady = (pending: typeof survivors) => {
    if (!pending.length) return;
    const { hostname, role } = pending[0];
    const expected = role === 'control-plane' ? 'control-plane node with etcd' : 'worker';
    throw new Error(`Cannot retire ${node} until ${hostname} is a Ready ${expected}`);
  };
  const refuseLocalPathVolumes = async () => {
    const { stdout: volumes } = await kubectl(
      'get',
      'persistentvolumes',
      `--output=jsonpath={.items[?(@.metadata.annotations.local\\.path\\.provisioner/selected-node=="${node}")].metadata.name}`
    );
    if (volumes) throw new Error(`${node} still holds local-path volumes: ${volumes}`);
  };

  let nodes = await readNodes();
  if (nodes.pending.length) {
    await Promise.all(
      nodes.pending.map(({ hostname, role }) => {
        const waiting = joining.get(hostname);
        if (waiting) return waiting;

        // NOTE: kubectl wait can fail immediately when several named nodes are missing.
        const wait = kubectl(
          'wait',
          '--for=create',
          '--for=condition=Ready',
          ...(role === 'control-plane'
            ? [`--for=jsonpath=${CONTROL_PLANE}=true`, `--for=jsonpath=${ETCD}=true`]
            : []),
          '--timeout=15m',
          `node/${hostname}`
        ).finally(() => joining.delete(hostname));
        joining.set(hostname, wait);
        return wait;
      })
    );
    nodes = await readNodes();
  }
  requireReady(nodes.pending);
  await refuseLocalPathVolumes();
  if (nodes.drain) {
    await kubectl('patch', 'node', node, '--type=merge', '--patch={"spec":{"unschedulable":true}}');
    await refuseLocalPathVolumes();
    await kubectl('drain', node, '--ignore-daemonsets', '--delete-emptydir-data', '--timeout=15m');
    await refuseLocalPathVolumes();
    requireReady((await readNodes()).pending);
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
  inventory,
  tailnet,
  clientId,
  clientSecret
}: {
  stage: string;
  name: string;
  clusters: Record<string, Cluster<Hardware>>;
  inventory: Inventory<Hardware['machine']>;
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
  if (!removeProxy) {
    const previous = inventory.clusters.get(cluster);
    if (!previous?.some((entry) => entry.name === name)) {
      throw new Error(`Missing assignment for ${name}`);
    }
    const survivors = planCluster({
      stage,
      name: cluster,
      cluster: clusters[cluster],
      previous
    }).filter((entry) => !entry.retiring);
    await removeNodeFromCluster({ node, server: `${proxy}.${tailnet}`, survivors });
  }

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
