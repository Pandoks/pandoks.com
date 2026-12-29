import * as pulumi from '@pulumi/pulumi';
import * as digitalocean from '@pulumi/digitalocean';
import type { MachineArgs } from './nodes.ts';

type DigitalOceanMachine = { provider: 'digitalocean'; size: string; region: string };
export type DigitalOcean = { machine: DigitalOceanMachine };

const VM_IMAGE = 'ubuntu-24-04-x64';
const ALL_ADDRESSES = ['0.0.0.0/0', '::/0'];
const firewallsByMonitor = new WeakMap<
  object,
  Map<string, { tag: digitalocean.Tag; firewall?: digitalocean.Firewall }>
>();

export function vm({ size, region }: Omit<DigitalOceanMachine, 'provider'>): DigitalOceanMachine {
  return { provider: 'digitalocean', size, region };
}

export function createMachine({
  partial,
  node,
  renderUserData,
  options
}: MachineArgs<DigitalOcean>) {
  const { size, region } = node.machine;

  const monitor = pulumi.runtime.getMonitor();
  let firewalls = monitor && firewallsByMonitor.get(monitor);
  if (!firewalls) {
    firewalls = new Map();
    if (monitor) firewallsByMonitor.set(monitor, firewalls);
  }

  const [cluster] = node.name.split('-');
  const tagName = `${cluster}-digitalocean-tag`;
  const firewallName = `${cluster}-digitalocean-firewall`;
  if (partial && !partial.resources.has(tagName)) return partial.release();
  const sharedOptions = { protect: options.protect, retainOnDelete: options.retainOnDelete };
  let shared = firewalls.get(cluster);
  if (!shared) {
    shared = {
      tag: new digitalocean.Tag(tagName, {}, { ...sharedOptions, dependsOn: options.dependsOn })
    };
    firewalls.set(cluster, shared);
  }
  if (partial && !partial.resources.has(firewallName)) {
    return partial.release({ dependsOn: shared.tag });
  }
  const firewall = (shared.firewall ??= new digitalocean.Firewall(
    firewallName,
    {
      tags: [shared.tag.id],
      inboundRules: [{ protocol: 'udp', portRange: '41641', sourceAddresses: ALL_ADDRESSES }],
      outboundRules: [
        { protocol: 'tcp', portRange: '1-65535', destinationAddresses: ALL_ADDRESSES },
        { protocol: 'udp', portRange: '1-65535', destinationAddresses: ALL_ADDRESSES },
        { protocol: 'icmp', destinationAddresses: ALL_ADDRESSES }
      ]
    },
    sharedOptions
  ));

  if (partial) return partial.release({ dependsOn: firewall });

  return new digitalocean.Droplet(
    node.name,
    {
      name: node.hostname,
      image: VM_IMAGE,
      size,
      region,
      tags: firewall.tags,
      userData: renderUserData({ dependsOn: firewall })
    },
    { ...options, ignoreChanges: ['userData', 'image'], replaceOnChanges: ['size'] }
  );
}
