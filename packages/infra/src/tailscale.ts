async function tailscaleApiToken({
  clientId,
  clientSecret
}: {
  clientId: string;
  clientSecret: string;
}): Promise<string> {
  const response = await fetch('https://api.tailscale.com/api/v2/oauth/token', {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({
      grant_type: 'client_credentials',
      client_id: clientId,
      client_secret: clientSecret
    })
  });
  if (!response.ok) {
    throw new Error(
      `Tailscale OAuth token exchange failed: ${response.status} ${response.statusText}`
    );
  }
  const { access_token: accessToken } = (await response.json()) as { access_token: string };
  return accessToken;
}

type Device = { nodeId: string; hostname: string; tags?: string[] };

export async function deleteTailscaleDevices({
  clientId,
  clientSecret,
  matches
}: {
  clientId: string;
  clientSecret: string;
  matches: (device: Device) => boolean | undefined;
}) {
  const accessToken = await tailscaleApiToken({ clientId, clientSecret });
  const headers = { Authorization: `Bearer ${accessToken}` };
  const response = await fetch('https://api.tailscale.com/api/v2/tailnet/-/devices', { headers });
  if (!response.ok) {
    throw new Error(`Listing Tailscale devices failed: ${response.status} ${response.statusText}`);
  }
  const { devices } = (await response.json()) as { devices: Device[] };

  await Promise.all(
    devices.filter(matches).map(async ({ nodeId, hostname }) => {
      const response = await fetch(`https://api.tailscale.com/api/v2/device/${nodeId}`, {
        method: 'DELETE',
        headers
      });
      if (!response.ok && response.status !== 404) {
        throw new Error(
          `Deleting Tailscale device ${hostname} failed: ${response.status} ${response.statusText}`
        );
      }
    })
  );
}
