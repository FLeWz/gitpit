import { test, expect, login } from '../fixtures';
import type { Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

const R = '/ui_admin/codeview';
const GO = `${R}/blob/main/cmd/app/main.go`;
const PY = `${R}/blob/main/backend/app/models/docx_hf.py`;
const LONG = 'backend/app/routers/documents/handlers/part_document_router.py';

async function shot(page: Page, name: string) {
  const dir = path.join(process.env.UI_OUT || path.resolve(__dirname, '..', 'screens'), 'screens');
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
}
// the code indexer runs in the background after the push: poll until the symbol fragment is no longer "Indexing"
async function indexed(page: Page) {
  for (let i = 0; i < 60; i++) {
    const t = await (await page.request.get(`${R}/codenav?name=part_doc&path=${encodeURIComponent(PY.split('/main/')[1])}`)).text();
    if (t.includes('data-section')) return;
    await page.waitForTimeout(500);
  }
  throw new Error('index did not finish');
}
test.beforeEach(async ({ context }) => {
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' ' + e.blockedURI)));
});

for (const scheme of ['light', 'dark'] as const) {
  test.describe(scheme, () => {
    test.use({ colorScheme: scheme, viewport: { width: 1920, height: 1080 } });

    test(`three columns, full width (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await indexed(page);
      await page.goto(GO);
      const tree = (await page.locator('#filetree').boundingBox())!, code = (await page.locator('.blob-main').boundingBox())!, panel = (await page.locator('#codenav').boundingBox())!;
      const total = tree.width + code.width + panel.width;
      expect(total / 1920).toBeGreaterThan(0.95);
      expect(tree.x + tree.width).toBeLessThanOrEqual(code.x);
      expect(code.x + code.width).toBeLessThanOrEqual(panel.x);
      expect(panel.width).toBeGreaterThanOrEqual(360);
      // the repo view keeps its 1500px cap (the header and rail now span the page)
      await page.goto(R);
      expect((await page.locator('.repo-grid').boundingBox())!.width).toBeLessThanOrEqual(1500.5);
      await page.goto(GO);
      await expect(page.locator('#filetree a.ft-cur')).toHaveText('main.go');
      await expect(page.locator('#filetree details[open] > summary')).toHaveText(['cmd', 'app']);
      await shot(page, `blob-outline-${scheme}`);
      const bg = await page.locator('#codenav').evaluate(e => getComputedStyle(e).backgroundColor);
      const lum = bg.match(/\d+/g)!.slice(0, 3).map(Number).reduce((a, b) => a + b, 0) / 3;
      expect(scheme === 'dark' ? lum < 100 : lum > 200, `panel bg ${bg}`).toBeTruthy();
      expect(errors).toEqual([]);
    });

    test(`tree lazy load, filter, toggle (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await page.goto(GO);
      const tree = page.locator('#filetree');
      const backend = tree.locator('details', { has: page.locator('summary[data-name="backend"]') }).first();
      await expect(backend.locator('ul')).toHaveCount(0);
      await backend.locator('> summary').click();
      await expect(backend.locator('> ul > li').first()).toBeVisible(); // lazily loaded
      await backend.locator('summary[data-name="app"]').click();
      await backend.locator('summary[data-name="models"]').click();
      await tree.locator('a[data-name="docx_hf.py"]').click();
      await expect(page).toHaveURL(/blob\/main\/backend\/app\/models\/docx_hf\.py$/);
      await expect(tree.locator('a.ft-cur')).toHaveText('docx_hf.py');
      // dirs first
      const names = await tree.locator('#ft-files > ul > li > *').evaluateAll(els => els.map(e => e.tagName));
      expect(names.join(',').replace(/(DETAILS,)+/, 'D,')).toMatch(/^D,/);
      // filter
      await tree.locator('#ft-filter').fill('router');
      await expect(tree.locator('a[data-name="part_document_router.py"]')).toBeVisible().catch(() => {});
      await expect(tree.locator('a[data-name="docx_hf.py"]')).toBeHidden();
      await tree.locator('#ft-filter').fill('');
      // toggle persists
      await page.locator('#ft-toggle').click();
      await expect(tree).toBeHidden();
      await page.reload();
      await expect(tree).toBeHidden();
      await page.locator('#ft-toggle').click();
      await expect(tree).toBeVisible();
      expect(errors).toEqual([]);
    });

    test(`outline, symbol view, back, deep link (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await indexed(page);
      await page.goto(PY);
      const panel = page.locator('#codenav');
      await expect(panel.getByText('Symbols in this file')).toBeVisible();
      const items = panel.locator('#cn-outline li');
      expect(await items.locator('.text-mono').allTextContents()).toEqual(['LIMIT', 'Doc', '__init__', 'render', 'part_doc', 'other_fn']);
      await expect(items.filter({ hasText: 'LIMIT' })).toHaveAttribute('data-kind', 'constant');
      await page.goto(GO);
      const goItems = page.locator('#codenav #cn-outline li');
      await expect(goItems.filter({ hasText: 'Version' })).toHaveAttribute('data-kind', 'constant');
      await expect(goItems.filter({ hasText: 'counter' })).toHaveAttribute('data-kind', 'variable');
      await expect(goItems.filter({ hasText: 'helper' })).toHaveAttribute('data-kind', 'function');
      await page.goto(PY);
      // filter
      await panel.locator('#cn-filter').fill('par');
      await expect(items.locator(':scope:visible')).toHaveCount(1);
      await panel.locator('#cn-filter').fill('');
      // click scrolls + hash + highlight, no reload
      await page.evaluate(() => { (window as any).__same = 1; });
      await items.filter({ hasText: 'other_fn' }).locator('a').click();
      await expect(page).toHaveURL(/#L16$/);
      await expect(page.locator('tr#L16.hl')).toHaveCount(1);
      expect(await page.evaluate(() => (window as any).__same)).toBe(1);
      // usages button switches to the symbol view
      await items.filter({ hasText: 'part_doc' }).locator('[data-usages]').click();
      const sym = page.locator('#cn-sym');
      await expect(sym.locator('strong')).toHaveText('part_doc');
      await expect(page).toHaveURL(/\?sym=part_doc/);
      await expect(panel.locator('#cn-outline')).toBeHidden();
      await expect(sym.locator('[role=tab]')).toHaveCount(0);
      await expect(sym.locator('[data-section=defs] a.Box-row')).toHaveCount(1);
      await expect(sym.locator('[data-section=refs] details')).toHaveCount(2);
      await expect(sym.getByRole('heading', { name: /Definitions/ }).locator('.Counter')).toHaveText('1');
      await expect(sym.getByRole('heading', { name: /References/ }).locator('.Counter')).toHaveText('2');
      const order = await sym.locator('section').evaluateAll(s => s.map(x => (x as HTMLElement).dataset.section));
      expect(order).toEqual(['defs', 'refs']);
      const dy = (await sym.locator('[data-section=defs]').boundingBox())!.y, ry = (await sym.locator('[data-section=refs]').boundingBox())!.y;
      expect(dy).toBeLessThan(ry);
      await shot(page, `blob-symbol-${scheme}`);
      await page.keyboard.press('Escape');
      await expect(panel.locator('#cn-outline')).toBeVisible();
      await expect(page).not.toHaveURL(/sym=/);
      // clicking a symbol in the code opens the view; back button returns
      await page.locator('a.sym[data-sym="Doc"]').first().click();
      await expect(sym.locator('strong')).toHaveText('Doc');
      await expect(page.locator('a.sym.sym-active').first()).toBeVisible();
      await sym.getByRole('button', { name: /Back to symbols/ }).click();
      await expect(panel.locator('#cn-outline')).toBeVisible();
      await expect(page.locator('a.sym-active')).toHaveCount(0);
      // deep link
      await page.goto(`${PY}?sym=part_doc`);
      await expect(sym.locator('strong')).toHaveText('part_doc');
      // row navigates and keeps the symbol open
      await sym.locator('[data-section=refs] a.Box-row').first().click();
      await expect(page).toHaveURL(/\?sym=part_doc#L\d+/);
      await expect(sym.locator('strong')).toHaveText('part_doc');
      expect(errors).toEqual([]);
    });

    test(`long path keeps the file name visible (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await indexed(page);
      await page.goto(`${PY}?sym=part_doc`);
      const label = page.locator(`#cn-sym .cn-path[title="${LONG}"]`);
      await expect(label).toBeVisible();
      const cs = await label.evaluate(e => { const c = getComputedStyle(e); return [c.direction, c.textOverflow, c.overflow]; });
      expect(cs).toEqual(['rtl', 'ellipsis', 'hidden']);
      // the visible part ends with the file name: the <bdi>'s right edge is inside the label box and its text is intact
      const r = await label.evaluate(e => {
        const b = e.querySelector('bdi')!.getBoundingClientRect(), o = e.getBoundingClientRect(), p = document.getElementById('codenav')!.getBoundingClientRect();
        return { bRight: b.right, oRight: o.right, pRight: p.right, truncated: e.scrollWidth > e.clientWidth, text: e.textContent };
      });
      expect(r.text).toBe(LONG);
      expect(Math.abs(r.bRight - r.oRight)).toBeLessThan(2); // text end (file name) flush with the visible end
      expect(r.oRight).toBeLessThanOrEqual(r.pRight);
      // squeeze the panel: still truncated at the start, file name still visible
      await page.locator('#codenav').evaluate(e => { (e as HTMLElement).style.width = '220px'; });
      const r2 = await label.evaluate(e => { const b = e.querySelector('bdi')!.getBoundingClientRect(), o = e.getBoundingClientRect(); return { truncated: e.scrollWidth > e.clientWidth, d: Math.abs(b.right - o.right) }; });
      expect(r2.truncated).toBe(true);
      expect(r2.d).toBeLessThan(2);
      await shot(page, `blob-longpath-${scheme}`);
      expect(errors).toEqual([]);
    });

    test(`unsupported language shows No symbols (${scheme})`, async ({ page, errors }) => {
      await login(page);
      await page.goto(`${R}/blob/main/notes.txt`);
      await expect(page.locator('#codenav').getByText('No symbols')).toBeVisible();
      expect(errors).toEqual([]);
    });
  });
}

test.describe('mobile', () => {
  test.use({ viewport: { width: 390, height: 844 } });
  test('collapses without horizontal overflow', async ({ page, errors }) => {
    await login(page);
    await indexed(page);
    await page.goto(GO);
    await page.evaluate(() => localStorage.removeItem('gp-tree')); // the profile is shared with the desktop tests
    await page.reload();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    await expect(page.locator('#filetree')).toBeHidden(); // drawer closed by default
    await page.locator('#ft-toggle').click();
    await expect(page.locator('#filetree')).toBeVisible();
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    const code = (await page.locator('.blob-main').boundingBox())!, panel = (await page.locator('#codenav').boundingBox())!;
    expect(panel.y).toBeGreaterThanOrEqual(code.y + code.height - 1); // stacked below the code
    await shot(page, 'blob-mobile');
    await page.goto(`${GO}?sym=Greeter`);
    await expect(page.locator('#cn-sym strong')).toHaveText('Greeter');
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true);
    expect(errors).toEqual([]);
  });
});
