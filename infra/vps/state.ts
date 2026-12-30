import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import * as pulumi from '@pulumi/pulumi';
import type { PreviousNode } from './cluster.ts';

export type Inventory<M> = {
  clusters: Map<string, PreviousNode<M>[]>;
  resources: Set<string>;
};

type StackResource = {
  urn: string;
  type: string;
  delete?: boolean;
  outputs?: Record<string, unknown>;
};

export async function readInventory<M>(): Promise<Inventory<M>> {
  // WARNING: readStackResourceOutputs logs unrelated plaintext secrets in Pulumi debug mode.
  const { stdout } = await promisify(execFile)(
    'pulumi',
    ['stack', 'export', '--stack', pulumi.getStack(), '--non-interactive'],
    { maxBuffer: 128 * 1024 * 1024 }
  ).catch(() => {
    throw new Error('Failed to export Pulumi stack');
  });

  const invalid = new Error('Invalid Pulumi stack export');
  let checkpoint: {
    version: number;
    deployment: { manifest: { version: string }; resources?: StackResource[] } | null;
  };
  try {
    checkpoint = JSON.parse(stdout) as typeof checkpoint;
  } catch {
    throw invalid;
  }
  if (typeof checkpoint?.version !== 'number') throw invalid;
  if (checkpoint.deployment === null) return { clusters: new Map(), resources: new Set() };
  if (typeof checkpoint.deployment?.manifest?.version !== 'string') throw invalid;

  const { resources: entries = [] } = checkpoint.deployment;
  if (!Array.isArray(entries)) throw invalid;

  const resources = new Set<string>();
  const clusters = new Map<string, PreviousNode<M>[]>();
  for (const resource of entries) {
    if (resource?.delete === true) continue;
    if (typeof resource?.urn !== 'string' || typeof resource.type !== 'string') {
      throw invalid;
    }
    const name = resource.urn.split('::').at(-1)!;
    resources.add(name);
  }
  for (const resource of entries) {
    if (resource.delete === true || resource.type !== 'pulumi:index:Stash') continue;
    const slot = /::([a-z0-9]+)-(\d+)$/.exec(resource.urn);
    if (!slot) continue;

    const [, cluster, number] = slot;
    const assignment = resource.outputs?.output as
      | Pick<PreviousNode<M & { provider: string }>, 'name' | 'role' | 'network' | 'machine'>
      | undefined;
    if (
      typeof assignment?.name !== 'string' ||
      (assignment.role !== 'control-plane' && assignment.role !== 'worker') ||
      typeof assignment.machine?.provider !== 'string' ||
      typeof assignment.network?.provider !== 'string' ||
      typeof assignment.network.cidr !== 'string'
    ) {
      throw invalid;
    }

    const { name, role, network, machine } = assignment;
    const nodes = clusters.get(cluster) ?? [];
    nodes.push({
      name,
      role,
      network,
      machine,
      number: Number(number),
      provisioned: resources.has(name)
    });
    clusters.set(cluster, nodes);
  }
  return { clusters, resources };
}
