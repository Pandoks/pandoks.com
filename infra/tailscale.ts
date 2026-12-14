import type * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import stringify from 'json-stringify-pretty-compact';
import { isProduction, isCoreStack, STAGE_NAME } from '@pandoks.com/infra/stack';

export const hubTailscaleServices = [
  {
    name: 'cliproxyapi',
    comment: 'CLIProxyAPI on the homelab hub',
    ports: ['tcp:443'],
    src: ['*']
  },
  { name: 'beszel', comment: 'Beszel monitoring hub', ports: ['tcp:443'], src: ['*'] },
  { name: 'artex', comment: 'ARTEX on the homelab hub', ports: ['tcp:443'], src: ['*'] },
  {
    name: 'mcphub',
    comment: 'MCPHub on the homelab hub',
    ports: ['tcp:443'],
    src: ['autogroup:member', 'tag:ssh']
  },
  {
    name: 'protonmail-bridge',
    comment: 'Proton Mail Bridge IMAP and SMTP on the homelab hub',
    ports: ['tcp:1143', 'tcp:1025'],
    src: ['*']
  }
];

export const TAILNET_DNS_NAME = 'tailb2c81d.ts.net';

// NOTE: the ACL and settings span the whole tailnet, so production owns them for every stack.
export let tailscaleAcl: tailscale.Acl | undefined;
if (isProduction) {
  new tailscale.TailnetSettings('TailscaleSettings', {
    httpsEnabled: true
  });

  tailscaleAcl = new tailscale.Acl('TailscaleAcl', {
    overwriteExistingContent: true,
    acl: stringify(
      {
        nodeAttrs: [
          {
            target: ['tag:funnel'],
            attr: ['funnel']
          }
        ],
        autoApprovers: {
          services: Object.fromEntries(
            hubTailscaleServices.map(({ name }) => [`svc:${name}`, ['tag:hub']])
          )
        },
        grants: [
          { src: ['*'], dst: ['*'], ip: ['*'] },
          ...hubTailscaleServices.map(({ name, ports, src }) => ({
            src,
            dst: [`svc:${name}`],
            ip: ports
          })),
          {
            src: ['tag:ci'],
            dst: ['tag:k8s-operator'],
            app: {
              'tailscale.com/cap/kubernetes': [
                {
                  impersonate: { groups: ['argocd-deployer'] }
                }
              ]
            }
          },
          {
            src: ['tag:ci-production'],
            dst: ['tag:k8s-operator'],
            app: {
              'tailscale.com/cap/kubernetes': [
                {
                  impersonate: { groups: ['node-drainer'] }
                }
              ]
            }
          }
        ],
        ssh: [
          {
            action: 'check',
            src: ['autogroup:member'],
            dst: ['autogroup:self'],
            users: ['autogroup:nonroot', 'root']
          },
          {
            action: 'check',
            src: ['pandoks@github'],
            dst: ['tag:hetzner', 'tag:ovh', 'tag:ec2'],
            users: ['autogroup:nonroot', 'root']
          },
          {
            action: 'check',
            src: ['autogroup:member'],
            dst: ['tag:ssh'],
            users: ['autogroup:nonroot']
          },
          // NOTE: tailscale doesn't allow check mode from tagged devices
          {
            action: 'accept',
            src: ['tag:ssh'],
            dst: ['tag:ssh'],
            users: ['autogroup:nonroot']
          }
        ],
        tagOwners: {
          'tag:funnel': ['pandoks@github'],
          'tag:hetzner': ['pandoks@github'],
          'tag:ovh': ['pandoks@github'],
          'tag:ec2': ['pandoks@github'],
          'tag:k8s-operator': ['tag:k8s-operator'],
          'tag:k8s': ['tag:k8s-operator'],
          'tag:control-plane': ['pandoks@github'],
          'tag:worker': ['pandoks@github'],
          'tag:dev': ['pandoks@github', 'tag:k8s-operator'],
          'tag:prod': ['pandoks@github', 'tag:k8s-operator'],
          'tag:ci': ['pandoks@github'],
          'tag:ci-production': ['pandoks@github'],
          'tag:hub': ['pandoks@github'],
          'tag:ssh': ['pandoks@github']
        }
      },
      { maxLength: 80, indent: 2 }
    )
  });
}

// NOTE: only core stacks (production, dev) have a tag:<stage> in the ACL.
export const kubernetesOperatorOauthClient = isCoreStack
  ? new tailscale.OauthClient(
      `${STAGE_NAME}TailscaleKubernetesOperatorOauthClient`.replace(/^./, (char) =>
        char.toUpperCase()
      ),
      {
        description: `${STAGE_NAME} k8s operator`,
        scopes: ['devices:core', 'auth_keys', 'services'],
        tags: ['tag:k8s-operator', `tag:${STAGE_NAME}`]
      },
      { dependsOn: tailscaleAcl }
    )
  : undefined;

export const outputs: Record<string, pulumi.Output<string>> = kubernetesOperatorOauthClient
  ? {
      KubernetesTailscaleOauthClientId: kubernetesOperatorOauthClient.id,
      KubernetesTailscaleOauthClientSecret: kubernetesOperatorOauthClient.key
    }
  : {};
