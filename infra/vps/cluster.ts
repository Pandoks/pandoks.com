import type { OvhMachine, OvhVrack } from './ovh.ts';

export type Machine = OvhMachine;
export type Network = OvhVrack;

export type Pool<M = Machine> = {
  role: 'control-plane' | 'worker';
  labels?: Record<string, string>;
  taints?: `${string}:${'NoSchedule' | 'PreferNoSchedule' | 'NoExecute'}`[];
  machines: { machine: M; nodes: number[] }[];
};

export type Cluster<M = Machine, N = Network> = {
  network: N;
  initialize?: number;
  pools: Record<string, Pool<M>>;
};

export type Node<M = Machine> = {
  name: string;
  hostname: string;
  role: Pool['role'];
  machine: M;
  privateIp: string;
  initialize: boolean;
  servers: string[];
  labels: Record<string, string>;
  taints: string[];
};

export function planCluster<
  M extends { provider: string },
  N extends { provider: string; cidr: string }
>({ stage, name, cluster }: { stage: string; name: string; cluster: Cluster<M, N> }): Node<M>[] {
  const ipPrefix = cluster.network.cidr.split('.').slice(0, 2).join('.');
  const numbers = new Set<number>();

  const nodes = Object.entries(cluster.pools).flatMap(([poolName, pool]) =>
    pool.machines.flatMap(({ machine, nodes }) =>
      nodes.map((number) => {
        const nodeName = `${name}-${poolName}-${number}`;
        if (!Number.isInteger(number) || number < 2 || number > 99) {
          throw new Error(`${nodeName}'s number must be a whole number from 2 to 99`);
        }
        if (!/^[a-z0-9]+(-[a-z0-9]+)*$/.test(nodeName)) {
          throw new Error(`${nodeName} must be lowercase words joined by single hyphens`);
        }
        if (numbers.has(number)) {
          throw new Error(`Node number ${number} is used twice in cluster ${name}`);
        }
        numbers.add(number);
        if (machine.provider !== cluster.network.provider) {
          throw new Error(
            `${nodeName} is a ${machine.provider} machine on a ${cluster.network.provider} network`
          );
        }

        return {
          name: nodeName,
          hostname: `${stage}-${nodeName}`,
          role: pool.role,
          machine,
          privateIp: `${ipPrefix}.1.${number}`,
          initialize: number === cluster.initialize,
          labels: pool.labels ?? {},
          taints: pool.taints ?? []
        };
      })
    )
  );

  const servers = nodes.filter((node) => node.role === 'control-plane');
  if (nodes.length > 0 && servers.length === 0) {
    throw new Error(`Cluster ${name} has workers but no control-plane node to join`);
  }
  if (cluster.initialize !== undefined && (servers.length !== 1 || !servers[0].initialize)) {
    throw new Error(
      `Cluster ${name}'s initialize must name its only control-plane node; clear it before adding servers`
    );
  }

  return nodes.map((node) => ({
    ...node,
    servers: servers.filter((server) => server !== node).map((server) => server.privateIp)
  }));
}
