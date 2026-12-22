// Structured output with zod, via LangChain and via the OpenAI SDK.
// Run: SLUICE_KEY=gw_... node examples/structured.ts
import { ChatOpenAI } from '@langchain/openai';
import OpenAI from 'openai';
import { zodResponseFormat } from 'openai/helpers/zod';
import { z } from 'zod';

const baseURL = process.env.SLUICE_BASE_URL ?? 'http://127.0.0.1:8787/v1';
const Location = z.object({ city: z.string(), country: z.string() });

const model = new ChatOpenAI({ model: 'balanced', apiKey: process.env.SLUICE_KEY, configuration: { baseURL },
  useResponsesApi: false, maxRetries: 0, timeout: 180_000 });
const extract = model.withStructuredOutput(Location, { name: 'location', method: 'jsonSchema', strict: true });
console.log(await extract.invoke('I live in Pune, India.'));

const client = new OpenAI({ baseURL, apiKey: process.env.SLUICE_KEY, maxRetries: 0 });
const completion = await client.chat.completions.parse({
  model: 'fast',
  messages: [{ role: 'user', content: 'The Eiffel Tower is in Paris.' }],
  response_format: zodResponseFormat(Location, 'location'),
});
console.log(completion.choices[0].message.parsed);
