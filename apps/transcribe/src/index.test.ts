import { createHash } from 'node:crypto';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { createTestHarness, type TestHarness } from 'wrangler';

const TEST_TOKEN = 'test-bearer-token-value';
const SAMPLE_AUDIO = new Uint8Array([0x00, 0x00, 0x00, 0x20, 0x66, 0x74, 0x79, 0x70, 0x4d, 0x34]);

const AI_STUB_SOURCE = `
import { WorkerEntrypoint } from 'cloudflare:workers';

const EMPTY_OUTPUT = {
  results: { channels: [{ alternatives: [{ transcript: '', words: [] }] }] }
};

let nextOutput = EMPTY_OUTPUT;
let nextError = null;
const calls = [];

export default class AiStub extends WorkerEntrypoint {
  async run(model, input) {
    const reader = input.audio.body.getReader();
    const chunks = [];
    let byteLength = 0;
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      chunks.push(value);
      byteLength += value.byteLength;
    }

    const bytes = new Uint8Array(byteLength);
    let offset = 0;
    for (const chunk of chunks) {
      bytes.set(chunk, offset);
      offset += chunk.byteLength;
    }

    const digest = await crypto.subtle.digest('SHA-256', bytes);
    const sha256 = [...new Uint8Array(digest)]
      .map((byte) => byte.toString(16).padStart(2, '0'))
      .join('');

    calls.push({
      model,
      contentType: input.audio.contentType,
      byteLength,
      sha256,
      smartFormat: input.smart_format,
      hasKeyterm: 'keyterm' in input,
      keyterm: input.keyterm
    });

    if (nextError !== null) {
      throw new Error(nextError);
    }
    return nextOutput;
  }

  configure(options) {
    nextOutput = options.output ?? EMPTY_OUTPUT;
    nextError = options.error ?? null;
  }

  getCalls() {
    return calls;
  }

  reset() {
    calls.length = 0;
    nextOutput = EMPTY_OUTPUT;
    nextError = null;
  }
}
`;

interface RecordedAiCall {
  model: string;
  contentType: string;
  byteLength: number;
  sha256: string;
  smartFormat: boolean;
  hasKeyterm: boolean;
  keyterm?: string;
}

interface AiStubRpc {
  configure(options: {
    output?: Ai_Cf_Deepgram_Nova_3_Output;
    error?: string | null;
  }): Promise<void>;
  getCalls(): Promise<RecordedAiCall[]>;
  reset(): Promise<void>;
}

let tempDirectory: string;
let server: TestHarness;
let baseUrl: URL;
let aiStub: AiStubRpc;
let store: KVNamespace;

beforeAll(async () => {
  tempDirectory = await mkdtemp(join(tmpdir(), 'transcribe-test-'));
  const stubPath = join(tempDirectory, 'ai-stub.mjs');
  await writeFile(stubPath, AI_STUB_SOURCE);

  server = createTestHarness({
    root: tempDirectory,
    workers: [
      {
        config: {
          name: 'transcribe',
          main: resolve(import.meta.dirname, 'index.ts'),
          compatibility_date: '2026-11-04',
          kv_namespaces: [{ binding: 'STORE', id: 'store' }],
          services: [{ binding: 'AI', service: 'ai-stub' }],
          vars: { AUTH_TOKEN: TEST_TOKEN }
        }
      },
      {
        config: {
          name: 'ai-stub',
          main: stubPath,
          compatibility_date: '2026-11-04'
        }
      }
    ]
  });

  ({ url: baseUrl } = await server.listen());
  aiStub = (await server.getWorker('ai-stub').getExport()) as unknown as AiStubRpc;
  const env = await server.getWorker<{ STORE: KVNamespace }>('transcribe').getEnv();
  store = env.STORE;
}, 30_000);

beforeEach(async () => {
  await aiStub.reset();
  const { keys } = await store.list();
  await Promise.all(keys.map((key) => store.delete(key.name)));
});

afterAll(async () => {
  await server?.close();
  if (tempDirectory) {
    await rm(tempDirectory, { recursive: true, force: true });
  }
});

function postCorrections(pairs: Record<string, unknown>) {
  return fetch(new URL('/corrections', baseUrl), {
    method: 'POST',
    headers: {
      authorization: `Bearer ${TEST_TOKEN}`,
      'content-type': 'application/json'
    },
    body: JSON.stringify(pairs)
  });
}

function postAudio(body: Uint8Array, contentType: string) {
  const headers: Record<string, string> = { authorization: `Bearer ${TEST_TOKEN}` };
  if (contentType) headers['content-type'] = contentType;
  return fetch(new URL('/transcribe', baseUrl), {
    method: 'POST',
    headers,
    body
  });
}

function sha256Hex(bytes: Uint8Array): string {
  return createHash('sha256').update(bytes).digest('hex');
}

describe('routing and auth', () => {
  it('returns 200 on GET /health without auth', async () => {
    const response = await fetch(new URL('/health', baseUrl));
    expect(response.status).toBe(200);
    expect(await response.json()).toEqual({ ok: true });
  });

  it.each([
    ['GET', '/unknown'],
    ['GET', '/transcribe'],
    ['GET', '/corrections'],
    ['POST', '/health'],
    ['POST', '/unknown']
  ])('returns 404 on %s %s', async (method, path) => {
    const response = await fetch(new URL(path, baseUrl), { method });
    expect(response.status).toBe(404);
  });

  it.each(['/transcribe', '/corrections'])(
    'returns 401 on POST %s for missing, non-Bearer, wrong, and same-length wrong tokens',
    async (path) => {
      const body = path === '/corrections' ? JSON.stringify({ gosti: 'Ghostty' }) : SAMPLE_AUDIO;
      const contentType = path === '/corrections' ? 'application/json' : 'audio/mp4';

      for (const authorization of [
        undefined,
        `Basic ${TEST_TOKEN}`,
        `Bearer ${TEST_TOKEN}x`,
        `Bearer ${'x'.repeat(TEST_TOKEN.length)}`
      ]) {
        const headers: Record<string, string> = { 'content-type': contentType };
        if (authorization !== undefined) headers['authorization'] = authorization;

        const response = await fetch(new URL(path, baseUrl), {
          method: 'POST',
          headers,
          body
        });
        expect(response.status).toBe(401);
      }
    }
  );
});

describe('transcription', () => {
  it('forwards exact audio bytes and content type, returns raw and duration, and rejects a missing body or content type', async () => {
    await aiStub.configure({
      output: {
        results: {
          channels: [
            {
              alternatives: [
                {
                  transcript: 'Hello world',
                  words: [
                    { word: 'Hello', start: 0.1, end: 0.5 },
                    { word: 'world', start: 0.6, end: 4.72 }
                  ]
                }
              ]
            }
          ]
        }
      }
    });

    const emptyBody = await postAudio(new Uint8Array(0), 'audio/mp4');
    expect(emptyBody.status).toBe(400);

    const missingContentType = await postAudio(SAMPLE_AUDIO, '');
    expect(missingContentType.status).toBe(400);
    expect(await aiStub.getCalls()).toHaveLength(0);

    const m4aResponse = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(m4aResponse.status).toBe(200);
    expect(await m4aResponse.json()).toEqual({
      raw: 'Hello world',
      text: 'Hello world',
      duration: 4.72
    });

    const quicktimeBytes = new Uint8Array([0xde, 0xad, 0xbe, 0xef, 0x01, 0x02]);
    const qtaResponse = await postAudio(quicktimeBytes, 'audio/quicktime');
    expect(qtaResponse.status).toBe(200);

    const calls = await aiStub.getCalls();
    expect(calls).toHaveLength(2);
    expect(calls[0]).toMatchObject({
      model: '@cf/deepgram/nova-3',
      contentType: 'audio/mp4',
      byteLength: SAMPLE_AUDIO.byteLength,
      sha256: sha256Hex(SAMPLE_AUDIO),
      smartFormat: true
    });
    expect(calls[1]).toMatchObject({
      model: '@cf/deepgram/nova-3',
      contentType: 'audio/quicktime',
      byteLength: quicktimeBytes.byteLength,
      sha256: sha256Hex(quicktimeBytes),
      smartFormat: true
    });
  });

  it('maps corrupt or unsupported data errors to 415 and does not map other model errors to 415', async () => {
    await aiStub.configure({ error: 'AiError: 8007: corrupt or unsupported data' });
    const unsupportedResponse = await postAudio(SAMPLE_AUDIO, 'audio/quicktime');
    expect(unsupportedResponse.status).toBe(415);

    await aiStub.configure({ error: 'AiError: 8007: keyterm limit exceeded' });
    const otherModelError = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(otherModelError.status).toBe(500);
  });
});

describe('corrections and replacements', () => {
  it('stores multiple pairs in one call, applies whole-word Unicode replacements, and updates existing pairs', async () => {
    const firstStore = await postCorrections({
      ' Pandocs ': ' Pandoks ',
      gosti: 'Ghostty',
      'hammer   spoon': 'Hammerspoon',
      café: 'Cafe'
    });
    expect(firstStore.status).toBe(200);
    expect(await firstStore.json()).toEqual({
      pandocs: 'Pandoks',
      gosti: 'Ghostty',
      'hammer spoon': 'Hammerspoon',
      café: 'Cafe'
    });

    await aiStub.configure({
      output: {
        results: {
          channels: [
            {
              alternatives: [
                {
                  transcript:
                    'Pandocs met at café with Gosti and hammer   spoon, ignoring agostic, gosti2, 2gosti, _gosti, gosti_, sledgehammer spoon, caféine, and décafé.',
                  words: [{ word: 'décafé', start: 0.1, end: 1.25 }]
                }
              ]
            }
          ]
        }
      }
    });

    const firstTranscribe = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(firstTranscribe.status).toBe(200);
    expect(await firstTranscribe.json()).toEqual({
      raw: 'Pandocs met at café with Gosti and hammer   spoon, ignoring agostic, gosti2, 2gosti, _gosti, gosti_, sledgehammer spoon, caféine, and décafé.',
      text: 'Pandoks met at Cafe with Ghostty and Hammerspoon, ignoring agostic, gosti2, 2gosti, _gosti, gosti_, sledgehammer spoon, caféine, and décafé.',
      duration: 1.25
    });

    const updateStore = await postCorrections({ gosti: 'Ghostty App' });
    expect(updateStore.status).toBe(200);
    expect(await updateStore.json()).toEqual({ gosti: 'Ghostty App' });

    const secondTranscribe = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(secondTranscribe.status).toBe(200);
    expect(await secondTranscribe.json()).toEqual({
      raw: 'Pandocs met at café with Gosti and hammer   spoon, ignoring agostic, gosti2, 2gosti, _gosti, gosti_, sledgehammer spoon, caféine, and décafé.',
      text: 'Pandoks met at Cafe with Ghostty App and Hammerspoon, ignoring agostic, gosti2, 2gosti, _gosti, gosti_, sledgehammer spoon, caféine, and décafé.',
      duration: 1.25
    });
  });

  it('prefers longest phrase, avoids cascading, and treats $ and regex characters literally', async () => {
    const storeResponse = await postCorrections({
      foo: 'bar',
      'foo bar': 'FooBar',
      bar: 'WRONG',
      'c++': 'C++',
      'path var': '$PATH',
      'dollar seq': '$& $1 $$'
    });
    expect(storeResponse.status).toBe(200);

    await aiStub.configure({
      output: {
        results: {
          channels: [
            {
              alternatives: [
                {
                  transcript: 'Try foo bar, foo, c++, path var, and dollar seq in c++20.',
                  words: []
                }
              ]
            }
          ]
        }
      }
    });

    const response = await postAudio(SAMPLE_AUDIO, 'audio/quicktime');
    expect(response.status).toBe(200);
    expect(await response.json()).toEqual({
      raw: 'Try foo bar, foo, c++, path var, and dollar seq in c++20.',
      text: 'Try FooBar, bar, C++, $PATH, and $& $1 $$ in c++20.',
      duration: 0
    });
  });

  it('returns 400 and stores nothing for invalid /corrections payloads', async () => {
    for (const body of [
      'not json',
      'null',
      '["Ghostty"]',
      '"text"',
      '123',
      '{}',
      JSON.stringify({ '': 'Ghostty' }),
      JSON.stringify({ '   ': 'Ghostty' }),
      JSON.stringify({ gosti: '' }),
      JSON.stringify({ gosti: '   ' }),
      JSON.stringify({ gosti: 42 }),
      JSON.stringify({ gosti: null }),
      JSON.stringify({ valid: 'Good', bad: '' })
    ]) {
      const response = await fetch(new URL('/corrections', baseUrl), {
        method: 'POST',
        headers: {
          authorization: `Bearer ${TEST_TOKEN}`,
          'content-type': 'application/json'
        },
        body
      });
      expect(response.status).toBe(400);
    }

    await aiStub.configure({
      output: {
        results: {
          channels: [{ alternatives: [{ transcript: 'valid phrase', words: [] }] }]
        }
      }
    });
    const transcribe = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(transcribe.status).toBe(200);
    expect(await transcribe.json()).toEqual({
      raw: 'valid phrase',
      text: 'valid phrase',
      duration: 0
    });
    const [call] = await aiStub.getCalls();
    expect(call.hasKeyterm).toBe(false);
  });
});

describe('key terms', () => {
  it('deduplicates by latest occurrence, promotes re-sent phrases, and keeps the 50 newest terms', async () => {
    await postCorrections({
      gosti: 'Ghostty',
      'hammer spoon': 'Hammerspoon',
      ghosty: 'Ghostty'
    });

    await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const [dedupedCall] = await aiStub.getCalls();
    expect(dedupedCall.keyterm).toBe('Hammerspoon, Ghostty');

    const batch: Record<string, string> = {};
    for (let index = 1; index <= 55; index += 1) {
      batch[`heard-${index}`] = `Term${String(index).padStart(2, '0')}`;
    }
    batch['heard-55 again'] = 'Term55';
    expect((await postCorrections(batch)).status).toBe(200);

    await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const calls = await aiStub.getCalls();
    const cappedTerms = calls[1].keyterm!.split(', ');
    expect(cappedTerms).toHaveLength(50);
    expect(new Set(cappedTerms).size).toBe(50);
    expect(cappedTerms[0]).toBe('Term06');
    expect(cappedTerms.at(-1)).toBe('Term55');
    expect(cappedTerms).not.toContain('Ghostty');
    expect(cappedTerms).not.toContain('Term05');

    expect((await postCorrections({ 'heard-1': 'Term01' })).status).toBe(200);

    await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const promotedTerms = (await aiStub.getCalls())[2].keyterm!.split(', ');
    expect(promotedTerms).toHaveLength(50);
    expect(promotedTerms[0]).toBe('Term07');
    expect(promotedTerms.at(-1)).toBe('Term01');
    expect(promotedTerms).not.toContain('Term06');
  });

  it('moves a repeated heard phrase within one /corrections payload to newest', async () => {
    const response = await postCorrections({
      Gosti: 'First',
      'hammer spoon': 'Hammerspoon',
      ' gosti ': 'Ghostty'
    });
    expect(response.status).toBe(200);
    const body = await response.json<Record<string, string>>();
    expect(body).toEqual({ 'hammer spoon': 'Hammerspoon', gosti: 'Ghostty' });
    expect(Object.keys(body)).toEqual(['hammer spoon', 'gosti']);

    await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const [call] = await aiStub.getCalls();
    expect(call.keyterm).toBe('Hammerspoon, Ghostty');
  });

  it('keeps number-like and __proto__ heard phrases as the newest terms', async () => {
    const batch: Record<string, string> = {};
    for (let index = 1; index <= 50; index += 1) {
      batch[`heard-${index}`] = `Term${index}`;
    }
    await postCorrections(batch);

    const response = await postCorrections(
      JSON.parse('{"404":"FourOhFour","__proto__":"Proto"}') as Record<string, unknown>
    );
    expect(Object.keys(await response.json<object>())).toEqual(['404', '__proto__']);

    await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const [call] = await aiStub.getCalls();
    expect(call.keyterm!.split(', ').slice(-2)).toEqual(['FourOhFour', 'Proto']);
  });
});

function nextUtcMidnightMs(timestampMs: number): number {
  const date = new Date(timestampMs);
  return Date.UTC(date.getUTCFullYear(), date.getUTCMonth(), date.getUTCDate() + 1);
}

async function expectAllowanceExhausted(
  response: Response,
  beforeMs: number,
  afterMs: number
): Promise<void> {
  expect(response.status).toBe(429);

  const body = await response.json<{ error: string; retryAt: string }>();
  expect(body).toEqual({ error: 'daily free allowance used', retryAt: body.retryAt });
  expect(body.retryAt).toMatch(/^\d{4}-\d{2}-\d{2}T00:00:00\.000Z$/);

  const retryAtMs = Date.parse(body.retryAt);
  expect(retryAtMs).toBeGreaterThanOrEqual(nextUtcMidnightMs(beforeMs));
  expect(retryAtMs).toBeLessThanOrEqual(nextUtcMidnightMs(afterMs));

  const retryAfterHeader = response.headers.get('retry-after');
  expect(retryAfterHeader).toMatch(/^\d+$/);
  const retryAfterSeconds = Number(retryAfterHeader);
  expect(retryAfterSeconds).toBeGreaterThanOrEqual(Math.ceil((retryAtMs - afterMs) / 1000));
  expect(retryAfterSeconds).toBeLessThanOrEqual(Math.ceil((retryAtMs - beforeMs) / 1000));
}

function transcriptEndingAt(endSeconds: number): Ai_Cf_Deepgram_Nova_3_Output {
  return {
    results: {
      channels: [
        {
          alternatives: [
            {
              transcript: 'Long memo',
              words: [{ word: 'memo', start: 0, end: endSeconds }]
            }
          ]
        }
      ]
    }
  };
}

describe('daily free allowance', () => {
  it('allows transcriptions under the allowance, then returns 429 without calling the model once reached', async () => {
    await aiStub.configure({ output: transcriptEndingAt(600) });
    const dayBefore = new Date().toISOString().slice(0, 10);
    const firstBeforeSeconds = Math.floor(Date.now() / 1000);
    const first = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const firstAfterSeconds = Math.ceil(Date.now() / 1000);
    const dayAfter = new Date().toISOString().slice(0, 10);

    expect(first.status).toBe(200);
    expect(await aiStub.getCalls()).toHaveLength(1);

    const { keys: firstKeys } = await store.list({ prefix: 'usage:' });
    expect(firstKeys).toHaveLength(1);
    const validDayPrefixes = [`usage:${dayBefore}:`, `usage:${dayAfter}:`];
    expect(
      validDayPrefixes.some(
        (prefix) => firstKeys[0].name.startsWith(prefix) && firstKeys[0].name.length > prefix.length
      )
    ).toBe(true);
    const twoDaysSeconds = 2 * 24 * 60 * 60;
    expect(firstKeys[0].expiration).toBeGreaterThanOrEqual(firstBeforeSeconds + twoDaysSeconds - 5);
    expect(firstKeys[0].expiration).toBeLessThanOrEqual(firstAfterSeconds + twoDaysSeconds + 5);

    await aiStub.configure({ output: transcriptEndingAt(700) });
    const second = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(second.status).toBe(200);
    expect(await aiStub.getCalls()).toHaveLength(2);
    expect((await store.list({ prefix: 'usage:' })).keys).toHaveLength(2);

    const beforeBlockedMs = Date.now();
    const blocked = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const afterBlockedMs = Date.now();
    await expectAllowanceExhausted(blocked, beforeBlockedMs, afterBlockedMs);
    expect(await aiStub.getCalls()).toHaveLength(2);
  });

  it('does not count usage recorded on another day', async () => {
    const now = new Date();
    const otherDay = now.getUTCDate() <= 15 ? '20' : '05';
    await store.put(`usage:${now.toISOString().slice(0, 8)}${otherDay}:prior`, '', {
      metadata: { neurons: 20_000 }
    });
    await aiStub.configure({ output: transcriptEndingAt(60) });

    const response = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    expect(response.status).toBe(200);
  });

  it('returns 429 when recorded usage equals the allowance', async () => {
    await store.put(`usage:${new Date().toISOString().slice(0, 10)}:prior`, '', {
      metadata: { neurons: 10_000 }
    });

    expect((await postAudio(SAMPLE_AUDIO, 'audio/mp4')).status).toBe(429);
    expect(await aiStub.getCalls()).toHaveLength(0);
  });

  it('counts concurrent transcriptions without losing updates', async () => {
    await aiStub.configure({ output: transcriptEndingAt(300) });

    const responses = await Promise.all(
      Array.from({ length: 5 }, () => postAudio(SAMPLE_AUDIO, 'audio/mp4'))
    );
    for (const response of responses) {
      expect(response.status).toBe(200);
    }
    expect(await aiStub.getCalls()).toHaveLength(5);

    const beforeBlockedMs = Date.now();
    const blocked = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
    const afterBlockedMs = Date.now();
    await expectAllowanceExhausted(blocked, beforeBlockedMs, afterBlockedMs);
    expect(await aiStub.getCalls()).toHaveLength(5);
  });

  it.each([
    [1269, 200, 2],
    [1270, 429, 1]
  ])(
    'after a %ds transcription, returns %d on the next request',
    async (durationSeconds, nextStatus, expectedCalls) => {
      await aiStub.configure({ output: transcriptEndingAt(durationSeconds) });
      expect((await postAudio(SAMPLE_AUDIO, 'audio/mp4')).status).toBe(200);

      const next = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
      expect(next.status).toBe(nextStatus);
      expect(await aiStub.getCalls()).toHaveLength(expectedCalls);
    }
  );

  it('maps daily-allocation 3036 and 4006 errors to 429 with Retry-After and leaves other errors as 500', async () => {
    for (const error of [
      "3036: You have used up your daily free allocation of 10,000 neurons. Please upgrade to Cloudflare's Workers Paid plan if you would like to continue usage.",
      "4006: AiError: AiError: you have used up your daily free allocation of 10,000 neurons, please upgrade to Cloudflare's Workers Paid plan if you would like to continue usage."
    ]) {
      await aiStub.configure({ error });

      const beforeMs = Date.now();
      const response = await postAudio(SAMPLE_AUDIO, 'audio/mp4');
      const afterMs = Date.now();
      await expectAllowanceExhausted(response, beforeMs, afterMs);
    }

    for (const error of [
      '4009: upstream failed (3036: daily free allocation)',
      '4009: upstream failed (4006: daily free allocation)',
      '4006: AiError: AiError: Service temporarily at capacity'
    ]) {
      await aiStub.configure({ error });
      expect((await postAudio(SAMPLE_AUDIO, 'audio/mp4')).status).toBe(500);
    }
  });

  it('still serves /corrections and /health when the daily allowance is exhausted', async () => {
    await aiStub.configure({ output: transcriptEndingAt(1300) });
    expect((await postAudio(SAMPLE_AUDIO, 'audio/mp4')).status).toBe(200);
    expect((await postAudio(SAMPLE_AUDIO, 'audio/mp4')).status).toBe(429);

    const corrections = await postCorrections({ gosti: 'Ghostty' });
    expect(corrections.status).toBe(200);
    expect(await corrections.json()).toEqual({ gosti: 'Ghostty' });

    const health = await fetch(new URL('/health', baseUrl));
    expect(health.status).toBe(200);
    expect(await health.json()).toEqual({ ok: true });
  });
});
