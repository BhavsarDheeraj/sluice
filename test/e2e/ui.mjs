// UI smoke check: boots the real binary on an empty data dir, seeds data
// through the admin API and the openai SDK, injects a portal session cookie
// and visits every console page in Chromium. It checks that the admin state
// JSON carries every field the console reads, and fails on any console error,
// page error, failed request or horizontal overflow, and saves screenshots
// to $UI_SHOTS_DIR (default: <tmp>/sluice-ui-shots).
//
//   npm run ui
//   PLAYWRIGHT_CHROMIUM=/path/to/chrome npm run ui   # use a specific browser build
//   PLAYWRIGHT_CHANNEL=chrome npm run ui             # use the installed Chrome
import { existsSync, readdirSync } from 'node:fs';
import { mkdir } from 'node:fs/promises';
import { homedir, tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import OpenAI from 'openai';
import { provision, startStack } from './harness.mjs';

const OUT = process.env.UI_SHOTS_DIR || join(tmpdir(), 'sluice-ui-shots');
const PAGES = ['overview', 'usage', 'apps', 'users', 'keys', 'models', 'accounts', 'docs', 'portal-access', 'audit', 'settings'];

// Prefer Playwright's own browser; fall back to any cached headless shell.
async function launch() {
  if (process.env.PLAYWRIGHT_CHROMIUM) return chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM });
  // An installed browser, e.g. PLAYWRIGHT_CHANNEL=chrome, as the e2e tests accept.
  if (process.env.PLAYWRIGHT_CHANNEL) return chromium.launch({ channel: process.env.PLAYWRIGHT_CHANNEL });
  try {
    return await chromium.launch();
  } catch (err) {
    const cache = join(homedir(), process.platform === 'darwin' ? 'Library/Caches/ms-playwright' : '.cache/ms-playwright');
    const shells = existsSync(cache) ? readdirSync(cache).filter((d) => d.startsWith('chromium_headless_shell-')).sort().reverse() : [];
    for (const d of shells) {
      for (const sub of readdirSync(join(cache, d))) {
        const exe = join(cache, d, sub, 'chrome-headless-shell');
        if (existsSync(exe)) return chromium.launch({ executablePath: exe });
      }
    }
    throw err;
  }
}

async function seed(stack) {
  const { app, secret } = await provision(stack, { name: 'Search assistant', description: 'Answers product questions', monthly_budget_usd: 25, rpm_limit: 120 });
  const user = await stack.admin('POST', 'users', { app_id: app.id, name: 'Nina', external_id: 'nina', email: 'nina@example.com', monthly_budget_usd: 5 });
  await stack.admin('POST', 'keys', { app_id: app.id, user_id: user.id, name: 'Nina laptop', rpm_limit: 30, allowed_models: ['fast'] });
  await provision(stack, { name: 'Batch jobs', default_model: 'fast' });
  await stack.admin('POST', 'accounts', { provider: 'openai', name: 'Team OpenAI', api_key: 'sk-db-account', base_url: stack.fakeURL, priority: 50, monthly_budget_usd: 100 });
  await stack.admin('POST', 'portal-users', { email: 'ops@example.com', password: 'ops starting password' });
  const client = new OpenAI({ baseURL: stack.v1, apiKey: secret, maxRetries: 0 });
  for (const model of ['balanced', 'fast', 'best']) {
    await client.chat.completions.create({ model, user: 'nina', messages: [{ role: 'user', content: 'seed usage' }] });
  }
  await client.embeddings.create({ model: 'embed', input: 'seed' });
  // One exhausted Anthropic account, so the status badges render.
  await stack.script('anthropic', { error: { status: 400, body: { type: 'error', error: { type: 'invalid_request_error', message: 'Your credit balance is too low to access the Anthropic API.' } } } });
  await client.chat.completions.create({ model: 'balanced', messages: [{ role: 'user', content: 'fails over' }] });
}

// The fields web/app.js reads, by object path. app.js reads exact names with
// no fallbacks, so the live state must carry every one of them.
const CONTRACT = {
  '': ['csrf', 'portalUser', 'portalUsers', 'apps', 'users', 'keys', 'accounts', 'aliases', 'prices', 'gatewayBaseUrl', 'usage'],
  portalUser: ['email', 'role', 'has_password'],
  'portalUsers[]': ['email', 'role', 'active', 'has_password', 'oidc_subject', 'last_login_at', 'created_at'],
  'apps[]': ['id', 'name', 'description', 'default_model', 'allowed_models', 'active', 'monthly_budget_usd', 'rpm_limit', 'created_at'],
  'users[]': ['id', 'app_id', 'name', 'external_id', 'email', 'active', 'monthly_budget_usd', 'created_at'],
  'keys[]': ['id', 'app_id', 'user_id', 'name', 'prefix', 'created_at', 'last_used_at', 'revoked_at', 'monthly_budget_usd', 'rpm_limit', 'allowed_models'],
  'accounts[]': ['id', 'provider', 'name', 'base_url', 'priority', 'enabled', 'managed', 'monthly_budget_usd', 'status', 'status_reason',
    'status_until', 'last_error', 'last_error_at', 'last_used_at', 'has_key', 'month_spend_usd', 'health'],
  'accounts[].health': ['consecutive_failures', 'tokens_remaining', 'requests_remaining'],
  'aliases[]': ['alias', 'description', 'kind', 'builtin', 'targets', 'updated_at'],
  'aliases[].targets[]': ['provider', 'model'],
  'prices[]': ['model', 'provider', 'long_threshold', 'updated_at', 'input_usd', 'output_usd', 'cache_read_usd', 'cache_write_usd',
    'long_input_usd', 'long_output_usd', 'long_cache_read_usd', 'long_cache_write_usd'],
  usage: ['summary', 'bucket', 'daily', 'by_app', 'by_user', 'by_key', 'by_model', 'by_upstream_model', 'by_provider', 'by_account', 'by_error', 'events', 'has_more'],
  'usage.summary': ['requests', 'errors', 'input_tokens', 'output_tokens', 'cached_tokens', 'total_tokens', 'avg_duration_ms', 'unknown_usage_requests', 'cost_usd'],
  'usage.daily[]': ['day', 'requests', 'tokens', 'errors', 'cost_usd'],
  'usage.by_app[]': ['id', 'name', 'requests', 'errors', 'input_tokens', 'output_tokens', 'tokens', 'web_searches', 'avg_duration_ms', 'last_at', 'cost_usd'],
  'usage.by_key[]': ['id', 'name', 'requests', 'errors', 'tokens', 'cost_usd'],
  'usage.by_account[]': ['id', 'name', 'requests', 'tokens', 'cost_usd'],
  'usage.events[]': ['id', 'app_id', 'app_name', 'user_id', 'user_name', 'key_id', 'key_name', 'model', 'provider', 'upstream_model', 'account_id',
    'account_name', 'attempts', 'status', 'error_code', 'started_at', 'duration_ms', 'stream', 'input_tokens', 'output_tokens', 'cached_tokens',
    'cache_write_tokens', 'reasoning_tokens', 'total_tokens', 'cost_usd'],
};

// at resolves a CONTRACT path ("a.b[]", "[]" = every element) to objects.
function at(root, path) {
  let objs = [root];
  for (const seg of path ? path.split('.') : []) {
    const many = seg.endsWith('[]');
    const key = many ? seg.slice(0, -2) : seg;
    objs = objs.flatMap((o) => { const v = o?.[key]; return many ? (Array.isArray(v) ? v : []) : [v]; });
  }
  return objs;
}

function checkContract(state) {
  for (const [path, fields] of Object.entries(CONTRACT)) {
    const objs = at(state, path);
    if (!objs.length || objs.some((o) => o == null)) { problems.push(`state.${path}: no objects to check (seed more data)`); continue; }
    for (const o of objs) {
      for (const f of fields) if (!(f in o)) problems.push(`state.${path}: missing field "${f}" that web/app.js reads`);
    }
  }
}

const stack = await startStack({ anthropicKeys: ['sk-ant-ui-1', 'sk-ant-ui-2'] });
const problems = [];
let shots = 0;
try {
  await seed(stack);
  checkContract(await stack.admin('GET', 'state?days=7'));
  await mkdir(OUT, { recursive: true });
  const browser = await launch();
  // The console is light by default; `dark` sets the saved theme preference.
  // Both themes are shot on desktop and on a phone (390 px light, 360 px dark).
  for (const [name, viewport, theme] of [
    ['desktop', { width: 1440, height: 900 }, 'light'],
    ['dark', { width: 1440, height: 900 }, 'dark'],
    ['mobile', { width: 390, height: 844 }, 'light'],
    ['mobile-dark', { width: 360, height: 780 }, 'dark'],
  ]) {
    const ctx = await browser.newContext({ viewport, colorScheme: theme });
    await ctx.addInitScript((t) => { try { localStorage.setItem('sluice-theme', t); } catch {} }, theme);
    await ctx.addCookies([{ name: 'sluice_admin', value: stack.session.token, domain: '127.0.0.1', path: '/admin', httpOnly: true, sameSite: 'Strict' }]);
    const page = await ctx.newPage();
    page.on('console', (m) => { if (m.type() === 'error' || m.type() === 'warning') problems.push(`${name}: console ${m.type()}: ${m.text()}`); });
    page.on('pageerror', (e) => problems.push(`${name}: pageerror ${e.message}`));
    page.on('requestfailed', (r) => problems.push(`${name}: request failed ${r.url()} ${r.failure()?.errorText}`));
    page.on('response', (r) => { if (r.status() >= 400) problems.push(`${name}: HTTP ${r.status()} ${r.url()}`); });
    for (const p of PAGES) {
      await page.goto(`${stack.base}/platform#${p}`);
      await page.waitForSelector('#main .page-head', { timeout: 10_000 });
      if (p.startsWith('docs')) await page.waitForSelector('#docs-content h2');
      if (p === 'audit') await page.waitForSelector('table.audit');
      await page.waitForLoadState('networkidle');
      const text = await page.locator('#main').innerText();
      const expect = { apps: 'Search assistant', users: 'Nina', keys: 'Nina laptop', accounts: 'Team OpenAI', 'portal-access': 'ops@example.com', models: 'balanced', audit: 'Added openai account', settings: 'Single sign-on' }[p];
      if (expect && !text.includes(expect)) problems.push(`${name}/${p}: missing "${expect}"`);
      if (/undefined|NaN|\[object Object\]/.test(text)) problems.push(`${name}/${p}: rendered undefined/NaN/[object Object]`);
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
      if (overflow > 0) problems.push(`${name}/${p}: horizontal overflow ${overflow}px`);
      await page.screenshot({ path: join(OUT, `${name}-${p.replace('/', '-')}.png`), fullPage: !p.startsWith('docs') });
      shots++;
    }
    // A form dialog in every pass, so inputs, selects and dialog chrome are reviewed too.
    await page.goto(`${stack.base}/platform#accounts`);
    await page.waitForSelector('#main .page-head .button.primary');
    await page.click('#main .page-head .button.primary');
    await page.waitForSelector('dialog[open]:not(#palette)');
    await page.waitForTimeout(300); // let the open animation finish before the shot
    await page.screenshot({ path: join(OUT, `${name}-dialog.png`) });
    shots++;
    await page.keyboard.press('Escape');
    if (name === 'desktop') {
      // Command palette: Ctrl+K opens it, typing filters, Enter runs; `g k` jumps.
      await page.goto(`${stack.base}/platform#overview`);
      await page.waitForSelector('#main .page-head');
      await page.keyboard.press('Control+k');
      await page.waitForSelector('#palette[open] .palette-item');
      await page.keyboard.type('api keys');
      await page.waitForTimeout(300); // let the open animation finish before the shot
      await page.screenshot({ path: join(OUT, 'desktop-palette.png') });
      shots++;
      await page.keyboard.press('Enter');
      await page.waitForFunction(() => location.hash === '#keys');
      await page.keyboard.press('g'); await page.keyboard.press('m');
      await page.waitForFunction(() => location.hash === '#models').catch(() => problems.push('g m did not open models'));
    }
    await ctx.close();
  }
  // Sign-in screen, signed out. The 401 from the session probe is expected here,
  // so this pass only takes screenshots and checks for overflow.
  for (const [name, viewport, theme] of [
    ['login', { width: 1440, height: 900 }, 'light'],
    ['login-dark', { width: 1440, height: 900 }, 'dark'],
    ['login-mobile', { width: 390, height: 844 }, 'light'],
  ]) {
    const ctx = await browser.newContext({ viewport, colorScheme: theme });
    await ctx.addInitScript((t) => { try { localStorage.setItem('sluice-theme', t); } catch {} }, theme);
    const page = await ctx.newPage();
    await page.goto(`${stack.base}/platform`);
    await page.waitForSelector('#auth-screen:not([hidden]) .auth-card', { timeout: 10_000 });
    await page.waitForLoadState('networkidle');
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
    if (overflow > 0) problems.push(`${name}: horizontal overflow ${overflow}px`);
    await page.screenshot({ path: join(OUT, `${name}.png`) });
    shots++;
    await ctx.close();
  }
  await browser.close();
} finally {
  await stack.stop();
}
console.log(`${shots} screenshots in ${OUT}`);
if (problems.length) {
  console.error(problems.join('\n'));
  process.exit(1);
}
console.log('UI OK: no console errors, page errors, failed requests or overflow');
