import * as pulumi from '@pulumi/pulumi';
import * as ovh from '@ovhcloud/pulumi-ovh';
import type { MachineArgs } from './nodes.ts';

type OvhMachine =
  | { provider: 'ovh'; kind: 'vm'; flavor: string; region?: OvhVrack['region'] }
  | { provider: 'ovh'; kind: 'metal'; physicalId: string };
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

type VmCatalog = {
  imageId: pulumi.Output<string>;
  flavors: ReturnType<typeof ovh.getCloudInstanceFlavorsOutput>['flavors'];
};

const VM_IMAGE = 'Ubuntu 24.04';
const VM_PRIVATE_INTERFACE = 'ens4';
// NOTE: keyed by the active monitor so cached catalogs never leak across deployments or tests
const vmCatalogs = new WeakMap<object, Map<string, VmCatalog>>();

export function vm({
  flavor,
  region
}: {
  flavor: string;
  region?: OvhVrack['region'];
}): OvhMachine {
  return { provider: 'ovh', kind: 'vm', flavor, region };
}

export function metal({ serviceName }: { serviceName: string }): OvhMachine {
  return { provider: 'ovh', kind: 'metal', physicalId: serviceName };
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

  return {
    region,
    vlan: privateNetwork.vlanId,
    networkId: privateNetwork.id,
    subnetId: subnet.id
  };
}

function getVmCatalog({
  serviceName,
  region
}: {
  serviceName: string;
  region: OvhVrack['region'];
}): VmCatalog {
  const monitor = pulumi.runtime.getMonitor();
  const key = `${serviceName}\0${region}`;
  let catalogs = monitor ? vmCatalogs.get(monitor) : undefined;
  const cached = catalogs?.get(key);
  if (cached) return cached;

  const catalog = {
    imageId: ovh.getCloudInstanceImagesOutput({ serviceName, region }).images.apply((images) => {
      const image = images.find(({ name }) => name === VM_IMAGE);
      if (!image) throw new Error(`No ${VM_IMAGE} image in ${region}`);
      return image.id;
    }),
    flavors: ovh.getCloudInstanceFlavorsOutput({ serviceName, region }).flavors
  };
  if (monitor) {
    if (!catalogs) {
      catalogs = new Map();
      vmCatalogs.set(monitor, catalogs);
    }
    catalogs.set(key, catalog);
  }
  return catalog;
}

export function createMachine({ node, network, renderUserData, options }: MachineArgs<Ovh>) {
  if (node.machine.kind === 'metal') {
    // TODO: order servers through Pulumi once https://github.com/ovh/pulumi-ovh/issues/425 is fixed
    const { physicalId: serviceName } = node.machine;
    // NOTE: the provider hardcodes a 60-minute install wait and ignores custom timeouts
    const timeoutSeconds = 60 * 60;
    let userData;
    if (network) {
      const vrackId = new pulumi.Config().require('OvhVrackId');
      const vrackInterface = ovh.getServerOutput({ serviceName }).vnis.apply((interfaces) => {
        const vrackInterfaces = interfaces.filter(
          ({ enabled, mode }) => enabled && mode === 'vrack'
        );
        if (vrackInterfaces.length !== 1 || vrackInterfaces[0].nics.length !== 1) {
          throw new Error(`Expected one enabled vRack interface with one NIC on ${node.name}`);
        }
        return vrackInterfaces[0];
      });
      const attachment = new ovh.vrack.DedicatedServerInterface(
        `${node.name}-vrack`,
        { serviceName: vrackId, interfaceId: vrackInterface.uuid },
        {
          protect: options.protect,
          hooks: { beforeCreate: options.hooks?.beforeCreate },
          dependsOn: options.dependsOn,
          replaceOnChanges: ['interfaceId']
        }
      );

      userData = renderUserData({
        privateInterface: 'vrack',
        netplan: {
          ethernets: { private: { match: { macaddress: vrackInterface.nics[0] } } },
          vlans: {
            vrack: { id: network.vlan, link: 'private', addresses: [`${node.privateIp}/16`] }
          }
        },
        dependsOn: attachment,
        timeoutSeconds
      });
    } else {
      userData = renderUserData({ timeoutSeconds });
    }

    new ovh.dedicated.ServerReinstallTask(
      node.name,
      {
        serviceName,
        os: 'byoi_64',
        customizations: {
          hostname: node.hostname,
          imageUrl:
            'https://cloud-images.ubuntu.com/releases/noble/release-20261017/ubuntu-24.04-server-cloudimg-amd64.img',
          imageCheckSum: '04e8f2461a16a44e78a370284471f29616cdd9baf1893df25807b71f985b6c94',
          imageCheckSumType: 'sha256',
          imageType: 'qcow2',
          efiBootloaderPath: '\\efi\\ubuntu\\grubx64.efi',
          configDriveUserData: userData.apply((data) => Buffer.from(data).toString('base64'))
        }
      },
      { ...options, ignoreChanges: ['os', 'customizations'], replaceOnChanges: ['serviceName'] }
    );
    return;
  }

  const { flavor, region: machineRegion } = node.machine;
  if (network && machineRegion) throw new Error(`${node.name} takes its region from the vRack`);
  const region = network?.region ?? machineRegion;
  if (!region) throw new Error(`${node.name} needs a region on the tailnet`);

  const serviceName = new pulumi.Config().require('OvhCloudProjectId');
  const { imageId, flavors } = getVmCatalog({ serviceName, region });
  const flavorId = flavors.apply((flavors) => {
    const regionFlavor = flavors.find(({ name }) => name === flavor);
    if (!regionFlavor) throw new Error(`No ${flavor} flavor in ${region}`);
    return regionFlavor.id;
  });

  const userData = network
    ? renderUserData({
        privateInterface: VM_PRIVATE_INTERFACE,
        netplan: {
          ethernets: {
            [VM_PRIVATE_INTERFACE]: {
              dhcp4: true,
              'dhcp4-overrides': { 'use-routes': false, 'use-dns': false }
            }
          }
        }
      })
    : renderUserData();

  new ovh.CloudInstance(
    node.name,
    {
      serviceName,
      region,
      name: node.hostname,
      flavorId,
      imageId,
      networks: [
        { autoAssignPublicIp: true },
        ...(network
          ? [{ networkId: network.networkId, subnetId: network.subnetId, ip: node.privateIp }]
          : [])
      ],
      // NOTE: OVHcloud takes user data base64-encoded
      userData: userData.apply((data) => Buffer.from(data).toString('base64'))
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
