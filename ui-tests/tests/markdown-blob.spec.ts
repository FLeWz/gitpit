import { test, expect, login } from '../fixtures';

test('markdown file renders by default, toggle shows the source', async ({ page, errors }) => {
  await login(page, 'ui_admin');
  await page.goto('/ui_admin/demo/blob/main/README.md');
  await expect(page.locator('.blob-main .markdown-body h1').first()).toHaveText('Demo project');
  await expect(page.locator('table.blob')).toHaveCount(0);
  await expect(page.locator('.Box-header').getByRole('link', { name: 'Preview' })).toHaveAttribute('aria-current', 'true');
  await page.locator('.Box-header').getByRole('link', { name: 'Code' }).click();
  await expect(page).toHaveURL(/display=source/);
  await expect(page.locator('table.blob tr').first()).toContainText('# Demo project');
  await expect(page.locator('.markdown-body')).toHaveCount(0);
  await page.locator('.Box-header').getByRole('link', { name: 'Preview' }).click();
  await expect(page.locator('.markdown-body h1').first()).toHaveText('Demo project');
  // non-markdown files have no toggle
  await page.goto('/ui_admin/demo/blob/main/src/main.go');
  await expect(page.locator('.Box-header').getByRole('link', { name: 'Preview' })).toHaveCount(0);
  expect(errors.filter(e => !/4\d\d/.test(e))).toEqual([]);
});
