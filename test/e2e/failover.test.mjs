// Failover, account health, budgets and auth against the real openai SDK.
import assert from 'node:assert/strict';
import { after, before, describe, test } from 'node:test';
import OpenAI from 'openai';
import { provision, startStack } from './harness.mjs';

const ask = (client, extra = {}) => client.chat.completions.create({
  model: 'balanced', messages: [{ role: 'user', content: 'ping pong' }], ...extra,
}).withResponse();
const sdk = (stack, apiKey) => new OpenAI({ baseURL: stack.v1, apiKey, maxRetries: 0, timeout: 30_000 });
const keyOf = (req) => req.header['X-Api-Key']?.[0] ?? req.header.Authorization?.[0]?.replace(/^Bearer /, '');

describe('failover across providers', () => {
  let stack, client;
  before(async () => {
    stack = await startStack({ anthropicKeys: ['sk-ant-only'], openaiKeys: ['sk-oai-only'] });
    client = sdk(stack, (await provision(stack)).secret);
  });
  after(() => stack?.stop());

  test('an Anthropic 429 is not sent to OpenAI', async () => {
    const before = (await stack.requests('openai')).length;
    await stack.script('anthropic', { error: { status: 429, headers: { 'retry-after': '1' } } });
    await assert.rejects(ask(client), (e) => {
      assert.equal(e.status, 429);
      assert.equal(e.code, 'upstream_rate_limited');
      return true;
    });
    assert.equal((await stack.requests('openai')).length, before);
  });

  test('an Anthropic outage is not sent to OpenAI, streaming or not', async () => {
    await new Promise((r) => setTimeout(r, 1100)); // let the 1 s cooldown pass
    const before = (await stack.requests('openai')).length;
    await stack.script('anthropic', { error: { status: 529 } });
    await assert.rejects(client.chat.completions.create({
      model: 'balanced', stream: true, messages: [{ role: 'user', content: 'streamed failover' }],
    }), (e) => e.status === 503);
    assert.equal((await stack.requests('openai')).length, before);
  });

  test('a used-up Anthropic account is served by OpenAI, streaming too', async () => {
    await stack.script('anthropic', {
      error: { status: 400, body: { type: 'error', error: { type: 'invalid_request_error',
        message: 'Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits.' } } },
    });
    const { data, response } = await ask(client);
    assert.equal(response.headers.get('x-gateway-upstream'), 'openai');
    assert.match(data.choices[0].message.content, /ping pong/);
    assert.equal(data.model, 'balanced');
    const usage = await stack.admin('GET', 'usage?days=7');
    assert.equal(usage.events[0].provider, 'openai');
    assert.equal(usage.events[0].attempts, 2);
    assert.equal(usage.events[0].status, 200);

    const { data: stream, response: sres } = await client.chat.completions.create({
      model: 'balanced', stream: true, messages: [{ role: 'user', content: 'streamed failover' }],
    }).withResponse();
    assert.equal(sres.headers.get('x-gateway-upstream'), 'openai');
    let text = '';
    for await (const c of stream) text += c.choices[0]?.delta.content ?? '';
    assert.match(text, /streamed failover/);
  });

  test('OpenAI rate limited once Anthropic is used up → 429 with Retry-After', async () => {
    await stack.script('openai', { error: { status: 429, headers: { 'retry-after': '3' } } });
    await assert.rejects(ask(client), (e) => {
      assert.equal(e.status, 429);
      assert.equal(e.code, 'upstream_rate_limited');
      assert.ok(Number(e.headers.get('retry-after')) >= 1);
      return true;
    });
  });
});

describe('credit-exhausted account', () => {
  let stack, client;
  before(async () => {
    stack = await startStack({ anthropicKeys: ['sk-ant-one', 'sk-ant-two'], openaiKeys: ['sk-oai-x'] });
    client = sdk(stack, (await provision(stack)).secret);
  });
  after(() => stack?.stop());

  test('is marked exhausted and skipped on later requests', async () => {
    await stack.script('anthropic', {
      error: { status: 400, body: { type: 'error', error: { type: 'invalid_request_error',
        message: 'Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits.' } } },
    });
    const { response } = await ask(client);
    assert.equal(response.headers.get('x-gateway-upstream'), 'anthropic', 'served by the second Anthropic account');
    const reqs = await stack.requests('anthropic');
    assert.equal(reqs.length, 2);
    const [dead, alive] = reqs.map(keyOf);
    assert.notEqual(dead, alive);

    const { accounts } = await stack.admin('GET', 'state?days=7');
    const byStatus = Object.fromEntries(accounts.filter((a) => a.provider === 'anthropic').map((a) => [a.status, a]));
    assert.ok(byStatus.exhausted, 'one Anthropic account is exhausted');
    assert.match(byStatus.exhausted.status_reason, /credit balance is too low/);
    assert.ok(byStatus.exhausted.status_until > Date.now());
    assert.equal(byStatus.exhausted.managed, 'env');
    assert.ok(byStatus.ok);
    for (const a of accounts) assert.ok(!JSON.stringify(a).includes('sk-ant-'), 'no secret in the portal state');

    for (let i = 0; i < 4; i++) await ask(client);
    const later = (await stack.requests('anthropic')).slice(2).map(keyOf);
    assert.equal(later.length, 4);
    assert.ok(later.every((k) => k === alive), 'the exhausted key is never used again');

    // Reset from the portal puts it back in rotation.
    await stack.admin('POST', `accounts/${byStatus.exhausted.id}/reset`, {});
    const after = (await stack.admin('GET', 'state?days=7')).accounts.find((a) => a.id === byStatus.exhausted.id);
    assert.equal(after.status, 'ok');
  });

  test('portal account test sends a 1-token request through the adapter', async () => {
    const { accounts } = await stack.admin('GET', 'state?days=7');
    const oai = accounts.find((a) => a.provider === 'openai');
    const n = (await stack.requests('openai')).length;
    const res = await stack.admin('POST', `accounts/${oai.id}/test`, {});
    assert.equal(res.ok, true);
    assert.equal(typeof res.latency_ms, 'number');
    const [req] = (await stack.requests('openai')).slice(n);
    assert.equal(req.body.model, 'gpt-6-luna');
    assert.ok(req.body.max_output_tokens <= 16);

    await stack.script('anthropic', { error: { status: 401 } });
    const ant = accounts.find((a) => a.provider === 'anthropic');
    const bad = await stack.admin('POST', `accounts/${ant.id}/test`, {});
    assert.equal(bad.ok, false);
    assert.ok(bad.error);
  });
});

describe('limits and auth', () => {
  let stack;
  before(async () => { stack = await startStack(); });
  after(() => stack?.stop());

  test('an app over its monthly budget gets 429 budget_exceeded', async () => {
    const { secret } = await provision(stack, { monthly_budget_usd: 0.000001 });
    const client = sdk(stack, secret);
    await ask(client); // under budget until this request is billed
    await assert.rejects(ask(client), (e) => {
      assert.equal(e.status, 429);
      assert.equal(e.code, 'budget_exceeded');
      assert.match(e.message, /app/i);
      return true;
    });
  });

  test('a key over its own budget is refused while the app is fine', async () => {
    const { app } = await provision(stack);
    const { secret } = await stack.admin('POST', 'keys', { app_id: app.id, name: 'tiny', monthly_budget_usd: 0.000001 });
    const client = sdk(stack, secret);
    await ask(client);
    await assert.rejects(ask(client), (e) => e.status === 429 && e.code === 'budget_exceeded' && /key/i.test(e.message));
  });

  test('a key RPM limit gives 429 rate_limit_exceeded with Retry-After', async () => {
    const { secret } = await provision(stack, {}, { rpm_limit: 1 });
    const client = sdk(stack, secret);
    await ask(client);
    await assert.rejects(ask(client), (e) => e.status === 429 && e.code === 'rate_limit_exceeded' && Number(e.headers.get('retry-after')) > 0);
  });

  test('an invalid key gets 401', async () => {
    await assert.rejects(ask(sdk(stack, 'gw_not-a-real-key')), (e) => e.status === 401 && e.code === 'invalid_api_key');
    await assert.rejects(sdk(stack, 'nope').models.list(), (e) => e.status === 401);
  });

  test('a revoked key gets 401', async () => {
    const { key, secret } = await provision(stack);
    const client = sdk(stack, secret);
    const { data } = await ask(client);
    assert.match(data.choices[0].message.content, /ping pong/);
    await stack.admin('DELETE', `keys/${key.id}`);
    await assert.rejects(ask(client), (e) => e.status === 401 && e.code === 'invalid_api_key');
  });

  test('a model outside the app allowlist gets 403, an unknown one 404', async () => {
    const client = sdk(stack, (await provision(stack, { allowed_models: ['fast'] , default_model: 'fast' })).secret);
    await assert.rejects(ask(client, { model: 'best' }), (e) => e.status === 403 && e.code === 'model_not_allowed');
    await assert.rejects(ask(client, { model: 'no-such-model' }), (e) => e.status === 404 && e.code === 'model_not_found');
    const { data } = await ask(client, { model: 'default' });
    assert.equal(data.model, 'fast');
  });

  test('requests with a browser Origin are refused', async () => {
    const { secret } = await provision(stack);
    const r = await fetch(`${stack.v1}/models`, { headers: { authorization: `Bearer ${secret}`, origin: 'https://evil.example' } });
    assert.equal(r.status, 403);
    assert.equal((await r.json()).error.code, 'cors_not_allowed');
  });

  test('/health reports the stamped version', async () => {
    const h = await (await fetch(`${stack.base}/health`)).json();
    assert.equal(h.status, 'ok');
    assert.equal(h.version, 'e2e');
  });

  test('SIGTERM shuts down cleanly', async () => {
    const gw = stack.gatewayProcess;
    const code = new Promise((r) => gw.once('exit', (c) => r(c)));
    gw.kill('SIGTERM');
    assert.equal(await code, 0);
    assert.ok(stack.logs.join('').includes('"msg":"stopped"'));
  });
});
