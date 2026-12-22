// Drives the gateway with the real openai and @langchain/openai clients.
import assert from 'node:assert/strict';
import { after, before, describe, test } from 'node:test';
import OpenAI from 'openai';
import { ChatOpenAI } from '@langchain/openai';
import { HumanMessage, ToolMessage } from '@langchain/core/messages';
import { tool } from '@langchain/core/tools';
import { z } from 'zod';
import { provision, startStack } from './harness.mjs';

// 1x1 transparent PNG.
const PNG = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==';

let stack, client, secret;
// Each case runs on both adapters: `balanced` is Anthropic-first, and the
// `oai-first` alias created below targets OpenAI only (Anthropic targets
// must come first, so an alias cannot put OpenAI ahead of them).
const aliases = [['balanced', 'anthropic'], ['oai-first', 'openai']];

before(async () => {
  stack = await startStack();
  await stack.admin('PUT', 'aliases/oai-first', {
    description: 'OpenAI only', kind: 'chat',
    targets: [{ provider: 'openai', model: 'gpt-6.1-terra' }],
  });
  ({ secret } = await provision(stack));
  client = new OpenAI({ baseURL: stack.v1, apiKey: secret, maxRetries: 0, timeout: 30_000 });
});
after(() => stack?.stop());

const lc = (model, extra = {}) => new ChatOpenAI({
  model, apiKey: secret, configuration: { baseURL: stack.v1 }, useResponsesApi: false, maxRetries: 0, timeout: 30_000, ...extra,
});

describe('chat completions (openai SDK)', () => {
  for (const [model, provider] of aliases) {
    test(`non-stream via ${provider}`, async () => {
      const { data, response } = await client.chat.completions.create({
        model, messages: [{ role: 'system', content: 'Be brief.' }, { role: 'user', content: 'hello gateway world' }],
      }).withResponse();
      assert.equal(response.headers.get('x-gateway-upstream'), provider);
      assert.match(response.headers.get('x-request-id'), /^chatcmpl-/);
      assert.equal(data.object, 'chat.completion');
      assert.equal(data.model, model);
      assert.equal(data.system_fingerprint, 'sluice');
      assert.equal(data.choices[0].message.role, 'assistant');
      assert.match(data.choices[0].message.content, /hello gateway world/);
      assert.equal(data.choices[0].finish_reason, 'stop');
      assert.ok(data.usage.prompt_tokens > 0 && data.usage.completion_tokens > 0);
      assert.equal(data.usage.total_tokens, data.usage.prompt_tokens + data.usage.completion_tokens);
    });

    test(`stream with include_usage via ${provider}`, async () => {
      const stream = await client.chat.completions.create({
        model, stream: true, stream_options: { include_usage: true },
        messages: [{ role: 'user', content: 'one two three four' }],
      });
      let text = '', finish, usage, ids = new Set(), chunks = 0;
      for await (const c of stream) {
        chunks++;
        ids.add(c.id);
        if (c.usage) usage = c.usage;
        for (const ch of c.choices) {
          text += ch.delta.content ?? '';
          finish = ch.finish_reason ?? finish;
        }
        if (!c.usage) assert.equal(c.usage, null, 'every chunk carries usage:null when include_usage is set');
      }
      assert.ok(chunks >= 3);
      assert.equal(ids.size, 1);
      assert.match(text, /one two three four/);
      assert.equal(finish, 'stop');
      assert.ok(usage?.total_tokens > 0);
    });

    test(`stream without include_usage via ${provider}`, async () => {
      const stream = await client.chat.completions.create({ model, stream: true, messages: [{ role: 'user', content: 'alpha beta' }] });
      let text = '', sawUsage = false;
      for await (const c of stream) {
        if ('usage' in c && c.usage !== undefined) sawUsage = true;
        text += c.choices[0]?.delta.content ?? '';
      }
      assert.match(text, /alpha beta/);
      assert.equal(sawUsage, false);
    });

    test(`image data URL via ${provider}`, async () => {
      const before = (await stack.requests(provider)).length;
      const r = await client.chat.completions.create({
        model, messages: [{ role: 'user', content: [
          { type: 'text', text: 'describe the picture' },
          { type: 'image_url', image_url: { url: `data:image/png;base64,${PNG}` } },
        ] }],
      });
      assert.match(r.choices[0].message.content, /describe the picture/);
      const reqs = (await stack.requests(provider)).slice(before);
      assert.equal(reqs.length, 1);
      assert.ok(JSON.stringify(reqs[0].body).includes(PNG), 'image bytes reach the upstream');
      const part = reqs[0].body[provider === 'anthropic' ? 'messages' : 'input'][0].content[1];
      if (provider === 'anthropic') assert.deepEqual(part, { type: 'image', source: { type: 'base64', media_type: 'image/png', data: PNG } });
      else assert.equal(part.type, 'input_image');
    });

    test(`tools round trip via ${provider}`, async () => {
      const tools = [{ type: 'function', function: {
        name: 'add', description: 'Add two numbers', strict: true,
        parameters: { type: 'object', properties: { a: { type: 'number' }, b: { type: 'number' } }, required: ['a', 'b'], additionalProperties: false },
      } }];
      const messages = [{ role: 'user', content: 'What is 2 + 3?' }];
      const first = await client.chat.completions.create({ model, messages, tools });
      const msg = first.choices[0].message;
      assert.equal(first.choices[0].finish_reason, 'tool_calls');
      assert.equal(msg.tool_calls.length, 1);
      assert.equal(msg.tool_calls[0].function.name, 'add');
      const args = JSON.parse(msg.tool_calls[0].function.arguments);
      assert.equal(typeof args.a, 'number');
      messages.push(msg, { role: 'tool', tool_call_id: msg.tool_calls[0].id, content: '{"sum":5}' });
      const second = await client.chat.completions.create({ model, messages, tools });
      assert.equal(second.choices[0].finish_reason, 'stop');
      assert.match(second.choices[0].message.content, /sum/);
    });
  }

  test('/v1/models lists the allowed aliases plus default', async () => {
    const ids = [];
    for await (const m of client.models.list()) ids.push(m.id);
    for (const id of ['default', 'best', 'balanced', 'fast', 'embed', 'embed-large', 'oai-first']) assert.ok(ids.includes(id), id);
    assert.ok(!ids.some((id) => id.includes('*')));
  });
});

describe('langchain (@langchain/openai)', () => {
  for (const [model, provider] of aliases) {
    test(`invoke and stream via ${provider}`, async () => {
      const m = lc(model);
      const r = await m.invoke([['system', 'Be brief.'], ['human', 'langchain says hi']]);
      assert.match(r.content, /langchain says hi/);
      assert.ok(r.usage_metadata.total_tokens > 0);
      let text = '';
      for await (const c of await m.stream('streamed through langchain')) text += c.content;
      assert.match(text, /streamed through langchain/);
    });

    test(`bindTools round trip via ${provider}`, async () => {
      const weather = tool(async ({ city }) => `Sunny in ${city}`, {
        name: 'get_weather', description: 'Weather for a city', schema: z.object({ city: z.string() }),
      });
      const m = lc(model).bindTools([weather]);
      const history = [new HumanMessage('What is the weather in Pune?')];
      const ai = await m.invoke(history);
      assert.equal(ai.tool_calls.length, 1);
      assert.equal(ai.tool_calls[0].name, 'get_weather');
      assert.equal(typeof ai.tool_calls[0].args.city, 'string');
      const result = await weather.invoke(ai.tool_calls[0]);
      assert.ok(result instanceof ToolMessage);
      history.push(ai, result);
      const final = await m.invoke(history);
      assert.equal(final.tool_calls.length, 0);
      assert.match(final.content, /Sunny in/);
    });

    test(`withStructuredOutput zod jsonSchema via ${provider}`, async () => {
      const Person = z.object({ name: z.string(), age: z.number().int(), tags: z.array(z.string()), role: z.enum(['admin', 'user']) });
      const before = (await stack.requests(provider)).length;
      const out = await lc(model).withStructuredOutput(Person, { name: 'person', method: 'jsonSchema', strict: true })
        .invoke('Alice is a 30 year old admin.');
      assert.deepEqual(Person.parse(out), out);
      const [req] = (await stack.requests(provider)).slice(before);
      const format = provider === 'anthropic' ? req.body.output_config.format : req.body.text.format;
      assert.equal(format.type, 'json_schema');
      assert.deepEqual(format.schema.required, ['name', 'age', 'tags', 'role']);
      if (provider === 'openai') assert.equal(format.name, 'person');
    });

    test(`withStructuredOutput functionCalling via ${provider}`, async () => {
      const Loc = z.object({ city: z.string(), country: z.string() });
      const out = await lc(model).withStructuredOutput(Loc, { name: 'location', method: 'functionCalling' }).invoke('I live in Pune, India.');
      assert.deepEqual(Loc.parse(out), out);
    });
  }
});

describe('responses API (openai SDK)', () => {
  for (const [model, provider] of aliases) {
    test(`non-stream via ${provider}`, async () => {
      const { data: r, response } = await client.responses.create({ model, instructions: 'Be brief.', input: 'responses say hi' }).withResponse();
      assert.equal(response.headers.get('x-gateway-upstream'), provider);
      assert.match(r.id, /^resp_/);
      assert.equal(r.object, 'response');
      assert.equal(r.status, 'completed');
      assert.match(r.output_text, /responses say hi/);
      assert.match(r.output[0].id, /^msg_/);
      assert.ok(r.usage.total_tokens > 0);
    });

    test(`stream via ${provider}`, async () => {
      const stream = await client.responses.create({ model, input: 'streaming responses work', stream: true });
      const types = [];
      let text = '', seq = -1, completed;
      for await (const ev of stream) {
        types.push(ev.type);
        assert.ok(ev.sequence_number > seq, 'sequence_number increases');
        seq = ev.sequence_number;
        if (ev.type === 'response.output_text.delta') text += ev.delta;
        if (ev.type === 'response.completed') completed = ev.response;
      }
      assert.deepEqual(types.slice(0, 4), ['response.created', 'response.in_progress', 'response.output_item.added', 'response.content_part.added']);
      assert.deepEqual(types.slice(-4), ['response.output_text.done', 'response.content_part.done', 'response.output_item.done', 'response.completed']);
      assert.match(text, /streaming responses work/);
      assert.ok(completed.usage.total_tokens > 0);
    });

    test(`function call round trip via ${provider}`, async () => {
      const tools = [{ type: 'function', name: 'lookup', description: 'Look up a word', strict: true,
        parameters: { type: 'object', properties: { word: { type: 'string' } }, required: ['word'], additionalProperties: false } }];
      const first = await client.responses.create({ model, input: 'define gateway', tools });
      const call = first.output.find((o) => o.type === 'function_call');
      assert.ok(call, 'function_call item');
      assert.match(call.id, /^fc_/);
      assert.equal(call.name, 'lookup');
      const second = await client.responses.create({ model, tools, input: [
        { role: 'user', content: 'define gateway' }, call,
        { type: 'function_call_output', call_id: call.call_id, output: 'a gateway routes requests' },
      ] });
      assert.match(second.output_text, /routes requests/);
    });
  }
});

describe('embeddings (openai SDK)', () => {
  test('float', async () => {
    const r = await client.embeddings.create({ model: 'embed', input: ['hello', 'world'], encoding_format: 'float' });
    assert.equal(r.model, 'embed');
    assert.equal(r.data.length, 2);
    assert.equal(r.data[0].embedding.length, 1536);
    assert.equal(typeof r.data[0].embedding[0], 'number');
    assert.ok(r.usage.prompt_tokens > 0);
    const [req] = (await stack.requests('openai')).filter((q) => q.path === '/v1/embeddings').slice(-1);
    assert.equal(req.body.model, 'text-embedding-3-small');
  });

  test('base64 (SDK default, decoded to floats)', async () => {
    const r = await client.embeddings.create({ model: 'embed-large', input: 'hello' });
    assert.equal(r.model, 'embed-large');
    assert.equal(r.data[0].embedding.length, 3072);
    const norm = Math.sqrt(r.data[0].embedding.reduce((s, x) => s + x * x, 0));
    assert.ok(Math.abs(norm - 1) < 1e-3, 'unit vector survives base64 decoding');
    const raw = await client.embeddings.create({ model: 'embed', input: 'hello', encoding_format: 'base64', dimensions: 8 });
    assert.equal(typeof raw.data[0].embedding, 'string');
    assert.equal(Buffer.from(raw.data[0].embedding, 'base64').length, 8 * 4);
  });

  test('a chat alias on the embeddings endpoint is rejected', async () => {
    await assert.rejects(client.embeddings.create({ model: 'balanced', input: 'x' }),
      (e) => e.status === 400 && e.code === 'invalid_model');
  });
});

test('usage is recorded with cost for these requests', async () => {
  const state = await stack.admin('GET', 'state?days=7');
  assert.ok(state.usage.summary.requests > 20);
  assert.ok(state.usage.summary.cost_usd > 0);
  assert.equal(state.usage.summary.errors, 1, 'only the invalid_model embeddings call failed');
});
