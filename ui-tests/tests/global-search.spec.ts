import { test, expect, login } from '../fixtures';
import fs from 'node:fs';
import path from 'node:path';

const shot = async (page, name: string) => {
  const dir = path.join(process.env.UI_OUT || 'out', 'screens'); fs.mkdirSync(dir, { recursive: true });
  await page.screenshot({ path: path.join(dir, name + '.png') });
};
// the background indexer runs after the seed push: poll until code results show up
async function codeResults(page, q: string) {
  await expect(async () => {
    await page.goto('/search?type=code&q=' + encodeURIComponent(q));
    await expect(page.locator('.gs-snip mark').first()).toBeVisible({ timeout: 1000 });
  }).toPass({ timeout: 60_000, intervals: [1000] });
}

test.describe('global search', () => {
  test('header input on login page, "/" focuses, Esc blurs', async ({ page, errors }) => {
    await page.context().clearCookies();
    await page.goto('/login');
    const input = page.getByPlaceholder('Search or jump to...');
    await expect(input).toBeVisible();
    await page.evaluate(() => (document.activeElement as HTMLElement).blur()); // login form autofocuses
    await page.keyboard.press('/');
    await expect(input).toBeFocused();
    await page.keyboard.press('Escape');
    await expect(input).not.toBeFocused();
    await page.getByLabel('Username or email').focus();
    await page.keyboard.type('a/b'); // "/" inside inputs is typed, not captured
    await expect(page.getByLabel('Username or email')).toHaveValue('a/b');
    expect(errors).toEqual([]);
  });

  test('finds repo, code, symbol, issue; scope chip restricts', async ({ page, errors }) => {
    test.setTimeout(120_000);
    await login(page, 'ui_admin');
    await page.goto('/ui_admin/demo');
    const input = page.getByPlaceholder('Search or jump to...');
    await expect(page.locator('.hs-chip')).toBeVisible();
    await page.keyboard.press('/');
    await input.fill('main');
    await input.press('Enter');
    await expect(page).toHaveURL(/repo=ui_admin%2Fdemo/);
    await page.goto('/search?q=demo&type=repos');
    await expect(page.getByRole('link', { name: 'ui_admin/demo' }).first()).toBeVisible();
    await shot(page, 'gs-repos');
    await page.goto('/search?q=broken&type=issues');
    await expect(page.getByRole('link', { name: 'Something is broken' })).toBeVisible();
    await shot(page, 'gs-issues');
    await codeResults(page, 'println');
    await shot(page, 'gs-code');
    await page.goto('/search?q=main&type=symbols');
    await expect(page.locator('.Box-row a.text-bold', { hasText: 'main' }).first()).toBeVisible();
    await shot(page, 'gs-symbols');
    // scope chip: only the scoped repo's hits; clearing the chip searches everywhere
    await page.goto('/ui_admin/demo');
    await page.getByPlaceholder('Search or jump to...').fill('println');
    await page.keyboard.press('Enter');
    await expect(page.locator('.gs-code').first()).toBeVisible();
    for (const h of await page.locator('.Box-header a.Link--secondary').allTextContents()) expect(h).toBe('ui_admin/demo');
    await page.goto('/ui_admin/demo');
    await page.locator('.hs-clear').click();
    await expect(page.locator('.hs-chip')).toBeHidden();
    await page.getByPlaceholder('Search or jump to...').fill('demo');
    await page.keyboard.press('Enter');
    await expect(page).not.toHaveURL(/repo=/);
    expect(errors).toEqual([]);
  });

  test('private repo of ui_admin is invisible to ui_bob', async ({ page }) => {
    await login(page, 'ui_bob');
    await page.goto('/search?q=secret&type=repos');
    await expect(page.locator('a[href="/ui_admin/secret"]')).toHaveCount(0);
    await page.goto('/search?q=repo:ui_admin/secret+is:open');
    await expect(page.locator('a[href^="/ui_admin/secret"]')).toHaveCount(0);
    await login(page, 'ui_admin');
    await page.goto('/search?q=secret&type=repos');
    await expect(page.locator('a[href="/ui_admin/secret"]').first()).toBeVisible();
  });

  test('dark mode readable, no CSP errors', async ({ page, errors }) => {
    await page.emulateMedia({ colorScheme: 'dark' });
    await login(page, 'ui_admin');
    await page.goto('/search?q=demo');
    await page.getByPlaceholder('Search or jump to...').focus();
    await shot(page, 'gs-dark');
    const [fg, bg] = await page.locator('.hs-input').evaluate(e => [getComputedStyle(e).color, getComputedStyle(e.closest('form')!).backgroundColor]);
    expect(fg).not.toBe(bg);
    expect(errors).toEqual([]);
  });
});
