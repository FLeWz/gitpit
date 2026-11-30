import { test, expect, login } from '../fixtures';
import type { Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

async function shot(page: Page, name: string) {
  const dir = path.join(process.env.UI_OUT || path.resolve(__dirname, '..', 'screens'), 'screens');
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
}
test.beforeEach(async ({ context }) => {
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' ' + e.blockedURI)));
});

const R = '/ui_admin/site';
const WARN = 'Published files are PUBLIC to everyone on the internet even though this repository is private. Do not publish secrets.';

async function contrast(page: Page, sel: string) {
  return page.locator(sel).first().evaluate((el) => {
    const rgb = (c: string) => (c.match(/[\d.]+/g) || []).map(Number);
    const lum = ([r, g, b]: number[]) => { const f = (v: number) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; }; return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b); };
    let bg = [255, 255, 255];
    for (let n: Element | null = el; n; n = n.parentElement) { const c = rgb(getComputedStyle(n).backgroundColor); if (c.length === 3 || (c.length === 4 && c[3] > 0.9)) { bg = c.slice(0, 3); break; } }
    const a = lum(rgb(getComputedStyle(el).color)), b = lum(bg);
    return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
  });
}

test('pages: publish a private repo, fetch it unauthenticated, disable it', async ({ page, errors, browser, baseURL }) => {
  await login(page);
  // instance switch off => explanation + disabled form (reset first so the run is repeatable)
  await page.goto('/admin/settings');
  const sw = page.getByLabel(/Allow repositories to publish Pages/);
  await sw.uncheck();
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByText('Settings saved.')).toBeVisible();
  await page.goto(`${R}/settings/pages`);
  await expect(page.getByText('Pages is turned off for this instance')).toBeVisible();
  await expect(page.locator('#pg-branch')).toBeDisabled();
  const anon = await browser.newContext({ baseURL });
  const pub = `${baseURL}/pages/ui_admin/site/`;
  expect((await anon.request.get(pub)).status()).toBe(404);

  // admin turns it on
  await page.goto('/admin/settings');
  await page.getByLabel(/Allow repositories to publish Pages/).check();
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByText('Settings saved.')).toBeVisible();

  // repo settings → Pages (new nav entry), warning, defaults to gh-pages, ack required
  await page.goto(`${R}/settings`);
  await page.locator('nav[aria-label="Repository settings"] a', { hasText: 'Pages' }).click();
  await expect(page).toHaveURL(new RegExp(`${R}/settings/pages$`));
  await expect(page.getByText(WARN)).toBeVisible();
  await expect(page.locator('#pg-branch')).toHaveValue('gh-pages');
  await page.getByLabel('Publish this repository with Pages').check();
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByText('confirm that the published files will be public')).toBeVisible();
  await expect((await anon.request.get(pub)).status()).toBe(404);
  await page.getByLabel(/I understand that everything/).check();
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByText('Your site is live')).toBeVisible();
  await expect(page.getByLabel('Public URL')).toHaveValue(pub);
  await expect(page.getByText('Last deployed commit')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Copy URL' })).toBeVisible();
  await shot(page, 'pages-settings');

  // an UNAUTHENTICATED browser context fetches the private repo's site
  const ap = await anon.newPage();
  const resp = await ap.goto(pub);
  expect(resp!.status()).toBe(200);
  expect(resp!.headers()['content-security-policy']).toBe('sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads');
  expect(resp!.headers()['x-content-type-options']).toBe('nosniff');
  expect(resp!.headers()['set-cookie']).toBeUndefined();
  await expect(ap.locator('h1')).toHaveText('Hello Pages');
  expect(await ap.locator('h1').evaluate(e => getComputedStyle(e).color)).toBe('rgb(200, 30, 30)'); // css applied
  expect(await ap.evaluate(() => (window as any).__cookie)).toBe('blocked'); // sandbox: opaque origin, no cookie access
  await ap.getByRole('link', { name: 'Blog' }).click();
  await expect(ap.locator('h1')).toHaveText('Blog index');
  const nf = await ap.goto(`${pub}nope`);
  expect(nf!.status()).toBe(404);
  await expect(ap.locator('h1')).toHaveText('Custom not found');
  expect((await anon.request.get(`${pub}.git/config`)).status()).toBe(404);
  expect((await anon.request.get(`${baseURL}${R}`)).status()).toBe(404); // the repo itself stays private
  expect((await anon.request.get(`${baseURL}${R}/raw/gh-pages/index.html`)).status()).toBe(404);
  expect(await anon.cookies()).toEqual([]);

  // About sidebar shows the public URL
  await page.goto(R);
  await expect(page.locator('.repo-side').getByText(pub)).toBeVisible();

  // dark mode of the settings page
  await page.emulateMedia({ colorScheme: 'dark' });
  await page.goto(`${R}/settings/pages`);
  expect(await contrast(page, '.flash-error strong')).toBeGreaterThan(4.5);
  expect(await contrast(page, 'label[for="pg-branch"]')).toBeGreaterThan(4.5);
  await shot(page, 'pages-settings-dark');
  await page.emulateMedia({ colorScheme: 'light' });

  // disabling is immediate
  await page.goto(`${R}/settings/pages`);
  await page.getByLabel('Publish this repository with Pages').uncheck();
  await page.getByRole('button', { name: 'Save' }).click();
  await expect(page.getByText('Pages settings saved.')).toBeVisible();
  expect((await anon.request.get(pub)).status()).toBe(404);
  await anon.close();
  expect(errors.filter(e => !e.includes('422'))).toEqual([]); // the 422 is the deliberate no-acknowledgement save
});
