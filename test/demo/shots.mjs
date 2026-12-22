// README screenshots: boots the real binary on the invented demo month from
// test/demo/seed (against the fake upstream, never a real API) and writes
// docs/*.png.
//
//   npm run shots                         # PLAYWRIGHT_CHANNEL=chrome to use installed Chrome
import { execFile } from 'node:child_process';
import { mkdir } from 'node:fs/promises';
import { join } from 'node:path';
import { promisify } from 'node:util';
import { chromium } from '@playwright/test';
import { root, startStack } from '../e2e/harness.mjs';

const run = promisify(execFile);
const OUT = process.env.SHOTS_DIR || join(root, 'docs');
const OWNER = 'owner@demo.example';
process.env.SLUICE_BUILD_VERSION ??= 'v1.0.0';

const stack = await startStack({
  anthropicKeys: [], openaiKeys: [], adminEmail: OWNER, port: Number(process.env.SHOTS_PORT || 8787),
  env: { SLUICE_CREDIT_SYNC_INTERVAL: '0', SLUICE_LOG_LEVEL: 'info' },
  seed: (dataDir, fakeURL) => run('go', ['run', './test/demo/seed', '-data', dataDir, '-upstream', fakeURL], { cwd: root }),
});
let browser;
try {
  // One live request that meets a rate limit on the first account in line, so
  // the pool shows a cooldown and the request log shows the failover.
  const app = (await stack.admin('GET', 'state')).apps.find((a) => a.name === 'Support copilot');
  const { secret } = await stack.admin('POST', 'keys', { app_id: app.id, name: 'smoke test' });
  await stack.script('anthropic', { error: { status: 429, headers: { 'retry-after': '600' }, body: { type: 'error', error: { type: 'rate_limit_error', message: 'This request would exceed your organization’s rate limit.' } } } });
  const r = await fetch(`${stack.v1}/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${secret}`, 'content-type': 'application/json' },
    body: JSON.stringify({ model: 'balanced', messages: [{ role: 'user', content: 'Say hello.' }] }) });
  if (!r.ok) throw new Error(`live request: ${r.status} ${await r.text()}`);

  await mkdir(OUT, { recursive: true });
  browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  const open = async (theme) => {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: theme });
    await ctx.addInitScript((t) => { try { localStorage.setItem('sluice-theme', t); } catch {} }, theme);
    await ctx.addCookies([{ name: 'sluice_admin', value: stack.session.token, domain: '127.0.0.1', path: '/admin', httpOnly: true, sameSite: 'Strict' }]);
    return ctx.newPage();
  };
  // The sidebar is as tall as the window, so the window grows to fit the page
  // (up to maxHeight) instead of taking a full-page capture.
  const shot = async (page, name, maxHeight = 1500) => {
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.waitForLoadState('networkidle');
    const height = await page.evaluate(() => document.documentElement.scrollHeight);
    await page.setViewportSize({ width: 1440, height: Math.min(Math.max(height, 900), maxHeight) });
    await page.waitForTimeout(250);
    await page.screenshot({ path: join(OUT, `${name}.png`) });
    console.log(`docs/${name}.png`);
  };
  const go = async (page, hash, selector = '#main .page-head') => {
    await page.goto(`${stack.base}/platform#${hash}`);
    await page.waitForSelector(selector);
  };

  const page = await open('light');
  await go(page, 'overview');
  await shot(page, 'dashboard', 1340);
  await go(page, 'accounts');
  await shot(page, 'accounts');
  await go(page, 'apps');
  await shot(page, 'budgets');
  await go(page, 'usage', 'table.breakdown-table');
  await page.click('[data-action=drill][data-id^="app|"]:has-text("Support copilot")');
  await page.waitForSelector('.drill-chip:has-text("Support copilot")');
  await shot(page, 'usage-drilldown', 1500);
  await page.reload(); // drop the drill-down filter the other pages would inherit
  await go(page, 'access-requests');
  await shot(page, 'requests');
  await page.locator('[data-action="approve-request"]').first().click();
  await page.waitForSelector('#modal[open]');
  await page.waitForTimeout(300);
  await page.screenshot({ path: join(OUT, 'approve-request.png') });
  console.log('docs/approve-request.png');
  await page.keyboard.press('Escape');
  await go(page, 'audit', 'table.audit');
  await shot(page, 'audit', 1200);
  await go(page, 'models');
  await shot(page, 'models', 1300);
  await page.context().close();

  const dark = await open('dark');
  await go(dark, 'overview');
  await shot(dark, 'dashboard-dark', 1340);
  await dark.context().close();

  const anon = await (await browser.newContext({ viewport: { width: 1440, height: 900 } })).newPage();
  await anon.goto(`${stack.base}/platform`);
  await anon.waitForSelector('#auth-screen:not([hidden])');
  await anon.waitForTimeout(300);
  await anon.screenshot({ path: join(OUT, 'sign-in.png') });
  console.log('docs/sign-in.png');
} finally {
  await browser?.close();
  await stack.stop();
}
