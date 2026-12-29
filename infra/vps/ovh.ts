import * as pulumi from '@pulumi/pulumi';
import * as ovh from '@ovhcloud/pulumi-ovh';
import type { MachineArgs } from './nodes.ts';

type OvhMachine =
  | { provider: 'ovh'; kind: 'vm'; flavor: string }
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

const VM_IMAGE = 'Ubuntu 24.04';
const VM_PRIVATE_INTERFACE = 'ens4';
const METAL_PRIVATE_INTERFACE = 'vrack';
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

export function metal({ serviceName }: { serviceName: string }): OvhMachine {
  return { provider: 'ovh', kind: 'metal', physicalId: serviceName };
}

export function vrack({ cidr, vlan, region }: Omit<OvhVrack, 'provider'>): OvhVrack {
  return { provider: 'ovh', cidr, vlan, region };
}

export function createNetwork({ name, network }: { name: string; network: OvhVrack }) {
  const { region, cidr, vlan } = network;
  const serviceName = new pulumi.Config().require('OvhCloudProjectId');
  const ipPrefix = cidr.split('.').slice(0, 2).join('.');
  const resourceName = `${name}-${region.toLowerCase()}`;
  let vrackId: pulumi.Output<string> | undefined;
  let privateNetwork: ReturnType<typeof createPrivateNetwork> | undefined;
  let virtualMachines: ReturnType<typeof createVmResources> | undefined;

  function createPrivateNetwork() {
    const vrack = new ovh.CloudNetworkPrivateVrack(`${resourceName}-network`, {
      serviceName,
      region,
      name: `k3s-${name}`,
      vlanId: vlan
    });
    const subnet = new ovh.CloudNetworkPrivateVrackSubnet(`${resourceName}-subnet`, {
      serviceName,
      networkId: vrack.id,
      region,
      name: `k3s-${name}`,
      cidr,
      dhcpEnabled: true,
      // NOTE: OVHcloud's own ports take .0.x, clear of node numbers and MetalLB in .1.x
      allocationPools: [{ start: `${ipPrefix}.0.2`, end: `${ipPrefix}.0.254` }]
    });

    return { vlan: vrack.vlanId, networkId: vrack.id, subnetId: subnet.id };
  }

  function createVmResources() {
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
      securityGroupId: securityGroup.id,
      imageId,
      flavors: ovh.getCloudInstanceFlavorsOutput({ serviceName, region }).flavors
    };
  }

  return {
    get vrackId() {
      vrackId ??= ovh.cloudproject.getVRackOutput({ serviceName }).apply(({ id }) => {
        if (!id) throw new Error(`No vRack linked to OVHcloud project ${serviceName}`);
        return id;
      });
      return vrackId;
    },
    get privateNetwork() {
      return (privateNetwork ??= createPrivateNetwork());
    },
    get virtualMachines() {
      return (virtualMachines ??= createVmResources());
    }
  };
}

export function createMachine({
  partial,
  node,
  network,
  renderUserData,
  options
}: MachineArgs<Ovh>) {
  if (node.machine.kind === 'metal') {
    // TODO: order servers through Pulumi once https://github.com/ovh/pulumi-ovh/issues/425 is fixed
    const { physicalId: serviceName } = node.machine;
    // NOTE: the provider hardcodes a 60-minute install wait and ignores custom timeouts
    const installTimeoutSeconds = 60 * 60;
    if (partial && !partial.resources.has(`${node.name}-vrack`)) {
      return partial.release({ installTimeoutSeconds });
    }
    const vrackInterface = ovh.getServerOutput({ serviceName }).vnis.apply((interfaces) => {
      const vrackInterfaces = interfaces.filter(({ enabled, mode }) => enabled && mode === 'vrack');
      if (vrackInterfaces.length !== 1 || vrackInterfaces[0].nics.length !== 1) {
        throw new Error(`Expected one enabled vRack interface with one NIC on ${node.name}`);
      }
      return vrackInterfaces[0];
    });
    const attachment = new ovh.vrack.DedicatedServerInterface(
      `${node.name}-vrack`,
      { serviceName: network.vrackId, interfaceId: vrackInterface.uuid },
      {
        protect: options.protect,
        retainOnDelete: options.retainOnDelete,
        hooks: { beforeCreate: options.hooks?.beforeCreate },
        dependsOn: options.dependsOn
      }
    );

    if (partial) return partial.release({ dependsOn: attachment, installTimeoutSeconds });
    const userData = renderUserData({
      privateInterface: METAL_PRIVATE_INTERFACE,
      netplan: {
        ethernets: { private: { match: { macaddress: vrackInterface.nics[0] } } },
        vlans: {
          [METAL_PRIVATE_INTERFACE]: {
            id: network.privateNetwork.vlan,
            link: 'private',
            addresses: [`${node.privateIp}/16`]
          }
        }
      },
      dependsOn: attachment,
      installTimeoutSeconds
    });
    return new ovh.dedicated.ServerReinstallTask(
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
      { ...options, ignoreChanges: ['os', 'customizations'] }
    );
  }

  if (partial) return partial.release();

  const { networkId, subnetId } = network.privateNetwork;
  const { serviceName, region, imageId, securityGroupId, flavors } = network.virtualMachines;
  const { flavor } = node.machine;
  const flavorId = flavors.apply((flavors) => {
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
      securityGroupIds: [securityGroupId],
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
