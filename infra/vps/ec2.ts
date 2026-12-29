import * as aws from '@pulumi/aws';
import type { MachineArgs } from './nodes.ts';

type Ec2Machine = {
  provider: 'ec2';
  instanceType: string;
  ami: string;
  subnetId: string;
  securityGroupIds: [string, ...string[]];
};
export type Ec2 = { machine: Ec2Machine };

export function vm({
  instanceType,
  ami,
  subnetId,
  securityGroupIds
}: Omit<Ec2Machine, 'provider'>): Ec2Machine {
  return { provider: 'ec2', instanceType, ami, subnetId, securityGroupIds };
}

export function createMachine({ partial, node, renderUserData, options }: MachineArgs<Ec2>) {
  if (partial) return partial.release();
  const { instanceType, ami, subnetId, securityGroupIds } = node.machine;

  return new aws.ec2.Instance(
    node.name,
    {
      instanceType,
      ami,
      subnetId,
      vpcSecurityGroupIds: securityGroupIds,
      disableApiTermination: options.protect,
      rootBlockDevice: { encrypted: true },
      metadataOptions: { httpTokens: 'required', httpPutResponseHopLimit: 1 },
      userData: renderUserData(),
      tags: { Name: node.hostname }
    },
    { ...options, ignoreChanges: ['userData'], replaceOnChanges: ['instanceType'] }
  );
}
