import { test, expect, login, PASS } from '../fixtures';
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

test('login: card, wrong password message, success, sign out', async ({ page, errors }) => {
  await page.context().clearCookies();
  await page.goto('/login');
  await expect(page.locator('.auth-wrap .logo')).toBeVisible();
  await shot(page, 'acct-login');
  await page.getByLabel('Username or email').fill('ui_bob');
  await page.getByLabel('Password').fill('wrong-password');
  await page.getByRole('button', { name: 'Sign in' }).click();
  await expect(page.locator('.flash-error')).toContainText('Invalid username or password');
  await page.getByLabel('Username or email').fill('ui_bob');
  await page.getByLabel('Password').fill(PASS);
  await page.getByRole('button', { name: 'Sign in' }).click();
  await expect(page).not.toHaveURL(/\/login/);
  await page.locator('summary[aria-label="Account menu"]').click();
  await page.getByRole('button', { name: 'Sign out' }).click();
  await expect(page).toHaveURL(/\/login/);
  expect(errors.filter(e => !/401/.test(e))).toEqual([]);
});

test('profile page: sidebar, repo list, filter, blankslate', async ({ page, errors }) => {
  await login(page, 'ui_admin');
  await page.goto('/ui_admin');
  await expect(page.locator('.avatar-lg')).toBeVisible();
  await expect(page.getByText(/\d+ repositories/)).toBeVisible();
  await expect(page.locator('.Box-row .Label').first()).toBeVisible();
  await shot(page, 'acct-profile');
  await page.goto('/ui_admin?q=zzzznomatch');
  await expect(page.locator('.blankslate')).toBeVisible();
  expect(errors).toEqual([]);
});

test('settings area: sidebar + pages render, PAT flow', async ({ page, errors }) => {
  await login(page, 'ui_admin');
  for (const [p, h] of [['/settings/password', 'Change password'], ['/settings/tokens', 'Personal access tokens'], ['/settings/sessions', 'Active sessions'], ['/settings/ssh-keys', 'SSH keys']]) {
    await page.goto(p);
    await expect(page.getByRole('heading', { name: h, exact: true })).toBeVisible();
    await expect(page.locator('nav[aria-label="Personal settings"] .menu-item.selected')).toHaveCount(1);
  }
  await page.goto('/settings/tokens');
  await page.getByLabel('Name').fill('pw-' + Date.now());
  await page.locator('input[name=scope]').first().check();
  await page.getByRole('button', { name: 'Generate token' }).click();
  await expect(page.locator('.flash-success code')).toBeVisible();
  await shot(page, 'acct-tokens');
  await page.getByRole('button', { name: 'Delete' }).first().click();
  await expect(page.locator('.flash-success code')).toHaveCount(0);
  expect(errors).toEqual([]);
});

test('create repo via form, settings sidebar, danger zone needs typed name', async ({ page, errors }) => {
  await login(page, 'ui_admin');
  const name = 'acct-' + Date.now();
  await page.goto('/new');
  await shot(page, 'acct-new');
  await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByRole('radio', { name: /Public/ }).check();
  await page.getByRole('button', { name: 'Create repository' }).click();
  await expect(page).toHaveURL(new RegExp('/ui_admin/' + name));
  for (const sub of ['', '/collaborators', '/branches', '/anonymous', '/ci']) {
    await page.goto(`/ui_admin/${name}/settings${sub}`);
    await expect(page.locator('nav[aria-label="Repository settings"] .menu-item.selected')).toHaveCount(1);
  }
  await page.goto(`/ui_admin/${name}/settings`);
  await expect(page.locator('.Box--danger')).toBeVisible();
  await shot(page, 'acct-reposettings');
  await page.locator('.Box--danger input[name=confirm]').last().fill('wrong/name');
  await page.getByRole('button', { name: 'Delete this repository' }).click();
  await expect(page.locator('.flash-error')).toBeVisible();
  expect((await page.request.get(`/ui_admin/${name}`)).status()).toBe(200);
  await page.locator('.Box--danger input[name=confirm]').last().fill(`ui_admin/${name}`);
  await page.getByRole('button', { name: 'Delete this repository' }).click();
  expect((await page.request.get(`/ui_admin/${name}`)).status()).toBe(404);
  expect(errors.filter(e => !/4\d\d/.test(e))).toEqual([]);
});

test('error pages are friendly', async ({ page }) => {
  await login(page, 'ui_bob');
  const r = await page.goto('/ui_admin/secret');
  expect(r!.status()).toBe(404);
  await expect(page.locator('.blankslate')).toContainText('Not found');
  await expect(page.locator('.flash-error')).toHaveCount(0);
  await shot(page, 'acct-404');
  const f = await page.goto('/ui_admin/demo/settings');
  expect([403, 404]).toContain(f!.status());
});

test.describe('dark mode', () => {
  test.use({ colorScheme: 'dark' });
  test('account pages readable', async ({ page, errors }) => {
    await login(page, 'ui_admin');
    await page.goto('/settings/tokens');
    await shot(page, 'acct-dark-tokens');
    await page.goto('/ui_admin');
    await shot(page, 'acct-dark-profile');
    const bg = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
    expect(bg).not.toBe('rgb(255, 255, 255)');
    expect(errors).toEqual([]);
  });
});
