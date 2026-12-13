import * as pulumi from '@pulumi/pulumi';
import * as ovh from '@ovhcloud/pulumi-ovh';
import type { MachineArgs } from './nodes.ts';

type Metal = {
  range: 'standard' | 'eco';
  planCode: string;
  datacenter: 'vin' | 'hil';
  memory: string;
  storage: string;
  bandwidth: string;
  vrack: string;
};
type OvhMachine =
  | { provider: 'ovh'; kind: 'vm'; flavor: string }
  | ({ provider: 'ovh'; kind: 'metal' } & Metal);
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

export function vm({ flavor }: { flavor: string }): OvhMachine {
  return { provider: 'ovh', kind: 'vm', flavor };
}

export function metal({ range, datacenter, ...codes }: Metal): OvhMachine {
  for (const code of Object.values(codes)) {
    if (!/^[a-z0-9]+(-[a-z0-9]+)*$/.test(code)) {
      throw new Error(`Invalid OVHcloud plan code: ${code}`);
    }
  }
  return { provider: 'ovh', kind: 'metal', range, datacenter, ...codes };
}

export function vrack({ cidr, vlan, region }: Omit<OvhVrack, 'provider'>): OvhVrack {
  if (!/^\d+\.\d+\.0\.0\/16$/.test(cidr)) {
    throw new Error(`vRack cidr ${cidr} must be a /16 like 10.0.0.0/16`);
  }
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
    vlan: privateNetwork.vlanId,
    networkId: privateNetwork.id,
    subnetId: subnet.id,
    imageId,
    flavors: ovh.getCloudInstanceFlavorsOutput({ serviceName, region }).flavors
  };
}

export function createMachine({ node, network, renderUserData, options }: MachineArgs<Ovh>) {
  if (node.machine.kind === 'metal') {
    const { range, planCode, datacenter, memory, storage, bandwidth, vrack } = node.machine;
    const vrackId = new pulumi.Config().require('OvhVrackId');
    const { protect } = options;
    const monthly = { duration: 'P1M', pricingMode: 'default', quantity: 1 };
    const server = new ovh.dedicated.Server(
      `${node.name}-server`,
      {
        ovhSubsidiary: 'US',
        range,
        plans: [
          {
            ...monthly,
            planCode,
            configurations: [
              { label: 'dedicated_datacenter', value: datacenter },
              { label: 'dedicated_os', value: 'none_64.en' },
              { label: 'region', value: 'united_states' }
            ]
          }
        ],
        planOptions: [memory, storage, bandwidth, vrack].map((planCode) => ({
          ...monthly,
          planCode
        })),
        preventInstallOnCreate: true,
        keepServiceAfterDestroy: false
      },
      { protect, replaceOnChanges: ['range', 'plans', 'planOptions'] }
    );

    const privateInterface = ovh
      .getServerOutput({ serviceName: server.serviceName })
      .vnis.apply((interfaces) => {
        const vni = interfaces.find(({ enabled, mode }) => enabled && mode === 'vrack');
        if (!vni || vni.nics.length !== 1) {
          throw new Error(`No single-NIC vRack interface on ${node.name}`);
        }
        return vni;
      });
    const attachment = new ovh.vrack.DedicatedServerInterface(
      `${node.name}-vrack`,
      { serviceName: vrackId, interfaceId: privateInterface.uuid },
      { protect }
    );

    const userData = renderUserData({
      privateInterface: 'vrack',
      netplan: {
        ethernets: { private: { match: { macaddress: privateInterface.nics[0] } } },
        vlans: { vrack: { id: network.vlan, link: 'private', addresses: [`${node.privateIp}/16`] } }
      },
      dependsOn: attachment,
      installTimeoutSeconds: 60 * 60
    });
    new ovh.dedicated.ServerReinstallTask(
      node.name,
      {
        serviceName: server.serviceName,
        os: 'byoi_64',
        customizations: {
          hostname: node.hostname,
          imageUrl:
            'https://cloud-images.ubuntu.com/releases/24.04/release-20261017/ubuntu-24.04-server-cloudimg-amd64.img',
          imageCheckSum: '04e8f2461a16a44e78a370284471f29616cdd9baf1893df25807b71f985b6c94',
          imageCheckSumType: 'sha256',
          imageType: 'qcow2',
          efiBootloaderPath: '\\efi\\ubuntu\\grubx64.efi',
          configDriveUserData: userData.apply((data) => Buffer.from(data).toString('base64'))
        }
      },
      { ...options, ignoreChanges: ['os', 'customizations'] }
    );
    return;
  }

  const { serviceName, region, networkId, subnetId, imageId } = network;
  const { flavor } = node.machine;
  const flavorId = network.flavors.apply((flavors) => {
    const regionFlavor = flavors.find(({ name }) => name === flavor);
    if (!regionFlavor) throw new Error(`No ${flavor} flavor in ${region}`);
    return regionFlavor.id;
  });

  new ovh.CloudInstance(
    node.name,
    {
      serviceName,
      region,
      name: node.hostname,
      flavorId,
      imageId,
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
