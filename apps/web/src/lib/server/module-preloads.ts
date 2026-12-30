import { readFileSync } from 'node:fs';
import { building } from '$app/env';
import { immutable } from '$app/manifest';
import { getSlugFromBlogTitle } from '#lib/utils.js';

const PRELOADED_POSTS = 10;

const bundledJs = immutable
  .map((file) => file.path)
  .filter((path) => path.endsWith('.js'))
  .map((path) => `/${path}`);

const postUrls = new Map(building ? readPostUrls() : []);
const olderPostUrls = new Set([...postUrls.values()].slice(PRELOADED_POSTS));

function readPostUrls(): [slug: string, url: string][] {
  const clientManifest = JSON.parse(
    readFileSync('.svelte-kit/output/client/.vite/manifest.json', 'utf8')
  ) as Record<string, { file: string }>;

  return __BLOG_TITLES__.map((title) => {
    const slug = getSlugFromBlogTitle(title);
    return [slug, `/${clientManifest[`src/lib/blog/${slug}.json`]!.file}`];
  });
}

export function injectPrefetchHints(html: string, currentPostSlug = ''): string {
  const existingPreloads = new Set<string>();
  for (const preload of html.matchAll(/<link\s[^>]*rel="modulepreload"[^>]*>/g)) {
    const href = preload[0].match(/href="([^"]+)"/)?.[1];
    if (href) existingPreloads.add(href);
  }

  const currentPostUrl = postUrls.get(currentPostSlug);

  // NOTE: `modulepreloads` automatically deduped by the browser because packages parsed by the
  // browser and are smartly cached if used again. We don't need complicated logic to avoid
  // duplicates. Our simple deduping logis is just to keep the HTML reasonably small.
  const tags = bundledJs
    .filter((url) => !existingPreloads.has(url))
    .filter((url) => !olderPostUrls.has(url) || url === currentPostUrl)
    .map((url) => `<link rel="modulepreload" href="${url}">`)
    .join('\n    ');

  return tags ? html.replace('</head>', `  ${tags}\n  </head>`) : html;
}
