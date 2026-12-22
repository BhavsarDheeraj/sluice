// Telegram approvals, end to end, against a fake Bot API: the owner connects
// a bot; an admin links their chat with the one-time t.me link; a member's
// request arrives in that chat; the admin customises and approves it with
// buttons and gets the key back as a spoiler; every copy is updated; the
// audit log says "via telegram"; the console's Settings page shows it all and
// raises a browser notification for the next request.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import { adminEmail, startStack } from './harness.mjs';

const opsEmail = 'ops@example.com';
const devEmail = 'dev@example.com';
const TOKEN = '424242:AAe2e-telegram-token_abcdefghij';
const OPS_CHAT = 5005;
const SHOTS = process.env.UI_SHOTS_DIR || join(tmpdir(), 'gateway-ui-shots');

// fakeTelegram answers the Bot API methods the gateway uses and lets the test
// push updates (what a user types or taps) and inspect what the bot sent.
async function fakeTelegram() {
  const calls = [];
  const updates = [];
  const waiters = new Set();
  let nextUpdate = 1, nextMsg = 1000;
  const server = createServer(async (req, res) => {
    let body = '';
    for await (const chunk of req) body += chunk;
    const [, token, method] = req.url.match(/^\/bot([^/]+)\/(\w+)/) ?? [];
    const params = body ? JSON.parse(body) : {};
    const entry = { method, params };
    calls.push(entry);
    const reply = result => { res.setHeader('content-type', 'application/json'); res.end(JSON.stringify({ ok: true, result })); };
    if (token !== TOKEN) { res.statusCode = 401; res.end(JSON.stringify({ ok: false, error_code: 401, description: 'Unauthorized' })); return; }
    switch (method) {
      case 'getMe': return reply({ id: 424242, is_bot: true, first_name: 'Gateway approvals', username: 'sluice_approvals_bot' });
      case 'deleteWebhook': case 'answerCallbackQuery': case 'deleteMessage': return reply(true);
      case 'sendMessage': entry.messageId = ++nextMsg; return reply({ message_id: entry.messageId, chat: { id: params.chat_id, type: 'private' }, date: 1 });
      case 'editMessageText': return reply({ message_id: params.message_id, chat: { id: params.chat_id, type: 'private' }, date: 1 });
      case 'getUpdates': {
        const pending = () => updates.filter(u => u.update_id >= params.offset);
        const deadline = Date.now() + Math.min(params.timeout ?? 0, 2) * 1000;
        while (!pending().length && Date.now() < deadline) await new Promise(r => { waiters.add(r); setTimeout(r, 100); });
        return reply(pending());
      }
      default: res.statusCode = 404; res.end(JSON.stringify({ ok: false, error_code: 404, description: 'Not Found' }));
    }
  });
  await new Promise(r => server.listen(0, '127.0.0.1', r));
  const push = u => { updates.push({ update_id: nextUpdate++, ...u }); for (const w of waiters) w(); waiters.clear(); };
  const from = { id: OPS_CHAT, is_bot: false, first_name: 'Ops', username: 'ops_on_tg' };
  const chat = { id: OPS_CHAT, type: 'private' };
  return {
    base: `http://127.0.0.1:${server.address().port}`,
    calls,
    sent: (method, pred = () => true) => calls.filter(c => c.method === method && pred(c.params)),
    say: text => push({ message: { message_id: nextMsg + 500, from, chat, date: 1, text } }),
    tap: (messageId, data) => push({ callback_query: { id: `cq${nextUpdate}`, from, data, message: { message_id: messageId, chat, date: 1 } } }),
    close: () => new Promise(r => { server.closeAllConnections(); server.close(r); }),
  };
}

async function until(what, fn, timeout = 10_000) {
  const end = Date.now() + timeout;
  for (;;) {
    const v = await fn();
    if (v) return v;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
    await new Promise(r => setTimeout(r, 50));
  }
}

async function call(stack, session, method, path, body) {
  const r = await fetch(`${stack.base}/admin/api/${path}`, {
    method,
    headers: { cookie: `sluice_admin=${session.token}`, 'x-csrf-token': session.csrf, ...(body && { 'content-type': 'application/json' }) },
    body: body && JSON.stringify(body),
  });
  const text = await r.text();
  return { status: r.status, json: text ? JSON.parse(text) : null };
}

const buttonData = (params, label) => params.reply_markup?.inline_keyboard.flat().find(b => b.text.includes(label))?.callback_data;

test('requests are approved from Telegram with chosen limits, and the key comes back there', { timeout: 120_000 }, async t => {
  const tg = await fakeTelegram();
  t.after(() => tg.close());
  const stack = await startStack({ env: { SLUICE_TELEGRAM_API_BASE: tg.base } });
  t.after(() => stack.stop());
  const owner = stack.session;
  await stack.admin('POST', 'portal-users', { email: opsEmail, role: 'admin', password: 'ops starting password' });
  const ops = await stack.mintSession(opsEmail, 'admin');
  const dev = await stack.mintSession(devEmail, 'member');

  // Only the owner connects the bot; a refused token is a field error.
  assert.equal((await call(stack, ops, 'PUT', 'telegram/bot', { token: TOKEN })).json.error.code, 'superadmin_required');
  const bad = await call(stack, owner, 'PUT', 'telegram/bot', { token: '1:AAwrong-token-value_000000000' });
  assert.equal(bad.status, 400);
  assert.equal(bad.json.error.param, 'token');
  const bot = await call(stack, owner, 'PUT', 'telegram/bot', { token: TOKEN });
  assert.equal(bot.status, 200, JSON.stringify(bot.json));
  assert.equal(bot.json.username, 'sluice_approvals_bot');
  assert.ok(!JSON.stringify(bot.json).includes('AAe2e'), 'token echoed back');
  await until('polling', () => tg.sent('getUpdates').length > 0);

  // The admin links their chat with the one-time link.
  const link = (await call(stack, ops, 'POST', 'telegram/link', {})).json;
  const code = new URL(link.url).searchParams.get('start');
  assert.match(link.url, /^https:\/\/t\.me\/sluice_approvals_bot\?start=/);
  tg.say(`/start ${code}`);
  await until('link reply', () => tg.sent('sendMessage', p => p.chat_id === OPS_CHAT && p.text.includes('Linked to')).length);
  const view = (await call(stack, ops, 'GET', 'telegram')).json;
  assert.deepEqual(view.links.map(l => [l.chat_id, l.email, l.tg_username]), [[OPS_CHAT, opsEmail, 'ops_on_tg']]);

  // A member files a request: it arrives with Approve / Customize / Reject.
  const app = await stack.admin('POST', 'apps', { name: 'Tutor', default_model: 'balanced' });
  const req = (await call(stack, dev, 'POST', 'requests', { kind: 'key', app_id: app.id, reason: 'homework helper' })).json;
  const note = await until('request message', () => tg.sent('sendMessage', p => p.chat_id === OPS_CHAT && p.text.includes(devEmail)).at(-1));
  assert.match(note.params.text, /homework helper/);
  const msgId = note.messageId;
  assert.ok(buttonData(note.params, 'Approve') && buttonData(note.params, 'Reject'));

  // Customize: 30 days, only "fast", $50 budget, 60 RPM, then issue.
  let edits = tg.sent('editMessageText').length;
  const latestPanel = async () => { await until('panel', () => tg.sent('editMessageText').length > edits); edits = tg.sent('editMessageText').length; return tg.sent('editMessageText').at(-1).params; };
  tg.tap(msgId, buttonData(note.params, 'Customize'));
  let panel = await latestPanel();
  assert.match(panel.text, /Key settings/);
  for (const label of ['30d', 'fast', '$50', '60/min']) {
    tg.tap(msgId, buttonData(panel, label));
    panel = await latestPanel();
  }
  assert.match(panel.text, /Models:<\/b> fast/);
  assert.match(panel.text, /\$50\/month/);
  tg.tap(msgId, buttonData(panel, 'Issue key'));
  const secretMsg = await until('key message', () => tg.sent('sendMessage', p => p.text.includes('<tg-spoiler>')).at(-1));
  const secret = secretMsg.params.text.match(/<tg-spoiler><code>(gw_[^<]+)<\/code>/)[1];
  assert.match(secretMsg.params.text, /deletes itself in 30 minutes/);

  // The request is approved by the admin with those limits, and the
  // requester sees the same key in the console.
  const mine = (await call(stack, dev, 'GET', `requests/${req.id}/secret`)).json;
  assert.equal(mine.secret, secret);
  const state = (await call(stack, owner, 'GET', 'state')).json;
  const r = state.requests.find(x => x.id === req.id);
  assert.equal(r.status, 'approved');
  assert.equal(r.decided_by, opsEmail);
  const key = state.keys.find(k => k.id === r.key_id);
  assert.deepEqual(key.allowed_models, ['fast']);
  assert.equal(key.rpm_limit, 60);
  assert.ok(Math.abs(key.expires_at - Date.now() - 30 * 86_400_000) < 3_600_000, 'expiry 30 days out');
  await until('decision shown', () => tg.sent('editMessageText', p => p.text.includes('Approved</b> by ops@example.com') && !p.reply_markup).length);

  // The audit log names the admin, via Telegram, without the secret.
  const log = (await call(stack, owner, 'GET', 'audit?limit=200')).json;
  const approval = log.events.find(e => e.action === 'request.approve');
  assert.equal(approval.actor_email, opsEmail);
  assert.equal(approval.via, 'telegram');
  assert.deepEqual(approval.details.allowed_models, ['fast']);
  assert.ok(log.events.some(e => e.action === 'telegram.link' && e.via === 'telegram' && e.actor_email === opsEmail));
  assert.ok(log.events.some(e => e.action === 'telegram.bot.set' && e.actor_email === adminEmail));
  const dump = JSON.stringify(log);
  assert.ok(!dump.includes(secret) && !dump.includes('AAe2e'), 'secret in the audit log');

  // A request decided in the console updates the Telegram copy too.
  const req2 = (await call(stack, dev, 'POST', 'requests', { kind: 'app', app_name: 'Flashcards' })).json;
  await until('second request', () => tg.sent('sendMessage', p => p.text.includes('Flashcards')).length);
  assert.equal((await call(stack, owner, 'POST', `requests/${req2.id}/reject`, { note: 'use Tutor' })).status, 200);
  await until('console decision mirrored', () => tg.sent('editMessageText', p => p.text.includes('Flashcards') && p.text.includes('Rejected</b>')).length);

  // The console: Settings shows the bot and the linked chat, and a browser
  // notification fires for the next request.
  await mkdir(SHOTS, { recursive: true });
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: 'dark' });
  await ctx.addInitScript(() => {
    try { localStorage.setItem('gateway-notify', 'on'); } catch {}
    window.__notes = [];
    window.Notification = class { constructor(title, opts) { window.__notes.push({ title, ...opts }); } close() {} static permission = 'granted'; static requestPermission() { return Promise.resolve('granted'); } };
  });
  await ctx.addCookies([{ name: 'sluice_admin', value: owner.token, domain: '127.0.0.1', path: '/admin', httpOnly: true, sameSite: 'Strict' }]);
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('response', res => { if (res.status() >= 400) errors.push(`HTTP ${res.status()} ${res.url()}`); });
  await page.clock.install();
  await page.goto(`${stack.base}/platform#settings`);
  await page.waitForSelector('text=Telegram approvals');
  await page.waitForSelector('text=@sluice_approvals_bot');
  const text = await page.locator('#main').innerText();
  for (const want of ['Connected', '@ops_on_tg', opsEmail, 'Browser notifications', 'Replace or disconnect the bot']) assert.ok(text.includes(want), `settings missing ${want}`);
  assert.ok(!/undefined|NaN|\[object Object\]/.test(text), text);
  await page.screenshot({ path: join(SHOTS, 'settings-telegram.png'), fullPage: true });
  await call(stack, dev, 'POST', 'requests', { kind: 'app', app_name: 'Quiz maker', reason: 'weekly quizzes' });
  await page.clock.fastForward('00:31');
  const notes = await until('browser notification', () => page.evaluate(() => window.__notes.length && window.__notes));
  assert.equal(notes[0].title, 'New access request');
  assert.match(notes[0].body, /dev@example.com asks for a new app “Quiz maker”/);

  // An admin sees only their own chat and cannot unlink anyone else's.
  const opsView = (await call(stack, ops, 'GET', 'telegram')).json;
  assert.equal(opsView.links.length, 1);
  assert.equal((await call(stack, ops, 'DELETE', `telegram/links/${OPS_CHAT}`)).status, 204);
  await until('unlink notice', () => tg.sent('sendMessage', p => p.chat_id === OPS_CHAT && p.text.includes('unlinked')).length);
  assert.deepEqual(errors, []);
});
