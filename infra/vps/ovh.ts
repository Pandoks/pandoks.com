import * as pulumi from '@pulumi/pulumi';
import * as ovh from '@ovhcloud/pulumi-ovh';
import type { MachineArgs } from './nodes.ts';

type OvhMachine = { provider: 'ovh'; kind: 'vm'; flavor: string };
type OvhVrack = {
  provider: 'ovh';
  cidr: string;
  vlan: number;
  // NOTE: the regions of OVHcloud's US API, which the provider uses
  region: 'US-EAST-VA-1' | 'US-WEST-OR-1';
};
export type Ovh = {
  machine: OvhMachine;
  network: OvhVrack;
  resources: ReturnType<typeof createNetwork>;
};

const VM_IMAGE = 'Ubuntu 24.04';
const VM_PRIVATE_INTERFACE = 'ens4';
const TAILSCALE_RULES = ['IPV4', 'IPV6'].map((ethernetType) => ({
  direction: 'INGRESS',
  ethernetType,
  protocol: 'UDP',
  portRangeMin: 41641,
  portRangeMax: 41641,
  remoteIpPrefix: ethernetType === 'IPV4' ? '0.0.0.0/0' : '::/0'
}));

export function vm({ flavor }: { flavor: string }): OvhMachine {
  return { provider: 'ovh', kind: 'vm', flavor };
}

export function vrack({ cidr, vlan, region }: Omit<OvhVrack, 'provider'>): OvhVrack {
  return { provider: 'ovh', cidr, vlan, region };
}

export function createNetwork({ name, network }: { name: string; network: OvhVrack }) {
  const { region, cidr, vlan } = network;
  const serviceName = new pulumi.Config().require('OvhCloudProjectId');
  const ipPrefix = cidr.split('.').slice(0, 2).join('.');
  const resourceName = `${name}-${region.toLowerCase()}`;
  const privateNetwork = new ovh.CloudNetworkPrivateVrack(`${resourceName}-network`, {
    serviceName,
    region,
    name: `k3s-${name}`,
    vlanId: vlan
  });
  const subnet = new ovh.CloudNetworkPrivateVrackSubnet(`${resourceName}-subnet`, {
    serviceName,
    networkId: privateNetwork.id,
    region,
    name: `k3s-${name}`,
    cidr,
    dhcpEnabled: true,
    // NOTE: OVHcloud's own ports take .0.x, clear of node numbers and MetalLB in .1.x
    allocationPools: [{ start: `${ipPrefix}.0.2`, end: `${ipPrefix}.0.254` }]
  });

  const securityGroup = new ovh.CloudSecurityGroup(`${resourceName}-security-group`, {
    serviceName,
    region,
    name: `k3s-${name}`,
    rules: [
      ...TAILSCALE_RULES,
      { direction: 'INGRESS', ethernetType: 'IPV4', remoteIpPrefix: cidr }
    ]
  });

  const imageId = ovh
    .getCloudInstanceImagesOutput({ serviceName, region })
    .images.apply((images) => {
      const image = images.find(({ name }) => name === VM_IMAGE);
      if (!image) throw new Error(`No ${VM_IMAGE} image in ${region}`);
      return image.id;
    });

  return {
    serviceName,
    region,
    networkId: privateNetwork.id,
    subnetId: subnet.id,
    securityGroupId: securityGroup.id,
    imageId,
    flavors: ovh.getCloudInstanceFlavorsOutput({ serviceName, region }).flavors
  };
}

export function createMachine({ node, network, renderUserData, options }: MachineArgs<Ovh>) {
  const { serviceName, region, networkId, subnetId, imageId } = network;
  const { flavor } = node.machine;
  const flavorId = network.flavors.apply((flavors) => {
    const regionFlavor = flavors.find(({ name }) => name === flavor);
    if (!regionFlavor) throw new Error(`No ${flavor} flavor in ${region}`);
    return regionFlavor.id;
  });

  return new ovh.CloudInstance(
    node.name,
    {
      serviceName,
      region,
      name: node.hostname,
      flavorId,
      imageId,
      securityGroupIds: [network.securityGroupId],
      networks: [{ autoAssignPublicIp: true }, { networkId, subnetId, ip: node.privateIp }],
      // NOTE: OVHcloud takes user data base64-encoded
      userData: renderUserData({
        privateInterface: VM_PRIVATE_INTERFACE,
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
      // NOTE: protect can refuse a replacement but cannot stop an in-place resize or reattachment
      replaceOnChanges: ['flavorId', 'networks']
    }
  );
}
