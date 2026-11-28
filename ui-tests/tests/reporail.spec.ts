import { test, expect, login } from '../fixtures';
import fs from 'node:fs';
import path from 'node:path';

const DEMO = '/ui_admin/demo';
const rail = (p: import('@playwright/test').Page) => p.locator('#reporail');
const row = (p: import('@playwright/test').Page, q: string) => p.locator(`#reporail a.rail-row[data-q="${q}"]`);
const shot = async (p: import('@playwright/test').Page, n: string) => {
  const d = path.join(process.env.UI_OUT || '.', 'screens'); fs.mkdirSync(d, { recursive: true });
  await p.screenshot({ path: path.join(d, n + '.png') });
};

test.beforeEach(async ({ context }) => {
  await context.addInitScript(() => { if (!sessionStorage.getItem('rail-init')) { sessionStorage.setItem('rail-init', '1'); localStorage.removeItem('gp-repos'); localStorage.removeItem('gp-leftpane'); } });
  await context.addInitScript(() => document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective)));
});

test('rail lists visible repos, highlights current, filter, collapse persists', async ({ page, errors }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await login(page);
  await page.goto(DEMO);
  await expect(rail(page)).toBeVisible();
  await expect(rail(page).getByText('Your repositories')).toBeVisible();
  await expect(row(page, 'ui_admin/secret')).toBeVisible();
  await expect(row(page, 'ui_admin/demo')).toHaveAttribute('aria-current', 'page');
  await expect(row(page, 'ui_bob/bobs-public')).toBeAttached(); // other owner's public repo, group collapsed
  await expect(row(page, 'ui_bob/bobs-private')).toBeAttached(); // site admin can read everything (repo.Can)
  await expect(row(page, 'ui_bob/bobs-public')).toBeHidden();
  // filter expands matching groups, hides the rest
  await rail(page).getByLabel('Filter repositories').fill('bobs-pub');
  await expect(row(page, 'ui_bob/bobs-public')).toBeVisible();
  await expect(row(page, 'ui_admin/demo')).toBeHidden();
  await rail(page).getByLabel('Filter repositories').fill('zzzz-none');
  await expect(rail(page).getByText('No matching repositories')).toBeVisible();
  await rail(page).getByLabel('Filter repositories').fill('');
  // collapse persists across reload and returns the width to the content
  const before = (await page.locator('.rail-main').boundingBox())!.width;
  await page.locator('#rail-toggle').click();
  await expect(rail(page)).toBeHidden();
  expect((await page.locator('.rail-main').boundingBox())!.width).toBeGreaterThan(before + 200);
  await page.reload();
  await expect(rail(page)).toBeHidden();
  await page.locator('#rail-toggle').click();
  await expect(rail(page)).toBeVisible();
  // other pages and the dashboard have it, auth/admin/settings don't
  for (const u of ['/', `${DEMO}/issues`, `${DEMO}/settings`]) { await page.goto(u); await expect(rail(page), u).toBeVisible(); }
  for (const u of ['/settings/password', '/admin/users', '/search?q=demo']) { await page.goto(u); await expect(rail(page), u).toHaveCount(0); }
  expect(errors).toEqual([]);
});

test('private repo of ui_admin is not listed for ui_bob', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await login(page, 'ui_bob');
  await page.goto('/ui_bob/bobs-public');
  await expect(row(page, 'ui_bob/bobs-private')).toBeAttached();
  await expect(row(page, 'ui_admin/demo')).toBeAttached();
  await expect(row(page, 'ui_admin/secret')).toHaveCount(0);
  expect(await page.content()).not.toContain('ui_admin/secret');
  await login(page); // restore the default user for later tests
});

test('blob page: Files | Repositories tabs inside the tree pane, no second left column', async ({ page, errors }) => {
  await page.setViewportSize({ width: 1440, height: 900 });
  await login(page);
  await page.goto(`${DEMO}/blob/main/src/main.go`);
  await expect(page.locator('#reporail')).toHaveCount(0);
  const tabs = page.locator('#filetree .ft-tab');
  await expect(tabs).toHaveText(['Files', 'Repositories']);
  await expect(page.locator('#ft-files')).toBeVisible();
  const lefts = await page.evaluate(() => [...document.querySelectorAll('.blob-grid > *')].map(e => Math.round(e.getBoundingClientRect().left)));
  expect(new Set(lefts.slice(0, 2)).size).toBe(2); // tree | main only (third = code panel)
  await tabs.nth(1).click();
  await expect(page.locator('#ft-repos')).toBeVisible();
  await expect(page.locator('#ft-files')).toBeHidden();
  await page.locator('#ft-repos').getByLabel('Filter repositories').fill('bobs-pub');
  await expect(page.locator('#ft-repos a[data-q="ui_bob/bobs-public"]')).toBeVisible();
  await page.reload(); // gp-leftpane remembered
  await expect(page.locator('#ft-repos')).toBeVisible();
  await tabs.nth(0).click();
  await expect(page.locator('#ft-files')).toBeVisible();
  // file-tree filter must not touch repo rows
  await page.locator('#ft-filter').fill('main');
  await expect(page.locator('#ft-repos a.rail-row').first()).toBeAttached();
  expect(errors).toEqual([]);
});

for (const w of [1280, 1440, 1920]) {
  test(`widths ${w}: no overflow, README not squeezed`, async ({ page }) => {
    await page.setViewportSize({ width: w, height: 900 });
    await login(page);
    for (const u of [DEMO, '/', `${DEMO}/commits/main`]) {
      await page.goto(u);
      expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), u).toBeLessThanOrEqual(0);
    }
    await page.goto(DEMO);
    const readme = await page.locator('.repo-main').boundingBox();
    expect(readme!.width).toBeGreaterThanOrEqual(600);
    // header stays aligned with the outer container
    const e = await page.evaluate(() => ({ h: document.querySelector('.Header-item')!.getBoundingClientRect().left,
      m: document.querySelector('main')!.getBoundingClientRect().left + parseFloat(getComputedStyle(document.querySelector('main')!).paddingLeft),
      r: document.querySelector('#reporail')!.getBoundingClientRect().left }));
    expect(Math.abs(e.h - e.m)).toBeLessThanOrEqual(1);
    expect(Math.abs(e.r - e.m)).toBeLessThanOrEqual(1);
    await shot(page, `reporail-${w}`);
  });
}

test('mobile 390: hidden by default, toggle opens a drawer above the content', async ({ page, errors }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await login(page);
  await page.goto(DEMO);
  await expect(rail(page)).toBeHidden();
  await page.locator('#rail-toggle').click();
  await expect(rail(page)).toBeVisible();
  const r = (await rail(page).boundingBox())!, m = (await page.locator('.rail-main').boundingBox())!;
  expect(r.y + r.height).toBeLessThanOrEqual(m.y + 1);
  expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(0);
  await shot(page, 'reporail-390');
  await page.locator('#rail-toggle').click();
  await expect(rail(page)).toBeHidden();
  expect(errors).toEqual([]);
});

test('dark mode: rail text is readable', async ({ browser, page }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await page.setViewportSize({ width: 1440, height: 900 });
  await login(page);
  await page.goto(DEMO);
  const c = await row(page, 'ui_admin/secret').evaluate(el => { const f = getComputedStyle(el).color, b = getComputedStyle(document.querySelector('#reporail')!).backgroundColor; return { f, b }; });
  const lum = (s: string) => { const [r, g, b] = s.match(/[\d.]+/g)!.slice(0, 3).map(Number).map(v => { v /= 255; return v <= .03928 ? v / 12.92 : ((v + .055) / 1.055) ** 2.4; }); return .2126 * r + .7152 * g + .0722 * b; };
  const [a, b] = [lum(c.f), lum(c.b)].sort((x, y) => y - x);
  expect((a + .05) / (b + .05)).toBeGreaterThan(4.5);
  await shot(page, 'reporail-dark');
});
