import * as hcloud from '@pulumi/hcloud';
import type { MachineArgs } from './nodes.ts';

type HetznerMachine = { provider: 'hetzner'; serverType: string; location: string };
export type Hetzner = { machine: HetznerMachine };

const VM_IMAGE = 'ubuntu-24.04';

export function vm({ serverType, location }: Omit<HetznerMachine, 'provider'>): HetznerMachine {
  return { provider: 'hetzner', serverType, location };
}

export function createMachine({ node, renderUserData, options }: MachineArgs<Hetzner>) {
  const { serverType, location } = node.machine;

  new hcloud.Server(
    node.name,
    {
      name: node.hostname,
      serverType,
      location,
      image: VM_IMAGE,
      deleteProtection: options.protect,
      rebuildProtection: options.protect,
      userData: renderUserData()
    },
    { ...options, ignoreChanges: ['userData', 'image'], replaceOnChanges: ['serverType'] }
  );
}
