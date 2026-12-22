// Billing sessions, end to end: an admin pastes a billing request copied as
// cURL from their own browser into the portal; the gateway binary verifies it
// with a balance read against the fake provider console, stores it encrypted,
// keeps reading with rotated cookies, and asks for a new import once the
// provider ends the session. No browser or helper runs on the server side.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import { startStack } from './harness.mjs';

// Every value is synthetic.
const org = '11111111-2222-4333-8444-555555555555';
const oaOrg = 'org-E2eFakeOrg123';
const pastedCookie = 'sk-ant-sid-e2e-fake-pasted';
const oaToken = 'sess-e2e-fake-openai-token';

test('billing sessions are imported in the portal, verified, encrypted and kept syncing', { timeout: 120_000 }, async t => {
  const stack = await startStack({ env: { SLUICE_CREDIT_SYNC_INTERVAL: '0' } });
  t.after(() => stack.stop());
  const origin = stack.fakeURL;
  // Anthropic rotates the session cookie on every read: a later read only
  // works if the gateway saved the cookie it was handed last time.
  await stack.billingSession('anthropic', { organization: org, session: pastedCookie, balance_usd: 204.99, rotate: true });
  await stack.billingSession('openai', { organization: oaOrg, session: oaToken, balance_usd: 12.5 });

  const account = async id => (await stack.admin('GET', 'state')).accounts.find(a => a.id === id);
  const sync = id => stack.admin('POST', `accounts/${id}/sync-credit`, {});

  const channel = process.env.PLAYWRIGHT_CHANNEL;
  const browser = await chromium.launch({ headless: true, ...(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM } : channel ? { channel } : {}) });
  t.after(() => browser.close());
  const context = await browser.newContext();
  await context.addCookies([{ name: 'sluice_admin', value: stack.session.token, url: stack.base, httpOnly: true, sameSite: 'Strict' }]);
  const page = await context.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await page.goto(stack.base + '/platform#accounts');

  const row = id => page.locator('tr', { has: page.locator(`[data-action="import-billing"][data-id="${id}"]`) });
  const dialog = page.locator('dialog[open]');
  const submit = async curl => {
    await dialog.getByLabel('Request copied as cURL').fill(curl);
    await dialog.getByRole('button', { name: 'Verify and connect', exact: true }).click();
  };
  // Secondary account actions sit in the row's ⋯ menu.
  const menuAction = async (action, id) => {
    await row(id).locator('details.menu > summary').click();
    await page.locator(`[data-action="${action}"][data-id="${id}"]`).click();
  };
  const openImport = async (id, organization) => {
    await menuAction('import-billing', id);
    await dialog.getByLabel('Organization ID', { exact: true }).fill(organization);
  };

  // The import button is offered for both providers, and the server-browser
  // sign-in and helper pairing are gone.
  for (const id of ['env_anthropic_1', 'env_openai_1']) await row(id).waitFor();
  assert.equal(await page.locator('[data-action="connect-console"]').count(), 0);

  await openImport('env_anthropic_1', org);
  // A pasted response instead of the request is caught before it is sent.
  await submit('<!DOCTYPE html><html><body>Billing</body></html>');
  await dialog.getByRole('alert').filter({ hasText: 'page response, not the request' }).waitFor();
  // An expired session is rejected and leaves no connection behind.
  await submit(`curl '${origin}/settings/billing' -H 'cookie: sessionKey=sk-ant-sid-e2e-fake-expired; __cf_bm=x' -H 'user-agent: UA' --compressed`);
  await dialog.getByRole('alert').filter({ hasText: 'rejected this session' }).waitFor();
  assert.equal((await account('env_anthropic_1')).console ?? null, null, 'a failed import creates no connection');
  // Chrome's multi-line cURL, with a repeated cookie name: the first value wins.
  await submit(`curl '${origin}/settings/billing' \\\n  -H 'accept-language: en-US,en;q=0.9' \\\n  -b 'sessionKey=${pastedCookie}; __cf_bm=x; sessionKey=sk-ant-sid-e2e-fake-shadowed' \\\n  -H 'user-agent: Mozilla/5.0 (e2e)' \\\n  --compressed`);
  await page.waitForFunction(() => !document.querySelector('dialog')?.open);
  await row('env_anthropic_1').getByText('Connected', { exact: true }).waitFor();

  await openImport('env_openai_1', oaOrg);
  await submit(`curl '${origin}/dashboard/billing/credit_grants' -H 'authorization: Bearer ${oaToken}' -H 'openai-organization: ${oaOrg}' -H 'user-agent: UA'`);
  await page.waitForFunction(() => !document.querySelector('dialog')?.open);
  await row('env_openai_1').getByText('Connected', { exact: true }).waitFor();

  let a = await account('env_anthropic_1');
  assert.equal(a.console.status, 'connected');
  assert.equal(a.console.organization_id, org);
  assert.equal(a.credit_basis, 'console_balance');
  assert.equal(a.credit_remaining_usd, 204.99);
  let o = await account('env_openai_1');
  assert.equal(o.console.status, 'connected');
  assert.equal(o.credit_remaining_usd, 12.5);
  for (const v of [a, o]) {
    const json = JSON.stringify(v);
    assert(!json.includes(pastedCookie) && !json.includes(oaToken) && !json.includes('session_encrypted'), 'the API never returns the session');
  }

  // Sync now reads immediately and the toast reports the new balance.
  await stack.billingSession('openai', { organization: oaOrg, session: oaToken, balance_usd: 7.25 });
  await page.locator('[data-action="sync-credit"][data-id="env_openai_1"]').click();
  await page.locator('#toast').filter({ hasText: '$7.25 left' }).waitFor();
  assert.equal((await account('env_openai_1')).credit_remaining_usd, 7.25);

  // Rotated cookies are persisted: repeated reads keep working although the
  // pasted cookie stopped being valid after the first read.
  await sync('env_anthropic_1');
  await sync('env_anthropic_1');
  a = await account('env_anthropic_1');
  assert.equal(a.console.status, 'connected');
  assert.equal(a.console.error_code || '', '');

  // Sessions are encrypted at rest.
  const db = Buffer.concat(await Promise.all(['sluice.sqlite', 'sluice.sqlite-wal'].map(f => readFile(join(stack.dataDir, f)).catch(() => Buffer.alloc(0)))));
  assert(!db.includes(pastedCookie) && !db.includes(oaToken), 'sessions are stored encrypted');

  // A bot challenge keeps the session and the last good balance.
  await stack.billingSession('openai', { organization: oaOrg, session: oaToken, balance_usd: 1, challenge: true });
  await sync('env_openai_1');
  o = await account('env_openai_1');
  assert.equal(o.console.status, 'error');
  assert.equal(o.console.error_code, 'blocked');
  assert.equal(o.credit_remaining_usd, 7.25, 'last good balance is retained');

  // When the provider ends the session, the account asks for a fresh import.
  await stack.billingSession('anthropic', { organization: org, session: 'sk-ant-sid-e2e-fake-elsewhere', balance_usd: 1 });
  await sync('env_anthropic_1');
  a = await account('env_anthropic_1');
  assert.equal(a.console.status, 'needs_reconnect');
  assert.equal(a.console.error_code, 'login_required');
  assert.equal(a.credit_remaining_usd, 204.99, 'last good balance is retained');
  await page.reload();
  await row('env_anthropic_1').getByText('Reconnect needed', { exact: true }).waitFor();
  await row('env_openai_1').getByText('Sync error · using last balance', { exact: true }).waitFor();

  // Disconnect deletes the connection and its session.
  await menuAction('disconnect-console', 'env_openai_1');
  await dialog.getByRole('button', { name: 'Disconnect', exact: true }).click();
  await page.locator('#toast').filter({ hasText: 'Billing session disconnected.' }).waitFor();
  assert.equal((await account('env_openai_1')).console ?? null, null);

  assert.deepEqual(errors, []);
  const logs = stack.logs.join('');
  assert(!logs.includes(pastedCookie) && !logs.includes(oaToken), 'sessions never reach the logs');
});
