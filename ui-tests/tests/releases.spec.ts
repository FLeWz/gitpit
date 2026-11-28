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

const R = '/ui_admin/demo';
const TAG = 'v9.0.0-ui';

// luminance contrast between an element's text colour and the first opaque background above it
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

test('release lifecycle: create with asset, list, download, edit, prerelease, delete', async ({ page, errors }) => {
  await login(page);
  // clean slate if a previous run on a persistent instance left it behind
  if ((await page.request.get(`${R}/releases/edit/${TAG}`)).status() === 200) {
    await page.goto(`${R}/releases/edit/${TAG}`);
    await page.getByLabel('Also delete the git tag').check();
    await page.getByRole('button', { name: 'Delete release' }).click();
  }

  await page.goto(`${R}/tags`);
  await expect(page.getByRole('link', { name: 'Create release' })).toBeVisible();
  await page.getByRole('link', { name: 'Create release' }).click();
  await expect(page.getByRole('heading', { name: 'New release' })).toBeVisible();
  await shot(page, 'releases-form');
  await page.getByLabel('Tag name').fill(TAG);
  await page.getByLabel('Title').fill('First <b>UI</b> release');
  await page.getByLabel('Release notes').fill('## Notes\n\nShips **bold** things <script>alert(1)</script>');
  await page.locator('#files').setInputFiles([{ name: 'hello.txt', mimeType: 'text/plain', buffer: Buffer.from('hello release\n') }]);
  await page.getByRole('button', { name: 'Publish release' }).click();
  await expect(page).toHaveURL(new RegExp(`/releases/tag/${TAG}$`));
  await expect(page.locator('.Label--success', { hasText: 'Latest' })).toBeVisible();
  await expect(page.locator('.Box-title')).toContainText('First <b>UI</b> release'); // escaped, not markup
  await expect(page.locator('.markdown-body strong')).toHaveText('bold');
  await expect(page.locator('.markdown-body script')).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'hello.txt' })).toBeVisible();
  await shot(page, 'releases-single');

  // list page
  await page.goto(`${R}/releases`);
  await expect(page.locator('.UnderlineNav-item.selected', { hasText: 'Releases' })).toBeVisible();
  await expect(page.locator('.Label--success', { hasText: 'Latest' })).toHaveCount(1);
  await expect(page.getByText('Source code (zip)').first()).toBeVisible();
  await shot(page, 'releases-list');

  // download the asset
  const [dl] = await Promise.all([page.waitForEvent('download'), page.getByRole('link', { name: 'hello.txt' }).click()]);
  expect(dl.suggestedFilename()).toBe('hello.txt');
  expect(fs.readFileSync(await dl.path()!, 'utf8')).toBe('hello release\n');
  await page.goto(`${R}/releases/tag/${TAG}`);
  await expect(page.getByText('1 download', { exact: false })).toBeVisible();

  // source archive: zip content type
  const zipHref = await page.getByRole('link', { name: 'Source code (zip)' }).getAttribute('href');
  const z = await page.request.get(zipHref!);
  expect(z.status()).toBe(200);
  expect(z.headers()['content-type']).toContain('zip');
  expect((await z.body()).subarray(0, 2).toString()).toBe('PK');
  expect((await page.request.get(`${R}/releases/latest`, { maxRedirects: 0 })).status()).toBe(303);

  // edit notes and mark prerelease
  await page.getByRole('link', { name: 'Edit' }).click();
  await page.getByLabel('Release notes').fill('edited notes');
  await page.getByLabel('This is a pre-release').check();
  await page.getByRole('button', { name: 'Save release' }).click();
  await expect(page.getByText('edited notes')).toBeVisible();
  await expect(page.locator('.Label--attention', { hasText: 'Pre-release' })).toBeVisible();
  await expect(page.locator('.Label--success', { hasText: 'Latest' })).toHaveCount(0);

  // delete: the release goes, the tag stays (the Code archive still works)
  await page.goto(`${R}/releases/edit/${TAG}`);
  await page.getByRole('button', { name: 'Delete release' }).click();
  await expect(page).toHaveURL(new RegExp(`${R}/releases$`));
  expect((await page.request.get(`${R}/releases/tag/${TAG}`)).status()).toBe(404);
  expect((await page.request.get(`${R}/archive/${TAG}.zip`)).status()).toBe(200);
  // tidy: delete the tag by re-creating the release with the delete-tag box
  await page.goto(`${R}/releases/new?tag=${TAG}&existing=1`);
  await page.getByRole('button', { name: 'Publish release' }).click();
  await page.goto(`${R}/releases/edit/${TAG}`);
  await page.getByLabel('Also delete the git tag').check();
  await page.getByRole('button', { name: 'Delete release' }).click();
  expect((await page.request.get(`${R}/archive/${TAG}.zip`)).status()).toBe(404);
  expect(errors).toEqual([]);
});

test.describe('dark', () => {
  test.use({ colorScheme: 'dark' });
  test('release pages are readable in dark mode', async ({ page, errors }) => {
    await login(page);
    await page.goto(`${R}/releases/new`);
    await page.getByLabel('Tag name').fill('v9.1.0-dark');
    await page.getByLabel('Release notes').fill('dark **notes**');
    await page.locator('#files').setInputFiles([{ name: 'a.bin', mimeType: 'application/octet-stream', buffer: Buffer.from('x') }]);
    await page.getByRole('button', { name: 'Publish release' }).click();
    await expect(page.locator('.Label--success', { hasText: 'Latest' })).toBeVisible();
    await shot(page, 'releases-dark');
    for (const sel of ['.Box-title a', '.markdown-body p', '.Box-row a.text-bold', '.Label--success'])
      expect(await contrast(page, sel), sel).toBeGreaterThan(3);
    await page.goto(`${R}/releases/edit/v9.1.0-dark`);
    await shot(page, 'releases-edit-dark');
    await page.getByLabel('Also delete the git tag').check();
    await page.getByRole('button', { name: 'Delete release' }).click();
    expect(errors).toEqual([]);
  });
});
