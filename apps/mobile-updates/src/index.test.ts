import { expect, test } from 'vitest';
import worker, { type Env } from './index';

const updates = new Map(
  ['ios', 'android'].map((platform) => [
    `app/${platform}/fingerprint`,
    {
      id: `${platform}-update`,
      manifest: JSON.stringify({ id: `${platform}-update` }),
      manifestSignature: `${platform}-manifest-signature`,
      noUpdateSignature: `${platform}-no-update-signature`
    }
  ])
);

const env = {
  MOBILE_UPDATES_MANIFESTS: {
    get: (key: string) => Promise.resolve(updates.get(key) ?? null)
  } as unknown as KVNamespace
} satisfies Env;

function checkForUpdate(path: string, headers: Record<string, string>) {
  return worker.fetch(new Request(`https://mobile-updates.test${path}`, { headers }), env);
}

async function readPart(response: Response) {
  const boundary = /boundary=(.+)$/.exec(response.headers.get('content-type')!)![1];
  const [part] = (await response.text()).split(`--${boundary}`).slice(1, -1);
  const [headers, body] = part.slice(2, -2).split('\r\n\r\n');
  return {
    name: /name="([^"]+)"/.exec(headers)![1],
    signatureHeader: /^expo-signature: (.+)$/m.exec(headers)![1],
    body
  };
}

test('serves the signed manifest for the phone platform and runtime version', async () => {
  for (const platform of ['ios', 'android']) {
    const response = await checkForUpdate('/app', {
      'expo-platform': platform,
      'expo-runtime-version': 'fingerprint'
    });
    expect(response.headers.get('expo-protocol-version')).toBe('1');
    expect(await readPart(response)).toEqual({
      name: 'manifest',
      signatureHeader: `sig="${platform}-manifest-signature", keyid="main", alg="rsa-v1_5-sha256"`,
      body: JSON.stringify({ id: `${platform}-update` })
    });
  }
});

test('tells a phone already running the update that there is none', async () => {
  const response = await checkForUpdate('/app', {
    'expo-platform': 'ios',
    'expo-runtime-version': 'fingerprint',
    'expo-current-update-id': 'ios-update'
  });
  expect(await readPart(response)).toEqual({
    name: 'directive',
    signatureHeader: 'sig="ios-no-update-signature", keyid="main", alg="rsa-v1_5-sha256"',
    body: '{"type":"noUpdateAvailable"}'
  });
});

test('answers an unpublished app or runtime version with no content', async () => {
  for (const [path, runtimeVersion] of [
    ['/app', 'older-fingerprint'],
    ['/other-app', 'fingerprint']
  ]) {
    const response = await checkForUpdate(path, {
      'expo-platform': 'ios',
      'expo-runtime-version': runtimeVersion
    });
    expect(response.status).toBe(204);
    expect(response.headers.get('expo-protocol-version')).toBe('1');
  }
});

test('rejects a missing runtime version or an unknown platform', async () => {
  for (const headers of [
    { 'expo-platform': 'ios' } as Record<string, string>,
    { 'expo-platform': 'web', 'expo-runtime-version': 'fingerprint' }
  ]) {
    expect((await checkForUpdate('/app', headers)).status).toBe(400);
  }
});

test('rejects non-GET requests and invalid app slugs', async () => {
  const methodResponse = await worker.fetch(
    new Request('https://mobile-updates.test/app', {
      method: 'POST',
      headers: { 'expo-platform': 'ios', 'expo-runtime-version': 'fingerprint' }
    }),
    env
  );
  expect(methodResponse.status).toBe(405);
  expect(methodResponse.headers.get('allow')).toBe('GET');

  for (const path of ['/', '/a/b']) {
    const response = await checkForUpdate(path, {
      'expo-platform': 'ios',
      'expo-runtime-version': 'fingerprint'
    });
    expect(response.status).toBe(404);
  }
});
