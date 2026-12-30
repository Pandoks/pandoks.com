import { expect, test } from '@playwright/test';

test('home page renders the human experience tagline', async ({ page }) => {
  await page.goto('/');
  await expect(page.getByText('Human Experience')).toBeVisible();
});

test('clicking a wallet yanks its full address', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write']);
  await page.goto('/', { waitUntil: 'networkidle' });
  const wallet = page.getByRole('button', { name: /^xmr / });
  await expect(wallet).toHaveCSS('color', 'rgba(0, 0, 0, 0)');
  await wallet.click();

  await expect(wallet).not.toHaveCSS('color', 'rgba(0, 0, 0, 0)');
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  expect(copied).toMatch(/^\S+$/);
  await expect(wallet).toHaveText(`xmr ${copied}`);
  await expect(page.getByRole('status')).toHaveText('xmr copied');
});

test('enter on a focused wallet yanks without vim navigating', async ({ page, context }) => {
  await context.grantPermissions(['clipboard-read', 'clipboard-write']);
  await page.goto('/', { waitUntil: 'networkidle' });
  const wallet = page.getByRole('button', { name: /^xmr / });
  await wallet.focus();
  await page.keyboard.press('l');
  await page.keyboard.press('l');
  await expect(page.getByRole('link', { name: 'Socials' })).toHaveClass(/bg-highlight/);
  await page.keyboard.press('Enter');

  const textColor = await page.locator('body').evaluate((body) => getComputedStyle(body).color);
  await expect(wallet).toHaveCSS('color', textColor);
  await expect(wallet).not.toHaveCSS('color', textColor);
  await expect(page).toHaveURL('/');
});

test('the wallet spotlight turns on only near the wallets', async ({ page }) => {
  await page.goto('/', { waitUntil: 'networkidle' });
  const wallet = page.getByRole('button', { name: /^xmr / });
  const box = await wallet.boundingBox();
  if (!box) throw new Error('wallet not rendered');

  await page.mouse.move(box.x + 20, box.y - 20);
  await expect(wallet).toHaveCSS('background-image', /radial-gradient/);
  await page.mouse.move(box.x + 20, box.y - 200);
  await expect(wallet).toHaveCSS('background-image', 'none');
});

test('pages never fall back to another font while the full fonts load', async ({ page }) => {
  let releaseFonts = () => {};
  const fontsReleased = new Promise<void>((resolve) => (releaseFonts = resolve));
  await page.route('**/fonts/*-Italic.woff2', async (route) => {
    await fontsReleased;
    await route.continue();
  });

  await page.goto('/blog/the-human-experience', { waitUntil: 'domcontentloaded' });
  await expect(async () => {
    await page.keyboard.press('l');
    await expect(page.getByRole('link', { name: 'Work' })).toHaveClass(/bg-highlight/, {
      timeout: 100
    });
  }).toPass();
  await page.evaluate(() => document.fonts.load('1em "EB Garamond"'));
  const inlinedFonts = page.locator('style[data-critical-font]');
  await expect(inlinedFonts).toHaveCount(3);

  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/work');
  await expect(inlinedFonts).toHaveCount(2);

  releaseFonts();
  await expect(inlinedFonts).toHaveCount(0);
});

test('fonts are cached by the browser', async ({ request }) => {
  test.skip(!process.env.CI, 'vite preview ignores _headers');
  const response = await request.get('/fonts/Inter.woff2');
  expect(response.headers()['cache-control']).toBe('max-age=31536000,public,immutable');
});
