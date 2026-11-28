import { test, expect, login } from '../fixtures';
import fs from 'node:fs';
import path from 'node:path';

const R = '/ui_admin/demo';
const sizes = [{ width: 1280, height: 800 }, { width: 1920, height: 1080 }, { width: 390, height: 844 }];

// Page list; {sha} is resolved from the commits page, ids come from seed.mjs / seed-ci.mjs.
const pages: [string, string][] = [
  ['repo-home', R], ['longmsg-home', '/ui_admin/longmsg'], ['tree', `${R}/tree/main/src`], ['blob', `${R}/blob/main/src/main.go`],
  ['blame', `${R}/blame/main/src/main.go`], ['commits', `${R}/commits/main`], ['commit', `${R}/commit/{sha}`],
  ['commit-split', `${R}/commit/{sha}?view=split`], ['compare', `${R}/compare/main...feature/x-y`], ['branches', `${R}/branches`],
  ['tags', `${R}/tags`], ['search', `${R}/search?q=main`], ['issues', `${R}/issues`], ['issue', `${R}/issues/1`],
  ['mrs', `${R}/merge_requests`], ['mr', `${R}/merge_requests/1`], ['mr-commits', `${R}/merge_requests/1?tab=commits`],
  ['mr-files', `${R}/merge_requests/1?tab=files`], ['pipelines', `${R}/pipelines`], ['pipeline', `${R}/pipelines/2`],
  ['job', `${R}/jobs/{job}`], ['new-repo', '/new'], ['profile', '/ui_admin'], ['repo-settings', `${R}/settings`],
  ['repo-settings-ci', `${R}/settings/ci`], ['collaborators', `${R}/settings/collaborators`],
  ['settings-password', '/settings/password'], ['settings-tokens', '/settings/tokens'], ['settings-ssh', '/settings/ssh-keys'],
  ['admin-users', '/admin/users'], ['admin-settings', '/admin/settings'], ['admin-stats', '/admin/stats'], ['admin-runners', '/admin/runners'],
];

// Elements that are intentionally scrollable/clipped are skipped via their clipping ancestor.
const overflowers = () => {
  const W = window.innerWidth, out: string[] = [];
  for (const el of document.body.querySelectorAll('*')) {
    const r = el.getBoundingClientRect();
    if (r.width === 0 || r.right <= W + 1) continue;
    if (getComputedStyle(el).position === 'fixed') continue;
    let clipped = false;
    for (let p = el.parentElement; p && p !== document.body; p = p.parentElement) {
      const cs = getComputedStyle(p);
      if (cs.overflowX !== 'visible' || cs.display === 'none') { clipped = true; break; }
    }
    if (!clipped && !el.closest('pre,.diffscroll,.codewrap,.stages,.joblog')) out.push(`${el.tagName}.${(el.className + '').slice(0, 40)} right=${Math.round(r.right)}`);
  }
  return out.slice(0, 8);
};

async function resolve(page: import('@playwright/test').Page, url: string) {
  if (url.includes('{sha}')) {
    const h = await (await page.request.get(`${R}/commits/main`)).text();
    url = url.replace('{sha}', /\/commit\/([0-9a-f]{40})/.exec(h)![1]);
  }
  return url.replace('{job}', '1');
}

for (const scheme of ['light', 'dark'] as const) for (const vp of sizes) {
  test.describe(`${scheme} ${vp.width}`, () => {
    test.use({ colorScheme: scheme, viewport: vp });
    test(`no overflow, aligned edges`, async ({ page }) => {
      test.setTimeout(180_000);
      await login(page);
      const bad: string[] = [];
      for (const [name, u] of pages) {
        const url = await resolve(page, u);
        const resp = await page.goto(url);
        if (resp!.status() >= 400) { bad.push(`${name}: HTTP ${resp!.status()}`); continue; }
        if (process.env.LAYOUT_SHOTS) {
          const d = path.join(process.env.UI_OUT || '.', 'screens'); fs.mkdirSync(d, { recursive: true });
          await page.screenshot({ path: path.join(d, `${name}-${scheme}-${vp.width}.png`) });
        }
        const sw = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
        if (sw > 0) bad.push(`${name}: scrollWidth exceeds viewport by ${sw}px`);
        const o = await page.evaluate(overflowers);
        if (o.length) bad.push(`${name}: beyond right edge: ${o.join(', ')}`);
        // header content, repo tabs and main content share left/right edges
        const e = await page.evaluate(() => {
          const px = (s: string) => parseFloat(s) || 0;
          const m = document.querySelector('main')!, cs = getComputedStyle(m), mr = m.getBoundingClientRect();
          const rm = document.querySelector('#railgrid:not(.rail-off) #reporail') && getComputedStyle(document.querySelector('#reporail')!).display !== 'none' ? document.querySelector('.rail-main')!.getBoundingClientRect().left : null; // rail widens the left inset of the tabs
          const items = [...document.querySelectorAll('.Header > .Header-item')].map(x => x.getBoundingClientRect()).filter(r => r.width);
          const tabs = document.querySelector('nav.UnderlineNav')?.getBoundingClientRect();
          return { ml: mr.left + px(cs.paddingLeft), mr: mr.right - px(cs.paddingRight), hl: items[0].left, hr: items[items.length - 1].right,
            tl: tabs?.left, tr: tabs?.right, rm, ful: document.querySelector('.Header-item')!.getBoundingClientRect().left };
        });
        const near = (a: number, b: number) => Math.abs(a - b) <= 1;
        if (!near(e.hl, e.ml)) bad.push(`${name}: header left ${e.hl} != main left ${e.ml}`);
        if (!near(e.hr, e.mr)) bad.push(`${name}: header right ${e.hr} != main right ${e.mr}`);
        if (e.tl !== undefined && (!near(e.tl, e.rm ?? e.ml) || !near(e.tr!, e.mr))) bad.push(`${name}: repo tabs ${e.tl}-${e.tr} != main ${e.ml}-${e.mr}`);
      }
      expect(bad).toEqual([]);
    });
  });
}

test('file browser: long commit message is one ellipsized line', async ({ page }) => {
  await login(page);
  await page.goto('/ui_admin/longmsg');
  for (const sel of ['.Box-row:has-text("short.txt") .msg', '.Box-header .msg']) {
    const c = page.locator(sel).first();
    await expect(c, sel).toBeVisible();
    const m = await c.evaluate(el => ({ h: el.getBoundingClientRect().height, lh: parseFloat(getComputedStyle(el).lineHeight), sw: el.scrollWidth, cw: el.clientWidth,
      to: getComputedStyle(el).textOverflow, t: el.querySelector('a')?.getAttribute('title') }));
    expect(m.h, sel).toBeLessThanOrEqual(m.lh + 2);
    expect(m.sw, sel).toBeGreaterThan(m.cw);
    expect(m.to).toBe('ellipsis');
    expect(m.t).toContain('until the end');
  }
  // long file name ellipsizes, age column is right aligned in one line
  const row = page.locator('.Box-row:has-text("a-very-long")').first();
  const name = row.locator('.fname');
  expect(await name.evaluate(el => el.scrollWidth > el.clientWidth)).toBe(true);
  const age = row.locator('.fage');
  expect(await age.evaluate(el => getComputedStyle(el).textAlign)).toBe('right');
  const rr = await row.evaluate(el => el.getBoundingClientRect().right), ar = await age.evaluate(el => el.getBoundingClientRect().right);
  expect(rr - ar).toBeLessThan(20);
});
