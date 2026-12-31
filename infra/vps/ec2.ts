import * as aws from '@pulumi/aws';
import { createDeploymentCache } from '@pandoks.com/infra/stack';
import { getRange, type Site } from './cluster.ts';
import type { MachineArgs } from './nodes.ts';

type Ec2Machine = {
  provider: 'ec2';
  instanceType: string;
  ami: string;
  subnetId: string;
  securityGroupIds: [string, ...string[]];
};
type Ec2Vpc = Site & { provider: 'ec2'; vpcId?: string };
export type Ec2 = { machine: Ec2Machine; site: Ec2Vpc };

const getCachedGateway = createDeploymentCache<Promise<string>>();

export function vm({
  instanceType,
  ami,
  subnetId,
  securityGroupIds
}: Omit<Ec2Machine, 'provider'>): Ec2Machine {
  return { provider: 'ec2', instanceType, ami, subnetId, securityGroupIds };
}

export function vpc({ cidr, vpcId, links }: Omit<Ec2Vpc, 'provider'>): Ec2Vpc {
  return { provider: 'ec2', cidr, vpcId, links };
}

function getGateway({ site, subnetId }: { site: Ec2Vpc; subnetId: string }) {
  return getCachedGateway(`${site.vpcId || ''}\0${site.cidr}\0${subnetId}`, async () => {
    const [network, subnet, tables] = await Promise.all([
      aws.ec2.getVpc(site.vpcId ? { id: site.vpcId } : { default: true }),
      aws.ec2.getSubnet({ id: subnetId }),
      aws.ec2.getRouteTables({ filters: [{ name: 'association.subnet-id', values: [subnetId] }] })
    ]);

    const range = getRange(site.cidr);
    const { start, end } = getRange(subnet.cidrBlock);
    if (
      network.cidrBlock !== site.cidr ||
      subnet.vpcId !== network.id ||
      start < range.start ||
      end > range.end
    ) {
      throw new Error(`Expected subnet ${subnetId} in VPC ${network.id} on ${site.cidr}`);
    }

    await aws.ec2.getRoute({
      routeTableId: tables.ids[0] ?? network.mainRouteTableId,
      destinationCidrBlock: site.cidr,
      gatewayId: 'local'
    });

    const [base] = subnet.cidrBlock.split('/');
    return base.replace(/\d+$/, (octet) => String(Number(octet) + 1));
  });
}

export function createMachine({ partial, node, renderUserData, options }: MachineArgs<Ec2>) {
  if (partial) return partial.release();
  const { site } = node;
  const { instanceType, ami, subnetId, securityGroupIds } = node.machine;

  const machine = new aws.ec2.Instance(
    node.name,
    {
      instanceType,
      ami,
      subnetId,
      vpcSecurityGroupIds: securityGroupIds,
      disableApiTermination: options.protect,
      rootBlockDevice: { encrypted: true },
      metadataOptions: { httpTokens: 'required', httpPutResponseHopLimit: 1 },
      userData:
        site && !node.retiring
          ? renderUserData({ gateway: getGateway({ site, subnetId }) })
          : renderUserData(),
      tags: { Name: node.hostname }
    },
    { ...options, ignoreChanges: ['userData'], replaceOnChanges: ['instanceType'] }
  );
  return site ? { machine, privateIp: machine.privateIp } : machine;
}
