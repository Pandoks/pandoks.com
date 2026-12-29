import { isIPv4 } from 'node:net';

export type Hardware = {
  machine: { provider: string; physicalId?: string };
} & (
  | { network: { provider: string; cidr: string }; resources: NonNullable<unknown> }
  | { network?: never; resources?: never }
);

export type NetworkProvider<P extends Hardware, K extends string = string> = Extract<
  P,
  { network: { provider: K } }
>;

type Role = 'control-plane' | 'worker';

type ClusterConfig<M, Network> = {
  network: Network;
  pools: Record<
    string,
    {
      role: Role;
      labels?: Record<string, string>;
      taints?: `${string}:${'NoSchedule' | 'PreferNoSchedule' | 'NoExecute'}`[];
      machines: { machine: M; count: number }[];
    }
  >;
};

export type Cluster<P extends Hardware> =
  | ClusterConfig<P['machine'], 'tailnet'>
  | (P extends { network: infer Network } ? ClusterConfig<P['machine'], Network> : never);

export type Node<M> = {
  number: number;
  name: string;
  hostname: string;
  role: Role;
  machine: M;
  privateIp: string | undefined;
  initialize: boolean;
  retiring: boolean;
  servers: string[];
  labels: Record<string, string>;
  taints: string[];
};

export type PreviousNode<M> = {
  name: string;
  number: number;
  role: Role;
  machine: M;
  network: Cluster<Hardware>['network'];
  provisioned: boolean;
  released: boolean;
};

function serializeIdentity(value: unknown) {
  return JSON.stringify(value, (_, entry: unknown) => {
    if (entry === null || typeof entry !== 'object' || Array.isArray(entry)) return entry;
    return Object.fromEntries(
      Object.entries(entry).sort(([left], [right]) => (left < right ? -1 : 1))
    );
  });
}

export function planCluster<P extends Hardware>({
  stage,
  name,
  cluster,
  previous = []
}: {
  stage: string;
  name: string;
  cluster: Cluster<P>;
  previous?: PreviousNode<P['machine']>[];
}): Node<P['machine']>[] {
  if (name.includes('-')) {
    throw new Error(`Cluster ${name} must be one word, so a node's name starts with its cluster`);
  }
  const { network } = cluster;
  let ipPrefix: string | undefined;
  if (network !== 'tailnet') {
    const { cidr } = network;
    if (
      !isIPv4(cidr.split('/')[0]) ||
      !/^(?:10\.\d+|172\.(?:1[6-9]|2\d|3[01])|192\.168)\.0\.0\/16$/.test(cidr)
    ) {
      throw new Error('Cluster CIDR ' + cidr + ' must be a private IPv4 network like 10.0.0.0/16');
    }
    if (cidr === '10.42.0.0/16' || cidr === '10.43.0.0/16') {
      throw new Error(`Cluster CIDR ${cidr} overlaps the K3s pod or service network`);
    }
    ipPrefix = cidr.split('.').slice(0, 2).join('.');
  }

  type Group = { pool: string; role: Role; machine: P['machine'] };
  function getGroupKey({ pool, role, machine }: Group) {
    if (network !== 'tailnet' && machine.provider !== network.provider) {
      throw new Error(
        `${name}-${pool} uses ${machine.provider} hardware on the ${network.provider} network`
      );
    }
    return serializeIdentity([role, pool, machine.provider, machine]);
  }

  const requested = new Map<string, Group & { count: number }>();
  let total = 0;
  let hasServers = false;
  for (const [pool, { role, machines }] of Object.entries(cluster.pools)) {
    const prefix = `${name}-${pool}`;
    if (!/^[a-z0-9]+(-[a-z0-9]+)*$/.test(prefix)) {
      throw new Error(`${prefix} must be lowercase words joined by single hyphens`);
    }
    for (const { machine, count } of machines) {
      if (!Number.isInteger(count) || count < 0) {
        throw new Error(`${prefix} count must be a non-negative whole number`);
      }
      total += count;
      if (total > 98) {
        throw new Error(`Cluster ${name} exceeds its capacity of 98 nodes (numbers 2 to 99)`);
      }
      if (machine.physicalId !== undefined && count > 1) {
        throw new Error(
          `Physical machine ${machine.provider}:${machine.physicalId} can have count at most 1`
        );
      }

      const key = getGroupKey({ pool, role, machine });
      if (requested.has(key)) throw new Error(`Duplicate machine row in ${prefix}`);
      requested.set(key, { pool, role, machine, count });
      if (role === 'control-plane' && count > 0) hasServers = true;
    }
  }
  if (total > 0 && !hasServers) {
    throw new Error(`Cluster ${name} has workers but no control-plane node to join`);
  }

  const assignments: (Group & { number: number; retiring: boolean })[] = [];
  const reserved = new Set<number>();
  const provisionedServers = new Set<number>();
  const releasedServers: PreviousNode<P['machine']>[] = [];
  const networkKey = serializeIdentity(network);
  for (const node of previous.toSorted(
    (left, right) =>
      Number(right.provisioned) - Number(left.provisioned) || left.number - right.number
  )) {
    const { number, role, machine } = node;
    if (!Number.isInteger(number) || number < 2 || number > 99) {
      throw new Error(`${node.name}'s number must be a whole number from 2 to 99`);
    }
    if (reserved.has(number)) {
      throw new Error(`Node number ${number} is used twice in cluster ${name}`);
    }
    reserved.add(number);
    const pool = node.name.slice(name.length + 1, node.name.lastIndexOf('-'));
    if (node.name !== `${name}-${pool}-${number}` || !/^[a-z0-9]+(-[a-z0-9]+)*$/.test(pool)) {
      throw new Error(`Stored node ${node.name} must match cluster ${name} and number ${number}`);
    }
    if (serializeIdentity(node.network) !== networkKey) {
      throw new Error(`Cannot change the network of ${name} until ${node.name} is removed`);
    }
    if (role === 'control-plane' && node.provisioned) {
      provisionedServers.add(number);
      if (node.released) releasedServers.push(node);
    }
    if (node.released) continue;

    const row = requested.get(getGroupKey({ pool, role, machine }));
    const retiring = !row || row.count === 0;
    if (!retiring) row.count--;
    assignments.push({ pool, role, machine: row?.machine ?? machine, number, retiring });
  }

  const shouldBootstrap = hasServers && provisionedServers.size === 0;
  if (
    hasServers &&
    releasedServers.length &&
    !assignments.some((node) => node.role === 'control-plane')
  ) {
    throw new Error(
      `Finish removing ${releasedServers[0].name} with ${name}'s counts at zero before creating a new cluster`
    );
  }

  let next = 2;
  for (const key of [...requested.keys()].sort()) {
    const { pool, role, machine, count } = requested.get(key)!;
    for (let index = 0; index < count; index++) {
      while (reserved.has(next)) next++;
      if (next > 99) {
        throw new Error(`Cluster ${name} is at capacity. Finish removing nodes before adding more`);
      }
      assignments.push({ pool, role, machine, number: next++, retiring: false });
    }
  }

  function getAddress({ name, number }: { name: string; number: number }) {
    return {
      name,
      number,
      hostname: `${stage}-${name}`,
      privateIp: ipPrefix === undefined ? undefined : `${ipPrefix}.1.${number}`
    };
  }

  const nodes = assignments
    .sort((left, right) => left.number - right.number)
    .map(({ pool, role, machine, number, retiring }) => ({
      ...getAddress({ name: `${name}-${pool}-${number}`, number }),
      role,
      machine,
      retiring,
      labels: cluster.pools[pool]?.labels ?? {},
      taints: cluster.pools[pool]?.taints ?? []
    }));
  const servers = nodes.filter(
    (node) =>
      node.role === 'control-plane' && (!node.retiring || provisionedServers.has(node.number))
  );
  const peers = [...servers, ...releasedServers.map(getAddress)];
  return nodes.map((node) => ({
    ...node,
    initialize: shouldBootstrap && node === servers[0],
    servers: peers
      .filter((server) => server.number !== node.number)
      .map((server) => server.privateIp ?? server.hostname)
  }));
}
