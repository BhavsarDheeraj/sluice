// Image input as a data URL (an https URL works too).
// Run: SLUICE_KEY=gw_... node examples/vision.ts ./photo.png
import { readFile } from 'node:fs/promises';
import { extname } from 'node:path';
import OpenAI from 'openai';

const path = process.argv[2];
if (!path) throw Error('usage: node examples/vision.ts <image.png|jpg|webp|gif>');
const types: Record<string, string> = { '.png': 'image/png', '.jpg': 'image/jpeg', '.jpeg': 'image/jpeg', '.webp': 'image/webp', '.gif': 'image/gif' };
const mime = types[extname(path).toLowerCase()];
if (!mime) throw Error('use a PNG, JPEG, WebP or GIF image');
const url = `data:${mime};base64,${(await readFile(path)).toString('base64')}`;

const client = new OpenAI({ baseURL: process.env.SLUICE_BASE_URL ?? 'http://127.0.0.1:8787/v1',
  apiKey: process.env.SLUICE_KEY, maxRetries: 0, timeout: 180_000 });
const result = await client.chat.completions.create({ model: 'balanced', messages: [{ role: 'user', content: [
  { type: 'text', text: 'Describe this image in one paragraph.' },
  { type: 'image_url', image_url: { url } },
] }] });
console.log(result.choices[0].message.content);
