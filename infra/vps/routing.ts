import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import * as pulumi from '@pulumi/pulumi';
import * as tailscale from '@pulumi/tailscale';
import { getRange, type Cluster, type Hardware, type Site } from './cluster.ts';

const configure = readFileSync(join(import.meta.dirname, 'routing.sh'), 'utf8');

export function configureRouting({
  network,
  site,
  server,
  install
}: {
  network: Cluster<Hardware>['network'];
  site?: Site;
  server: boolean;
  install: {
    privateInterface?: string;
    netplan?: pulumi.Input<Record<string, unknown>>;
    gateway?: pulumi.Input<string>;
    setup?: string;
  };
}) {
  const files: Record<string, pulumi.Input<string>> = {};
  const setup: string[] = [];
  if (install.netplan) {
    files['/etc/netplan/60-private.yaml'] = pulumi
      .output(install.netplan)
      .apply((plan) => JSON.stringify({ network: { version: 2, ...plan } }));
    setup.push('netplan apply');
  }
  if (network === 'tailnet') {
    const service = server ? 'k3s' : 'k3s-agent';
    files[`/etc/systemd/system/${service}.service.d/tailscale.conf`] =
      '[Unit]\nRequires=tailscale-online.target\nAfter=tailscale-online.target\n';
    setup.push('systemctl daemon-reload');
  }

  const direct = network !== 'tailnet' && network.provider !== undefined;
  const privateInterface = install.privateInterface ?? 'tailscale0';
  const options: Record<string, pulumi.Input<string>> = {
    NETWORK_SETUP: setup.join('\n    '),
    PRIVATE_INTERFACE: privateInterface,
    INTERNAL_INTERFACES: direct ? `"tailscale0", "${privateInterface}"` : '"tailscale0"',
    PRIVATE_INPUT: direct
      ? `iifname "${privateInterface}" ip saddr ${network.cidr} accept comment "Private network"`
      : '',
    FLANNEL_BACKEND: direct ? 'vxlan' : 'wireguard-native',
    SITE_CIDR: '',
    FLANNEL_CONFIG: '',
    ROUTE_FILTER: '',
    TAILSCALE_ROUTES: '',
    ROUTING_SETUP: ''
  };
  if (site && network !== 'tailnet') {
    const links = site.links ?? [];
    const local = [site.cidr, ...links.map(({ cidr }) => cidr)].join(', ');
    // NOTE: WireGuard subtracts its overhead from the smallest path, the Tailscale MTU.
    files['/etc/rancher/k3s/flannel.json'] =
      '{"Network":"10.42.0.0/16","Backend":{"Type":"wireguard","MTU":1280}}';
    options.SITE_CIDR = site.cidr;
    options.FLANNEL_CONFIG = ' --flannel-conf=/etc/rancher/k3s/flannel.json';
    options.PRIVATE_INPUT = `iifname "@private" ip saddr { ${local} } accept comment "Private network"`;
    options.ROUTE_FILTER = [
      `ip daddr { ${local} } oifname { "lo", "@private" } accept`,
      `ip daddr { ${local} } drop`,
      `ip daddr ${network.cidr} oifname != "tailscale0" drop`
    ].join('\n          ');
    options.TAILSCALE_ROUTES = ' --accept-routes --advertise-routes="$node_ip/32"';
    const prepare = install.privateInterface
      ? `/usr/lib/systemd/systemd-networkd-wait-online --ipv4 --interface=${install.privateInterface}`
      : install.setup;
    options.ROUTING_SETUP = pulumi.output(install.gateway).apply((via) => {
      const routes = via ? [{ cidr: site.cidr, via }, ...links] : links;
      const args = [network.cidr, site.cidr, ...routes.map(({ cidr, via }) => `${cidr},${via}`)];
      return [prepare, `set -- ${args.join(' ')}`, configure]
        .filter(Boolean)
        .join('\n')
        .replaceAll('\n', '\n    ');
    });
  }
  options.NETWORK_FILES = pulumi.all(files).apply((entries) =>
    Object.entries(entries)
      .map(([path, content]) =>
        JSON.stringify({
          path,
          permissions: '0600',
          encoding: 'b64',
          content: Buffer.from(content).toString('base64')
        })
      )
      .join('\n  - ')
  );
  return options;
}

export function approveRoute({
  name,
  hostname,
  tailnet,
  tags,
  machine,
  privateIp,
  site,
  hooks
}: {
  name: string;
  hostname: string;
  tailnet: string;
  tags: string[];
  machine: pulumi.CustomResource;
  privateIp: pulumi.Input<string>;
  site: Site;
  hooks: pulumi.ResourceHookBinding;
}) {
  const domain = `${hostname}.${tailnet}`;
  const device = tailscale.getDeviceOutput(
    { name: domain, waitFor: '15m' },
    { dependsOn: [machine] }
  );
  const deviceId = device.apply((peer) => {
    if (
      !peer.authorized ||
      peer.name !== domain ||
      peer.hostname !== hostname ||
      !tags.every((tag) => peer.tags.includes(tag))
    ) {
      throw new Error(`Unexpected Tailscale device for ${domain}`);
    }
    return peer.nodeId;
  });
  const routes = pulumi.output(privateIp).apply((ip) => {
    const route = `${ip}/32`;
    const address = getRange(route).start;
    const { start, end } = getRange(site.cidr);
    if (address <= start || address >= end) throw new Error(`${ip} is outside site ${site.cidr}`);
    return [route];
  });

  // NOTE: refresh can forget a deleted device's route, so pin its identity independently.
  const assignment = new pulumi.Stash(
    `${name}-owner`,
    { input: { deviceId, routes } },
    { protect: false, retainOnDelete: false, hooks, dependsOn: [machine] }
  );

  // NOTE: retiring nodes need their routes through drain. Deleting the device removes its approval.
  return new tailscale.DeviceSubnetRoutes(
    name,
    { deviceId, routes },
    { protect: false, retainOnDelete: true, dependsOn: [assignment] }
  );
}
