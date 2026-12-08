import * as pulumi from '@pulumi/pulumi';
import * as aws from '@pulumi/aws';
import { isDev } from '@pandoks.com/infra/stack';

const DEFAULT_POLICY_ARNS: string[] = [aws.iam.ManagedPolicy.AdministratorAccess];

export const outputs: Record<string, pulumi.Output<string> | string[]> = {};

if (isDev) {
  const config = new pulumi.Config();
  const caCertificate = config.require('DeviceLoginCaCertificate');
  const deviceNames = config.getObject<string[]>('DeviceLoginDeviceNames') ?? [];
  const revokedDeviceNames = config.getObject<string[]>('DeviceLoginRevokedDeviceNames') ?? [];
  const policyArns = config.getObject<string[]>('DeviceLoginPolicyArns') ?? DEFAULT_POLICY_ARNS;
  const hasDevices = deviceNames.length > 0;

  const overlap = deviceNames.filter((name) => revokedDeviceNames.includes(name));
  if (overlap.length > 0) {
    throw new Error(`DeviceLoginDeviceNames cannot include revoked devices: ${overlap.join(', ')}`);
  }

  const trustAnchor = new aws.rolesanywhere.TrustAnchor('DeviceLoginTrustAnchor', {
    name: 'device-login',
    enabled: true,
    source: {
      sourceType: 'CERTIFICATE_BUNDLE',
      sourceData: {
        x509CertificateData: caCertificate
      }
    }
  });

  const assumeRolePolicy = aws.iam.getPolicyDocumentOutput({
    statements: [
      {
        effect: hasDevices ? 'Allow' : 'Deny',
        principals: [{ type: 'Service', identifiers: ['rolesanywhere.amazonaws.com'] }],
        actions: ['sts:AssumeRole', 'sts:TagSession', 'sts:SetSourceIdentity'],
        ...(hasDevices && {
          conditions: [
            {
              test: 'ArnEquals',
              variable: 'aws:SourceArn',
              values: [trustAnchor.arn]
            },
            {
              test: 'StringEquals',
              variable: 'aws:PrincipalTag/x509Subject/CN',
              values: deviceNames
            }
          ]
        })
      },
      ...(hasDevices && revokedDeviceNames.length > 0
        ? [
            {
              effect: 'Deny',
              principals: [{ type: 'Service', identifiers: ['rolesanywhere.amazonaws.com'] }],
              actions: ['sts:AssumeRole', 'sts:TagSession', 'sts:SetSourceIdentity'],
              conditions: [
                {
                  test: 'StringEquals',
                  variable: 'aws:PrincipalTag/x509Subject/CN',
                  values: revokedDeviceNames
                }
              ]
            }
          ]
        : [])
    ]
  });

  const role = new aws.iam.Role('DeviceLoginRole', {
    name: 'device-login',
    assumeRolePolicy: assumeRolePolicy.json
  });

  for (const policyArn of policyArns) {
    new aws.iam.RolePolicyAttachment(
      `DeviceLoginRolePolicyAttachment-${policyArn.replace(/^arn:aws:iam::/, '')}`,
      {
        role: role.name,
        policyArn
      }
    );
  }

  const profile = new aws.rolesanywhere.Profile('DeviceLoginProfile', {
    name: 'device-login',
    enabled: hasDevices,
    roleArns: hasDevices ? [role.arn] : []
  });

  outputs.DeviceLoginTrustAnchorArn = trustAnchor.arn;
  outputs.DeviceLoginProfileArn = profile.arn;
  outputs.DeviceLoginRoleArn = role.arn;
  outputs.DeviceLoginDeviceNames = deviceNames;
  outputs.DeviceLoginRevokedDeviceNames = revokedDeviceNames;
}
