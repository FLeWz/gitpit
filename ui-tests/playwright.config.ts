import { defineConfig } from '@playwright/test';

// Tests need a running throwaway instance: `make ui-test` (scripts/ui-dev.sh) starts one on 127.0.0.1:13001.
// NEVER point this at the live deployment.
export default defineConfig({
  testDir: './tests',
  workers: 1, // one persistent browser profile (../.playwright-profile) cannot be shared
  fullyParallel: false,
  timeout: 30_000,
  outputDir: (process.env.UI_OUT || './test-results') + '/results',
  reporter: [['list'], ['html', { open: 'never', outputFolder: (process.env.UI_OUT || './playwright-report') + '/report' }]],
  use: { baseURL: process.env.UI_BASE || 'http://127.0.0.1:13001', trace: 'retain-on-failure' },
});
