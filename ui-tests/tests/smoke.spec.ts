import { test, expect, login } from '../fixtures';
import type { Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

// viewport-only screenshots for local visual inspection (gitignored)
async function shot(page: Page, name: string) {
  const dir = (process.env.UI_OUT ? path.join(process.env.UI_OUT, 'screens') : path.resolve(__dirname, '..', 'screens'));
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
}

test.beforeEach(async ({ context }) => {
  // surface CSP violations as console errors
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' ' + e.blockedURI)));
});

const NESTED = '/ui_admin/demo/blob/main/dir%20with%20spaces/file%20with%20spaces.txt';
const UNI = '/ui_admin/demo/blob/main/%C3%BCn%C3%AF/%E6%97%A5%E6%9C%AC%E8%AA%9E%20%E3%83%95%E3%82%A1%E3%82%A4%E3%83%AB.txt';
const DEEP = '/ui_admin/demo/tree/main/docs/guide/advanced';
const SLASH_REF = '/ui_admin/demo/tree/feature/x-y/src/util';
const SLASH_BLOB = '/ui_admin/demo/blob/feature/x-y/src/util/feature.go';

test('login page renders, favicon links present', async ({ page, errors }) => {
  await page.context().clearCookies();
  await page.goto('/login');
  await expect(page.getByRole('heading', { name: 'Sign in' })).toBeVisible();
  await expect(page.locator('link[rel=icon][href="/favicon.svg"]')).toHaveCount(1);
  await shot(page, 'login');
  expect(errors).toEqual([]);
});

test('favicons are served at the root', async ({ request }) => {
  for (const [p, type] of [['/favicon.ico', /image\//], ['/favicon.svg', /image\/svg/], ['/apple-touch-icon.png', /image\/png/]] as const) {
    const r = await request.get(p);
    expect(r.status(), p).toBe(200);
    expect(r.headers()['content-type'], p).toMatch(type);
  }
});

test('header menus open and work without scripts', async ({ page, errors }) => {
  await login(page, 'ui_admin');
  await page.getByRole('button', { name: 'Create new…' }).or(page.locator('summary[aria-label="Create new…"]')).click();
  await expect(page.getByRole('banner').getByRole('link', { name: 'New repository' })).toBeVisible();
  await expect(page.getByRole('banner').getByRole('link', { name: 'Import repository' })).toBeVisible();
  await shot(page, 'menu-plus');
  await page.mouse.click(5, 600); // outside click closes the details overlay
  await expect(page.getByRole('banner').getByRole('link', { name: 'New repository' })).toBeHidden();
  await page.locator('summary[aria-label="Account menu"]').click();
  await expect(page.getByRole('button', { name: 'Sign out' })).toBeVisible();
  await expect(page.getByRole('link', { name: 'Users' })).toBeVisible(); // admin only
  await shot(page, 'menu-user');
  expect(errors).toEqual([]);
});

test('non-admin has no admin menu entries', async ({ page }) => {
  await login(page, 'ui_bob');
  await page.locator('summary[aria-label="Account menu"]').click();
  await expect(page.getByRole('link', { name: 'Your profile' })).toBeVisible();
  await expect(page.getByRole('link', { name: 'Users' })).toHaveCount(0);
});

test('sign out works (POST + CSRF)', async ({ page }) => {
  await login(page, 'ui_bob');
  await page.locator('summary[aria-label="Account menu"]').click();
  await page.getByRole('button', { name: 'Sign out' }).click();
  await expect(page.getByRole('link', { name: 'Sign in' })).toBeVisible();
});

test('repo page: header, tabs, readme', async ({ page, errors }) => {
  await login(page);
  await page.goto('/ui_admin/demo');
  await expect(page.locator('.UnderlineNav-item.selected')).toHaveText(/Code/);
  await expect(page.getByRole('link', { name: /Issues/ }).locator('.Counter')).toHaveText('1');
  await expect(page.getByRole('link', { name: /Merge requests/ }).locator('.Counter')).toHaveText('1');
  await expect(page.locator('.markdown-body h1').first()).toHaveText('Demo project');
  await shot(page, 'repo');
  await page.goto('/ui_admin/demo/issues');
  await expect(page.locator('.UnderlineNav-item.selected')).toHaveText(/Issues/);
  await shot(page, 'issues');
  await page.goto('/ui_admin/demo/issues/1');
  await shot(page, 'issue');
  expect(errors).toEqual([]);
});

test('every breadcrumb and ref-selector link returns 200', async ({ page, errors }) => {
  await login(page);
  let checked = 0;
  for (const p of ['/ui_admin/demo', DEEP, DEEP + '/', SLASH_REF, NESTED, UNI, SLASH_BLOB,
    '/ui_admin/demo/blame/main/src/main.go', '/ui_admin/demo/commits/main', '/ui_admin/demo/commits/feature/x-y']) {
    const r = await page.goto(p);
    expect(r!.status(), p).toBe(200);
    const links = await page.evaluate(() => [
      ...[...document.querySelectorAll('nav.crumbs a')].map(a => (a as HTMLAnchorElement).href),
      ...[...document.querySelectorAll('select[data-nav] option')].map(o => new URL((o as HTMLOptionElement).value, location.href).href),
    ]);
    for (const l of links) {
      const resp = await page.goto(l);
      expect(resp!.status(), `${p} -> ${l}`).toBe(200);
      await expect(page.locator('body')).not.toContainText('Not found');
      checked++;
    }
  }
  expect(checked).toBeGreaterThan(20);
  expect(errors.slice(0, 5)).toEqual([]);
});

test('clicking through crumbs and the ref selector', async ({ page }) => {
  await login(page);
  await page.goto('/ui_admin/demo/blob/main/docs/guide/advanced/deep.md');
  await shot(page, 'blob');
  await page.locator('nav.crumbs').getByRole('link', { name: 'advanced' }).click();
  await expect(page).toHaveURL(/\/tree\/main\/docs\/guide\/advanced$/);
  await page.locator('nav.crumbs').getByRole('link', { name: 'guide' }).click();
  await expect(page).toHaveURL(/\/tree\/main\/docs\/guide$/);
  await page.locator('nav.crumbs').getByRole('link', { name: 'demo' }).click();
  await expect(page).toHaveURL(/\/tree\/main$/);
  await page.locator('select[data-nav]').selectOption({ label: 'branch: feature/x-y' });
  await expect(page).toHaveURL(/\/tree\/feature\/x-y$/);
  await expect(page.locator('body')).not.toContainText('Not found');
  await shot(page, 'tree-feature');
});

test.describe('dark mode', () => {
  test.use({ colorScheme: 'dark' });
  const lum = (c: string) => {
    const [r, g, b] = (c.match(/[\d.]+/g) || []).slice(0, 3).map(Number).map(v => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; });
    return 0.2126 * r + 0.7152 * g + 0.0722 * b;
  };
  for (const p of ['/login', '/ui_admin/demo', '/ui_admin/demo/blob/main/src/main.go', '/ui_admin/demo/issues/1', '/ui_admin/demo/merge_requests/1', '/ui_admin/demo/commits/main', '/new']) {
    test('readable ' + p, async ({ page, errors }, info) => {
      if (p !== '/login') await login(page);
      await page.goto(p);
      // effective background: nearest non-transparent ancestor
      const pairs = await page.evaluate(() => {
        const bg = (el: Element | null): string => {
          for (; el; el = el.parentElement) { const c = getComputedStyle(el).backgroundColor; const a = /rgba\(.*, ?([\d.]+)\)$/.exec(c); if (c !== 'transparent' && (!a || +a[1] >= 0.9)) return c; }
          return 'rgb(255, 255, 255)';
        };
        return [...document.querySelectorAll('body, main p, main td, main h1, main a, .UnderlineNav-item, main label, main code, .crumbs a')].slice(0, 80)
          .filter(e => (e as HTMLElement).offsetParent !== null || e === document.body)
          .map(e => ({ sel: e.tagName + '.' + e.className, fg: getComputedStyle(e).color, bg: bg(e) }));
      });
      expect(pairs.length).toBeGreaterThan(2);
      for (const { sel, fg, bg } of pairs) {
        const [a, b] = [lum(fg), lum(bg)].sort((x, y) => y - x);
        const ratio = (a + 0.05) / (b + 0.05);
        expect(ratio, `${sel} fg=${fg} bg=${bg}`).toBeGreaterThan(3);
      }
      expect(lum(pairs[0].bg), 'body must be dark').toBeLessThan(0.1);
      await shot(page, 'dark-' + p.replace(/\W+/g, '_'));
      expect(errors).toEqual([]);
    });
  }
});

test('no console errors or CSP violations on key pages', async ({ page, errors }) => {
  await login(page);
  for (const p of ['/', '/new', '/ui_admin', '/ui_admin/demo/tags', '/ui_admin/demo/branches', '/ui_admin/demo/pipelines',
    '/ui_admin/demo/merge_requests/1', '/ui_admin/demo/commit/' + (await page.request.get('/ui_admin/demo/commits/main').then(r => r.text())).match(/\/commit\/([0-9a-f]{40})/)![1],
    '/settings/password', '/admin/users', '/ui_admin/demo/settings']) {
    const r = await page.goto(p);
    expect(r!.status(), p).toBeLessThan(400);
  }
  expect(errors).toEqual([]);
});
