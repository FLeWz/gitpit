import { test, expect, login } from '../fixtures';
import type { Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

const ABOUT = '/ui_admin/about';

test.beforeEach(async ({ context }) => {
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' ' + e.blockedURI)));
});

async function shot(page: Page, name: string) {
  const d = path.join(process.env.UI_OUT || path.resolve(__dirname, '..', 'screens'), 'screens');
  fs.mkdirSync(d, { recursive: true });
  await page.screenshot({ path: path.join(d, name + '.png') });
}
const side = (page: Page) => page.locator('aside.repo-side');
const noHScroll = (page: Page) => page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth);

for (const width of [1280, 1920]) {
  test(`sidebar sits right of the file table at ${width}px`, async ({ page, errors }) => {
    await page.setViewportSize({ width, height: 900 });
    await login(page);
    await page.goto(ABOUT);
    const s = await side(page).boundingBox(), m = await page.locator('.repo-main').boundingBox();
    expect(Math.round(s!.width)).toBe(296);
    expect(s!.x).toBeGreaterThan(m!.x + m!.width - 1);
    expect(Math.abs(s!.y - m!.y)).toBeLessThan(4);
    expect(await noHScroll(page)).toBe(true);
    await shot(page, `about-${width}`);
    expect(errors).toEqual([]);
  });
}

test('sidebar stacks below README at 390px without overflow', async ({ page, errors }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await login(page);
  await page.goto(ABOUT);
  const s = await side(page).boundingBox(), r = await page.locator('.repo-main .markdown-body').last().boundingBox();
  expect(s!.y).toBeGreaterThan(r!.y);
  expect(s!.x).toBeLessThan(40);
  expect(await noHScroll(page)).toBe(true);
  await shot(page, 'about-390');
  expect(errors).toEqual([]);
});

test('About, license, activity, readme, topics, website', async ({ page, errors }) => {
  await login(page);
  await page.goto(ABOUT);
  const s = side(page);
  await expect(s.getByText('Sidebar fixture repository')).toBeVisible();
  const site = s.getByRole('link', { name: 'example.com/about' });
  await expect(site).toHaveAttribute('href', 'https://example.com/about');
  await expect(site).toHaveAttribute('rel', 'noopener noreferrer nofollow');
  await expect(s.getByRole('link', { name: 'MIT license' })).toHaveAttribute('href', `${ABOUT}/blob/main/LICENSE`);
  await expect(s.getByRole('link', { name: 'Readme' })).toHaveAttribute('href', `${ABOUT}/blob/main/README.md`);
  await expect(s.getByRole('link', { name: 'Activity' })).toHaveAttribute('href', `${ABOUT}/commits/main`);
  await expect(s.getByText('2 commits')).toBeVisible();
  await expect(s.getByRole('link', { name: 'Edit repository details' })).toHaveAttribute('href', `${ABOUT}/settings`);
  // the unrecognised seed LICENSE of demo is a plain "View license"
  await page.goto('/ui_admin/demo');
  await expect(side(page).getByRole('link', { name: 'View license' })).toBeVisible();
  // topic chip finds the repo through global search
  await page.goto(ABOUT);
  await s.getByRole('link', { name: 'ui-test', exact: true }).click();
  await expect(page).toHaveURL(/\/search\?q=topic:ui-test/);
  await expect(page.getByRole('link', { name: 'ui_admin/about' }).first()).toBeVisible();
  expect(errors).toEqual([]);
});

test('languages bar: Go, Python, TypeScript; data and vendored files excluded', async ({ page, errors }) => {
  await login(page);
  await page.goto(ABOUT);
  const s = side(page);
  const legend = s.locator('.lang-legend');
  for (const n of ['Go', 'Python', 'TypeScript', 'Makefile']) await expect(legend.getByText(n, { exact: true })).toBeVisible();
  await expect(legend.getByText('JSON')).toHaveCount(0);
  const bar = s.locator('.lang-bar span');
  expect(await bar.count()).toBe(await legend.locator('li').count());
  const w = await bar.evaluateAll(els => els.map(e => e.getBoundingClientRect().width));
  const total = await s.locator('.lang-bar').evaluate(e => e.getBoundingClientRect().width);
  expect(Math.abs(w.reduce((a, b) => a + b, 0) - total)).toBeLessThan(3);
  await expect(bar.first()).toHaveAttribute('title', /^Go \d+\.\d%$/);
  // demo (Go only) shows Go, no Python
  await page.goto('/ui_admin/demo');
  await expect(side(page).locator('.lang-legend').getByText('Go', { exact: true })).toBeVisible();
  expect(errors).toEqual([]);
});

test('contributors: initials, commit counts, no email leak', async ({ page }) => {
  await login(page);
  await page.goto(ABOUT);
  const s = side(page);
  await expect(s.getByRole('heading', { name: /Contributors/ })).toBeVisible();
  await expect(s.locator('.avatar-initial')).toHaveCount(2);
  await expect(s.locator('[title="Grace Hopper · 1 commit"]')).toBeVisible();
  await expect(s.locator('[title="Ada Dev · 1 commit"]')).toBeVisible();
  const html = await page.content();
  expect(html).not.toContain('ada@example.com');
  expect(html).not.toContain('grace@example.org');
});

test('releases and packages: empty and populated states', async ({ page, errors }) => {
  await login(page);
  await page.goto(ABOUT);
  let s = side(page);
  await expect(s.getByRole('link', { name: 'First sidebar release' })).toHaveAttribute('href', `${ABOUT}/releases/tag/v1.2.0`);
  await expect(s.locator('.Label', { hasText: 'Latest' })).toBeVisible();
  await expect(s.getByText('No packages published')).toBeVisible();
  await page.goto('/ui_admin/longmsg');
  s = side(page);
  await expect(s.getByText('No releases published')).toBeVisible();
  await expect(s.getByRole('link', { name: 'Create a new release' })).toHaveAttribute('href', '/ui_admin/longmsg/releases/new');
  await expect(s.getByRole('link', { name: 'Publish your first package' })).toHaveAttribute('href', '/ui_admin/longmsg/packages');
  await page.goto('/ui_admin/images');
  s = side(page);
  await expect(s.getByText('docker pull').first()).toBeVisible();
  await expect(s.getByText('2 packages').or(s.locator('.Counter', { hasText: '2' }))).toBeVisible();
  await s.getByRole('link', { name: 'Packages', exact: true }).click();
  await expect(page).toHaveURL(/\/ui_admin\/images\/packages$/);
  // empty repo: trimmed sidebar
  await page.goto('/ui_admin/empty');
  s = side(page);
  await expect(s.getByText('No description, website, or topics provided.').or(s.getByText('empty (seeded)'))).toBeVisible();
  await expect(s.getByText('Languages')).toHaveCount(0);
  await expect(s.getByText('No releases published')).toBeVisible();
  expect(errors).toEqual([]);
});

test('dark mode: sidebar text and chips are readable', async ({ page, errors }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await login(page);
  await page.goto(ABOUT);
  const lum = ([r, g, b]: number[]) => { const f = (v: number) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; }; return 0.2126 * f(r) + 0.7152 * f(g) + 0.0722 * f(b); };
  const bad = await side(page).locator('a.topic-tag, .repo-side-sec h2, .side-rows a, .color-fg-muted').evaluateAll((els, L) => {
    const f = eval('(' + L + ')') as (c: number[]) => number;
    const rgb = (c: string) => (c.match(/[\d.]+/g) || []).map(Number);
    const out: string[] = [];
    for (const el of els) {
      let bg = [13, 17, 23];
      for (let n: Element | null = el; n; n = n.parentElement) { const c = rgb(getComputedStyle(n).backgroundColor); if (c.length === 3 || (c.length === 4 && c[3] > 0.9)) { bg = c.slice(0, 3); break; } }
      const a = f(rgb(getComputedStyle(el).color)), b = f(bg), r = (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
      if (r < 3.5) out.push(`${el.className} ${r.toFixed(2)}`);
    }
    return out;
  }, lum.toString());
  expect(bad).toEqual([]);
  await shot(page, 'about-dark');
  expect(errors).toEqual([]);
});
