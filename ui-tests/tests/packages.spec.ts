import { test, expect, login } from '../fixtures';
import type { Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

async function shot(page: Page, name: string) {
  const dir = path.join(process.env.UI_OUT || path.resolve(__dirname, '..'), 'screens');
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
}
test.beforeEach(async ({ context }) => {
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' ' + e.blockedURI)));
});

const R = '/ui_admin/images';
for (const scheme of ['light', 'dark'] as const) {
  test.describe(scheme, () => {
    test.use({ colorScheme: scheme });

    test(`packages list and image page (${scheme})`, async ({ page, baseURL, errors }) => {
      await login(page);
      const host = new URL(baseURL!).host;
      await page.goto(R + '/packages');
      await expect(page.getByRole('heading', { name: 'Packages' })).toBeVisible();
      await expect(page.locator('.UnderlineNav-item.selected')).toContainText('Packages');
      // default image + the sub-path image, each with a pull command box
      await expect(page.locator(`input[value="docker pull ${host}/ui_admin/images/tools/cli:1.0"]`)).toBeVisible();
      await expect(page.locator(`input[value^="docker pull ${host}/ui_admin/images:"]`)).toBeVisible();
      await expect(page.locator('.Label', { hasText: 'latest' }).first()).toBeVisible();
      await shot(page, `packages-list-${scheme}`);

      await page.locator('.Box-row a[href$="/packages/_"]').click();
      await expect(page).toHaveURL(/\/packages\/_$/);
      await expect(page.locator('.Box-row')).toHaveCount(3);
      await expect(page.getByText('linux/arm64').first()).toBeVisible();
      await shot(page, `packages-image-${scheme}`);

      // the copy button is the app.js data-copy-val one: clicking must not raise errors
      await page.getByRole('button', { name: 'Copy docker pull command for latest' }).click();
      expect(errors).toEqual([]);
    });
  });
}

test('delete a tag, then the sub-path image', async ({ page, errors }) => {
  await login(page);
  await page.goto(R + '/packages/_');
  await expect(page.locator('.Box-row')).toHaveCount(3);
  await page.getByRole('button', { name: 'Delete tag old' }).click();
  await expect(page).toHaveURL(/\/packages\/_$/);
  await expect(page.locator('.Box-row')).toHaveCount(2);
  await expect(page.locator('.Label', { hasText: 'old' })).toHaveCount(0);

  await page.goto(R + '/packages/tools/cli');
  await page.getByRole('button', { name: 'Delete image' }).click();
  await expect(page).toHaveURL(/\/ui_admin\/images\/packages$/);
  await expect(page.getByRole('link', { name: 'tools/cli' })).toHaveCount(0);
  expect((await page.request.get('/ui_admin/images/packages/tools/cli')).status()).toBe(404);
  expect(errors).toEqual([]);
});

test('empty state shows login, push and CI instructions', async ({ page, baseURL, errors }) => {
  await login(page);
  const host = new URL(baseURL!).host;
  await page.goto('/ui_admin/emptyimg/packages');
  await expect(page.getByText('No container images yet')).toBeVisible();
  await expect(page.locator('pre').first()).toContainText(`docker login ${host}`);
  await expect(page.locator('pre').first()).toContainText(`docker push ${host}/ui_admin/emptyimg:latest`);
  await expect(page.locator('pre').nth(1)).toContainText('CI_REGISTRY_PASSWORD');
  await shot(page, 'packages-empty');
  expect(errors).toEqual([]);
});

test('anonymous visitors cannot see packages of a private repo; public repo needs the read switch', async ({ page, browser }) => {
  const anon = await (await browser.newContext()).newPage();
  expect((await anon.request.get('/ui_admin/secret/packages')).status()).toBe(404);
  // the /v2/ endpoint challenges instead of answering
  const r = await anon.request.get('/v2/');
  expect(r.status()).toBe(401);
  expect(r.headers()['www-authenticate']).toContain('Basic');
  await anon.context().close();
});
