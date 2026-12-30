import { describe, it, expect } from 'vitest';
import { parse } from 'node-html-parser';
import { collectFontData, fontFromHtmlElement, injectCriticalFonts } from './critical-fonts';
import { FONTS, type FontKey } from '#lib/fonts.js';

const wrap = (body: string) => `<html><body>${body}</body></html>`;

const page = (body: string) => `<html><head></head><body>${body}</body></html>`;

describe('fontFromHtmlElement', () => {
  it('inherits font-garamond from an ancestor', () => {
    const root = parse('<body><section class="font-garamond"><p>hi</p></section></body>');
    expect(fontFromHtmlElement(root.querySelector('p')!)).toBe('garamond');
  });

  it('stops walking once an explicit font-inter is found, ignoring outer font-garamond', () => {
    const root = parse(
      '<body><div class="font-garamond"><div class="font-inter"><p>hi</p></div></div></body>'
    );
    expect(fontFromHtmlElement(root.querySelector('p')!)).toBe('inter');
  });

  it('still applies italic collected before reaching an explicit font-inter ancestor', () => {
    const root = parse('<body><div class="font-inter"><em class="italic">hi</em></div></body>');
    expect(fontFromHtmlElement(root.querySelector('em')!)).toBe('inter-italic');
  });

  it('returns null when font-mono is in the ancestor chain', () => {
    const root = parse('<body><div class="font-mono"><span>x</span></div></body>');
    expect(fontFromHtmlElement(root.querySelector('span')!)).toBeNull();
  });

  it('font-mono on the element itself returns null even if italic was collected', () => {
    const root = parse('<body><em class="italic"><code class="font-mono">x</code></em></body>');
    expect(fontFromHtmlElement(root.querySelector('code')!)).toBeNull();
  });
});

describe('collectFontData', () => {
  it('initializes every font key with weight 400 and an empty char set', () => {
    const data = collectFontData(wrap(''));
    for (const key of ['inter', 'inter-italic', 'garamond', 'garamond-italic'] as const) {
      expect(data[key].chars.size).toBe(0);
      expect([...data[key].weights]).toEqual([400]);
    }
  });

  it('returns the empty initial state when no <body> exists', () => {
    const data = collectFontData('<html><head></head></html>');
    expect(data.inter.chars.size).toBe(0);
    expect(data.garamond.chars.size).toBe(0);
  });

  it('keeps spaces but drops other whitespace characters', () => {
    const { inter } = collectFontData(wrap('<p>a b\nc\td</p>'));
    expect(inter.chars.has(' ')).toBe(true);
    expect(inter.chars.has('\n')).toBe(false);
    expect(inter.chars.has('\t')).toBe(false);
    for (const ch of ['a', 'b', 'c', 'd']) expect(inter.chars.has(ch)).toBe(true);
  });

  it('attributes only direct text children to each element, avoiding double-count across nested fonts', () => {
    const { inter, garamond } = collectFontData(
      wrap('<p>outer<span class="font-garamond">inner</span></p>')
    );
    expect([...inter.chars].sort().join('')).toBe('eortu');
    expect([...garamond.chars].sort().join('')).toBe('einr');
  });

  it('splits italic text into the matching italic bucket', () => {
    const { inter, 'inter-italic': interItalic } = collectFontData(
      wrap('<p>plain<em class="italic">slanted</em></p>')
    );
    expect([...inter.chars].sort().join('')).toBe('ailnp');
    expect([...interItalic.chars].sort().join('')).toBe('adelnst');
  });

  it('routes garamond italic correctly', () => {
    const data = collectFontData(
      wrap('<div class="font-garamond"><em class="italic">hi</em></div>')
    );
    expect([...data['garamond-italic'].chars].sort().join('')).toBe('hi');
    expect(data.garamond.chars.size).toBe(0);
    expect(data['inter-italic'].chars.size).toBe(0);
  });

  it('skips text inside <script> and <style>', () => {
    const { inter } = collectFontData(
      wrap('<p>visible</p><script>secret</script><style>hidden</style>')
    );
    expect([...inter.chars].sort().join('')).toBe('beilsv');
  });

  it('skips text inside font-mono', () => {
    const { inter } = collectFontData(wrap('<p>ab</p><code class="font-mono">xy</code>'));
    expect(inter.chars.has('a')).toBe(true);
    expect(inter.chars.has('b')).toBe(true);
    expect(inter.chars.has('x')).toBe(false);
    expect(inter.chars.has('y')).toBe(false);
  });

  it('ignores classes that are not in the WEIGHT_MAP', () => {
    const { inter } = collectFontData(wrap('<p class="text-lg my-cool-class">x</p>'));
    expect([...inter.weights]).toEqual([400]);
  });

  it('recognizes every supported tailwind weight class', () => {
    const { inter } = collectFontData(
      wrap(
        '<p class="font-thin">a</p>' +
          '<p class="font-extralight">b</p>' +
          '<p class="font-light">c</p>' +
          '<p class="font-normal">d</p>' +
          '<p class="font-medium">e</p>' +
          '<p class="font-semibold">f</p>' +
          '<p class="font-bold">g</p>' +
          '<p class="font-extrabold">h</p>' +
          '<p class="font-black">i</p>'
      )
    );
    expect([...inter.weights].sort((a, b) => a - b)).toEqual([
      100, 200, 300, 400, 500, 600, 700, 800, 900
    ]);
  });

  it('routes weight classes to the correct font bucket', () => {
    const data = collectFontData(
      wrap(
        '<p class="font-bold">a</p>' +
          '<p class="font-garamond font-light">b</p>' +
          '<em class="italic font-medium">c</em>'
      )
    );
    expect(data.inter.weights.has(700)).toBe(true);
    expect(data.garamond.weights.has(300)).toBe(true);
    expect(data['inter-italic'].weights.has(500)).toBe(true);
    expect(data.inter.weights.has(300)).toBe(false);
    expect(data.garamond.weights.has(700)).toBe(false);
  });

  it('handles elements with empty class attribute', () => {
    const { inter } = collectFontData(wrap('<p class="">hi</p>'));
    expect([...inter.weights]).toEqual([400]);
  });
});

describe('injectCriticalFonts inline → woff2 switch contract', () => {
  const blogish = page(
    '<h1 class="font-black">Hello</h1>' +
      '<div class="font-garamond"><p>The quick brown fox</p>' +
      '<em class="italic">jumps over</em></div>'
  );

  it('keeps the :root variable rule in a tag with no data-critical-font attribute', () => {
    return injectCriticalFonts(blogish).then((html) => {
      const dom = parse(html);
      const rootTags = dom.querySelectorAll('style').filter((s) => s.innerHTML.includes(':root'));
      expect(rootTags).toHaveLength(1);
      const [rootTag] = rootTags;
      expect(rootTag?.getAttribute('data-critical-font')).toBeUndefined();
    });
  });

  it('every injected inline face is removable by the client per-key selector', async () => {
    const dom = parse(await injectCriticalFonts(blogish));
    expect(dom.querySelectorAll('style[data-critical-font]').length).toBeGreaterThan(0);

    for (const key of Object.keys(FONTS) as FontKey[]) {
      dom.querySelector(`style[data-critical-font="${key}"]`)?.remove();
    }

    const survivors = dom
      .querySelectorAll('style')
      .filter((s) => /font-family:'[^']*-Inline'/.test(s.innerHTML));
    expect(survivors.map((s) => s.innerHTML)).toEqual([]);
  });
});
