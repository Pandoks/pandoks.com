import * as hcloud from '@pulumi/hcloud';
import { createDeploymentCache } from '@pandoks.com/infra/stack';
import { getSlotAddress, type Site } from './cluster.ts';
import type { MachineArgs } from './nodes.ts';

type HetznerMachine = { provider: 'hetzner'; serverType: string; location: string };
type HetznerNetwork = Site & { provider: 'hetzner'; networkZone: string; networkId?: number };
export type Hetzner = { machine: HetznerMachine; site: HetznerNetwork };

const VM_IMAGE = 'ubuntu-24.04';
const getFirewall = createDeploymentCache<hcloud.Firewall>();
const getNetwork = createDeploymentCache<hcloud.Network>();
const getSubnet = createDeploymentCache<hcloud.NetworkSubnet>();
const getLocation = createDeploymentCache<ReturnType<typeof hcloud.getLocationOutput>>();

export function vm({ serverType, location }: Omit<HetznerMachine, 'provider'>): HetznerMachine {
  return { provider: 'hetzner', serverType, location };
}

export function network(args: Omit<HetznerNetwork, 'provider'>): HetznerNetwork {
  if (!args.cidr.endsWith('/16')) throw new Error('Hetzner networks require a /16');
  if (args.links?.length && args.networkId === undefined) {
    throw new Error('Hetzner links require an existing networkId');
  }
  return { provider: 'hetzner', ...args };
}

export function createMachine({ partial, node, renderUserData, options }: MachineArgs<Hetzner>) {
  const { site } = node;
  const { serverType, location } = node.machine;
  const [cluster] = node.name.split('-');
  const sharedOptions = {
    protect: options.protect,
    retainOnDelete: options.retainOnDelete,
    dependsOn: options.dependsOn
  };
  const firewallName = `${cluster}-firewall`;
  const firewall =
    !partial || partial.resources.has(firewallName)
      ? getFirewall(
          firewallName,
          () =>
            new hcloud.Firewall(
              firewallName,
              {
                rules: [
                  {
                    direction: 'in',
                    protocol: 'udp',
                    port: '41641',
                    sourceIps: ['0.0.0.0/0', '::/0']
                  }
                ]
              },
              sharedOptions
            )
        )
      : undefined;

  const prefix = site?.cidr.split('.').slice(0, 2).join('.');
  let subnet: hcloud.NetworkSubnet | undefined;
  if (site && site.networkId === undefined) {
    const { cidr, networkZone } = site;
    const name = `${cluster}-hetzner-${cidr.split('/')[0].replaceAll('.', '-')}`;
    const networkName = `${name}-network`;
    const subnetName = `${name}-subnet`;
    if (partial && !partial.resources.has(networkName)) {
      return partial.release({ dependsOn: firewall });
    }

    const network = getNetwork(
      `${cluster}\0${cidr}`,
      () =>
        new hcloud.Network(
          networkName,
          { ipRange: cidr, deleteProtection: options.protect },
          sharedOptions
        )
    );
    if (partial && !partial.resources.has(subnetName)) {
      return partial.release({ dependsOn: network });
    }
    subnet = getSubnet(
      `${cluster}\0${cidr}`,
      () =>
        new hcloud.NetworkSubnet(
          subnetName,
          {
            networkId: network.id.apply(Number),
            type: 'cloud',
            networkZone,
            ipRange: `${prefix}.1.0/24`
          },
          sharedOptions
        )
    );
  }

  if (partial) return partial.release({ dependsOn: subnet ?? firewall });

  const privateIp = site && getSlotAddress({ cidr: site.cidr, number: node.number });
  // NOTE: hcloud attaches after power-on, sometimes between cloud-init's metadata read and hotplug setup.
  const setup =
    privateIp &&
    String.raw`until mac=$(curl -fsS http://169.254.169.254/hetzner/v1/metadata/private-networks |
  sed -nE 's/^ +mac_address: .?(([[:xdigit:]]{2}:){5}[[:xdigit:]]{2}).?$/\1/p') && [ -n "$mac" ]; do
  sleep 1
done
printf '[Match]\nMACAddress=%s\n[Network]\nDHCP=ipv4\n[DHCPv4]\nUseMTU=yes\n' "$mac" >/etc/systemd/network/05-hetzner.network
networkctl reload
until ip -o -4 addr show to ${privateIp} | grep -q .; do sleep 1; done`;

  const machine = new hcloud.Server(
    node.name,
    {
      name: node.hostname,
      serverType,
      location:
        site && !node.retiring
          ? getLocation(location, () => hcloud.getLocationOutput({ name: location })).apply(
              ({ networkZone }) => {
                if (networkZone !== site.networkZone) {
                  throw new Error(`${location} is not in Hetzner network zone ${site.networkZone}`);
                }
                return location;
              }
            )
          : location,
      image: VM_IMAGE,
      firewallIds: [firewall!.id.apply(Number)],
      networks: site
        ? [{ networkId: site.networkId, subnetId: subnet?.id, ip: privateIp, aliasIps: [] }]
        : undefined,
      deleteProtection: options.protect,
      rebuildProtection: options.protect,
      userData: setup ? renderUserData({ setup }) : renderUserData()
    },
    {
      ...options,
      ignoreChanges:
        site && node.retiring ? ['userData', 'image', 'networks'] : ['userData', 'image'],
      replaceOnChanges: ['serverType']
    }
  );
  return privateIp ? { machine, privateIp } : machine;
}
