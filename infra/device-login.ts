import * as pulumi from '@pulumi/pulumi';
import * as aws from '@pulumi/aws';
import { isDev } from '@pandoks.com/infra/stack';

const SESSION_DURATION_SECONDS = 3600;
const DEFAULT_POLICY_ARNS: string[] = [aws.iam.ManagedPolicy.AdministratorAccess];

export const outputs: Record<string, pulumi.Output<string>> = {};

if (isDev) {
  const config = new pulumi.Config();
  const caCertificate = config.requireSecret('DeviceLoginCaCertificate');
  const deviceNames = config.requireObject<string[]>('DeviceLoginDeviceNames');
  const policyArns = config.getObject<string[]>('DeviceLoginPolicyArns') ?? DEFAULT_POLICY_ARNS;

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
        effect: 'Allow',
        principals: [{ type: 'Service', identifiers: ['rolesanywhere.amazonaws.com'] }],
        actions: ['sts:AssumeRole', 'sts:TagSession', 'sts:SetSourceIdentity'],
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
      }
    ]
  });

  const role = new aws.iam.Role('DeviceLoginRole', {
    name: 'device-login',
    maxSessionDuration: SESSION_DURATION_SECONDS,
    assumeRolePolicy: assumeRolePolicy.json
  });

  for (const policyArn of policyArns) {
    new aws.iam.RolePolicyAttachment(
      `DeviceLoginRolePolicyAttachment-${policyArn.replace(/^.*:policy\//, '')}`,
      {
        role: role.name,
        policyArn
      }
    );
  }

  const profile = new aws.rolesanywhere.Profile('DeviceLoginProfile', {
    name: 'device-login',
    enabled: true,
    durationSeconds: SESSION_DURATION_SECONDS,
    roleArns: [role.arn]
  });

  outputs.DeviceLoginTrustAnchorArn = trustAnchor.arn;
  outputs.DeviceLoginProfileArn = profile.arn;
  outputs.DeviceLoginRoleArn = role.arn;
}
