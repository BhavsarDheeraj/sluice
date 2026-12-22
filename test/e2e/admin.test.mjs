// Delegated admins and the audit log, end to end: the superadmin appoints an
// admin; the admin approves a member's request and manages apps and keys, is
// refused on upstream accounts, models, prices and portal access, and every
// change lands in the append-only audit log without a secret.
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import { adminEmail, startStack } from './harness.mjs';

const opsEmail = 'ops@example.com';
const devEmail = 'dev@example.com';
const SHOTS = process.env.UI_SHOTS_DIR || join(tmpdir(), 'gateway-ui-shots');

async function call(stack, session, method, path, body) {
  const r = await fetch(`${stack.base}/admin/api/${path}`, {
    method,
    headers: { cookie: `sluice_admin=${session.token}`, 'x-csrf-token': session.csrf, ...(body && { 'content-type': 'application/json' }) },
    body: body && JSON.stringify(body),
  });
  return { status: r.status, json: await r.json().catch(() => null) };
}

test('admins run access day to day; the owner keeps accounts, models and roles; everything is audited', { timeout: 120_000 }, async t => {
  const stack = await startStack();
  t.after(() => stack.stop());
  const account = await stack.admin('POST', 'accounts', { provider: 'openai', name: 'Owner OpenAI', api_key: 'sk-e2e-owner-secret', base_url: stack.fakeURL });
  // Only the superadmin appoints admins.
  await stack.admin('POST', 'portal-users', { email: opsEmail, role: 'admin', password: 'ops starting password' });
  const ops = await stack.mintSession(opsEmail, 'admin');
  const dev = await stack.mintSession(devEmail, 'member');

  const state = (await call(stack, ops, 'GET', 'state')).json;
  assert.equal(state.portalUser.role, 'admin');
  assert.ok(state.accounts.some(a => a.id === account.id), 'admins see accounts read-only');
  assert.ok(state.portalUsers.some(u => u.email === opsEmail), 'admins see who has access');
  assert.ok(!JSON.stringify(state).includes('sk-e2e-owner-secret'));

  const refused = [
    ['POST', 'accounts', { provider: 'openai', name: 'x', api_key: 'sk-x' }],
    ['PATCH', `accounts/${account.id}`, { name: 'renamed' }],
    ['DELETE', `accounts/${account.id}`],
    ['POST', `accounts/${account.id}/reset`, {}],
    ['PUT', 'aliases/fast', { kind: 'chat', targets: [{ provider: 'openai', model: 'gpt-x' }] }],
    ['PUT', 'prices/gpt-x', { provider: 'openai', input_usd: 1 }],
    ['POST', 'portal-users', { email: 'new@example.com', role: 'admin' }],
    ['PATCH', 'portal-users', { email: opsEmail, role: 'member' }],
  ];
  for (const [method, path, body] of refused) {
    const r = await call(stack, ops, method, path, body);
    assert.equal(r.status, 403, `${method} ${path}`);
    assert.equal(r.json.error.code, 'superadmin_required', `${method} ${path}`);
  }

  // Day-to-day access work.
  const app = (await call(stack, ops, 'POST', 'apps', { name: 'Tutor', default_model: 'fast' })).json;
  const req = (await call(stack, dev, 'POST', 'requests', { kind: 'key', app_id: app.id, reason: 'homework helper' })).json;
  const approved = await call(stack, ops, 'POST', `requests/${req.id}/approve`, { rpm_limit: 20 });
  assert.equal(approved.status, 200, JSON.stringify(approved.json));
  const key = (await call(stack, ops, 'POST', 'keys', { app_id: app.id, name: 'tutor backend' })).json;
  assert.match(key.secret, /^gw_/);
  assert.equal((await call(stack, ops, 'DELETE', `keys/${key.key.id}`)).status, 200);

  // The audit log: admins read it, members cannot, nobody can change it.
  assert.equal((await call(stack, dev, 'GET', 'audit')).status, 403);
  for (const method of ['POST', 'PUT', 'PATCH', 'DELETE']) {
    assert.equal((await call(stack, stack.session, method, 'audit', {})).status, 404, method);
  }
  const log = (await call(stack, ops, 'GET', 'audit?limit=200')).json;
  const actions = log.events.map(e => `${e.actor_email} ${e.action}`);
  for (const want of [`${adminEmail} account.create`, `${adminEmail} portal_user.add`, `${opsEmail} app.create`, `${devEmail} request.create`,
    `${opsEmail} request.approve`, `${opsEmail} key.create`, `${opsEmail} key.revoke`]) {
    assert.ok(actions.includes(want), `missing ${want} in ${actions.join(', ')}`);
  }
  assert.ok(!actions.some(a => a.startsWith(`${opsEmail} account.`) || a.startsWith(`${opsEmail} price.`)), 'refused calls are not audited');
  const approval = log.events.find(e => e.action === 'request.approve');
  assert.equal(approval.actor_role, 'admin');
  assert.equal(approval.details.requester, devEmail);
  assert.equal(approval.details.rpm_limit, 20);
  const dump = JSON.stringify(log);
  for (const secret of [key.secret, approved.json.secret, 'sk-e2e-owner-secret', ops.csrf, ops.token]) {
    assert.ok(secret && !dump.includes(secret), 'secret in the audit log');
  }
  const mine = (await call(stack, ops, 'GET', `audit?actor=${encodeURIComponent(opsEmail)}&action=key.`)).json;
  assert.deepEqual(mine.events.map(e => e.action), ['key.revoke', 'key.create']);

  // The console hides owner-only controls from admins and shows the log.
  await mkdir(SHOTS, { recursive: true });
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  await ctx.addCookies([{ name: 'sluice_admin', value: ops.token, domain: '127.0.0.1', path: '/admin', httpOnly: true, sameSite: 'Strict' }]);
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('response', r => { if (r.status() >= 400) errors.push(`HTTP ${r.status()} ${r.url()}`); });
  await page.goto(`${stack.base}/platform#accounts`);
  await page.waitForSelector('#main .page-head');
  assert.ok((await page.locator('#main').innerText()).includes('Owner OpenAI'));
  assert.equal(await page.locator('[data-action=new-account], [data-action=edit-account], [data-action=reset-account]').count(), 0, 'owner controls shown to an admin');
  await page.goto(`${stack.base}/platform#models`);
  await page.waitForSelector('#main .page-head');
  assert.equal(await page.locator('[data-action=new-alias], [data-action=edit-alias], [data-action=edit-price]').count(), 0);
  await page.goto(`${stack.base}/platform#portal-access`);
  await page.waitForSelector('#main .page-head');
  assert.equal(await page.locator('[data-form=portal-user], [data-action=set-portal-role], [data-action=add-admin], [data-action=remove-portal-user]').count(), 0);
  await page.goto(`${stack.base}/platform#audit`);
  await page.waitForSelector('table.audit');
  const text = await page.locator('#main').innerText();
  assert.ok(text.includes('Approved dev@example.com'), text);
  await page.selectOption('[data-audit=action]', 'key.');
  await page.waitForFunction(() => document.querySelectorAll('table.audit tbody tr').length === 2);
  await page.locator('.audit-details summary').first().click();
  await page.screenshot({ path: join(SHOTS, 'admin-audit.png'), fullPage: true });
  assert.deepEqual(errors, []);
});

test('the owner promotes a member who signed in on their own, switches roles and removes access', { timeout: 120_000 }, async t => {
  const stack = await startStack();
  t.after(() => stack.stop());
  const maya = 'maya.lee@example.com', omar = 'omar@example.com';
  // Both signed in by themselves, so they already exist as members.
  await stack.mintSession(maya, 'member');
  await stack.mintSession(omar, 'member');

  // Granting an existing account updates it instead of failing.
  const again = await call(stack, stack.session, 'POST', 'portal-users', { email: omar, role: 'admin' });
  assert.equal(again.status, 200, JSON.stringify(again.json));
  assert.equal(again.json.role, 'admin');
  assert.equal((await call(stack, stack.session, 'PATCH', 'portal-users', { email: omar, role: 'member' })).status, 200);

  await mkdir(SHOTS, { recursive: true });
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  await ctx.addCookies([{ name: 'sluice_admin', value: stack.session.token, domain: '127.0.0.1', path: '/admin', httpOnly: true, sameSite: 'Strict' }]);
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('response', r => { if (r.status() >= 400) errors.push(`HTTP ${r.status()} ${r.url()}`); });
  await page.goto(`${stack.base}/platform#portal-access`);
  await page.waitForSelector('table.portal-users');
  const row = email => page.locator('table.portal-users tbody tr', { hasText: email });

  // Add admin: pick the member from the list and save.
  await page.click('[data-action=add-admin]');
  await page.click(`.pick[data-email="${maya}"]`);
  assert.equal(await page.inputValue('#f-email'), maya);
  await page.screenshot({ path: join(SHOTS, 'portal-add-admin.png') });
  await page.click('[data-form=portal-user] [type=submit]');
  await page.waitForSelector('.toast', { hasText: 'now an admin' });
  await row(maya).locator('.seg.on', { hasText: 'Admin' }).waitFor();

  // One-click role switch with a confirmation.
  await row(omar).locator('[data-action=set-portal-role][data-role=admin]').click();
  await page.click('[data-action=confirm-portal-role]');
  await row(omar).locator('.seg.on', { hasText: 'Admin' }).waitFor();
  await row(omar).locator('[data-action=set-portal-role][data-role=member]').click();
  await page.click('[data-action=confirm-portal-role]');
  await row(omar).locator('.seg.on', { hasText: 'Member' }).waitFor();

  // Tabs and search.
  await page.click('[data-action=access-tab][data-id=admin]');
  await page.waitForFunction(() => document.querySelectorAll('table.portal-users tbody tr').length === 2);
  assert.ok(!(await page.locator('#main').innerText()).includes(omar));
  await page.click('[data-action=access-tab][data-id=all]');
  await page.fill('[data-access-search]', 'omar');
  await page.waitForFunction(() => document.querySelectorAll('table.portal-users tbody tr').length === 1);
  await page.fill('[data-access-search]', '');

  // Remove and restore.
  await row(omar).locator('[data-action=remove-portal-user]').click();
  await page.click('[data-action=confirm-remove-portal-user]');
  await row(omar).locator('[data-action=restore-portal-user]').waitFor();
  await page.screenshot({ path: join(SHOTS, 'portal-access.png'), fullPage: true });
  await row(omar).locator('[data-action=restore-portal-user]').click();
  await row(omar).locator('[data-action=remove-portal-user]').waitFor();

  const users = (await call(stack, stack.session, 'GET', 'state')).json.portalUsers;
  assert.equal(users.find(u => u.email === maya).role, 'admin');
  assert.equal(users.find(u => u.email === omar).role, 'member');
  assert.equal(users.find(u => u.email === omar).active, true);
  const log = (await call(stack, stack.session, 'GET', 'audit?limit=200')).json.events.filter(e => e.action.startsWith('portal_user.'));
  assert.ok(log.some(e => e.target_id === maya && e.summary.includes('member → admin')), JSON.stringify(log.map(e => e.summary)));
  assert.deepEqual(errors, []);
});
