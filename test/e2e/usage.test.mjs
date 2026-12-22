// Usage drill-downs in the console: breakdown rows, filter chips, the
// click-a-day hourly view, request details and the CSV export.
import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { chromium } from '@playwright/test';
import OpenAI from 'openai';
import { provision, startStack } from './harness.mjs';

const SHOTS = process.env.UI_SHOTS_DIR || join(tmpdir(), 'gateway-ui-shots');

test('usage drills from app to user to request, by day and hour, and exports CSV', { timeout: 120_000 }, async t => {
  const stack = await startStack();
  t.after(() => stack.stop());
  const a = await provision(stack, { name: 'Studio' });
  const b = await provision(stack, { name: 'Batch' });
  const user = await stack.admin('POST', 'users', { app_id: a.app.id, name: 'Nina', external_id: 'nina' });
  const ca = new OpenAI({ baseURL: stack.v1, apiKey: a.secret, maxRetries: 0 });
  const cb = new OpenAI({ baseURL: stack.v1, apiKey: b.secret, maxRetries: 0 });
  for (const model of ['fast', 'best']) await ca.chat.completions.create({ model, user: 'nina', messages: [{ role: 'user', content: 'hi' }] });
  await ca.chat.completions.create({ model: 'fast', messages: [{ role: 'user', content: 'service call' }] });
  await cb.chat.completions.create({ model: 'balanced', messages: [{ role: 'user', content: 'batch' }] });

  await mkdir(SHOTS, { recursive: true });
  const browser = await chromium.launch(process.env.PLAYWRIGHT_CHROMIUM ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM }
    : process.env.PLAYWRIGHT_CHANNEL ? { channel: process.env.PLAYWRIGHT_CHANNEL } : {});
  t.after(() => browser.close());
  const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, acceptDownloads: true });
  await ctx.addCookies([{ name: 'sluice_admin', value: stack.session.token, domain: '127.0.0.1', path: '/admin', httpOnly: true, sameSite: 'Strict' }]);
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('response', r => { if (r.status() >= 400) errors.push(`HTTP ${r.status()} ${r.url()}`); });
  await page.goto(`${stack.base}/platform#usage`);
  await page.waitForSelector('table.breakdown-table');
  const requests = () => page.locator('.metric').filter({ has: page.locator('.metric-label span', { hasText: /^Requests$/ }) }).locator('.metric-value').innerText();
  assert.equal(await requests(), '4');

  // Apps breakdown → Studio: the page narrows to it and moves on to users.
  await page.click('[data-action=drill][data-id^="app|"]:has-text("Studio")');
  await page.waitForSelector('.drill-chip:has-text("Studio")');
  assert.equal(await requests(), '3');
  assert.equal(await page.locator('.dim-tabs .seg.on').innerText().then(s => s.trim().split(/\s/)[0]), 'Users');
  // Users → Nina.
  await page.click(`[data-action=drill][data-id="user|${user.id}"]`);
  await page.waitForSelector('.drill-chip:has-text("Nina")');
  assert.equal(await requests(), '2');
  await page.screenshot({ path: join(SHOTS, 'usage-drill.png'), fullPage: true });

  // Removing a chip widens the view again; the app filter stays.
  await page.click('.drill-chip:has-text("Nina") [data-action=clear-filter]');
  await page.waitForFunction(() => !document.querySelector('.drill-chip')?.textContent.includes('Nina') && document.querySelectorAll('.drill-chip').length === 1);
  assert.equal(await requests(), '3');

  // A day bar zooms into that day by hour.
  await page.click('.chart .hit.drill', { force: true });
  await page.waitForSelector('.drill-chip:has-text("Day")');
  assert.match(await page.locator('.panel', { hasText: 'Activity' }).first().innerText(), /UTC hours/);
  assert.equal(await requests(), '3');

  // Request details, then drill from it to its alias.
  await page.click('[data-action=event-detail] >> nth=0');
  await page.waitForSelector('#modal[open] .detail-kv');
  assert.match(await page.locator('#modal').innerText(), /Upstream/);
  await page.screenshot({ path: join(SHOTS, 'usage-detail.png') });
  await page.click('#modal [data-action=event-drill][data-id^="model|"]');
  await page.waitForSelector('.drill-chip:has-text("Alias")');

  // The export carries the same filters.
  const [download] = await Promise.all([page.waitForEvent('download'), page.click('[data-action=export-usage]')]);
  const csv = await (await download.createReadStream()).toArray().then(c => Buffer.concat(c).toString());
  const lines = csv.trim().split('\n');
  assert.match(lines[0], /^id,started_at_utc,app_id,app,/);
  assert.equal(lines.length - 1, Number(await requests()), csv);
  assert.ok(lines.slice(1).every(l => l.includes(',Studio,')), csv);

  await page.click('[data-action=clear-filters]');
  await page.waitForFunction(() => !document.querySelector('.drill-chip'));
  assert.equal(await requests(), '4');
  assert.deepEqual(errors, []);
});
