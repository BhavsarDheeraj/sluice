// Tool calling round trip with the OpenAI SDK.
// Run: SLUICE_KEY=gw_... node examples/tools.ts
import OpenAI from 'openai';

const client = new OpenAI({ baseURL: process.env.SLUICE_BASE_URL ?? 'http://127.0.0.1:8787/v1',
  apiKey: process.env.SLUICE_KEY, maxRetries: 0, timeout: 180_000 });

const tools: OpenAI.Chat.Completions.ChatCompletionTool[] = [{ type: 'function', function: {
  name: 'add', description: 'Add two numbers.', strict: true,
  parameters: { type: 'object', properties: { a: { type: 'number' }, b: { type: 'number' } }, required: ['a', 'b'], additionalProperties: false },
} }];
const messages: OpenAI.Chat.Completions.ChatCompletionMessageParam[] = [
  { role: 'user', content: 'What is 19 + 23? Use the add function, then tell me the result.' },
];

for (let turn = 0; turn < 4; turn++) {
  const result = await client.chat.completions.create({ model: 'balanced', messages, tools });
  const message = result.choices[0].message;
  messages.push(message);
  if (!message.tool_calls?.length) { console.log(message.content); break; }
  for (const call of message.tool_calls) {
    // Your app runs the tool, so validate the arguments first.
    if (call.type !== 'function' || call.function.name !== 'add') throw Error(`unknown tool ${call.id}`);
    const { a, b } = JSON.parse(call.function.arguments);
    if (typeof a !== 'number' || typeof b !== 'number') throw Error('invalid arguments');
    messages.push({ role: 'tool', tool_call_id: call.id, content: JSON.stringify({ sum: a + b }) });
  }
}
