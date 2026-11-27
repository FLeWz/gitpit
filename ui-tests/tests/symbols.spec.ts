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

const R = '/ui_admin/symbols';
// the code indexer runs in the background after the push: wait until the panel fragment is no longer "Indexing"
async function indexed(page: Page) {
  for (let i = 0; i < 60; i++) {
    const t = await (await page.request.get(`${R}/codenav?name=Serve&path=main.go`)).text();
    if (t.includes('data-section')) return;
    await page.waitForTimeout(500);
  }
  throw new Error('index did not finish');
}

for (const scheme of ['light', 'dark'] as const) {
  test.describe(scheme, () => {
    test.use({ colorScheme: scheme });

    test(`symbol panel (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await indexed(page);
      await page.goto(`${R}/blob/main/main.go`);
      const panel = page.locator('#codenav'), sym = page.locator('#cn-sym');
      await expect(panel).toBeVisible(); // default state: outline of the file
      await expect(sym).toBeHidden();
      await page.locator('a.sym[data-sym="Serve"]').first().click();
      await expect(sym).toBeVisible();
      await expect(sym.locator('strong')).toHaveText('Serve');
      await expect(page).toHaveURL(/\?sym=Serve/);
      await expect(page.locator('a.sym.sym-active').first()).toBeVisible();
      // no tabs: definitions (2: config.go, server/server.go, same file first) above references, both with counters
      await expect(sym.locator('[role=tab], [data-tab]')).toHaveCount(0);
      await expect(sym.getByRole('heading', { name: /Definitions/ }).locator('.Counter')).toHaveText('2');
      await expect(sym.locator('[data-section=defs] a.Box-row')).toHaveCount(2);
      await expect(sym.locator('[data-section=defs] a.Box-row').first()).toContainText('config.go');
      await expect(sym.locator('[data-section=defs] mark').first()).toHaveText('Serve');
      await expect(sym.locator('[data-section=defs] .Label').first()).toHaveText('function');
      await expect(sym.locator('[data-section=refs]')).toBeVisible();
      await shot(page, `symbols-panel-${scheme}`);
      const bg = await panel.evaluate(e => getComputedStyle(e).backgroundColor);
      const lum = bg.match(/\d+/g)!.slice(0, 3).map(Number).reduce((a, b) => a + b, 0) / 3;
      expect(scheme === 'dark' ? lum < 100 : lum > 200, `panel bg ${bg}`).toBeTruthy();
      // Esc returns to the outline and drops ?sym=
      await page.keyboard.press('Escape');
      await expect(sym).toBeHidden();
      await expect(panel.locator('#cn-outline')).toBeVisible();
      await expect(page).not.toHaveURL(/sym=/);
      await expect(page.locator('a.sym-active')).toHaveCount(0);
      // shareable URL reopens it; back button works too
      await page.goto(`${R}/blob/main/main.go?sym=Serve`);
      await expect(sym.locator('strong')).toHaveText('Serve');
      await sym.getByRole('button', { name: /Back to symbols/ }).click();
      await expect(sym).toBeHidden();
      // clicking a definition row navigates in the same tab and keeps the symbol open there
      await page.goto(`${R}/blob/main/main.go?sym=Serve`);
      await sym.locator('[data-section=defs] a.Box-row', { hasText: 'server/server.go' }).click();
      await expect(page).toHaveURL(/\/blob\/main\/server\/server\.go\?sym=Serve#L9/);
      await expect(sym.locator('strong')).toHaveText('Serve');
      await expect(page.locator('tr#L9.hl')).toHaveCount(1);
      expect(errors).toEqual([]);
    });

    test(`references load more + empty state (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await indexed(page);
      await page.goto(`${R}/blob/main/main.go?sym=LoadConfig`);
      const panel = page.locator('#cn-sym');
      const rows = panel.locator('[data-section=refs] a.Box-row');
      await expect(rows).toHaveCount(30);
      await panel.getByRole('button', { name: 'Load more' }).click();
      await expect(rows).toHaveCount(36); // 35 in bulk.go + the call in main.go
      await expect(panel.getByRole('button', { name: 'Load more' })).toHaveCount(0);
      await expect(panel.locator('details[data-path="bulk.go"]')).toHaveCount(1); // split file merged
      // unknown symbol: blankslate with a text-search link
      await page.goto(`${R}/blob/main/main.go?sym=Nope`);
      await expect(panel.getByText('No definitions found in this repository')).toBeVisible();
      await expect(panel.getByText('No references found in this repository')).toBeVisible();
      await expect(panel.getByRole('link', { name: /Search text instead/i }).first()).toHaveAttribute('href', /\/search\?q=Nope/);
      expect(errors).toEqual([]);
    });

    test(`symbols search page (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await indexed(page);
      await page.goto(`${R}/search?q=load`);
      const tabs = page.getByRole('navigation', { name: 'Result type' });
      await expect(tabs.getByRole('link', { name: /Code/ })).toHaveAttribute('aria-current', 'page');
      await expect(tabs.getByRole('link', { name: /Symbols/ }).locator('.Counter')).toHaveText('2'); // LoadConfig, load_user
      await shot(page, `search-code-${scheme}`);
      await tabs.getByRole('link', { name: /Symbols/ }).click();
      await expect(page).toHaveURL(/type=symbols/);
      const rows = page.locator('table.cn-table tbody tr');
      await expect(rows).toHaveCount(2);
      await expect(rows.first().locator('mark')).toHaveText(/^load$/i);
      await shot(page, `search-symbols-${scheme}`);
      // language filter
      await page.getByRole('navigation', { name: 'Language' }).getByRole('link', { name: /Python/ }).click();
      await expect(rows).toHaveCount(1);
      await expect(rows.first()).toContainText('load_user');
      await expect(rows.first()).toContainText('app/models.py:6');
      // kind filter: clicking the active language again clears it; kind=function keeps both
      await page.getByRole('navigation', { name: 'Language' }).getByRole('link', { name: /Python/ }).click();
      await expect(rows).toHaveCount(2);
      await page.getByRole('navigation', { name: 'Kind' }).getByRole('link', { name: /function/ }).click();
      await expect(rows).toHaveCount(2);
      await page.getByRole('link', { name: 'config.go:6' }).click();
      await expect(page).toHaveURL(/\/blob\/main\/config\.go#L6/);
      // sym: prefix switches tab; exact match ranks first; empty state offers code search
      await page.goto(`${R}/search?q=sym:serve`);
      const sr = page.locator('table.cn-table tbody tr');
      await expect(sr).toHaveCount(4); // Serve x2, Server, NewServer
      await expect(sr.nth(0).locator('mark')).toHaveText('Serve');
      await expect(sr.nth(1).locator('mark')).toHaveText('Serve'); // both exact matches before the prefix match
      await expect(sr.nth(2)).toContainText('Server');
      await page.goto(`${R}/search?q=zzzqqq&type=symbols`);
      await expect(page.getByText('No symbols found')).toBeVisible();
      await page.goto(`${R}/search?q=zzzqqq`);
      await expect(page.getByText('No code matches')).toBeVisible();
      expect(errors).toEqual([]);
    });
  });
}

test('panel stacks below the code on mobile', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 });
  await login(page);
  await indexed(page);
  await page.goto(`${R}/blob/main/main.go?sym=Serve`);
  await expect(page.locator('#cn-sym strong')).toHaveText('Serve');
  const code = (await page.locator('.blob-main').boundingBox())!, box = (await page.locator('#codenav').boundingBox())!;
  expect(box.width).toBeGreaterThan(340);
  expect(box.y).toBeGreaterThanOrEqual(code.y + code.height - 1);
  await shot(page, 'symbols-panel-mobile');
});
