import * as pulumi from '@pulumi/pulumi';
import * as ovh from '@ovhcloud/pulumi-ovh';
import type { MachineArgs, NetworkArgs } from './nodes.ts';

// NOTE: the regions of OVHcloud's US API, which the provider uses
type Region = 'US-EAST-VA-1' | 'US-WEST-OR-1';
export type OvhMachine = { provider: 'ovh'; kind: 'vm'; flavor: string; region: Region };
export type OvhVrack = { provider: 'ovh'; cidr: string; vlan: number };
type OvhNetwork = {
  projectId: string;
  regions: Record<string, { networkId: pulumi.Output<string>; subnetId: pulumi.Output<string> }>;
};

const VM_IMAGE = 'Ubuntu 24.04';
const VM_PRIVATE_INTERFACE = 'ens4';

export function vm({ flavor, region }: { flavor: string; region: Region }): OvhMachine {
  return { provider: 'ovh', kind: 'vm', flavor, region };
}

export function vrack({ cidr, vlan }: { cidr: string; vlan: number }): OvhVrack {
  if (!/^\d+\.\d+\.0\.0\/16$/.test(cidr)) {
    throw new Error(`vRack cidr ${cidr} must be a /16 like 10.0.0.0/16`);
  }
  return { provider: 'ovh', cidr, vlan };
}

export function createNetwork({
  name,
  network,
  nodes
}: NetworkArgs<OvhMachine, OvhVrack>): OvhNetwork {
  const projectId = new pulumi.Config().require('OvhCloudProjectId');
  const ipPrefix = network.cidr.split('.').slice(0, 2).join('.');

  return {
    projectId,
    regions: Object.fromEntries(
      [...new Set(nodes.map((node) => node.machine.region))].map((region) => {
        const resourceName = `${name}-${region.toLowerCase()}`;
        const privateNetwork = new ovh.CloudNetworkPrivateVrack(`${resourceName}-network`, {
          serviceName: projectId,
          region,
          name: `k3s-${name}`,
          vlanId: network.vlan
        });
        const subnet = new ovh.CloudNetworkPrivateVrackSubnet(`${resourceName}-subnet`, {
          serviceName: projectId,
          networkId: privateNetwork.id,
          region,
          name: `k3s-${name}`,
          cidr: network.cidr,
          dhcpEnabled: true,
          // NOTE: OVHcloud's own ports take .0.x, clear of node numbers and MetalLB in .1.x
          allocationPools: [{ start: `${ipPrefix}.0.2`, end: `${ipPrefix}.0.254` }]
        });
        return [region, { networkId: privateNetwork.id, subnetId: subnet.id }];
      })
    )
  };
}

export function createMachine({
  node,
  network,
  renderUserData,
  options
}: MachineArgs<OvhMachine, OvhNetwork>) {
  const { flavor, region } = node.machine;
  const flavorId = ovh
    .getCloudInstanceFlavorsOutput({ serviceName: network.projectId, region })
    .flavors.apply((flavors) => {
      const regionFlavor = flavors.find(({ name }) => name === flavor);
      if (!regionFlavor) throw new Error(`No ${flavor} flavor in ${region}`);
      return regionFlavor.id;
    });
  const imageId = ovh
    .getCloudInstanceImagesOutput({ serviceName: network.projectId, region })
    .images.apply((images) => {
      const regionImage = images.find(({ name }) => name === VM_IMAGE);
      if (!regionImage) throw new Error(`No ${VM_IMAGE} image in ${region}`);
      return regionImage.id;
    });

  new ovh.CloudInstance(
    node.name,
    {
      serviceName: network.projectId,
      region,
      name: node.hostname,
      flavorId,
      imageId,
      networks: [{ autoAssignPublicIp: true }, { ...network.regions[region], ip: node.privateIp }],
      // NOTE: OVHcloud takes user data base64-encoded
      userData: renderUserData({
        name: VM_PRIVATE_INTERFACE,
        // NOTE: the private network must never supply the default route or DNS
        netplan: {
          ethernets: {
            [VM_PRIVATE_INTERFACE]: {
              dhcp4: true,
              'dhcp4-overrides': { 'use-routes': false, 'use-dns': false }
            }
          }
        }
      }).apply((userData) => Buffer.from(userData).toString('base64'))
    },
    {
      ...options,
      // NOTE: OVHcloud reinstalls a VM in place, wiping its disk, when either changes
      ignoreChanges: ['userData', 'imageId'],
      // NOTE: OVHcloud would resize in place; as a replacement, `protect` refuses the change
      replaceOnChanges: ['flavorId']
    }
  );
}
