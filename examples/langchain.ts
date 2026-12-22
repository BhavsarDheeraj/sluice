// LangChain JS: invoke and stream.
// Run: SLUICE_KEY=gw_... node examples/langchain.ts
import { ChatOpenAI } from '@langchain/openai';

const model = new ChatOpenAI({
  model: 'balanced',
  apiKey: process.env.SLUICE_KEY,
  configuration: { baseURL: process.env.SLUICE_BASE_URL ?? 'http://127.0.0.1:8787/v1' },
  useResponsesApi: false,
  maxRetries: 0,
  timeout: 180_000,
});

const result = await model.invoke([
  ['system', 'You answer concisely.'],
  ['human', 'Give me three names for an LLM gateway.'],
]);
console.log(result.content, result.usage_metadata);

for await (const chunk of await model.stream('Write a haiku about failover.')) process.stdout.write(String(chunk.content));
console.log();
