// Read-only members and key expiry, end to end: an admin registers a person's
// email on an app user and issues them an expiring key; that person signs in
// as a member, sees only their own keys and usage, and cannot change anything.
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import { startStack } from './harness.mjs';

const memberEmail = 'dev@example.com';
const SHOTS = process.env.UI_SHOTS_DIR || join(tmpdir(), 'gateway-ui-shots');

async function call(stack, session, method, path, body) {
  const r = await fetch(`${stack.base}/admin/api/${path}`, {
    method,
    headers: { cookie: `sluice_admin=${session.token}`, 'x-csrf-token': session.csrf, ...(body && { 'content-type': 'application/json' }) },
    body: body && JSON.stringify(body),
  });
  return { status: r.status, json: await r.json().catch(() => null) };
}

test('members only read their own keys and usage; keys carry an expiry', { timeout: 120_000 }, async t => {
  const stack = await startStack();
  t.after(() => stack.stop());
  const app = await stack.admin('POST', 'apps', { name: 'Search assistant', default_model: 'fast' });
  const dev = await stack.admin('POST', 'users', { app_id: app.id, name: 'Dev', external_id: 'dev', email: memberEmail });
  const other = await stack.admin('POST', 'users', { app_id: app.id, name: 'Other', external_id: 'other', email: 'other@example.com' });
  const expires = Date.now() + 30 * 86_400_000;
  const mine = await stack.admin('POST', 'keys', { app_id: app.id, user_id: dev.id, name: 'dev laptop', expires_at: expires });
  assert.equal(mine.key.expires_at, expires);
  await stack.admin('POST', 'keys', { app_id: app.id, user_id: other.id, name: 'other laptop' });
  for (const secret of [mine.secret]) {
    const r = await fetch(`${stack.v1}/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${secret}`, 'content-type': 'application/json' },
      body: JSON.stringify({ model: 'fast', messages: [{ role: 'user', content: 'hi' }] }) });
    assert.equal(r.status, 200, await r.text());
  }

  const member = await stack.mintSession(memberEmail, 'member');
  const state = (await call(stack, member, 'GET', 'state')).json;
  assert.equal(state.portalUser.role, 'member');
  assert.deepEqual(state.keys.map(k => k.name), ['dev laptop']);
  assert.equal(state.accounts, undefined, 'no upstream accounts for members');
  assert.equal(state.usage.summary.requests, 1);
  for (const [method, path, body] of [['POST', 'keys', { app_id: app.id, user_id: dev.id, name: 'x' }], ['PATCH', `keys/${mine.key.id}`, { expires_at: null }],
    ['DELETE', `keys/${mine.key.id}`], ['POST', 'apps', { name: 'x', default_model: 'fast' }], ['GET', 'models']]) {
    const r = await call(stack, member, method, path, body);
    assert.equal(r.status, 403, `${method} ${path}`);
    assert.equal(r.json.error.code, 'admin_required');
  }

  await mkdir(SHOTS, { recursive: true });
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const errors = [];
  const open = async (session, hash) => {
    const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    await ctx.addCookies([{ name: 'sluice_admin', value: session.token, url: `${stack.base}/admin` }]);
    const page = await ctx.newPage();
    page.on('pageerror', e => errors.push(e.message));
    page.on('console', m => m.type() === 'error' && errors.push(m.text()));
    await page.goto(`${stack.base}/platform#${hash}`);
    await page.locator('#main h1').waitFor();
    return page;
  };

  const mp = await open(member, 'overview');
  assert.deepEqual(await mp.locator('#nav .nav-item span').allTextContents(), ['My usage', 'My keys', 'Requests', 'Docs']);
  assert.match(await mp.locator('#account-role').textContent(), /Member/);
  await mp.screenshot({ path: join(SHOTS, 'member-usage.png'), fullPage: true });
  await mp.goto(`${stack.base}/platform#keys`);
  await mp.locator('#main h1', { hasText: 'My keys' }).waitFor();
  assert.equal(await mp.locator('#main [data-action]').count(), 0, 'members get no actions');
  assert.match(await mp.locator('#main table').textContent(), /dev laptop/);
  assert.doesNotMatch(await mp.locator('#main table').textContent(), /other laptop/);
  await mp.screenshot({ path: join(SHOTS, 'member-keys.png'), fullPage: true });

  const ap = await open(stack.session, 'keys');
  assert.match(await ap.locator('#main table thead').textContent(), /Expires/);
  await ap.locator('[data-action="new-key"]').first().click();
  assert.equal(await ap.locator('#f-expiry').inputValue(), '90');
  await ap.screenshot({ path: join(SHOTS, 'admin-new-key.png') });
  assert.deepEqual(errors, []);
});

// Any member requests a key on a shared app in the browser; an admin
// approves it with an expiry; the requester shows the key and it works.
test('members request a key; an admin approves; the requester sees the key and expiry', { timeout: 120_000 }, async t => {
  const stack = await startStack();
  t.after(() => stack.stop());
  const app = await stack.admin('POST', 'apps', { name: 'Shared tutor', description: 'Common app', default_model: 'fast' });
  const email = 'newbie@example.com';
  const member = await stack.mintSession(email, 'member');

  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const errors = [];
  const open = async (session, hash) => {
    const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    await ctx.addCookies([{ name: 'sluice_admin', value: session.token, url: `${stack.base}/admin` }]);
    await ctx.grantPermissions(['clipboard-read', 'clipboard-write'], { origin: stack.base });
    const page = await ctx.newPage();
    page.on('pageerror', e => errors.push(e.message));
    page.on('console', m => m.type() === 'error' && errors.push(m.text()));
    await page.goto(`${stack.base}/platform#${hash}`);
    await page.locator('#main h1').waitFor();
    return page;
  };
  await mkdir(SHOTS, { recursive: true });

  const mp = await open(member, 'access-requests');
  await mp.locator('#main [data-action="new-request"]').first().click();
  assert.equal(await mp.locator('#f-app_id').inputValue(), app.id);
  await mp.locator('#f-reason').fill('Homework helper');
  await mp.locator('#modal [type=submit]').click();
  await mp.locator('#main table', { hasText: 'Pending' }).waitFor();
  await mp.screenshot({ path: join(SHOTS, 'member-requests-pending.png'), fullPage: true });

  const ap = await open(stack.session, 'access-requests');
  assert.match(await ap.locator('#nav .nav-count').first().textContent(), /1/);
  await ap.locator('[data-action="approve-request"]').click();
  await ap.locator('#f-expiry').selectOption('30');
  await ap.screenshot({ path: join(SHOTS, 'admin-approve-request.png') });
  await ap.locator('#modal [type=submit]').click();
  const shown = (await ap.locator('#new-secret').textContent()).trim();
  assert.match(shown, /^gw_/);
  // The key-created dialog links the API guide.
  await ap.locator('#modal a[href="#docs"]').click();
  await ap.locator('#docs-content h1').first().waitFor();

  await mp.reload();
  await mp.locator('#main [data-action="show-request-key"]').waitFor();
  assert.match(await mp.locator('#main table').textContent(), /Approved/);
  await mp.locator('[data-action="show-request-key"]').click();
  assert.equal((await mp.locator('#new-secret').textContent()).trim(), shown);
  await mp.screenshot({ path: join(SHOTS, 'member-request-key.png') });

  const state = (await call(stack, member, 'GET', 'state')).json;
  assert.equal(state.keys.length, 1);
  const days = (state.keys[0].expires_at - Date.now()) / 86_400_000;
  assert.ok(days > 29 && days <= 30, `expiry ${days} days`);
  const r = await fetch(`${stack.v1}/chat/completions`, { method: 'POST', headers: { authorization: `Bearer ${shown}`, 'content-type': 'application/json' },
    body: JSON.stringify({ model: 'fast', messages: [{ role: 'user', content: 'hi' }] }) });
  assert.equal(r.status, 200, await r.text());
  assert.equal((await call(stack, member, 'GET', 'state')).json.usage.summary.requests, 1);
  assert.deepEqual(errors, []);
});
