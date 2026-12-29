import { isIPv4 } from 'node:net';

export type Hardware = {
  machine: { provider: string };
  network: { provider: string; cidr: string };
};

type Role = 'control-plane' | 'worker';

export type Cluster<P extends Hardware> = {
  network: P['network'];
  initialize?: number;
  retiring?: number[];
  pools: Record<
    string,
    {
      role: Role;
      labels?: Record<string, string>;
      taints?: `${string}:${'NoSchedule' | 'PreferNoSchedule' | 'NoExecute'}`[];
      machines: {
        machine: P['machine'];
        /** One ID per node (2–99), unique per cluster. On 10.0.0.0/16, 20 maps to 10.0.1.20. */
        octetIds: number[];
      }[];
    }
  >;
};

export type Node<M> = {
  name: string;
  hostname: string;
  role: Role;
  machine: M;
  privateIp: string;
  initialize: boolean;
  retiring: boolean;
  servers: string[];
  labels: Record<string, string>;
  taints: string[];
};

export function planCluster<P extends Hardware>({
  stage,
  name,
  cluster
}: {
  stage: string;
  name: string;
  cluster: Cluster<P>;
}): Node<P['machine']>[] {
  if (name.includes('-')) {
    throw new Error(`Cluster ${name} must be one word, so a node's name starts with its cluster`);
  }

  const { cidr } = cluster.network;
  if (
    !isIPv4(cidr.split('/')[0]) ||
    !/^(?:10\.\d+|172\.(?:1[6-9]|2\d|3[01])|192\.168)\.0\.0\/16$/.test(cidr)
  ) {
    throw new Error('Cluster CIDR ' + cidr + ' must be a private IPv4 network like 10.0.0.0/16');
  }

  if (cidr === '10.42.0.0/16' || cidr === '10.43.0.0/16') {
    throw new Error(`Cluster CIDR ${cidr} overlaps the K3s pod or service network`);
  }
  const ipPrefix = cidr.split('.').slice(0, 2).join('.');
  const retiring = cluster.retiring ?? [];
  const numbers = new Set<number>();

  const nodes = Object.entries(cluster.pools).flatMap(([poolName, pool]) =>
    pool.machines.flatMap(({ machine, octetIds }) =>
      octetIds.map((number) => {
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
            `${nodeName} uses ${machine.provider} hardware on the ${cluster.network.provider} network`
          );
        }

        return {
          number,
          name: nodeName,
          hostname: `${stage}-${nodeName}`,
          role: pool.role,
          machine,
          privateIp: `${ipPrefix}.1.${number}`,
          initialize: number === cluster.initialize,
          retiring: retiring.includes(number),
          labels: pool.labels ?? {},
          taints: pool.taints ?? []
        };
      })
    )
  );

  const servers = nodes
    .filter((node) => node.role === 'control-plane')
    .sort((left, right) => left.number - right.number);
  if (nodes.length > 0 && servers.length === 0) {
    throw new Error(`Cluster ${name} has workers but no control-plane node to join`);
  }
  if (cluster.initialize !== undefined && (servers.length !== 1 || !servers[0].initialize)) {
    throw new Error(`Cluster ${name}'s initialize must name its only control-plane node`);
  }
  const removed = retiring.filter((number) => !numbers.has(number));
  if (removed.length > 0) {
    throw new Error(
      `Cluster ${name}'s retiring lists ${removed.join(', ')}, which it has no node for; remove a number from retiring when you remove its node`
    );
  }

  return nodes.map(({ number, ...node }) => ({
    ...node,
    servers: servers.filter((server) => server.number !== number).map((server) => server.privateIp)
  }));
}
