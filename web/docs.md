# Sluice

The gateway is an **OpenAI-compatible API** in front of Anthropic Claude and OpenAI GPT models. Any client that lets you set a base URL works unchanged: the OpenAI SDKs, LangChain, LiteLLM, plain HTTP. You call a model **alias** such as `balanced`; the gateway picks the upstream model, fails over between accounts when one is rate limited or down, moves to OpenAI only once every Anthropic account is used up, enforces your key's budget and limits, and records usage and cost per app, user and key.

- Base URL: `{{SLUICE_BASE_URL}}`
- Auth: `Authorization: Bearer <your gateway key>` (keys start with `gw_`)
- Supported: Chat Completions, Responses, Embeddings, Models. Streaming, tools, structured output and image input all work on every chat alias.

## Contents

- [Quick start](#quick-start)
- [Endpoints](#endpoints)
- [Models and aliases](#models-and-aliases)
- [OpenAI Python SDK](#openai-python-sdk)
- [OpenAI JavaScript / TypeScript SDK](#openai-javascript-typescript-sdk)
- [LangChain Python](#langchain-python)
- [LangChain JavaScript / TypeScript](#langchain-javascript-typescript)
- [LiteLLM](#litellm)
- [cURL](#curl)
- [Streaming](#streaming)
- [Tool calling](#tool-calling)
- [Structured output](#structured-output)
- [Images](#images)
- [Responses API](#responses-api)
- [Embeddings](#embeddings)
- [Attributing requests to users](#attributing-requests-to-users)
- [Errors](#errors)
- [Limits and budgets](#limits-and-budgets)
- [Accepted but ignored parameters](#accepted-but-ignored-parameters)

## Quick start

1. Sign in to the portal with the email and password the gateway owner gave you (or the single sign-on button, if your gateway shows one) and open **Requests → Request a key**. Pick one of the shared apps (or request a new app). When an admin approves it, the key and its expiry appear on your Requests page; **Show key** reveals it until it expires. Store it as a secret.
2. Point your client at the gateway and pick an alias:

```sh
export SLUICE_BASE_URL="{{SLUICE_BASE_URL}}"
export SLUICE_KEY="gw_..."

curl "$SLUICE_BASE_URL/chat/completions" \
  -H "Authorization: Bearer $SLUICE_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "balanced", "messages": [{"role": "user", "content": "Say hello in five words."}]}'
```

The base URL already ends in `/v1`. SDKs append `/chat/completions` themselves, so do not add it to `base_url`.

Call the gateway **from your backend only**. Requests that carry a browser `Origin` header are rejected with `403 cors_not_allowed`, so a key can't be used from a web page.

## Endpoints

| Method and path | What it does |
|---|---|
| `POST /v1/chat/completions` | OpenAI Chat Completions, streaming and non-streaming |
| `POST /v1/responses` | OpenAI Responses API (stateless subset, see [Responses API](#responses-api)) |
| `POST /v1/embeddings` | OpenAI embeddings, for `embed` and `embed-large` |
| `GET /v1/models` | Lists the aliases your key may call, plus `default` |
| `GET /health` | Liveness check, no auth: `{"status":"ok", ...}` |

Every response carries `x-request-id`; include it when you report a problem. Chat responses also send `x-gateway-upstream` (`anthropic` or `openai`), and `x-gateway-dropped-params` when the gateway ignored some of your parameters.

## Models and aliases

Send an alias as `model`. Each alias has an ordered list of upstream targets: the first is preferred. The gateway tries every Anthropic account before any OpenAI target, and moves to OpenAI only when all Anthropic accounts are out of credit, disabled or over budget; an Anthropic rate limit or outage returns `429` or `503` instead. The response's `model` field echoes the alias you sent.

| Alias | Use it for | Preferred target | Fallback target |
|---|---|---|---|
| `best` | Hardest reasoning, long agentic work | Claude Opus 5.5 (`claude-opus-5-5`) | GPT-6.2 Sol (`gpt-6.2-sol`) |
| `balanced` | The default for most apps | Claude Sonnet 5.5 (`claude-sonnet-5-5`) | GPT-6.1 Terra (`gpt-6.1-terra`) |
| `fast` | High volume, classification, extraction | Claude Haiku 5.5 (`claude-haiku-5-5`) | GPT-6 Luna (`gpt-6-luna`) |
| `embed` | Embeddings, 1536 dimensions | `text-embedding-3-small` | |
| `embed-large` | Embeddings, 3072 dimensions | `text-embedding-3-large` | |
| `default` | Whatever your app's default model is | set by the admin | |

Admins can change aliases and their targets, and can restrict which aliases an app or key may call. `GET /v1/models` is always the authoritative list for your key. If your key's allowlist permits it, you can also pin an upstream model directly with `anthropic/<model>` or `openai/<model>` (for example `anthropic/claude-haiku-5-5`); direct refs do not fail over to another provider.

List prices, in USD per 1M tokens (your admin's price table is what the gateway bills):

| Upstream model | Input | Cached input | Output |
|---|---|---|---|
| `claude-opus-5-5` | 4.00 | 0.20 | 20.00 |
| `claude-sonnet-5-5` | 2.00 | 0.10 | 10.00 |
| `claude-haiku-5-5` (prompt up to 100K) | 0.10 | 0.01 | 0.50 |
| `gpt-6.2-sol` (prompt up to 272K) | 2.00 | 0.10 | 10.00 |
| `gpt-6.1-terra` (prompt up to 272K) | 1.00 | 0.05 | 5.00 |
| `gpt-6-luna` (prompt up to 272K) | 0.10 | 0.01 | 0.50 |
| `text-embedding-3-small` / `-large` | 0.02 / 0.13 | | |

Above the long-context threshold, the whole request is billed at that model's higher long-context rate.

## OpenAI Python SDK

```sh
pip install openai
```

```python
import os
from openai import OpenAI

client = OpenAI(
    base_url=os.environ["SLUICE_BASE_URL"],
    api_key=os.environ["SLUICE_KEY"],
    timeout=300,
    max_retries=2,
)

completion = client.chat.completions.create(
    model="balanced",
    messages=[
        {"role": "system", "content": "You are a concise assistant."},
        {"role": "user", "content": "Explain photosynthesis to a 10-year-old."},
    ],
    max_completion_tokens=500,
)
print(completion.choices[0].message.content)
print(completion.usage.prompt_tokens, completion.usage.completion_tokens)
```

`AsyncOpenAI` works the same way with `await client.chat.completions.create(...)`.

## OpenAI JavaScript / TypeScript SDK

```sh
npm install openai
```

```ts
import OpenAI from 'openai';

const client = new OpenAI({
  baseURL: process.env.SLUICE_BASE_URL,
  apiKey: process.env.SLUICE_KEY,
  timeout: 300_000,
  maxRetries: 2,
});

const completion = await client.chat.completions.create({
  model: 'balanced',
  messages: [
    { role: 'system', content: 'You are a concise assistant.' },
    { role: 'user', content: 'Explain photosynthesis to a 10-year-old.' },
  ],
  max_completion_tokens: 500,
});
console.log(completion.choices[0].message.content);
```

Run it on a server (Node, Bun, Deno, edge functions). Don't set `dangerouslyAllowBrowser`: browser requests are refused.

## LangChain Python

```sh
pip install langchain-openai
```

```python
import os
from langchain_openai import ChatOpenAI

llm = ChatOpenAI(
    model="balanced",
    base_url=os.environ["SLUICE_BASE_URL"],
    api_key=os.environ["SLUICE_KEY"],
    timeout=300,
    max_retries=2,
)
print(llm.invoke("Give me three names for a study app.").content)

for chunk in llm.stream("Count from one to five."):
    print(chunk.content, end="", flush=True)
```

Structured output with `with_structured_output` (the result is a validated Pydantic object):

```python
from pydantic import BaseModel, Field

class Quiz(BaseModel):
    question: str = Field(description="One multiple-choice question")
    options: list[str] = Field(description="Exactly four options")
    answer_index: int = Field(description="Index of the correct option, 0-3")

quiz_llm = llm.with_structured_output(Quiz, method="json_schema", strict=True)
quiz = quiz_llm.invoke("Write a quiz question about the water cycle.")
print(quiz.question, quiz.options[quiz.answer_index])
```

`method="function_calling"` also works if you prefer the tool-call route.

Tools with `bind_tools` (your code runs the tool; the gateway never executes anything):

```python
from langchain_core.messages import HumanMessage, ToolMessage
from langchain_core.tools import tool

@tool
def get_weather(city: str) -> str:
    """Get the current weather for a city."""
    return f"It is 24 C and sunny in {city}."

llm_with_tools = llm.bind_tools([get_weather])
messages = [HumanMessage("What's the weather in Pune?")]

ai_msg = llm_with_tools.invoke(messages)
messages.append(ai_msg)
for call in ai_msg.tool_calls:
    result = get_weather.invoke(call["args"])
    messages.append(ToolMessage(content=result, tool_call_id=call["id"]))

print(llm_with_tools.invoke(messages).content)
```

LangGraph's `create_react_agent` and other agents built on `ChatOpenAI` work the same way.

## LangChain JavaScript / TypeScript

```sh
npm install @langchain/openai @langchain/core zod
```

```ts
import { ChatOpenAI } from '@langchain/openai';

const llm = new ChatOpenAI({
  model: 'balanced',
  apiKey: process.env.SLUICE_KEY,
  configuration: { baseURL: process.env.SLUICE_BASE_URL },
  timeout: 300_000,
  maxRetries: 2,
});

const reply = await llm.invoke('Give me three names for a study app.');
console.log(reply.content);
```

Structured output with `withStructuredOutput` and zod:

```ts
import { z } from 'zod';

const Quiz = z.object({
  question: z.string().describe('One multiple-choice question'),
  options: z.array(z.string()).describe('Exactly four options'),
  answer_index: z.number().int().describe('Index of the correct option, 0-3'),
});

const quizLlm = llm.withStructuredOutput(Quiz, { name: 'quiz', method: 'jsonSchema', strict: true });
const quiz = await quizLlm.invoke('Write a quiz question about the water cycle.');
console.log(quiz.question, quiz.options[quiz.answer_index]);
```

Tools with `bindTools`:

```ts
import { tool } from '@langchain/core/tools';
import { HumanMessage, ToolMessage } from '@langchain/core/messages';
import { z } from 'zod';

const getWeather = tool(async ({ city }) => `It is 24 C and sunny in ${city}.`, {
  name: 'get_weather',
  description: 'Get the current weather for a city.',
  schema: z.object({ city: z.string() }),
});

const withTools = llm.bindTools([getWeather]);
const messages = [new HumanMessage("What's the weather in Pune?")];
const aiMsg = await withTools.invoke(messages);
messages.push(aiMsg);
for (const call of aiMsg.tool_calls ?? []) {
  messages.push(new ToolMessage({ content: await getWeather.invoke(call.args), tool_call_id: call.id }));
}
console.log((await withTools.invoke(messages)).content);
```

## LiteLLM

Use LiteLLM's OpenAI provider and prefix the alias with `openai/` so LiteLLM speaks the OpenAI protocol. The gateway receives the part after the prefix.

```sh
pip install litellm
```

```python
import os
import litellm

response = litellm.completion(
    model="openai/balanced",
    api_base=os.environ["SLUICE_BASE_URL"],
    api_key=os.environ["SLUICE_KEY"],
    messages=[{"role": "user", "content": "Hello from LiteLLM"}],
)
print(response.choices[0].message.content)

stream = litellm.completion(
    model="openai/fast",
    api_base=os.environ["SLUICE_BASE_URL"],
    api_key=os.environ["SLUICE_KEY"],
    messages=[{"role": "user", "content": "Count from one to five."}],
    stream=True,
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="", flush=True)

vectors = litellm.embedding(
    model="openai/embed",
    api_base=os.environ["SLUICE_BASE_URL"],
    api_key=os.environ["SLUICE_KEY"],
    input=["first text", "second text"],
)
print(len(vectors.data[0]["embedding"]))
```

`tools=`, `response_format=` (including a Pydantic model) and `litellm.responses(...)` pass through unchanged. If you run a LiteLLM proxy, register the gateway as an OpenAI-compatible model:

```yaml
model_list:
  - model_name: balanced
    litellm_params:
      model: openai/balanced
      api_base: {{SLUICE_BASE_URL}}
      api_key: os.environ/SLUICE_KEY
```

## cURL

```sh
curl "$SLUICE_BASE_URL/chat/completions" \
  -H "Authorization: Bearer $SLUICE_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "fast",
    "stream": true,
    "stream_options": {"include_usage": true},
    "messages": [{"role": "user", "content": "Write a haiku about the monsoon."}]
  }'

curl "$SLUICE_BASE_URL/models" -H "Authorization: Bearer $SLUICE_KEY"
```

## Streaming

Set `stream: true`. The gateway sends standard Chat Completions chunks over server-sent events, ending with `data: [DONE]`. Add `stream_options: {"include_usage": true}` to get a final chunk with `choices: []` and the token usage. While the model is thinking, the gateway sends `: ping` comments every 15 seconds so proxies keep the connection open; SDKs ignore them.

```python
stream = client.chat.completions.create(
    model="balanced",
    messages=[{"role": "user", "content": "Tell me a short story."}],
    stream=True,
    stream_options={"include_usage": True},
)
for chunk in stream:
    if chunk.choices and chunk.choices[0].delta.content:
        print(chunk.choices[0].delta.content, end="", flush=True)
    if chunk.usage:
        print("\ntokens:", chunk.usage.total_tokens)
```

```ts
const stream = await client.chat.completions.create({
  model: 'balanced',
  messages: [{ role: 'user', content: 'Tell me a short story.' }],
  stream: true,
  stream_options: { include_usage: true },
});
for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta?.content ?? '');
}
```

Failover only happens before the first token. If an upstream fails mid-stream, the stream ends with an `error` event and no `[DONE]`; retry the request.

## Tool calling

Send OpenAI `tools` (type `function`, at most 128, unique names). The model replies with `tool_calls` and `finish_reason: "tool_calls"`; your code runs the tools and sends the results back as `tool` messages. Parallel tool calls are on by default; set `parallel_tool_calls: false` to get at most one per turn.

```python
import json

tools = [{
    "type": "function",
    "function": {
        "name": "get_weather",
        "description": "Get the current weather for a city.",
        "parameters": {
            "type": "object",
            "properties": {"city": {"type": "string"}},
            "required": ["city"],
            "additionalProperties": False,
        },
        "strict": True,
    },
}]
messages = [{"role": "user", "content": "Weather in Pune and Delhi?"}]

first = client.chat.completions.create(model="balanced", messages=messages, tools=tools)
msg = first.choices[0].message
messages.append(msg)
for call in msg.tool_calls or []:
    args = json.loads(call.function.arguments)
    messages.append({"role": "tool", "tool_call_id": call.id, "content": f"24 C and sunny in {args['city']}"})

final = client.chat.completions.create(model="balanced", messages=messages, tools=tools)
print(final.choices[0].message.content)
```

Notes:

- `tool_choice` accepts `auto`, `none`, `required` and `{"type": "function", "function": {"name": "..."}}`. On `best` and `balanced`, Claude does not support forced tool choice, so the gateway turns `required` or a named tool into a firm instruction. The model almost always complies, but check that a tool call came back. `fast` honours forcing exactly.
- `strict: true` constrains arguments to your schema. Up to 20 strict tools per request are enforced; beyond that, strict is relaxed on the rest.
- Only function tools are supported. Built-in tools such as web search, file search or code interpreter return `400 unsupported_parameter`.
- Streaming tool calls arrive as standard `delta.tool_calls` fragments.

## Structured output

Use `response_format` with a JSON schema. Both providers enforce the schema, so the reply parses.

```python
from pydantic import BaseModel

class Summary(BaseModel):
    title: str
    bullet_points: list[str]
    sentiment: str

result = client.chat.completions.parse(
    model="balanced",
    messages=[{"role": "user", "content": "Summarise: the new library opens Monday with 2,000 books."}],
    response_format=Summary,
)
print(result.choices[0].message.parsed)
```

```ts
import { zodResponseFormat } from 'openai/helpers/zod';
import { z } from 'zod';

const Summary = z.object({ title: z.string(), bullet_points: z.array(z.string()), sentiment: z.string() });
const result = await client.chat.completions.parse({
  model: 'balanced',
  messages: [{ role: 'user', content: 'Summarise: the new library opens Monday with 2,000 books.' }],
  response_format: zodResponseFormat(Summary, 'summary'),
});
console.log(result.choices[0].message.parsed);
```

Raw JSON form: `"response_format": {"type": "json_schema", "json_schema": {"name": "summary", "strict": true, "schema": {...}}}`.

Schema tips, so it works on every target:

- Every object should set `additionalProperties: false` and list all properties in `required`. Express optional fields as `"type": ["string", "null"]`.
- Numeric and length bounds (`minimum`, `maxLength`, `maxItems` and the like) are passed to Claude as guidance in the description rather than enforced. Validate them in your code.
- Use `anyOf` rather than `oneOf`. Local `$ref`/`$defs` are fine; recursive schemas are not.
- If the model refuses, the refusal comes back as OpenAI shapes it: `message.refusal` (`delta.refusal` when streaming) with `content: null`, so the SDKs' `parse()` helpers expose it. A Claude safety stop ends with `finish_reason` `content_filter`, and its content may not match the schema. If it hits `max_tokens`, `finish_reason` is `length` and the JSON may be cut off.

`{"type": "json_object"}` also works: the reply is a single JSON object, but no schema is enforced.

## Images

Send images as `image_url` content parts, either an `https://` URL or a base64 data URL. Formats: JPEG, PNG, GIF and WebP.

```python
import base64

with open("diagram.png", "rb") as f:
    data_url = "data:image/png;base64," + base64.b64encode(f.read()).decode()

reply = client.chat.completions.create(
    model="balanced",
    messages=[{
        "role": "user",
        "content": [
            {"type": "text", "text": "What does this diagram show?"},
            {"type": "image_url", "image_url": {"url": data_url}},
            {"type": "image_url", "image_url": {"url": "https://example.com/photo.jpg"}},
        ],
    }],
)
print(reply.choices[0].message.content)
```

```ts
import { readFile } from 'node:fs/promises';

const dataUrl = `data:image/png;base64,${(await readFile('diagram.png')).toString('base64')}`;
const reply = await client.chat.completions.create({
  model: 'balanced',
  messages: [{
    role: 'user',
    content: [
      { type: 'text', text: 'What does this diagram show?' },
      { type: 'image_url', image_url: { url: dataUrl } },
    ],
  }],
});
```

Limits: 10 MiB per image, 40 MiB of images per request, at most 100 images. Image URLs must be public HTTPS; the gateway fetches them itself (up to 3 redirects, 15 s timeout) and refuses private or internal addresses. The file type must match its contents. `detail` is accepted and ignored. The gateway only reads images; it does not generate them.

## Responses API

`POST /v1/responses` supports the stateless part of the Responses API: `input` as a string or a list of items, `instructions`, `tools`, `tool_choice`, `text.format` for structured output, `reasoning.effort`, `max_output_tokens` and `stream`.

```python
response = client.responses.create(
    model="balanced",
    instructions="Answer in one sentence.",
    input="Why is the sky blue?",
)
print(response.output_text)

stream = client.responses.create(model="fast", input="Name three rivers in India.", stream=True)
for event in stream:
    if event.type == "response.output_text.delta":
        print(event.delta, end="", flush=True)
```

```ts
const response = await client.responses.create({
  model: 'balanced',
  input: [
    { role: 'user', content: [
      { type: 'input_text', text: 'Describe this image.' },
      { type: 'input_image', image_url: 'https://example.com/photo.jpg' },
    ] },
  ],
});
console.log(response.output_text);
```

The gateway keeps no conversation state. To continue a conversation, send the full history again in `input` (include earlier `function_call` and `function_call_output` items for tool loops). `previous_response_id`, `conversation`, `background: true` and `store: true` return `400 unsupported_parameter`.

## Embeddings

```python
result = client.embeddings.create(model="embed", input=["first text", "second text"])
print(len(result.data), len(result.data[0].embedding))
```

```ts
const result = await client.embeddings.create({ model: 'embed', input: ['first text', 'second text'] });
console.log(result.data[0].embedding.length);
```

```python
from langchain_openai import OpenAIEmbeddings

embeddings = OpenAIEmbeddings(
    model="embed",
    base_url=os.environ["SLUICE_BASE_URL"],
    api_key=os.environ["SLUICE_KEY"],
    check_embedding_ctx_length=False,
)
vector = embeddings.embed_query("hello world")
```

`dimensions` and `encoding_format` pass through to OpenAI. Set `check_embedding_ctx_length=False` in LangChain so it sends text rather than token ids. Chat aliases can't be used for embeddings, and embedding aliases can't be used for chat (`400 invalid_model`).

## Attributing requests to users

Usage, cost and budgets are tracked per app, per key and per app user.

- A **user key** is bound to one person, so every request is attributed to them.
- With an **app service key**, send the person's registered external ID in the standard `user` field (`user="student_42"` in Python, `user: 'student_42'` in JS, `safety_identifier` on Responses) to attribute that request. Ask an admin to register the user first.

Raw emails or names are never sent upstream; the gateway forwards a one-way hash.

## Errors

Errors use the OpenAI shape, so SDK exceptions work as usual:

```json
{"error": {"message": "Monthly budget for this key is exhausted.", "type": "rate_limit_error", "param": null, "code": "budget_exceeded"}}
```

| Status | `code` | Meaning and what to do |
|---|---|---|
| 400 | `invalid_request_error`, `unsupported_parameter`, `invalid_model` | Fix the request. `param` names the field |
| 401 | `invalid_api_key` | Missing, wrong or revoked key |
| 401 | `key_expired` | The key is past its expiry date; ask an admin to extend it or issue a new one |
| 403 | `model_not_allowed` | The alias is not in your app's or key's allowlist |
| 403 | `cors_not_allowed` | Called from a browser; call from your backend |
| 404 | `model_not_found` | Unknown alias. Check `GET /v1/models` |
| 413 | | Body over 64 MiB, or too much image data |
| 429 | `rate_limit_exceeded` | Your key or app RPM limit. Wait for `Retry-After` |
| 429 | `budget_exceeded` | Monthly budget for the key, user or app is spent. Resets on the 1st (UTC) or when an admin raises it |
| 429 | `gateway_busy` | The gateway is at capacity (concurrent requests or request data in flight). Retry with backoff |
| 429 | `upstream_rate_limited` | Every upstream is rate limited right now. Honour `Retry-After` |
| 503 | `no_upstream_available` | No healthy upstream account. Retry later |
| 4xx | `upstream_*` | The provider rejected the request (for example, context too long). The message comes from the provider |

Retries: the gateway already fails over between providers and accounts before it answers, so keep client retries low (`max_retries=2`) and retry only 429, 5xx and network errors.

## Limits and budgets

- **Request**: 1 to 2048 messages, at most 128 tools, `n` must be 1, body at most 64 MiB.
- **Timeouts**: a request may run for up to 10 minutes. Set your client timeout to at least 300 s for long generations.
- **Output length**: if you omit `max_tokens`, Claude targets default to a generous maximum (32K tokens on `best`/`balanced`, 16K on `fast`). Set `max_completion_tokens` to control cost.
- **Reasoning**: `reasoning_effort` (`low`, `medium`, `high`, and `xhigh`/`max` on Claude) is supported. Reasoning text is never returned, but its tokens are billed and reported in `completion_tokens_details.reasoning_tokens`.
- **Budgets and RPM**: admins can set a monthly USD budget on an app, a user and a key, and a requests-per-minute limit on an app and a key. The strictest one applies.
- **Conversations** must end with a user or tool message. If the last message is from the assistant (a "prefill"), the gateway adds a short "Continue." user turn, because current Claude models reject prefill.

## Accepted but ignored parameters

These are accepted so existing code keeps working, but have no effect. They are listed in the `x-gateway-dropped-params` response header when present:

`temperature`, `top_p`, `top_k`, `seed`, `presence_penalty`, `frequency_penalty`, `logit_bias`, `logprobs`, `top_logprobs`, `metadata`, `service_tier`, `store`, `verbosity`, `prediction`, and `modalities: ["text"]`.

On Claude targets, `stop` accepts up to 4 non-blank sequences; on OpenAI targets `stop` is ignored. Prompt caching is automatic on every model, with nothing to send:

- **Claude targets**: the gateway turns on Anthropic's automatic caching on every request, so tools, the system prompt and earlier turns are cached and reused for 5 minutes after each use. Prompts shorter than the model's minimum (about 1,024–4,096 tokens) are not cached.
- **OpenAI targets**: OpenAI caches prompts of 1,024+ tokens itself. The gateway sends a `prompt_cache_key` per API key so requests from one key land on the same cache. Send your own `prompt_cache_key` (on Chat Completions or Responses) to group requests differently, for example one per tenant. It is hashed and scoped to your app before it is sent.

To get the most out of it, keep the start of the prompt identical between requests: tools and the system prompt first, then the conversation, and anything that changes (timestamps, user data) at the end. Cached tokens are reported in `prompt_tokens_details.cached_tokens` and cache writes in `prompt_tokens_details.cache_write_tokens`, and are billed at the provider's cached rates (on Claude a cached read costs about a tenth of normal input and a cache write about 1.25×).
