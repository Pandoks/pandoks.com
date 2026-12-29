import * as pulumi from '@pulumi/pulumi';
import * as hcloud from '@pulumi/hcloud';
import type { MachineArgs } from './nodes.ts';

type HetznerMachine = { provider: 'hetzner'; serverType: string; location: string };
export type Hetzner = { machine: HetznerMachine };

const VM_IMAGE = 'ubuntu-24.04';
const firewallsByMonitor = new WeakMap<object, Map<string, hcloud.Firewall>>();

export function vm({ serverType, location }: Omit<HetznerMachine, 'provider'>): HetznerMachine {
  return { provider: 'hetzner', serverType, location };
}

export function createMachine({ partial, node, renderUserData, options }: MachineArgs<Hetzner>) {
  const { serverType, location } = node.machine;

  const monitor = pulumi.runtime.getMonitor();
  let firewalls = monitor && firewallsByMonitor.get(monitor);
  if (!firewalls) {
    firewalls = new Map();
    if (monitor) firewallsByMonitor.set(monitor, firewalls);
  }

  const [cluster] = node.name.split('-');
  const firewallName = `${cluster}-firewall`;
  if (partial && !partial.resources.has(firewallName)) return partial.release();
  let firewall = firewalls.get(cluster);
  if (!firewall) {
    firewall = new hcloud.Firewall(
      firewallName,
      {
        rules: [
          { direction: 'in', protocol: 'udp', port: '41641', sourceIps: ['0.0.0.0/0', '::/0'] }
        ]
      },
      {
        protect: options.protect,
        retainOnDelete: options.retainOnDelete,
        dependsOn: options.dependsOn
      }
    );
    firewalls.set(cluster, firewall);
  }

  if (partial) return partial.release({ dependsOn: firewall });

  return new hcloud.Server(
    node.name,
    {
      name: node.hostname,
      serverType,
      location,
      image: VM_IMAGE,
      firewallIds: [firewall.id.apply(Number)],
      deleteProtection: options.protect,
      rebuildProtection: options.protect,
      userData: renderUserData()
    },
    { ...options, ignoreChanges: ['userData', 'image'], replaceOnChanges: ['serverType'] }
  );
}
