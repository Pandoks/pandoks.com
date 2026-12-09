const CORRECTIONS_KEY = 'corrections';

export function normalizePhrase(phrase: string): string {
  return phrase.trim().replace(/\s+/g, ' ').toLowerCase();
}

export async function loadCorrections(store: KVNamespace): Promise<Map<string, string>> {
  return new Map(await store.get<[string, string][]>(CORRECTIONS_KEY, 'json'));
}

export async function saveCorrections(
  store: KVNamespace,
  corrections: Map<string, string>
): Promise<void> {
  await store.put(CORRECTIONS_KEY, JSON.stringify([...corrections]));
}

export function applyCorrections(raw: string, corrections: Map<string, string>): string {
  if (!raw || corrections.size === 0) return raw;

  const alternation = [...corrections.keys()]
    .sort((left, right) => right.length - left.length)
    .map((phrase) => phrase.replace(/[.*+?^${}()|[\]\\]/g, '\\$&').replace(/ /g, '\\s+'))
    .join('|');
  const pattern = new RegExp(`(?<![\\p{L}\\p{N}_])(?:${alternation})(?![\\p{L}\\p{N}_])`, 'giu');

  return raw.replace(pattern, (matched) => corrections.get(normalizePhrase(matched)) ?? matched);
}
