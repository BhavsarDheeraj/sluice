// Chat with the official OpenAI SDK, streaming with usage.
// Run: SLUICE_KEY=gw_... node examples/openai.ts
import OpenAI from 'openai';

const client = new OpenAI({
  baseURL: process.env.SLUICE_BASE_URL ?? 'http://127.0.0.1:8787/v1',
  apiKey: process.env.SLUICE_KEY,
  maxRetries: 0, // the gateway already fails over across upstream accounts
  timeout: 180_000,
});

const stream = await client.chat.completions.create({
  model: 'balanced', // best | balanced | fast | default (the app's default alias)
  messages: [
    { role: 'system', content: 'Answer in three sentences.' },
    { role: 'user', content: 'Explain retrieval augmented generation.' },
  ],
  stream: true,
  stream_options: { include_usage: true },
});
for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta.content ?? '');
  if (chunk.usage) console.log('\n\nusage:', chunk.usage);
}

// The Responses API works too (stateless: pass the history yourself).
const response = await client.responses.create({ model: 'fast', input: 'Say hello in French.' });
console.log(response.output_text);
