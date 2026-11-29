import { applyCorrections, loadCorrections, normalizePhrase, saveCorrections } from './corrections';
import { createNova3 } from './nova-3';
import { AllowanceExhaustedError, UnsupportedAudioError, type SpeechModel } from './speech-model';

const DAILY_FREE_NEURONS = 10_000;
const USAGE_TTL_SECONDS = 2 * 24 * 60 * 60;

interface Env {
  AI: Ai;
  STORE: KVNamespace;
  AUTH_TOKEN: string;
}

function allowanceExhaustedResponse(now: Date): Response {
  const nextReset = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() + 1)
  );
  const retryAfterSeconds = Math.ceil((nextReset.getTime() - now.getTime()) / 1000);

  return Response.json(
    { error: 'daily free allowance used', retryAt: nextReset.toISOString() },
    { status: 429, headers: { 'Retry-After': String(retryAfterSeconds) } }
  );
}

async function handleCorrections(request: Request, store: KVNamespace): Promise<Response> {
  let payload: unknown;
  try {
    payload = await request.json();
  } catch {
    return Response.json({ error: 'invalid json' }, { status: 400 });
  }

  if (typeof payload !== 'object' || payload === null || Array.isArray(payload)) {
    return Response.json({ error: 'invalid body' }, { status: 400 });
  }

  const entries = Object.entries(payload);
  if (entries.length === 0) {
    return Response.json({ error: 'corrections are required' }, { status: 400 });
  }

  const updates = new Map<string, string>();
  for (const [rawHeard, rawCorrect] of entries) {
    if (typeof rawCorrect !== 'string') {
      return Response.json({ error: 'invalid correction' }, { status: 400 });
    }
    const heard = normalizePhrase(rawHeard);
    const correct = rawCorrect.trim();
    if (!heard || !correct) {
      return Response.json({ error: 'invalid correction' }, { status: 400 });
    }
    updates.delete(heard);
    updates.set(heard, correct);
  }

  const stored = await loadCorrections(store);
  for (const [heard, correct] of updates) {
    stored.delete(heard);
    stored.set(heard, correct);
  }

  await saveCorrections(store, stored);
  return Response.json(Object.fromEntries(updates));
}

async function handleTranscribe(
  request: Request,
  store: KVNamespace,
  speechModel: SpeechModel
): Promise<Response> {
  const contentType = request.headers.get('content-type');
  if (!request.body || !contentType || request.headers.get('content-length') === '0') {
    return Response.json({ error: 'missing audio body or content type' }, { status: 400 });
  }

  const now = new Date();
  const usagePrefix = `usage:${now.toISOString().slice(0, 10)}:`;
  const { keys: usageEntries } = await store.list<{ neurons: number }>({ prefix: usagePrefix });
  const usedNeurons = usageEntries.reduce(
    (total, entry) => total + (entry.metadata?.neurons ?? 0),
    0
  );
  if (usedNeurons >= DAILY_FREE_NEURONS) {
    return allowanceExhaustedResponse(now);
  }

  const corrections = await loadCorrections(store);
  const keyterms = [...new Set([...corrections.values()].reverse())].reverse();

  let transcript: string;
  let durationSeconds: number;
  try {
    ({ transcript, durationSeconds } = await speechModel.transcribe(
      { body: request.body, contentType },
      keyterms
    ));
  } catch (error) {
    if (error instanceof UnsupportedAudioError) {
      return Response.json({ error: 'unsupported audio format' }, { status: 415 });
    }
    if (error instanceof AllowanceExhaustedError) {
      return allowanceExhaustedResponse(now);
    }
    throw error;
  }

  const neurons = (durationSeconds / 60) * speechModel.neuronsPerAudioMinute;
  await store.put(`${usagePrefix}${crypto.randomUUID()}`, '', {
    expirationTtl: USAGE_TTL_SECONDS,
    metadata: { neurons }
  });

  const text = applyCorrections(transcript, corrections);
  return Response.json({ text, raw: transcript, duration: durationSeconds });
}

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const { pathname } = new URL(request.url);

    if (request.method === 'GET' && pathname === '/health') {
      return Response.json({ ok: true });
    }

    if (request.method !== 'POST' || (pathname !== '/transcribe' && pathname !== '/corrections')) {
      return Response.json({ error: 'not found' }, { status: 404 });
    }

    const encoder = new TextEncoder();
    const provided = encoder.encode(request.headers.get('authorization') ?? '');
    const expected = encoder.encode(`Bearer ${env.AUTH_TOKEN}`);
    const authorized =
      provided.byteLength === expected.byteLength
        ? crypto.subtle.timingSafeEqual(provided, expected)
        : !crypto.subtle.timingSafeEqual(provided, provided);
    if (!authorized) {
      return Response.json({ error: 'unauthorized' }, { status: 401 });
    }

    if (pathname === '/corrections') return handleCorrections(request, env.STORE);
    return handleTranscribe(request, env.STORE, createNova3(env.AI));
  }
} satisfies ExportedHandler<Env>;
