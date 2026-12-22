<img src="web/icon.svg" width="64" height="64" alt="">

# Sluice

**A small LLM gateway that spends your free credits first.** Put it in front of a pool of Claude API accounts: it drains the credit balances in the order you choose, fails over between accounts on its own, and reaches for a paid provider only when every credit is gone. Your apps keep one OpenAI-compatible base URL and one key.

```
   your apps ──► Sluice ──►  1. Claude account with promo credits      ┐
  (OpenAI SDK,   one URL,    2. Claude account with startup credits    │ spent first, in
   LangChain,    one key     3. Claude account with partner credits    ┘ priority order
   plain HTTP)               4. Claude pay-as-you-go key                 then cash
                             5. OpenAI                                    last resort
```

![Sluice overview: credit left across the account pool, spend, requests, and the failover pool with one account exhausted, one cooling down and the next one serving](docs/dashboard.png)

One static Go binary, one SQLite file, about 23 MiB of memory. No Postgres, no Redis, no Python.

---

## The problem

LLM API bills grow fast. At the same time most teams are sitting on credit they never spend:

- **Credits are scattered.** A promotional balance on one Anthropic account, startup-programme credits on another, cloud-partner credits on a third. Each lives behind a different API key.
- **Nobody coordinates them.** Every app hard-codes one key, usually the one with a card on it. The credit accounts are remembered only when someone has time to switch keys by hand.
- **Credits expire.** A balance that is not used by its end date is simply gone, while the same month's usage was paid for in cash at list price.
- **Switching by hand breaks things.** When a credit balance runs out mid-day, requests start failing until someone rotates a key in every service.
- **Nobody can see who spends what.** One shared key means no per-app or per-person numbers, no limits, and no way to say no.

## The idea

One small gateway in front of all of it.

1. **Pool the accounts.** Add each Claude API key as an *upstream account* with a priority. Lower numbers are used first, so the balance that expires soonest goes first and the pay-as-you-go key goes last.
2. **Spend credit first.** Every request goes to the first account in line that can serve it. An account whose credit is gone is marked *exhausted* and skipped; the next one takes over on the same request.
3. **Fail over, do not fail.** A rate limit, an outage or a slow first byte moves the request to another account. Clients see one successful response.
4. **Keep the prompt cache.** A provider's prompt cache lives in one account and cannot be moved, so a conversation stays on the account that cached it instead of bouncing around the pool. See [Prompt caching across accounts](#prompt-caching-across-accounts).
5. **Paid provider last.** OpenAI is tried only when no Claude account can serve any more: every one is exhausted, disabled, over its budget or lacks the model. A rate limit or outage on Claude is never a reason to spend money elsewhere.
6. **Govern it.** Each app, person and key has its own budget, rate limit and model list; people ask for access and an admin approves; everything is logged.

The credits are ones you already hold. Sluice does not create credit and is not a way around a provider's terms: it makes sure the balances you legitimately have are used, in the right order, before they expire. Check that your credit programmes allow the use you have in mind.

### What is wired in, and what is pluggable

Honest scope, so nothing surprises you:

- **Wired in today:** Anthropic (the Claude Messages API) as the pooled, credit-first provider, and OpenAI (the Responses and Embeddings APIs) as the fallback and for embeddings.
- **OpenAI is only the fallback I wired in.** Nothing about the design is specific to it. A provider is a two-method Go interface (`core.Provider`: `Name` and `Open`, which returns a stream of provider-neutral events); the router, budgets, usage, pricing and portal work on that interface. Adding another provider means writing that adapter and registering its name. It is a code change, not a config switch.
- **Not included:** adapters for Google Gemini, Bedrock, Vertex or other providers, so credits held there cannot be pooled yet.
- **Credit tracking** understands Anthropic and OpenAI balances (see [Credit left](#credit-left)).

## What it saves

Sluice saves exactly as much as the credit it gets spent. A worked example, using Anthropic's public list prices (per million tokens: Claude Sonnet 5.5 $2 in / $10 out, Claude Opus 5.5 $4 / $20, Claude Haiku 5.5 $0.10 / $0.50; prompt-cache discounts ignored to keep the sum simple):

| A month of traffic | Tokens in / out | At list price |
|---|---|---|
| Claude Sonnet 5.5 | 400M / 40M | $800 + $400 = **$1,200** |
| Claude Opus 5.5 | 50M / 8M | $200 + $160 = **$360** |
| Claude Haiku 5.5 | 300M / 60M | $30 + $30 = **$60** |
| | | **$1,620 a month** |

Suppose the team holds three credit balances on three accounts:

| Account | Credit | Priority in Sluice |
|---|---|---|
| Promotional credit, expires in 60 days | $1,000 | 10 |
| Cloud-partner credit | $5,000 | 20 |
| Startup-programme credit, valid 12 months | $25,000 | 30 |
| Pay-as-you-go key | none | 100 |

- **Without coordination**, the apps call the pay-as-you-go key: $1,620 a month in cash, $19,440 a year, while $31,000 of credit sits unused and the first $1,000 expires after two months.
- **With Sluice**, month one is paid by the promotional credit ($1,000) and the partner credit ($620). The partner credit lasts into month four, then the startup credit takes over, with no key rotation and no failed request at any switch. The whole year, $19,440 at list price, is paid from credit: **$0 in cash**.

Several accounts with a few thousand dollars each add up quickly; that is the entire trick. The numbers above are an illustration, not a measurement.

## Prompt caching across accounts

Pooling accounts has one catch, and in a gateway like this it is the biggest cost risk.

**The problem.** Providers discount the part of a prompt they have already seen. On Anthropic's public price list a cache read costs 0.1x the normal input price or less, and a cache write costs 1.25x. Chats and agent loops resend their whole history on every turn, so nearly all of their input is cache reads. But a prompt cache belongs to one account (Anthropic isolates it per organization and workspace). It cannot be copied or moved to another account. In a pool that means:

- **Every switch throws the cache away.** A request that lands on a different account writes the whole history to a cold cache at 1.25x instead of reading it at 0.1x. That is 12.5 times the price for that turn's input, or more.
- **Priority routing pays twice.** When the better-priority account recovers from a rate limit, routing by priority alone sends the conversation straight back, to a cache that does not have the turns served elsewhere. That is a second cold write.
- **A pool spreads the shared prefix.** Conversations with the same system prompt and tools land on several accounts, and each account writes that prefix for itself.
- **Automatic caching does not share a prefix.** It writes only at the end of each request, so every new conversation writes the tools and system prompt again instead of reading them.

As arithmetic from those multipliers: with 100,000 tokens of history, a turn on the warm account bills the history as about 10,000 input tokens. The same turn on a cold account bills it as 125,000.

**What Sluice does.** The cache cannot move, so routing follows the cache.

1. **A conversation stays where its cache is.** Sluice fingerprints each conversation (app, tools, system prompt and first turn) and remembers which account served it last, for 5 minutes, refreshed by every request. That is the lifetime of the provider's cache. While it is warm, the conversation goes back to that account, even when a better-priority account is healthy again. The next conversation follows priority as usual.
2. **The shared prefix stays together.** Requests with the same system prompt and tools go to the same account among accounts of equal priority, so the prefix is written once, not once per account.
3. **The prefix gets its own cache breakpoint.** On top of automatic caching, Sluice marks the end of the client's system prompt as a breakpoint, which also covers the tools before it. A new conversation reads them from the cache and writes only its own turns.

**Limits.**

- A switch that has to happen (the account is exhausted, over its budget, rate limited or disabled) still costs one cache write on the new account. Nothing can avoid that. Sluice avoids the second write, on the way back.
- Staying put is a trade: a running conversation keeps spending on the account it failed over to until it ends or goes quiet for 5 minutes. Health still wins. A conversation is never kept on an account that is exhausted, disabled, cooling down or over its budget, and it is never kept on the paid fallback once a Claude account can serve.
- The memory of which account is warm is held in the process. After a restart the next request follows priority.
- Prompts shorter than the model's minimum cacheable length are not cached by the provider at all.
- This is covered by tests against a fake upstream. The saving on a real bill depends on your traffic and has not been measured here.

## Small on purpose

Sluice implements the features this job needs and nothing else. I measured its resident memory against a [LiteLLM](https://github.com/BerriAI/litellm) proxy doing the same work.

| | Sluice | LiteLLM proxy |
|---|---|---|
| Memory when idle (peak RSS) | **23 MiB** | 449 MiB |
| Memory under load (peak RSS, 2,000 requests, 20 at a time) | **38 MiB** | 522 MiB |
| Same, streaming responses | **38 MiB** | 527 MiB |
| Cold start to first healthy response | 17 ms | 3.4 s |
| On disk | 23 MiB binary | 813 MB virtualenv (145 packages) |
| Storage it needs for keys, budgets and usage | SQLite file (built in) | Postgres (not running in this test) |

**Method.** Both proxies ran on the same machine against the same local fake of the Anthropic Messages API (`go run ./cmd/fakeupstream`), one at a time, each from a fresh process. The same Go load generator sent OpenAI-style `POST /v1/chat/completions` requests for one model: 2,000 requests at concurrency 20, non-streaming and then streaming, three runs per scenario, medians reported. Every run finished with 0 errors and the fake received exactly the requests sent. Memory is the kernel's peak resident set size for the process (`/usr/bin/time -l`), cross-checked with `ps` samples every 0.5 s. Sluice ran with everything on: SQLite, key authentication, budgets, rate limits and usage recording. LiteLLM 1.114.2 (Python 3.12, one worker) ran in its lightest mode: a config file and a master key, with no database, so its virtual keys, budgets and spend tracking were off; turning them on needs Postgres and more memory.

**Caveats.** Apple M5 Max, macOS 27.2; resident memory on macOS is not identical to Linux, so treat the figures as indicative. In a longer run of 20,000 requests Sluice peaked at 49 MiB and LiteLLM stayed at 522 MiB. The fake upstream answers instantly, so this compares memory, not throughput or latency against a real provider. LiteLLM does far more than Sluice (a hundred providers, caching back ends, guardrails); if you need that breadth, use it. The scripts are in [`bench/`](bench/): build the binaries, create the virtualenv, then run `run-sluice.sh` and `run-litellm.sh`.

The systemd unit in [`deploy/setup.sh`](deploy/setup.sh) caps the service at `MemoryMax=256M`, so it shares the smallest VM with other things.

## Governance

Handing out one shared API key is how bills get out of hand. Sluice treats access as something you grant, limit and can account for.

| | |
|---|---|
| **Apps, people and keys** | Every key belongs to an app and, optionally, to a person. Keys are shown once, stored only as a hash, can expire, and can be revoked at any time. |
| **Budgets at three levels** | A monthly budget (USD, calendar month UTC) per app, per person and per key. A request over any of them gets `429 budget_exceeded` naming the budget that was hit. Upstream accounts can have a monthly budget too; an account at its budget is skipped. |
| **Rate limits** | Requests per minute per key and per app, answered with `429 rate_limit_exceeded` and `Retry-After`. |
| **Model allowlists** | An app or a single key can be limited to some aliases, for example only the cheap tier. |
| **Access requests** | A member asks for a key on a shared app, or for a new app, with a reason. An admin approves with an expiry, budget, rate limit and model list, or rejects with a note. The requester reads the key on their own Requests page. Approvals can also be done from Telegram, and the key can be emailed. |
| **Roles** | **Owner** (superadmin): upstream accounts, models, prices, sign-in settings and who may use the portal. **Admin**: day-to-day access (requests, apps, people, keys) and read everything. **Member**: read-only, their own keys and usage, and file requests. |
| **Audit log** | Append-only record of every change, sign-in, refused sign-in and approval: who, what, when, from where, and what changed. Keys, passwords and tokens are never written to it. |
| **Usage drill-down and export** | Every request is recorded with app, person, key, alias, upstream model, account, tokens, cost, latency and attempts (never the prompt or the response). Drill from app to person to a single request, by day and by hour, and export any view as CSV for chargeback. |

![Access requests: two pending requests with Approve and Reject, and the history with who decided, the note and the issued key's expiry](docs/requests.png)

![Apps with their default model, monthly budget, requests-per-minute limit and spend](docs/budgets.png)

![Approving a request: choose the app, key name, expiry, monthly budget, rate limit and allowed models](docs/approve-request.png)

## Screenshots

All screenshots show invented demo data from [`test/demo/seed`](test/demo/seed/main.go), served by the real binary. `npm run shots` regenerates them.

**Upstream accounts and failover.** One credit balance is used up, the next account is cooling down after a rate limit, and the third is serving.

![Upstream accounts: priority order, status (exhausted, cooldown, healthy), month spend, credit left and last error per account](docs/accounts.png)

**Usage drill-down.** Filtered to one app, broken down by person.

![Usage for one app: spend, requests, tokens, success rate, a daily activity chart and a per-person breakdown with cost](docs/usage-drilldown.png)

**Audit log.**

![Audit log: who did what and when, filterable by action and person](docs/audit.png)

**Model aliases.** Clients ask for `best`, `balanced` or `fast`; each alias is an ordered list of upstream models.

![Models page: aliases with their ordered targets, and the price table](docs/models.png)

**Dark theme and sign-in.**

<p>
<img src="docs/dashboard-dark.png" width="49%" alt="Overview in the dark theme">
<img src="docs/sign-in.png" width="49%" alt="Sign-in screen with email and password">
</p>

## Quick start

Download the binary for your platform from [Releases](https://github.com/BhavsarDheeraj/sluice/releases) (Linux and macOS, amd64 and arm64) and run it:

```sh
tar xzf sluice_*.tar.gz && cd sluice_*/
./sluice                       # listens on 127.0.0.1:8787, data in ./data
```

Or build from source with Go 1.27:

```sh
git clone https://github.com/BhavsarDheeraj/sluice && cd sluice
go run ./cmd/sluice
```

1. Open `http://127.0.0.1:8787/platform` and create the owner account (email and a password of 10+ characters). The first visitor becomes the owner, so do this before exposing the gateway.
2. **Upstream accounts → Add account**: paste a Claude API key, give it a priority, and optionally enter its current credit. Repeat for every account; add an OpenAI key if you want the fallback and embeddings.
3. **Apps → Create app**, then **API keys → Create key**. Copy the `gw_…` key.
4. Call it like the OpenAI API:

```sh
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer gw_..." -H 'content-type: application/json' \
  -d '{"model":"balanced","messages":[{"role":"user","content":"Hello"}]}'
```

```python
from openai import OpenAI
client = OpenAI(base_url="http://127.0.0.1:8787/v1", api_key="gw_...")
print(client.chat.completions.create(model="balanced", messages=[{"role": "user", "content": "Hi"}]).choices[0].message.content)
```

Upstream keys can also come from the environment (`SLUICE_ANTHROPIC_API_KEYS`, `SLUICE_OPENAI_API_KEYS`, comma-separated). The guide for people who call the gateway (SDK examples, tools, structured output, streaming, images, errors) is [web/docs.md](web/docs.md), which the portal also serves under **Docs**. Runnable samples are in [examples/](examples/).

### Try it with demo data

No accounts needed, and nothing leaves your machine: the demo accounts point at the local fake upstream.

```sh
go run ./cmd/fakeupstream &                               # fake Anthropic and OpenAI APIs on :8790
go run ./test/demo/seed -data ./demo-data                 # an invented month of apps, people and traffic
SLUICE_DATA_DIR=./demo-data SLUICE_CREDIT_SYNC_INTERVAL=0 go run ./cmd/sluice
```

Sign in at `http://127.0.0.1:8787/platform` as `owner@demo.example` with the password `sluice-demo-pass`.

## What clients get

- `POST /v1/chat/completions`, `POST /v1/responses` (stateless), `POST /v1/embeddings`, `GET /v1/models`, `GET /health`.
- Streaming, tool calling, structured output (JSON schema), image input and web search work on every chat alias, translated between the OpenAI wire format and each provider.
- The OpenAI SDKs, LangChain (Python and JS) and anything else with a configurable base URL work unchanged.
- Prompt caching is switched on automatically, and routing keeps each conversation on the account that holds its cache. See [Prompt caching across accounts](#prompt-caching-across-accounts).

## Model aliases

Clients send an alias as `model`. `default` (or an empty model) uses the app's default alias. Each alias has an ordered target list, and the first target is preferred.

| Alias | Targets, in order | Kind |
|---|---|---|
| `best` | anthropic `claude-opus-5-5`, openai `gpt-6.2-sol` | chat |
| `balanced` | anthropic `claude-sonnet-5-5`, openai `gpt-6.1-terra` | chat |
| `fast` | anthropic `claude-haiku-5-5`, openai `gpt-6-luna` | chat |
| `embed` | openai `text-embedding-3-small` | embedding |
| `embed-large` | openai `text-embedding-3-large` | embedding |

The aliases and the price table are seeded on first boot and can be edited under **Models**. The alias editor lists the models your accounts' keys can actually call (fetched from each provider's `/v1/models`, cached 10 minutes), each with its price. Providers do not publish prices through their APIs, so a model without a price-table row shows **Set price** and costs 0 until you add one. An app or a key can restrict its allowed models. Direct references such as `anthropic/<model>` work only when the allowed list contains that exact reference or `<provider>/*`. An unknown model returns `404 model_not_found`, and a disallowed one `403 model_not_allowed`.

## Upstream accounts and failover

An upstream account is one Anthropic or OpenAI API key, stored encrypted (AES-256-GCM). Accounts come from two places:

- **Portal-managed**, added under **Upstream accounts**, each with its own name, base URL, priority, monthly budget and a Test button.
- **Env-managed** (`SLUICE_ANTHROPIC_API_KEYS` / `SLUICE_OPENAI_API_KEYS`), synced on boot as `env_anthropic_<n>` / `env_openai_<n>` with priority 100. A key removed from the environment disables its row. Everything except the key and base URL can be edited in the portal.

For each request the router walks the alias targets in order. For each target it picks an account of that provider: lowest priority number first, then the most remaining tokens (from rate-limit headers), then the least recently used. It skips accounts that are disabled, cooling down, exhausted or at their monthly budget.

| Upstream failure | What happens |
|---|---|
| Client error (400 and similar) | Returned to the client, no failover |
| Rate limit (429) | Cooldown for `Retry-After` (default 30 s, at most 10 min); the next account of the same provider is tried |
| Credit or spend cap used up | Account marked `exhausted` (until the 1st of next month UTC for spend caps, else 1 h, then re-checked); its tracked credit drops to 0 |
| Invalid key or permission | Account marked `disabled` |
| 5xx, 529, network error, first-byte timeout | Cooldown with backoff (5 s doubling, at most 2 min); the next account is tried |
| Model not available on the account | That model is skipped on the account for 10 min |

**Claude first, always.** An alias must list its Anthropic targets before its OpenAI ones (the portal rejects anything else), and the router moves to an OpenAI target only when no Anthropic account can serve any more. A rate limit, outage or failed attempt on an Anthropic account does not count: the request is retried on another Anthropic account or returns `429`/`503`, and OpenAI is not called.

Failover stops after `SLUICE_MAX_ATTEMPTS` or when candidates run out. If every failure was a rate limit, the client gets `429 upstream_rate_limited` with `Retry-After`; otherwise `503 no_upstream_available`. When every account is cooling down, the one whose cooldown ends first is still tried. Once a response has started streaming, errors are not retried. **Reset** in the portal clears an exhausted or disabled status.

### Credit left

The portal shows what is left on each account and badges where the figure comes from:

- **gateway estimate**: you entered the balance once; Sluice subtracts the cost it tracked on that account since. Spend made outside the gateway is not seen.
- **provider spend**: you entered the balance and gave the account a provider **Admin key**. Sluice reads the organization's daily cost report and subtracts the real spend, including spend made elsewhere.
- **from provider**: OpenAI's credit-grants summary answered for the account's key, and its balance is used as is.
- **billing session**: the balance the provider's web console shows, including grants and their expiry dates, read with a session you copied from your own browser (below).

Billing reads never change an account's health. When a provider refuses a request because the credit is gone, the account is marked exhausted, traffic fails over, and its credit drops to 0.

### Billing sessions

No browser runs on the server: the binary reads the provider's billing endpoints over plain HTTPS with a session copied from your browser.

1. In your normal browser, sign in and open billing. **Anthropic**: `platform.claude.com` → Settings → Billing for the right organization. **OpenAI**: `platform.openai.com` → Settings → Billing.
2. DevTools → Network → reload. **Anthropic**: right-click the billing document request. **OpenAI**: right-click any `api.openai.com` request under `/dashboard/`, for example `credit_grants`. Choose **Copy → Copy as cURL (bash)**.
3. **Upstream accounts → Import billing session**: enter the organization ID and paste the request.

The text is parsed, never run: only a GET to the provider's billing origin is accepted, and only its cookies (Anthropic) or session token (OpenAI) plus the user agent are kept. Sluice reads the balance first and stores the session (encrypted like the API keys) only if that read succeeds for the same organization. The session lasts until the provider ends it; the account then shows **Reconnect needed** and keeps the last good balance. These console endpoints are not a public API contract: if a provider changes them, imports fail rather than report a wrong balance, and the other three credit sources keep working.

The same import works from a shell on the server, with the copied request on stdin: `sluice billing-import -account <id> -org <organization-id> < request.txt`.

## Signing in

- **Email and password always work.** The first visit creates the owner. The owner adds each person under **Portal access** with an email, a role and a starting password, and can reset anyone's password. Everyone can change their own. Passwords are 10 to 256 characters, stored as PBKDF2-HMAC-SHA256 hashes (600,000 iterations). Five wrong passwords lock that email for 15 minutes.
- **Single sign-on is optional**, set by the owner under **Settings → Single sign-on**: issuer URL, client ID, client secret (stored encrypted, never shown again) and the button label. It works with any OpenID Connect provider. Register `<SLUICE_PUBLIC_URL>/admin/auth/callback` as the redirect URI.
- **Who may use single sign-on:** people already on the Portal access page, plus, if you list email domains there, anyone with a verified address on one of those domains, who joins as a read-only member. Use a provider that verifies email addresses. The first single sign-on binds that identity to the account; a later sign-in with the same email but a different identity is refused.

| Provider | Issuer URL |
|---|---|
| Google | `https://accounts.google.com` |
| Microsoft Entra ID | `https://login.microsoftonline.com/<tenant-id>/v2.0` |
| Okta | `https://<your-org>.okta.com` |
| Keycloak | `https://<host>/realms/<realm>` |

Locked out? From a shell on the server, `sluice passwd -email <email>` reads a new password from stdin; add `-superadmin` to make that person the owner.

## Optional integrations

Both are off until you configure them, and neither has a default.

**Telegram approvals.** The owner creates a bot with [@BotFather](https://t.me/BotFather) and pastes its token under **Settings → Telegram approvals** (stored encrypted). Each admin links their own private chat with a one-time code. Every new access request then arrives with **Approve**, **Customize** (expiry, models, budget, rate limit) and **Reject** buttons. The key goes only to the admin who approved, as a tap-to-reveal message the bot deletes after 30 minutes. Sluice long-polls Telegram, so no public webhook is needed. Every button press is checked against the person's current role, and decisions made in Telegram are in the audit log.

**Approval emails.** With `SLUICE_EMAIL_FROM` and one transport set, an approved request's key is emailed to the requester, copying the owner and the admin who approved. Sending happens in the background with retries and never delays the approval; every outcome is in the audit log. The email carries the full key, so it is as secret as those inboxes.

| Transport | Setting |
|---|---|
| Any SMTP server | `SLUICE_SMTP_URL=smtp://user:password@host:587` (STARTTLS required) or `smtps://user:password@host:465` (TLS from the start). Plain SMTP is accepted only for a relay on localhost. |
| Azure Communication Services Email | `SLUICE_ACS_CONNECTION_STRING=endpoint=https://….communication.azure.com/;accesskey=…` |

Admins can also turn on browser notifications for new requests under **Settings**.

## Configuration

All configuration comes from environment variables; see [.env.example](.env.example).

| Variable | Default | Notes |
|---|---|---|
| `SLUICE_PORT`, `SLUICE_HOST` | `8787`, `127.0.0.1` | Listen address |
| `SLUICE_DATA_DIR` | `./data` | Holds `sluice.sqlite` and `sluice.sqlite.key` |
| `SLUICE_PUBLIC_URL`, `SLUICE_ADDITIONAL_PUBLIC_URLS` | none | Public origin(s): allowed hosts, links in emails, and the single sign-on redirect URI |
| `SLUICE_ANTHROPIC_API_KEYS`, `SLUICE_OPENAI_API_KEYS` | none | Comma-separated; become env-managed accounts |
| `SLUICE_ANTHROPIC_BASE_URL`, `SLUICE_OPENAI_BASE_URL` | official | Base URL of the env-managed accounts |
| `SLUICE_PROVIDER_ENCRYPTION_KEY` | key file | Base64 of 32 bytes. Without it, `sluice.sqlite.key` is created (mode 0600) |
| `SLUICE_TIMEOUT_MS` | `600000` | Whole-request deadline |
| `SLUICE_FIRST_BYTE_TIMEOUT_MS` | `60000` | Per attempt: time to the upstream's first event before failing over |
| `SLUICE_MAX_CONCURRENT`, `SLUICE_QUEUE_TIMEOUT_MS` | `64`, `30000` | In-flight upstream calls, and how long a request waits for a slot before `429 gateway_busy` |
| `SLUICE_MAX_ATTEMPTS` | `4` | Upstream attempts per request across targets and accounts |
| `SLUICE_CREDIT_SYNC_INTERVAL` | `15m` | How often account credit is read from the providers (1m to 24h); `0` turns periodic reads off |
| `SLUICE_USAGE_RETENTION_DAYS` | `180` | How long per-request usage rows are kept (95 to 3650) |
| `SLUICE_EMAIL_FROM`, `SLUICE_SMTP_URL`, `SLUICE_ACS_CONNECTION_STRING` | unset | Approval emails: the sender plus exactly one transport |
| `SLUICE_TIMEZONE` | `UTC` | IANA time zone for times in emails and Telegram messages |
| `SLUICE_LOG_LEVEL` | `info` | JSON logs: `debug`, `info`, `warn` or `error` |

`ANTHROPIC_API_KEY`, `OPENAI_API_KEY` and `ANTHROPIC_BASE_URL` are never read, so the settings of your own tools do not leak into the gateway.

Keep the database and its key file together. Without the key, the stored upstream keys and secrets cannot be decrypted.

## Deploying

Any host that can run a static binary works. [`deploy/setup.sh`](deploy/setup.sh) sets up Ubuntu 22.04/24.04 behind Caddy (which must already `import /etc/caddy/sites/*.caddy`):

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o sluice ./cmd/sluice
sudo SLUICE_DOMAIN=sluice.example.com SLUICE_BINARY=./sluice ./deploy/setup.sh
```

It creates a `sluice` system user, `/etc/sluice/env`, a hardened systemd unit (`MemoryMax=256M`, no capabilities, read-only system), the Caddy site with an access log that strips credentials, and a nightly backup. Then open `https://<domain>/platform` and create the owner.

- **Backups** run nightly into `/var/backups/sluice` (7 kept) with `sluice backup <dest>`, which writes a consistent copy while the server runs. The encryption key file is stored once under `keys/`. Copy both somewhere off the machine.
- **Releases.** `/opt/sluice/bin/release` (from [`deploy/release.sh`](deploy/release.sh)) accepts a tarball holding exactly `RELEASE` and `sluice`, checks the new binary as the unprivileged user, backs up the database, swaps the binary, health-checks, and rolls back on failure.
- **CI** ([.github/workflows/ci.yml](.github/workflows/ci.yml)) runs vet, the race-enabled tests, `govulncheck` and the end-to-end suite, builds linux amd64 and arm64 binaries, and smoke-tests one. The deploy job is skipped unless you set the `DEPLOY_URL` repository variable and the `DEPLOY_SSH_KEY`, `DEPLOY_HOST` and `DEPLOY_KNOWN_HOSTS` secrets.

Other subcommands: `sluice version`, `sluice backup <dest>`, `sluice passwd`, `sluice billing-import`.

## Layout

```
cmd/sluice           wiring and subcommands: serve, backup, passwd, billing-import, version
cmd/fakeupstream     scriptable fake Anthropic and OpenAI APIs for tests and demos
internal/core        provider-neutral request, stream and error contract (the Provider interface)
internal/anthropic   Claude Messages API adapter        internal/openai   OpenAI Responses and Embeddings adapter
internal/router      alias resolution, account pool, health, cooldowns, failover, cache affinity
internal/api         /v1 handlers, key auth, budgets and rate limits, SSE emitters, usage recording
internal/store       SQLite schema and queries, secret encryption
internal/portal      console API: sign-in, apps, keys, requests, accounts, audit, usage export
internal/billing, creditsync, billingsession      credit tracking
internal/telegram, mail                           optional approvals bot and key emails
web/                 the console: one HTML file, one script, one stylesheet, no build step
bench/               the memory benchmark          test/     end-to-end tests, demo seeder, screenshots
```

## Development

Tests use local fake upstreams and never call a real API.

```sh
go vet ./... && go test -race ./...   # unit and integration tests
npm ci && npm run e2e                 # the real openai and @langchain/openai clients and the console UI against the binary
npm run ui                            # every console page loads in light, dark and mobile with no console errors
npm run shots                         # regenerate docs/*.png from the demo data
```

`package.json` exists only for the end-to-end harness (Playwright is a dev dependency; set `PLAYWRIGHT_CHANNEL=chrome` to use an installed Chrome). Nothing from it ships in the binary.

## Things to know

- **Prompts and responses are never stored.** Usage rows hold metadata, token counts and cost only.
- **Cost is computed from the price table** you can edit (USD per million tokens for input, output, cache read and cache write, with an optional long-context tier). It tracks list prices, not your invoice.
- **It holds your upstream keys.** Treat the host like a password manager: keep it behind HTTPS, restrict who can reach `/platform`, and back up the key file.
- **One process, one SQLite file.** It is built for a team, not for multi-region scale; there is no clustering.
- **Check your terms.** Pooling several accounts and using promotional or programme credits is subject to each provider's terms. Make sure your setup is allowed before you rely on it.

## License

[MIT](LICENSE)
