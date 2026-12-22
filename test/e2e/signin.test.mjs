// Sign-in, end to end in a real browser: the first visitor creates the owner
// account, people sign in with email and password, the owner adds a member
// with a starting password and later resets it, and then turns on single
// sign-on against a local fake OpenID Connect provider. No real identity
// provider is contacted.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createSign, generateKeyPairSync, randomBytes } from 'node:crypto';
import { mkdir } from 'node:fs/promises';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import { startStack } from './harness.mjs';

const SHOTS = process.env.UI_SHOTS_DIR || join(tmpdir(), 'gateway-ui-shots');
const owner = { email: 'owner@example.com', password: 'the owner passphrase' };
const ops = { email: 'ops@example.com', password: 'ops starting password', next: 'ops chose this later' };
const b64 = v => Buffer.from(typeof v === 'string' ? v : JSON.stringify(v)).toString('base64url');

/**
 * A minimal OpenID Connect provider: discovery, an authorization endpoint that
 * signs in `idp.person` without asking, a token endpoint and the signing keys.
 */
async function fakeIdP() {
  const { publicKey, privateKey } = generateKeyPairSync('rsa', { modulusLength: 2048 });
  const jwk = { ...publicKey.export({ format: 'jwk' }), kid: 'e2e', use: 'sig', alg: 'RS256' };
  const codes = new Map();
  const idp = { person: null, tokenRequests: 0 };
  const server = createServer(async (req, res) => {
    const url = new URL(req.url, idp.issuer);
    const json = (status, body) => { res.writeHead(status, { 'content-type': 'application/json' }); res.end(JSON.stringify(body)); };
    if (url.pathname === '/.well-known/openid-configuration') {
      return json(200, { issuer: idp.issuer, authorization_endpoint: `${idp.issuer}/authorize`, token_endpoint: `${idp.issuer}/token`, jwks_uri: `${idp.issuer}/jwks`,
        response_types_supported: ['code'], subject_types_supported: ['public'], id_token_signing_alg_values_supported: ['RS256'],
        token_endpoint_auth_methods_supported: ['client_secret_post'] });
    }
    if (url.pathname === '/jwks') return json(200, { keys: [jwk] });
    if (url.pathname === '/authorize') {
      const q = url.searchParams, code = randomBytes(12).toString('hex');
      codes.set(code, { nonce: q.get('nonce'), client: q.get('client_id'), person: idp.person });
      res.writeHead(302, { location: `${q.get('redirect_uri')}?code=${code}&state=${encodeURIComponent(q.get('state'))}` });
      return res.end();
    }
    if (url.pathname === '/token' && req.method === 'POST') {
      let body = '';
      for await (const chunk of req) body += chunk;
      const form = new URLSearchParams(body), grant = codes.get(form.get('code'));
      codes.delete(form.get('code'));
      idp.tokenRequests++;
      if (!grant || form.get('client_secret') !== idp.secret) return json(400, { error: 'invalid_grant' });
      const now = Math.floor(Date.now() / 1000);
      const head = b64({ alg: 'RS256', typ: 'JWT', kid: jwk.kid });
      const claims = b64({ iss: idp.issuer, aud: grant.client, iat: now, exp: now + 300, nonce: grant.nonce, ...grant.person });
      const sig = createSign('RSA-SHA256').update(`${head}.${claims}`).sign(privateKey).toString('base64url');
      return json(200, { access_token: 'e2e', token_type: 'Bearer', expires_in: 300, id_token: `${head}.${claims}.${sig}` });
    }
    json(404, { error: 'not_found' });
  });
  await new Promise(r => server.listen(0, '127.0.0.1', r));
  idp.issuer = `http://127.0.0.1:${server.address().port}`;
  idp.secret = 'e2e-client-secret';
  // The gateway keeps its connections to the provider open, so end them first.
  idp.close = () => new Promise(r => { server.close(r); server.closeAllConnections(); });
  return idp;
}

test('the first visitor creates the owner; passwords and single sign-on both get people in', { timeout: 180_000 }, async t => {
  const idp = await fakeIdP();
  t.after(() => idp.close());
  const stack = await startStack({ noSession: true });
  t.after(() => stack.stop());
  await mkdir(SHOTS, { recursive: true });
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const status = async () => (await fetch(`${stack.base}/admin/api/auth/status`)).json();
  const post = (path, body) => fetch(`${stack.base}${path}`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });
  const open = async () => {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    ctx.setDefaultTimeout(20_000);
    const page = await ctx.newPage();
    const errors = [];
    page.on('pageerror', e => errors.push(e.message));
    await page.goto(`${stack.base}/platform`);
    return { ctx, page, errors };
  };
  const signIn = async (page, who, pw = who.password) => {
    await page.waitForSelector('#auth-form[data-mode=login]');
    await page.fill('#auth-email', who.email);
    await page.fill('#auth-password', pw);
    await page.click('#auth-submit');
  };
  // waitForSelector has no hasText option, so an older toast would satisfy it.
  const toast = (page, text) => page.locator('.toast', { hasText: text }).waitFor();
  const signedInAs = (page, email) => page.waitForFunction(e => !document.querySelector('#workspace').hidden && document.querySelector('#account-email').textContent === e, email);

  // A new install has no accounts: the sign-in screen asks for the owner.
  assert.deepEqual(await status(), { setup_required: true, oidc: { enabled: false, label: 'Continue with SSO' } });
  const first = await open();
  await first.page.waitForSelector('#auth-form[data-mode=setup]');
  assert.equal(await first.page.locator('#auth-title').textContent(), 'Create the owner account');
  assert.ok(await first.page.locator('#login-sso').isHidden());
  await first.page.screenshot({ path: join(SHOTS, 'signin-setup.png') });
  await first.page.fill('#auth-email', owner.email);
  await first.page.fill('#auth-password', owner.password);
  await first.page.fill('#auth-confirm', 'something else entirely');
  await first.page.click('#auth-submit');
  await first.page.locator('#login-error', { hasText: 'do not match' }).waitFor();
  await first.page.fill('#auth-password', owner.password);
  await first.page.fill('#auth-confirm', owner.password);
  await first.page.click('#auth-submit');
  await signedInAs(first.page, owner.email);
  assert.match(await first.page.locator('#account-role').textContent(), /Superadmin/);

  // The setup step is gone for everybody else.
  assert.equal((await status()).setup_required, false);
  const again = await post('/admin/auth/setup', { email: 'intruder@example.com', password: 'another long password' });
  assert.equal(again.status, 409);
  assert.equal((await again.json()).error.code, 'setup_complete');

  // The owner signs out and back in; a wrong password says so without
  // naming which part was wrong.
  await first.page.click('[data-action=logout]');
  await signIn(first.page, owner, 'not the password');
  await first.page.locator('#login-error', { hasText: 'do not match' }).waitFor();
  assert.ok(await first.page.locator('#workspace').isHidden());
  assert.equal(await first.page.inputValue('#auth-password'), '');
  await first.page.screenshot({ path: join(SHOTS, 'signin-password.png') });
  await signIn(first.page, owner);
  await signedInAs(first.page, owner.email);

  // The owner adds a member with a starting password.
  await first.page.goto(`${stack.base}/platform#portal-access`);
  await first.page.waitForSelector('table.portal-users');
  await first.page.click('[data-action=add-admin]');
  await first.page.fill('#f-email', ops.email);
  await first.page.check('[data-form=portal-user] [name=role][value=member]');
  await first.page.click('[data-form=portal-user] [type=submit]');
  await first.page.locator('[data-form=portal-user] .error-text', { hasText: 'starting password' }).waitFor();
  await first.page.fill('#f-password', ops.password);
  await first.page.click('[data-form=portal-user] [type=submit]');
  await toast(first.page, 'can now sign in as a member');

  // The member signs in from another browser and gets the read-only view.
  const second = await open();
  const unknown = await post('/admin/auth/password', { email: 'nobody@example.com', password: 'not the password' });
  assert.equal(unknown.status, 401);
  assert.equal((await unknown.json()).error.code, 'invalid_credentials');
  await signIn(second.page, ops);
  await signedInAs(second.page, ops.email);
  assert.match(await second.page.locator('#account-role').textContent(), /Member/);
  assert.deepEqual(await second.page.locator('#nav .nav-item').allTextContents(), ['My usage', 'My keys', 'Requests', 'Docs']);
  assert.equal(await second.page.locator('[data-action=new-app], [data-action=new-key], [data-action=add-admin]').count(), 0);

  // They change their own password from the sidebar.
  await second.page.click('[data-action=change-password]');
  const change = second.page.locator('[data-form=change-password]');
  await change.waitFor();
  await change.locator('[name=current]').fill('not the password');
  await change.locator('[name=new]').fill(ops.next);
  await change.locator('[name=confirm]').fill(ops.next);
  await change.locator('[type=submit]').click();
  await change.locator('.error-text', { hasText: 'current password is not right' }).waitFor();
  await change.locator('[name=current]').fill(ops.password);
  await change.locator('[name=new]').fill(ops.next);
  await change.locator('[name=confirm]').fill(ops.next);
  await change.locator('[type=submit]').click();
  await toast(second.page, 'Password changed');
  assert.equal((await post('/admin/auth/password', { email: ops.email, password: ops.password })).status, 401);
  assert.equal((await post('/admin/auth/password', { email: ops.email, password: ops.next })).status, 200);

  // The owner resets it with a generated password: the member is signed out at once.
  const row = first.page.locator('table.portal-users tbody tr', { hasText: ops.email });
  await row.locator('[data-action=set-portal-password]').click();
  await first.page.click('[data-form=portal-password] [data-action=generate-password]');
  const generated = await first.page.inputValue('[data-form=portal-password] [name=password]');
  assert.match(generated, /^[A-Za-z2-9]{20}$/, 'the generate helper fills a readable 20-character password');
  assert.equal(await first.page.inputValue('[data-form=portal-password] [name=confirm]'), generated);
  assert.equal(await first.page.getAttribute('[data-form=portal-password] [name=password]', 'type'), 'text', 'a generated password is shown so the owner can pass it on');
  ops.password = generated;
  await first.page.click('[data-form=portal-password] [type=submit]');
  await toast(first.page, 'Password set for');
  await second.page.reload();
  await second.page.waitForSelector('#auth-form[data-mode=login]');
  await second.ctx.close();

  // The owner turns on single sign-on in Settings.
  await first.page.goto(`${stack.base}/platform#settings`);
  const sso = first.page.locator('[data-form=signin]');
  await sso.waitFor();
  assert.equal(await first.page.locator('#signin-redirect').textContent(), `${stack.base}/admin/auth/callback`);
  await sso.locator('[name=issuer]').fill(idp.issuer);
  await sso.locator('[name=client_id]').fill('sluice-e2e');
  await sso.locator('[name=client_secret]').fill(idp.secret);
  await sso.locator('[name=label]').fill('Continue with Example ID');
  await sso.locator('[name=allowed_domains]').fill('example.com');
  await sso.locator('[data-action=signin-test]').click();
  await first.page.locator('#signin-test-result', { hasText: `${idp.issuer}/authorize` }).waitFor();
  assert.equal(await sso.locator('[name=client_id]').inputValue(), 'sluice-e2e', 'testing the issuer cleared the form');
  await first.page.screenshot({ path: join(SHOTS, 'signin-settings.png'), fullPage: true });
  await sso.locator('[type=submit]').click();
  await toast(first.page, 'Single sign-on is on');
  assert.deepEqual((await status()).oidc, { enabled: true, label: 'Continue with Example ID' });
  // The secret is write-only: the form comes back without it.
  assert.equal(await first.page.locator('[data-form=signin] [name=client_secret]').inputValue(), '');

  // Someone from an allowed domain joins through the provider as a member.
  const mia = { sub: 'idp-user-1', email: 'mia@example.com', email_verified: true };
  idp.person = mia;
  const third = await open();
  await third.page.waitForSelector('#auth-form[data-mode=login]');
  assert.equal(await third.page.locator('#login-button').textContent(), 'Continue with Example ID');
  await third.page.screenshot({ path: join(SHOTS, 'signin-sso.png') });
  await third.page.click('#login-button');
  await signedInAs(third.page, mia.email);
  assert.match(await third.page.locator('#account-role').textContent(), /Member/);
  assert.equal(new URL(third.page.url()).search, '');
  // An account without a password is not offered a password change.
  assert.ok(await third.page.locator('[data-action=change-password]').isHidden());
  await third.page.click('[data-action=logout]');
  await third.page.waitForSelector('#auth-form[data-mode=login]');

  // The same email under another identity, an unverified email and an
  // outside domain are each refused with their own message.
  for (const [person, message] of [
    [{ ...mia, sub: 'idp-user-2' }, 'linked to a different single sign-on identity'],
    [{ sub: 'idp-user-3', email: 'new@example.com', email_verified: false }, 'has not verified your email'],
    [{ sub: 'idp-user-4', email: 'eve@elsewhere.test', email_verified: true }, 'does not have access'],
  ]) {
    idp.person = person;
    await third.page.click('#login-button');
    await third.page.locator('#login-error', { hasText: message }).waitFor();
    assert.ok(await third.page.locator('#workspace').isHidden());
    assert.equal(new URL(third.page.url()).search, '', 'the error code stays out of the address bar');
  }

  // A person the owner added signs in either way, and the provider is then
  // linked to their account.
  idp.person = { sub: 'idp-ops', email: ops.email, email_verified: true };
  await third.page.click('#login-button');
  await signedInAs(third.page, ops.email);
  assert.match(await third.page.locator('#account-role').textContent(), /Member/);
  await third.ctx.close();
  await first.page.goto(`${stack.base}/platform#portal-access`);
  await first.page.reload();
  await first.page.locator('table.portal-users tbody tr', { hasText: ops.email }).locator('text=Password · Single sign-on').waitFor();
  await first.page.locator('table.portal-users tbody tr', { hasText: mia.email }).locator('text=Single sign-on').first().waitFor();
  await first.page.screenshot({ path: join(SHOTS, 'signin-portal-access.png'), fullPage: true });

  // Turning it off warns about the person without a password, and passwords keep working.
  await first.page.goto(`${stack.base}/platform#settings`);
  await first.page.click('[data-action=signin-disable]');
  await first.page.locator('#modal', { hasText: '1 person has no password' }).waitFor();
  await first.page.click('[data-action=confirm-signin-disable]');
  await toast(first.page, 'Single sign-on is off');
  assert.equal((await status()).oidc.enabled, false);
  const fourth = await open();
  await fourth.page.waitForSelector('#auth-form[data-mode=login]');
  assert.ok(await fourth.page.locator('#login-sso').isHidden());
  await signIn(fourth.page, ops);
  await signedInAs(fourth.page, ops.email);

  // The audit log has the whole story, without a password or the client secret.
  await first.page.goto(`${stack.base}/platform#audit`);
  await first.page.waitForSelector('table.audit');
  const state = await first.page.evaluate(async () => (await fetch('/admin/api/audit?limit=200', { credentials: 'same-origin' })).text());
  for (const action of ['auth.setup', 'auth.login', 'auth.denied', 'auth.password_changed', 'portal_user.add', 'portal_user.password_reset', 'portal_user.join', 'signin.enable', 'signin.test', 'signin.disable']) {
    assert.ok(state.includes(`"${action}"`), `audit log misses ${action}`);
  }
  for (const secret of [owner.password, 'ops starting password', ops.password, ops.next, idp.secret]) assert.ok(!state.includes(secret), 'a secret reached the audit log');
  assert.deepEqual([...first.errors, ...fourth.errors], []);
});
