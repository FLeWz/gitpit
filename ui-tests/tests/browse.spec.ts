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
for (const scheme of ['light', 'dark'] as const) {
  test.describe(scheme, () => {
    test.use({ colorScheme: scheme });
    test(`browse pages render (${scheme})`, async ({ page, errors }) => {
      await login(page);
      const visit = async (url: string, name: string) => {
        const r = await page.goto(url);
        expect(r!.status(), url).toBe(200);
        await shot(page, `browse-${name}-${scheme}`);
      };
      await visit(R, 'home');
      await expect(page.locator('.Box-row').first()).toBeVisible();
      await expect(page.locator('.markdown-body')).toHaveCount(1);
      await page.locator('summary', { hasText: 'Code' }).click();
      await expect(page.locator('.clone-menu input').first()).toBeVisible();
      await visit(R + '/tree/main/docs', 'tree');
      await visit(R + '/commits/main', 'commits');
      await expect(page.locator('.Box-header', { hasText: 'Commits on' }).first()).toBeVisible();
      const sha = (await page.locator('a.btn.text-mono').first().textContent())!.trim();
      await visit(R + '/commit/' + sha, 'commit');
      await visit(R + '/commit/' + sha + '?view=split', 'commit-split');
      await visit(R + '/branches', 'branches');
      await visit(R + '/tags', 'tags');
      await visit(R + '/compare/main...feature/x-y', 'compare');
      await visit(R + '/search?q=func', 'search');
      await visit(R + '/blob/main/README.md', 'blob-md');
      await visit(R + '/blob/feature/x-y/src/util/feature.go', 'blob');
      await visit(R + '/blame/feature/x-y/src/util/feature.go', 'blame');
      expect(errors).toEqual([]);
    });
  });
}

test('blob toolbar and line anchors work', async ({ page, errors }) => {
  await login(page);
  await page.goto(R + '/blob/feature/x-y/src/util/feature.go');
  for (const n of ['Raw', 'Blame', 'History']) await expect(page.getByRole('link', { name: n }).first()).toBeVisible();
  await page.locator('td.ln a').first().click();
  await expect(page.locator('tr.hl')).toHaveCount(1);
  await page.getByRole('link', { name: 'History' }).click();
  await expect(page.locator('code', { hasText: 'src/util/feature.go' })).toBeVisible();
  expect(errors).toEqual([]);
});
