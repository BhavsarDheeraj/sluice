import test from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { createServer as createTCPServer } from 'node:net';
import { mkdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import { adminEmail, startStack } from './harness.mjs';

const SHOTS = process.env.UI_SHOTS_DIR || join(tmpdir(), 'gateway-ui-shots');

// A stand-in for Azure Communication Services Email: accepts every send and
// keeps it. (The HMAC signature is checked by the Go tests.)
async function fakeACS() {
  const sent = [];
  const srv = createServer((req, res) => {
    let body = '';
    req.on('data', c => { body += c; });
    req.on('end', () => {
      if (req.method !== 'POST' || !req.url.startsWith('/emails:send?api-version=') || !/^HMAC-SHA256 SignedHeaders=x-ms-date;host;x-ms-content-sha256&Signature=/.test(req.headers.authorization ?? '')) {
        res.writeHead(401, { 'content-type': 'application/json' }).end('{"error":{"code":"Denied","message":"unsigned"}}');
        return;
      }
      sent.push(JSON.parse(body));
      res.writeHead(202, { 'content-type': 'application/json' }).end(`{"id":"op-${sent.length}","status":"Running"}`);
    });
  });
  await new Promise(r => srv.listen(0, '127.0.0.1', r));
  return { url: `http://127.0.0.1:${srv.address().port}`, sent, close: () => new Promise(r => srv.close(r)) };
}

async function call(stack, session, method, path, body) {
  const r = await fetch(`${stack.base}/admin/api/${path}`, {
    method, headers: { cookie: `sluice_admin=${session.token}`, 'x-csrf-token': session.csrf, ...(body !== undefined && { 'content-type': 'application/json' }) },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  return { status: r.status, json: await r.json().catch(() => null) };
}

const until = async (cond, ms = 10_000) => {
  for (const end = Date.now() + ms; Date.now() < end; await new Promise(r => setTimeout(r, 50))) if (await cond()) return;
  throw new Error('timed out');
};

// An admin approves in the console; the requester gets the key by email,
// with the owner and the approving admin copied, and the send is audited.
test('approving a request emails the key to the requester, copying the owner and the approver', { timeout: 120_000 }, async t => {
  const acs = await fakeACS();
  t.after(() => acs.close());
  const stack = await startStack({ env: {
    SLUICE_ACS_CONNECTION_STRING: `endpoint=${acs.url}/;accesskey=${Buffer.from('e2e-access-key').toString('base64')}`,
    SLUICE_EMAIL_FROM: 'sluice@example.com', SLUICE_PUBLIC_URL: 'http://localhost:8787' } });
  t.after(() => stack.stop());
  const app = await stack.admin('POST', 'apps', { name: 'Studio-Flow', default_model: 'balanced' });
  const requester = 'alex@example.com', approver = 'ops@example.com';
  const member = await stack.mintSession(requester, 'member');
  const admin = await stack.mintSession(approver, 'admin');
  const q = (await call(stack, member, 'POST', 'requests', { kind: 'key', app_id: app.id, reason: 'Evaluation framework' })).json;

  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const errors = [];
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  await ctx.addCookies([{ name: 'sluice_admin', value: admin.token, url: `${stack.base}/admin` }]);
  const page = await ctx.newPage();
  page.on('pageerror', e => errors.push(e.message));
  page.on('console', m => m.type() === 'error' && errors.push(m.text()));
  await page.goto(`${stack.base}/platform#access-requests`);
  await page.locator('#main h1').waitFor();
  await mkdir(SHOTS, { recursive: true });

  await page.locator('[data-action="approve-request"]').click();
  assert.match(await page.locator('#modal .approve-email').textContent(), new RegExp(`emailed to ${requester}, cc ${adminEmail}, ${approver}`));
  await page.locator('#f-note').fill('Evals only, please');
  await page.screenshot({ path: join(SHOTS, 'approve-email-hint.png') });
  await page.locator('#modal [type=submit]').click();
  const shown = (await page.locator('#new-secret').textContent()).trim();
  assert.match(await page.locator('#toast, .toast').first().textContent(), /Emailing the key to alex@example\.com, cc /);

  await until(() => acs.sent.length === 1);
  const m = acs.sent[0];
  assert.equal(m.senderAddress, 'sluice@example.com');
  assert.deepEqual(m.recipients.to.map(a => a.address), [requester]);
  assert.deepEqual(m.recipients.cc.map(a => a.address), [adminEmail, approver]);
  assert.deepEqual(m.replyTo.map(a => a.address), [approver]);
  assert.equal(m.content.subject, 'Your API key for Studio-Flow is ready');
  for (const s of [m.content.plainText, m.content.html]) {
    assert.ok(s.includes(shown), 'email carries the key');
    assert.match(s, /approved by ops@example\.com \(admin\) in the gateway console/);
    assert.match(s, /Evals only, please/);
    assert.match(s, /http:\/\/localhost:8787\/v1/);
  }

  await until(async () => (await stack.admin('GET', 'audit?action=email.')).events?.length === 1);
  const audit = await stack.admin('GET', 'audit?action=email.');
  assert.equal(audit.events[0].action, 'email.key_sent');
  assert.equal(audit.events[0].target_id, q.id);
  assert.ok(!JSON.stringify(audit).includes(shown), 'no key in the audit log');

  // Settings shows the sender to admins; only the owner may send a test.
  await page.goto(`${stack.base}/platform#settings`);
  await page.locator('#main', { hasText: 'sluice@example.com' }).waitFor();
  assert.equal((await page.locator('[data-email-transport="acs"]').textContent()).trim(), 'Sent through Azure Communication Services');
  assert.equal(await page.locator('[data-action="email-test"]').count(), 0);
  const owner = await ctx.newPage();
  await ctx.addCookies([{ name: 'sluice_admin', value: stack.session.token, url: `${stack.base}/admin` }]);
  await owner.goto(`${stack.base}/platform#settings`);
  await owner.locator('[data-action="email-test"]').click();
  await until(() => acs.sent.length === 2);
  assert.deepEqual(acs.sent[1].recipients.to.map(a => a.address), [adminEmail]);
  await owner.screenshot({ path: join(SHOTS, 'settings-email.png'), fullPage: true });
  assert.deepEqual(errors, []);
});

// A stand-in for an SMTP relay on loopback: no TLS, no AUTH, keeps every
// message. (STARTTLS, AUTH and the failure replies are covered by the Go tests.)
async function fakeSMTP() {
  const sent = [];
  const srv = createTCPServer(sock => {
    let buf = '', msg = null, inData = false;
    const say = line => sock.write(`${line}\r\n`);
    sock.on('error', () => {});
    say('220 fake.test ESMTP');
    sock.on('data', chunk => {
      buf += chunk.toString('latin1');
      for (let i; (i = buf.indexOf('\r\n')) >= 0;) {
        const line = buf.slice(0, i);
        buf = buf.slice(i + 2);
        if (inData) {
          if (line !== '.') { msg.data += `${line.replace(/^\./, '')}\r\n`; continue; }
          inData = false; sent.push(msg); say('250 2.0.0 queued');
        } else if (/^EHLO /i.test(line)) say('250 fake.test');
        else if (/^MAIL FROM:/i.test(line)) { msg = { from: line.match(/<(.*)>/)[1], rcpts: [], data: '' }; say('250 2.1.0 ok'); }
        else if (/^RCPT TO:/i.test(line)) { msg.rcpts.push(line.match(/<(.*)>/)[1]); say('250 2.1.5 ok'); }
        else if (/^DATA$/i.test(line)) { inData = true; say('354 go ahead'); }
        else if (/^QUIT$/i.test(line)) { say('221 2.0.0 bye'); sock.end(); }
        else say('500 5.5.2 what?');
      }
    });
  });
  await new Promise(r => srv.listen(0, '127.0.0.1', r));
  return { port: srv.address().port, sent, close: () => new Promise(r => srv.close(r)) };
}

const unQP = s => Buffer.from(s.replace(/=\r\n/g, '').replace(/=([0-9A-F]{2})/g, (_, h) => String.fromCharCode(parseInt(h, 16))), 'latin1').toString('utf8');

// The same approval with an SMTP server configured instead: the email goes
// out as a MIME message, and times read in SLUICE_TIMEZONE.
test('with SLUICE_SMTP_URL the key email goes out through SMTP', { timeout: 120_000 }, async t => {
  const smtp = await fakeSMTP();
  t.after(() => smtp.close());
  const stack = await startStack({ env: { SLUICE_SMTP_URL: `smtp://127.0.0.1:${smtp.port}`, SLUICE_EMAIL_FROM: 'sluice@example.com',
    SLUICE_PUBLIC_URL: 'http://localhost:8787', SLUICE_TIMEZONE: 'America/New_York' } });
  t.after(() => stack.stop());
  const app = await stack.admin('POST', 'apps', { name: 'Studio-Flow', default_model: 'balanced' });
  const requester = 'alex@example.com', approver = 'ops@example.com';
  const member = await stack.mintSession(requester, 'member');
  const admin = await stack.mintSession(approver, 'admin');
  const status = (await call(stack, admin, 'GET', 'email')).json;
  assert.equal(status.enabled, true);
  assert.equal(status.transport, 'smtp');
  assert.equal(status.from, 'sluice@example.com');

  const q = (await call(stack, member, 'POST', 'requests', { kind: 'key', app_id: app.id, reason: 'Evaluation framework' })).json;
  const approved = await call(stack, admin, 'POST', `requests/${q.id}/approve`, { note: 'Evals only, please' });
  assert.equal(approved.status, 200);
  assert.deepEqual(approved.json.emailed_to, [requester, adminEmail, approver]);

  await until(() => smtp.sent.length === 1);
  const m = smtp.sent[0];
  assert.equal(m.from, 'sluice@example.com');
  assert.deepEqual(m.rcpts, [requester, adminEmail, approver]);
  const [head, ...rest] = m.data.split('\r\n\r\n');
  const headers = head.replace(/\r\n[ \t]+/g, ' ');
  assert.match(headers, /^From: sluice@example\.com$/m);
  assert.match(headers, /^To: <alex@example\.com>$/m);
  assert.match(headers, /^Cc: <e2e-admin@example\.com>, <ops@example\.com>$/m);
  assert.match(headers, /^Reply-To: <ops@example\.com>$/m);
  assert.match(headers, /^Subject: Your API key for Studio-Flow is ready$/m);
  assert.match(headers, /^Message-ID: <[0-9a-f-]{36}@example\.com>$/m);
  assert.match(headers, /^Content-Type: multipart\/alternative; boundary="[0-9a-f]+"$/m);
  const body = unQP(rest.join('\r\n\r\n'));
  assert.match(body, /Content-Type: text\/plain; charset=utf-8/);
  assert.match(body, /Content-Type: text\/html; charset=utf-8/);
  assert.ok(body.split(approved.json.secret).length >= 3, 'both parts carry the key');
  assert.match(body, /approved by ops@example\.com \(admin\) in the gateway console/);
  assert.match(body, /Evals only, please/);
  assert.match(body, /Approved: \d+ \w+ \d{4}, \d\d:\d\d E[SD]T/);

  await until(async () => (await stack.admin('GET', 'audit?action=email.')).events?.length === 1);
  const ev = (await stack.admin('GET', 'audit?action=email.')).events[0];
  assert.equal(ev.action, 'email.key_sent');
  assert.equal(ev.details.transport, 'smtp');
  assert.match(ev.details.message_id, /^<[0-9a-f-]{36}@example\.com>$/);
  assert.ok(!JSON.stringify(ev).includes(approved.json.secret), 'no key in the audit log');
  assert.ok(!stack.logs.join('').includes('smtp://'), 'the SMTP URL is never logged');

  // The owner's test email takes the same road.
  const test = await call(stack, stack.session, 'POST', 'email/test', {});
  assert.equal(test.status, 200);
  await until(() => smtp.sent.length === 2);
  assert.deepEqual(smtp.sent[1].rcpts, [adminEmail]);
});
