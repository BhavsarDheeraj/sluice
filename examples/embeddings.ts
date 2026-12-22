// Embeddings with the OpenAI SDK and LangChain.
// Run: SLUICE_KEY=gw_... node examples/embeddings.ts
import { OpenAIEmbeddings } from '@langchain/openai';
import OpenAI from 'openai';

const baseURL = process.env.SLUICE_BASE_URL ?? 'http://127.0.0.1:8787/v1';
const client = new OpenAI({ baseURL, apiKey: process.env.SLUICE_KEY, maxRetries: 0 });

// embed → text-embedding-3-small (1536 dims); embed-large → text-embedding-3-large (3072 dims).
const r = await client.embeddings.create({ model: 'embed', input: ['first document', 'second document'] });
console.log(r.data.length, 'vectors of', r.data[0].embedding.length, 'dims; usage', r.usage);

const embeddings = new OpenAIEmbeddings({ model: 'embed-large', apiKey: process.env.SLUICE_KEY, configuration: { baseURL }, dimensions: 256 });
console.log((await embeddings.embedQuery('what is a gateway?')).length, 'dims');
