import * as digitalocean from '@pulumi/digitalocean';
import { createDeploymentCache } from '@pandoks.com/infra/stack';
import type { Site } from './cluster.ts';
import type { MachineArgs } from './nodes.ts';

type DigitalOceanMachine = { provider: 'digitalocean'; size: string; region: string };
type DigitalOceanVpc = Site & { provider: 'digitalocean'; vpcUuid?: string };
export type DigitalOcean = { machine: DigitalOceanMachine; site: DigitalOceanVpc };

const VM_IMAGE = 'ubuntu-24-04-x64';
const ALL_ADDRESSES = ['0.0.0.0/0', '::/0'];
const getTag = createDeploymentCache<digitalocean.Tag>();
const getFirewall = createDeploymentCache<digitalocean.Firewall>();
const getVpc = createDeploymentCache<ReturnType<typeof digitalocean.getVpcOutput>>();

export function vm({ size, region }: Omit<DigitalOceanMachine, 'provider'>): DigitalOceanMachine {
  return { provider: 'digitalocean', size, region };
}

export function vpc({ cidr, vpcUuid, links }: Omit<DigitalOceanVpc, 'provider'>): DigitalOceanVpc {
  return { provider: 'digitalocean', cidr, vpcUuid, links };
}

export function createMachine({
  partial,
  node,
  renderUserData,
  options
}: MachineArgs<DigitalOcean>) {
  const { site } = node;
  const { size, region } = node.machine;

  const [cluster] = node.name.split('-');
  const suffix = site ? `-${site.cidr.split('/')[0].replaceAll('.', '-')}` : '';
  const tagName = `${cluster}-digitalocean-tag${suffix}`;
  const firewallName = `${cluster}-digitalocean-firewall${suffix}`;
  if (partial && !partial.resources.has(tagName)) return partial.release();
  const sharedOptions = { protect: options.protect, retainOnDelete: options.retainOnDelete };
  const tag = getTag(
    tagName,
    () => new digitalocean.Tag(tagName, {}, { ...sharedOptions, dependsOn: options.dependsOn })
  );
  if (partial && !partial.resources.has(firewallName)) {
    return partial.release({ dependsOn: tag });
  }
  const inboundRules = [{ protocol: 'udp', portRange: '41641', sourceAddresses: ALL_ADDRESSES }];
  if (site) {
    const sourceAddresses = [site.cidr, ...(site.links ?? []).map(({ cidr }) => cidr)];
    inboundRules.push(
      { protocol: 'udp', portRange: '51820', sourceAddresses },
      ...['2379-2381', '6443', '9100', '10250', '30080', '30443'].map((portRange) => ({
        protocol: 'tcp',
        portRange,
        sourceAddresses
      }))
    );
  }
  const firewall = getFirewall(
    firewallName,
    () =>
      new digitalocean.Firewall(
        firewallName,
        {
          tags: [tag.id],
          inboundRules,
          outboundRules: [
            { protocol: 'tcp', portRange: '1-65535', destinationAddresses: ALL_ADDRESSES },
            { protocol: 'udp', portRange: '1-65535', destinationAddresses: ALL_ADDRESSES },
            { protocol: 'icmp', destinationAddresses: ALL_ADDRESSES }
          ]
        },
        sharedOptions
      )
  );

  if (partial) return partial.release({ dependsOn: firewall });

  const vpcUuid =
    site && !node.retiring
      ? getVpc(site.vpcUuid ? `id\0${site.vpcUuid}` : `region\0${region}`, () =>
          digitalocean.getVpcOutput(site.vpcUuid ? { id: site.vpcUuid } : { region })
        ).apply(({ id, ipRange, region: vpcRegion }) => {
          if (vpcRegion !== region || ipRange !== site.cidr) {
            throw new Error(`Expected VPC ${id} in ${region} on ${site.cidr}`);
          }
          return id;
        })
      : site?.vpcUuid;

  const machine = new digitalocean.Droplet(
    node.name,
    {
      name: node.hostname,
      image: VM_IMAGE,
      size,
      region,
      vpcUuid,
      tags: firewall.tags,
      userData: renderUserData({ dependsOn: firewall })
    },
    { ...options, ignoreChanges: ['userData', 'image'], replaceOnChanges: ['size'] }
  );

  if (!site) return machine;
  const privateIp = machine.ipv4AddressPrivate.apply((address) => {
    if (!node.retiring && !address) throw new Error(`No private IPv4 address for ${node.name}`);
    return address;
  });
  return { machine, privateIp };
}
