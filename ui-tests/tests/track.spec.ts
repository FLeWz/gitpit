import { test, expect, login } from '../fixtures';
import fs from 'node:fs';
import path from 'node:path';
import type { Page } from '@playwright/test';

async function shot(page: Page, name: string) {
  const dir = path.join(process.env.UI_OUT || path.resolve(__dirname, '..', 'screens'), 'screens');
  fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
}

test.beforeEach(async ({ context }) => {
  await context.addInitScript(() =>
    document.addEventListener('securitypolicyviolation', e => console.error('CSP violation: ' + e.violatedDirective)));
});

const R = '/ui_admin/demo';

test('issues: list, create, comment, close, reopen', async ({ page, errors }) => {
  await login(page);
  await page.goto(R + '/issues');
  await expect(page.getByRole('link', { name: /Open/ }).first()).toBeVisible();
  await expect(page.locator('.IssueLabel').first()).toBeVisible();
  await shot(page, 'issues');
  await page.getByRole('link', { name: 'New issue' }).click();
  await page.getByLabel('Title').fill('Track issue');
  await page.getByLabel('Description').fill('body **text**');
  await page.getByRole('button', { name: 'Submit new issue' }).click();
  await expect(page.getByRole('heading', { name: /Track issue/ })).toBeVisible();
  await page.getByLabel(/Add a comment/).fill('a comment');
  await page.getByRole('button', { name: 'Comment', exact: true }).click();
  await expect(page.locator('.Box-body', { hasText: 'a comment' })).toBeVisible();
  await page.getByRole('button', { name: /Close issue/ }).click();
  await expect(page.locator('.State', { hasText: 'closed' })).toBeVisible();
  await page.getByLabel(/Add a comment/).fill('again');
  await page.getByRole('button', { name: /Reopen issue/ }).click();
  await expect(page.locator('.State', { hasText: 'open' })).toBeVisible();
  await shot(page, 'issue');
  await page.goto(R + '/labels');
  await shot(page, 'labels');
  expect(errors).toEqual([]);
});

test('merge requests: list, inline comment, create via form, merge', async ({ page, errors }) => {
  await login(page);
  await page.goto(R + '/merge_requests');
  await shot(page, 'mr-list');
  await page.goto(R + '/merge_requests/1?tab=files');
  await page.locator('button.cmt').first().click();
  await page.locator('tr#inline-row textarea').fill('inline note');
  await page.locator('tr#inline-row').getByRole('button', { name: 'Comment' }).click();
  await expect(page.locator('tr.cm', { hasText: 'inline note' })).toBeVisible();
  await shot(page, 'mr-files');
  await page.goto(R + '/merge_requests/1');
  await shot(page, 'mr');
  await page.goto(R + '/merge_requests/new?source=feature/x-y&target=main');
  await shot(page, 'mr-new');
  // the seeded MR already covers these branches: the form must refuse a duplicate
  await page.getByLabel('Title').fill('Track MR');
  await page.getByRole('button', { name: 'Create merge request' }).click();
  await expect(page.getByRole('alert')).toContainText('already exists');
  await page.goto(R + '/merge_requests/1');
  await page.getByRole('button', { name: /^Merge$/ }).click();
  await expect(page.locator('.flash-success', { hasText: 'Merged by' })).toBeVisible();
  expect(errors.filter(e => !e.includes('422'))).toEqual([]); // 422 = the duplicate-MR refusal
});

test('dark mode: issue and MR pages readable', async ({ page, errors }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await login(page);
  for (const [p, n] of [[R + '/issues/1', 'issue-dark'], [R + '/merge_requests/1?tab=files', 'mr-files-dark']]) {
    await page.goto(p);
    expect(await page.evaluate(() => getComputedStyle(document.body).backgroundColor)).not.toBe('rgb(255, 255, 255)');
    await shot(page, n);
  }
  expect(errors).toEqual([]);
});
