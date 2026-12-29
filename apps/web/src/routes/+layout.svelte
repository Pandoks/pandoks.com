<script lang="ts">
  import '../app.css';
  import { page } from '$app/state';
  import { afterNavigate, goto } from '$app/navigation';
  import { resolve } from '$app/paths';
  import { onMount } from 'svelte';
  import { setVimState } from '#lib/vim.svelte.js';
  import { FONTS, FONT_FAMILIES, type FontKey } from '#lib/fonts.js';
  import type { LayoutProps } from './$types';

  const { children }: LayoutProps = $props();

  onMount(() => {
    const criticalFonts = [
      ...document.querySelectorAll<HTMLStyleElement>('style[data-critical-font]')
    ].map((element) => ({ element, ...FONTS[element.dataset.criticalFont as FontKey] }));

    for (const family of Object.keys(FONT_FAMILIES)) {
      const familyFonts = criticalFonts.filter((font) => font.family === family);

      // NOTE: remove a family's subsets together, a lone italic one renders upright text in italics
      void Promise.all(
        familyFonts.map(({ style }) => document.fonts.load(`${style} 1em "${family}"`))
      ).then(() => {
        for (const { element } of familyFonts) element.remove();
      });
    }
  });

  const navLinks = [
    { path: '/', text: 'Jason Kwok' } as const,
    { path: '/socials', text: 'Socials' } as const,
    { path: '/work', text: 'Work' } as const,
    ...(__HAS_POSTS__ ? [{ path: '/blog', text: 'Blog' } as const] : [])
  ];

  const wallets = [
    {
      ticker: 'xmr',
      address:
        '44isMdyhd2sBxn1Ph9se62fPsuYX55q9QBnYwgG3x1do8SFnxkA32ejdjR9py2s9xZeaFiaWw71CaGHADXUR2ijAT8V7XME'
    },
    { ticker: 'btc', address: 'bc1qjpv5538wmhsup0hcgqes4vs9kevtdg32l6853t' }
  ];
  let yankedTicker: string | undefined = $state();
  let yankTimeout: ReturnType<typeof setTimeout> | undefined;

  async function yankAddress(ticker: string, address: string) {
    await navigator.clipboard.writeText(address);
    yankedTicker = ticker;
    clearTimeout(yankTimeout);
    yankTimeout = setTimeout(() => {
      yankedTicker = undefined;
    }, 1000);
  }

  let walletList: HTMLDivElement;

  let mouseX = -Infinity;
  let mouseY = -Infinity;

  function moveSpotlight(event: PointerEvent) {
    if (event.pointerType === 'touch') return;
    mouseX = event.clientX;
    mouseY = event.clientY;
    updateSpotlight();
  }

  afterNavigate(updateSpotlight);

  function updateSpotlight() {
    if (mouseX === -Infinity) return;
    const { left, right, top, bottom } = walletList.getBoundingClientRect();
    const near =
      mouseX > left - 40 && mouseX < right + 40 && mouseY > top - 40 && mouseY < bottom + 40;
    if (!near) {
      walletList.style.removeProperty('--spotlight-x');
      walletList.style.removeProperty('--spotlight-y');
      return;
    }
    walletList.style.setProperty('--spotlight-x', `${mouseX}px`);
    walletList.style.setProperty('--spotlight-y', `${mouseY}px`);
  }

  let activeNavIndex: number | undefined = $state();
  const vimState = setVimState()
    .setInitNavState(() => {
      activeNavIndex = activeNavIndex === undefined ? 0 : activeNavIndex;
    })
    .setResetNavState(() => {
      activeNavIndex = undefined;
    });
  vimState.setNavHandler((e: KeyboardEvent) => {
    switch (e.key) {
      case 'h':
        if (activeNavIndex) {
          activeNavIndex--;
          return;
        }

        activeNavIndex = navLinks.length - 1;
        return;
      case 'l':
        if (activeNavIndex === navLinks.length - 1 || activeNavIndex === undefined) {
          activeNavIndex = 0;
          return;
        }

        activeNavIndex++;
        return;
      case 'Enter':
        if (activeNavIndex !== undefined) {
          const link = navLinks[activeNavIndex];
          if (link) {
            vimState.clearBody();
            void goto(resolve(link.path));
          }
        }
        return;
    }
  });
</script>

<svelte:window
  onpointermove={moveSpotlight}
  onscroll={updateSpotlight}
  onresize={updateSpotlight}
/>

<nav class="bg-background fixed flex w-full gap-2 rounded-br-xs p-2 text-sm xl:w-auto">
  {#each navLinks as { path, text }, index}
    {@render navLink(path, text, index)}
  {/each}
</nav>

<div class="flex min-h-dvh flex-col items-center">
  <div class="my-auto pt-9 pb-12">
    {@render children()}
  </div>

  <div bind:this={walletList} class="flex flex-col items-start self-start p-2 font-mono text-xs">
    {#each wallets as { ticker, address }}
      {@const yanked = yankedTicker === ticker}
      <div class="flex gap-2">
        <button
          type="button"
          onclick={() => void yankAddress(ticker, address)}
          onkeypress={(event) => event.key === 'Enter' && event.stopPropagation()}
          onmousedown={(event) => event.preventDefault()}
          class={`cursor-pointer from-neutral-300 bg-fixed bg-clip-text text-left break-all transition-colors forced-color-adjust-none select-none pointer-fine:[:root:hover_&]:bg-radial-[circle_40px_at_var(--spotlight-x)_var(--spotlight-y)] ${yanked ? 'text-foreground duration-0 forced-colors:text-[CanvasText]' : 'text-transparent duration-1000 focus-visible:text-neutral-300 forced-colors:focus-visible:text-[CanvasText]'}`}
        >
          {ticker}
          {address}
        </button>
        <span
          aria-hidden="true"
          class={`text-muted-foreground shrink-0 transition-opacity select-none ${yanked ? 'duration-0' : 'opacity-0 duration-1000'}`}
          >copied</span
        >
      </div>
    {/each}
    <span role="status" class="sr-only">{yankedTicker ? `${yankedTicker} copied` : ''}</span>
  </div>
</div>

{#snippet navLink(path: (typeof navLinks)[number]['path'], text: string, index: number)}
  {@const href = resolve(path)}
  <a
    data-sveltekit-preload-data="hover"
    {href}
    class={`${page.url.pathname === href ? 'underline' : 'hover:underline'} ${activeNavIndex === index && vimState.active === 'nav' ? 'bg-highlight' : ''}`}
  >
    {text}
  </a>
{/snippet}
