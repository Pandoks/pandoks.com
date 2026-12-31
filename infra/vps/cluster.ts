import { isIPv4 } from 'node:net';

export type Site = {
  provider: string;
  cidr: string;
  links?: { cidr: string; via: string }[];
};

export type RoutedNetwork = { cidr: string; provider?: never };

export type Hardware = {
  machine: { provider: string; physicalId?: string };
} & ({ site: Site } | { site?: never }) &
  ({ network: Site; resources: NonNullable<unknown> } | { network?: never; resources?: never });

export type NetworkProvider<P extends Hardware, K extends string = string> = Extract<
  P,
  { network: { provider: K } }
>;

type Role = 'control-plane' | 'worker';

type MachineRow<M> = { machine: M; site?: never };
type RoutedRow<P extends Hardware> = P extends { site: Site } ? Pick<P, 'machine' | 'site'> : never;

type ClusterConfig<Network, Row> = {
  network: Network;
  pools: Record<
    string,
    {
      role: Role;
      labels?: Record<string, string>;
      taints?: `${string}:${'NoSchedule' | 'PreferNoSchedule' | 'NoExecute'}`[];
      machines: (Row & { count: number })[];
    }
  >;
};

export type Cluster<P extends Hardware> =
  | ClusterConfig<'tailnet', MachineRow<P['machine']>>
  | ClusterConfig<RoutedNetwork, RoutedRow<P>>
  | (P extends { network: infer Network }
      ? ClusterConfig<Network, MachineRow<P['machine']>>
      : never);

export type Node<M, S extends Site | undefined = Site> = {
  number: number;
  name: string;
  hostname: string;
  role: Role;
  machine: M;
  site?: S;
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
  site?: Site;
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

export function getSlotAddress({ cidr, number }: { cidr: string; number: number }) {
  return `${cidr.split('.').slice(0, 2).join('.')}.1.${number}`;
}

function parseAddress(address: string) {
  return address.split('.').reduce((value, octet) => value * 256 + Number(octet), 0);
}

export function getRange(cidr: string) {
  const [address, prefix] = cidr.split('/');
  const size = 2 ** (32 - Number(prefix));
  const start = parseAddress(address);
  if (!isIPv4(address) || !/^[^/]+\/(?:[1-9]|[12]\d|3[0-2])$/.test(cidr) || start % size !== 0) {
    throw new Error(`CIDR ${cidr} must be an aligned private IPv4 network`);
  }
  return { start, end: start + size - 1 };
}

function validateSites(cidr: string, sites: Map<string, Site>, active: Set<string>) {
  const cluster = getRange(cidr);
  const allocations = new Map<string, ReturnType<typeof getRange>>();
  function allocate(cidr: string) {
    const existing = allocations.get(cidr);
    if (existing) return existing;

    const range = getRange(cidr);
    if (range.start < cluster.start || range.end > cluster.end) {
      throw new Error(`Site CIDR ${cidr} must be inside the cluster network`);
    }
    for (const [other, { start, end }] of allocations) {
      if (range.start <= end && range.end >= start) {
        throw new Error(`Site CIDR ${cidr} overlaps ${other}`);
      }
    }
    allocations.set(cidr, range);
    return range;
  }

  for (const site of sites.values()) {
    const { start, end } = allocate(site.cidr);
    const destinations = new Set([site.cidr]);
    for (const { cidr, via } of site.links ?? []) {
      if (destinations.has(cidr)) throw new Error(`Duplicate route to ${cidr} on ${site.cidr}`);
      destinations.add(cidr);
      allocate(cidr);
      const gateway = parseAddress(via);
      if (!isIPv4(via) || gateway <= start || gateway >= end) {
        throw new Error(`Gateway ${via} must be a host on ${site.cidr}`);
      }
      if (
        active.has(site.cidr) &&
        active.has(cidr) &&
        !sites.get(cidr)?.links?.some((link) => link.cidr === site.cidr)
      ) {
        throw new Error(`Site ${cidr} needs a return link to ${site.cidr}`);
      }
    }
  }
}

export function planCluster<P extends Hardware>({
  stage,
  name,
  cluster,
  previous
}: {
  stage: string;
  name: string;
  cluster: Cluster<P>;
  previous: PreviousNode<P['machine']>[];
}): Node<P['machine']>[] {
  if (name.includes('-')) {
    throw new Error(`Cluster ${name} must be one word, so a node's name starts with its cluster`);
  }
  const { network } = cluster;
  if (network !== 'tailnet') {
    const { cidr, provider } = network;
    if (provider !== undefined && network.links?.length) {
      throw new Error('Private links require a routed network with a site on each row');
    }
    const { start, end } = getRange(cidr);
    if (
      (provider !== undefined && !cidr.endsWith('/16')) ||
      !['10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16']
        .map(getRange)
        .some((range) => start >= range.start && end <= range.end)
    ) {
      throw new Error(`Cluster CIDR ${cidr} must be a private IPv4 network like 10.0.0.0/16`);
    }
    const k3s = getRange('10.42.0.0/15');
    if (start <= k3s.end && end >= k3s.start) {
      throw new Error(`Cluster CIDR ${cidr} overlaps the K3s pod or service network`);
    }
  }

  const sites = new Map<string, Site>();
  const active = new Set<string>();
  type Group = { pool: string; role: Role; machine: P['machine']; site?: Site };
  function getGroupKey({ pool, role, machine, site }: Group, inUse: boolean) {
    if (network !== 'tailnet' && network.provider === undefined) {
      if (!site || site.provider !== machine.provider) {
        throw new Error(`${name}-${pool} requires a site from ${machine.provider}`);
      }
      const existing = sites.get(site.cidr);
      if (existing && serializeIdentity(existing) !== serializeIdentity(site)) {
        throw new Error(`Conflicting sites for ${site.cidr}`);
      }
      sites.set(site.cidr, site);
      if (inUse) active.add(site.cidr);
    } else if (site) {
      throw new Error(`${name}-${pool} requires a routed network to use a site`);
    } else if (network !== 'tailnet' && machine.provider !== network.provider) {
      throw new Error(
        `${name}-${pool} uses ${machine.provider} hardware on the ${network.provider} network`
      );
    }
    return serializeIdentity([role, pool, machine.provider, machine, site]);
  }

  const requested = new Map<string, Group & { count: number }>();
  let total = 0;
  let hasServers = false;
  for (const pool of Object.keys(cluster.pools)) {
    const { role, machines } = cluster.pools[pool];
    const prefix = `${name}-${pool}`;
    if (!/^[a-z0-9]+(-[a-z0-9]+)*$/.test(prefix)) {
      throw new Error(`${prefix} must be lowercase words joined by single hyphens`);
    }
    for (const { machine, site, count } of machines) {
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

      const key = getGroupKey({ pool, role, machine, site }, count > 0);
      if (requested.has(key)) throw new Error(`Duplicate machine row in ${prefix}`);
      requested.set(key, { pool, role, machine, site, count });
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
    const { number, role, machine, site } = node;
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
    const key = getGroupKey({ pool, role, machine, site }, node.provisioned);
    if (node.released) continue;

    const row = requested.get(key);
    const retiring = !row || row.count === 0;
    if (!retiring) row.count--;
    assignments.push({
      pool,
      role,
      machine: row?.machine ?? machine,
      site: row?.site ?? site,
      number,
      retiring
    });
  }

  if (network !== 'tailnet' && network.provider === undefined) {
    validateSites(network.cidr, sites, active);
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
    const { count, ...group } = requested.get(key)!;
    for (let index = 0; index < count; index++) {
      while (reserved.has(next)) next++;
      if (next > 99) {
        throw new Error(`Cluster ${name} is at capacity. Finish removing nodes before adding more`);
      }
      assignments.push({ ...group, number: next++, retiring: false });
    }
  }

  function getAddress({ name, number }: { name: string; number: number }) {
    return {
      name,
      number,
      hostname: `${stage}-${name}`,
      privateIp:
        network !== 'tailnet' && network.provider
          ? getSlotAddress({ cidr: network.cidr, number })
          : undefined
    };
  }

  const nodes = assignments
    .sort((left, right) => left.number - right.number)
    .map(({ pool, role, machine, site, number, retiring }) => ({
      ...getAddress({ name: `${name}-${pool}-${number}`, number }),
      role,
      machine,
      ...(site && { site }),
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
