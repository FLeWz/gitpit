import { test as base, chromium, expect } from '@playwright/test';
import path from 'node:path';

export const PASS = 'uitest-pass-123';

// Every test runs in a persistent context stored in <repo>/.playwright-profile (gitignored).
export const test = base.extend<{ errors: string[] }>({
  context: async ({ baseURL, colorScheme, viewport }, use) => {
    const ctx = await chromium.launchPersistentContext(process.env.UI_PROFILE || path.resolve(__dirname, '..', '.playwright-profile'), {
      baseURL, colorScheme: colorScheme ?? 'light', viewport: viewport ?? { width: 1280, height: 800 },
    });
    await use(ctx);
    await ctx.close();
  },
  // collects console errors / CSP violations / failed requests; asserted at the end of each test using it
  errors: async ({ page, baseURL }, use) => {
    const errs: string[] = [];
    page.on('console', m => { if (m.type() === 'error') errs.push('console: ' + m.text()); });
    page.on('pageerror', e => errs.push('pageerror: ' + e.message));
    page.on('response', r => { if (r.url().startsWith(baseURL!) && r.status() >= 500) errs.push(`${r.status()} ${r.url()}`); });
    await use(errs);
  },
});
export { expect };

// Logs in unless the persistent profile already holds a session for `user` (the login endpoint is rate limited).
export async function login(page: import('@playwright/test').Page, user = 'ui_admin') {
  await page.goto('/');
  const me = page.locator('.dropdown-header strong');
  if (await me.count() && (await me.textContent()) === user) return;
  await page.context().clearCookies();
  await page.goto('/login');
  await page.getByLabel('Username or email').fill(user);
  await page.getByLabel('Password').fill(PASS);
  await page.getByRole('button', { name: 'Sign in' }).click();
  await expect(page).not.toHaveURL(/\/login/);
}
