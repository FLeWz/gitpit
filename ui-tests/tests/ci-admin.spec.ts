import { test, expect, login } from '../fixtures';
import type { Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';

async function shot(page: Page, name: string) {
  const dir = path.join(process.env.UI_OUT || path.resolve(__dirname, '..'), 'screens');
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
}
test.beforeAll(() => { execFileSync('node', [path.resolve(__dirname, '..', 'seed-ci.mjs')]); });
test.beforeEach(async ({ context }) => {
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective + ' ' + e.blockedURI)));
});

const R = '/ui_admin/demo';
test('ci variables: add via form', async ({ page }) => {
  await login(page);
  for (const [k, masked] of [['DEPLOY_TOKEN', true], ['GOFLAGS', false]] as const) {
    await page.goto(`${R}/settings/ci`);
    await page.locator('#key').fill(k);
    await page.locator('#value').fill('supersecret-value');
    if (masked) { await page.getByLabel('Masked').check(); await page.getByLabel('Protected').check(); }
    await page.getByRole('button', { name: 'Save variable' }).click();
  }
  await expect(page.getByText('DEPLOY_TOKEN')).toBeVisible();
  await expect(page.locator('.Label', { hasText: 'masked' })).toBeVisible();
});
const pages: [string, string, string][] = [
  ['pipelines', `${R}/pipelines`, 'Pipelines'], ['pipeline', `${R}/pipelines/2`, 'Pipeline #2'],
  ['new', `${R}/pipelines/new`, 'Run pipeline'], ['lint', `${R}/ci/lint`, 'CI lint'], ['ci-settings', `${R}/settings/ci`, 'CI variables'],
  ['admin-users', '/admin/users', 'Users'], ['admin-invites', '/admin/invites', 'Invites'], ['admin-runners', '/admin/runners', 'Runners'],
  ['admin-settings', '/admin/settings', 'Instance settings'], ['admin-stats', '/admin/stats', 'System stats'],
];
for (const scheme of ['light', 'dark'] as const) {
  test.describe(scheme, () => {
    test.use({ colorScheme: scheme });
    for (const [name, url, h] of pages) {
      test(`${name} renders`, async ({ page, errors }) => {
        await login(page);
        await page.goto(url);
        await expect(page.getByRole('heading', { name: h, exact: false }).first()).toBeVisible();
        await shot(page, `${name}-${scheme}`);
        expect(errors).toEqual([]);
      });
    }
    test('job page: terminal log, sections, retry', async ({ page, errors }) => {
      await login(page);
      await page.goto(`${R}/pipelines/2`);
      await page.getByRole('link', { name: 'unit-tests' }).click();
      await expect(page.locator('#log details').first()).toBeVisible();
      await expect(page.getByRole('button', { name: /Retry/ })).toBeVisible();
      await shot(page, `job-${scheme}`);
      expect(errors).toEqual([]);
    });
  });
}
test('pipelines list shows status icons', async ({ page }) => {
  await login(page);
  await page.goto(`${R}/pipelines`);
  await expect(page.locator('.color-fg-success svg').first()).toBeVisible();
  await expect(page.locator('.color-fg-danger svg').first()).toBeVisible();
});
test('lint shows errors', async ({ page, errors }) => {
  await login(page);
  await page.goto(`${R}/ci/lint`);
  await page.locator('textarea[name=text]').fill('build:\n  nonsense: [');
  await page.getByRole('button', { name: 'Lint this text' }).click();
  await expect(page.locator('.flash-error')).toBeVisible();
  await shot(page, 'lint-errors');
  expect(errors).toEqual([]);
});
test('admin pages 403 for non-admin', async ({ page }) => {
  await login(page, 'ui_bob');
  for (const u of ['/admin/users', '/admin/runners', '/admin/settings', '/admin/stats']) {
    const r = await page.goto(u);
    expect(r!.status(), u).toBe(403);
  }
  await login(page, 'ui_admin');
});
