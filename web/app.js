// Gateway ops console: vanilla ES module, hash routing, no build step.
// The CSP forbids inline styles, so markup never carries inline style attributes;
// dynamic widths are applied through CSSOM after each render (see applyWidths).

const $ = sel => document.querySelector(sel);
const $$ = sel => [...document.querySelectorAll(sel)];
const esc = value => String(value ?? '').replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const num = new Intl.NumberFormat();
const fmt = value => num.format(Math.round(Number(value) || 0));
const compact = value => new Intl.NumberFormat(undefined, { notation: 'compact', maximumFractionDigits: 1 }).format(Number(value) || 0);
const time = value => value ? new Date(value).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' }) : 'Never';
const fullTime = value => value ? new Date(value).toLocaleString() : '';
const duration = value => Number(value) >= 1000 ? `${(Number(value) / 1000).toFixed(1)}s` : `${Math.round(Number(value) || 0)}ms`;
const usd = (value, empty = '—') => {
  if (value == null || Number.isNaN(Number(value))) return empty;
  const v = Number(value);
  if (v !== 0 && Math.abs(v) < 0.01) return `$${v.toFixed(4)}`;
  return new Intl.NumberFormat('en-US', { style: 'currency', currency: 'USD', minimumFractionDigits: 2, maximumFractionDigits: 2 }).format(v);
};
// Per-1M-token prices often need three decimals ($0.125).
const rate = value => value == null ? '—' : `$${Number(value).toFixed(3).replace(/0$/, '')}`;
const relative = ms => {
  const s = Math.round((ms - Date.now()) / 1000);
  if (Math.abs(s) < 60) return s >= 0 ? `in ${s}s` : `${-s}s ago`;
  const m = Math.round(s / 60);
  if (Math.abs(m) < 60) return m >= 0 ? `in ${m}m` : `${-m}m ago`;
  const h = Math.round(m / 60);
  if (Math.abs(h) < 48) return h >= 0 ? `in ${h}h` : `${-h}h ago`;
  return time(ms);
};

// ---------------------------------------------------------------------------
// Normalization. Reads the admin API's exact field names: snake_case resource
// fields with money in *_usd, and camelCase top-level state keys. A renamed
// field shows up as an error in test/e2e/ui.mjs instead of being papered over.
// ---------------------------------------------------------------------------
const list = value => Array.isArray(value) ? value : [];
const time0 = v => v == null || v === 0 ? null : Number(v);
const dollars = v => v == null ? null : Number(v);

function normApp(a) {
  return { id: a.id, name: a.name, description: a.description, default_model: a.default_model, allowed_models: list(a.allowed_models),
    active: a.active, budget: dollars(a.monthly_budget_usd), rpm_limit: a.rpm_limit ?? null, created_at: a.created_at };
}
function normUser(u) {
  return { id: u.id, app_id: u.app_id, name: u.name, external_id: u.external_id, email: u.email, active: u.active,
    budget: dollars(u.monthly_budget_usd), created_at: u.created_at };
}
function normKey(k) {
  return { id: k.id, app_id: k.app_id, user_id: k.user_id ?? null, name: k.name, prefix: k.prefix, created_at: k.created_at,
    last_used_at: time0(k.last_used_at), revoked_at: time0(k.revoked_at), budget: dollars(k.monthly_budget_usd), rpm_limit: k.rpm_limit ?? null,
    allowed_models: Array.isArray(k.allowed_models) ? k.allowed_models : null, expires_at: time0(k.expires_at) };
}
function normAccount(a) {
  const h = a.health ?? {};
  return { id: a.id, provider: a.provider, name: a.name, base_url: a.base_url, priority: a.priority, enabled: a.enabled, managed: a.managed,
    budget: dollars(a.monthly_budget_usd), status: a.status, status_reason: a.status_reason, status_until: time0(a.status_until),
    last_error: a.last_error, last_error_at: time0(a.last_error_at), last_used_at: time0(a.last_used_at), has_key: a.has_key,
    cooldown_until: time0(h.cooldown_until), month_spend: dollars(a.month_spend_usd), errors: h.consecutive_failures ?? 0,
    tokens_remaining: h.tokens_remaining ?? null, requests_remaining: h.requests_remaining ?? null,
    credit: dollars(a.credit_usd), credit_spent: dollars(a.credit_spent_usd), credit_left: dollars(a.credit_remaining_usd), credit_set_at: time0(a.credit_set_at),
    credit_basis: a.credit_basis || 'gateway', credit_source: a.credit_source || 'manual', provider_spend: dollars(a.provider_spend_usd),
    credit_synced_at: time0(a.credit_synced_at), credit_sync_error: a.credit_sync_error || '', has_admin_key: Boolean(a.has_admin_key), console: a.console ?? null, console_stale: Boolean(a.console_stale) };
}
function normAlias(a) {
  return { alias: a.alias, description: a.description, kind: a.kind, builtin: a.builtin,
    targets: list(a.targets).map(t => ({ provider: t.provider, model: t.model })), updated_at: a.updated_at };
}
const PRICE_FIELDS = ['input', 'output', 'cache_read', 'cache_write'];
function normPrice(p) {
  const out = { model: p.model, provider: p.provider, long_threshold: p.long_threshold ?? null, updated_at: p.updated_at };
  for (const f of PRICE_FIELDS) { out[f] = dollars(p[`${f}_usd`]) ?? 0; out[`long_${f}`] = dollars(p[`long_${f}_usd`]); }
  return out;
}
function normRow(r) {
  return { id: r.id ?? '', name: r.name ?? '', requests: Number(r.requests) || 0, errors: Number(r.errors) || 0, tokens: Number(r.tokens) || 0,
    input_tokens: Number(r.input_tokens) || 0, output_tokens: Number(r.output_tokens) || 0, web_searches: Number(r.web_searches) || 0,
    avg_duration_ms: Number(r.avg_duration_ms) || 0, last_at: Number(r.last_at) || 0, cost: dollars(r.cost_usd) ?? 0 };
}
const EVENT_FIELDS = ['id', 'app_id', 'app_name', 'user_id', 'user_name', 'key_id', 'key_name', 'model', 'provider', 'upstream_model', 'account_id',
  'account_name', 'attempts', 'status', 'error_code', 'started_at', 'duration_ms', 'stream', 'input_tokens', 'output_tokens', 'cached_tokens',
  'cache_write_tokens', 'reasoning_tokens', 'total_tokens', 'web_searches'];
function normEvent(e) {
  const out = Object.fromEntries(EVENT_FIELDS.map(k => [k, e[k] ?? null]));
  out.cost = dollars(e.cost_usd);
  return out;
}
const SUMMARY_FIELDS = ['requests', 'errors', 'input_tokens', 'output_tokens', 'cached_tokens', 'total_tokens', 'avg_duration_ms', 'unknown_usage_requests', 'web_searches'];
function normUsage(u) {
  const s = u.summary ?? {};
  const summary = Object.fromEntries(SUMMARY_FIELDS.map(k => [k, Number(s[k]) || 0]));
  summary.cost = dollars(s.cost_usd) ?? 0;
  return {
    summary,
    daily: list(u.daily).map(d => ({ day: d.day, requests: d.requests, tokens: d.tokens, errors: d.errors, cost: dollars(d.cost_usd) ?? 0 })),
    bucket: u.bucket === 'hour' ? 'hour' : 'day',
    byApp: list(u.by_app).map(normRow),
    byUser: list(u.by_user).map(normRow),
    byKey: list(u.by_key).map(normRow),
    byModel: list(u.by_model).map(normRow),
    byUpstreamModel: list(u.by_upstream_model).map(normRow),
    byProvider: list(u.by_provider).map(normRow),
    byAccount: list(u.by_account).map(normRow),
    byError: list(u.by_error).map(normRow),
    events: list(u.events).map(normEvent),
    hasMore: Boolean(u.has_more),
  };
}
function normState(d) {
  const pu = d.portalUser ?? {};
  return {
    csrf: d.csrf,
    portalUser: { email: pu.email, role: pu.role, hasPassword: Boolean(pu.has_password) },
    portalUsers: list(d.portalUsers).map(p => ({ email: p.email, role: p.role, active: p.active, hasPassword: Boolean(p.has_password), sso: Boolean(p.oidc_subject), last_login_at: time0(p.last_login_at), created_at: p.created_at })),
    apps: list(d.apps).map(normApp),
    users: list(d.users).map(normUser),
    keys: list(d.keys).map(normKey),
    accounts: list(d.accounts).map(normAccount).sort((a, b) => a.provider.localeCompare(b.provider) || a.priority - b.priority || a.name.localeCompare(b.name)),
    aliases: list(d.aliases).map(normAlias).sort((a, b) => a.kind.localeCompare(b.kind) || a.alias.localeCompare(b.alias)),
    prices: list(d.prices).map(normPrice).sort((a, b) => a.provider.localeCompare(b.provider) || a.model.localeCompare(b.model)),
    baseUrl: d.gatewayBaseUrl || `${location.origin}/v1`,
    usage: normUsage(d.usage ?? {}),
    // Active apps a member may request a key for (members only).
    catalog: list(d.catalog).map(a => ({ id: a.id, name: a.name, description: a.description ?? '', default_model: a.default_model })),
    requests: list(d.requests).map(r => ({ id: r.id, email: r.email, kind: r.kind, app_id: r.app_id || '', app_name: r.app_name || '', reason: r.reason || '',
      status: r.status, key_id: r.key_id || '', decided_by: r.decided_by || '', note: r.decision_note || '', created_at: r.created_at, decided_at: time0(r.decided_at) })),
  };
}

// ---------------------------------------------------------------------------
// State, API
// ---------------------------------------------------------------------------
const PAGE_SIZE = 50;
const icons = {
  overview: '<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="3" width="7" height="7" rx="1.5"/><rect x="3" y="14" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/>',
  docs: '<path d="M6 3h8l5 5v13H6zM14 3v5h5M9 13h7M9 17h7"/>',
  apps: '<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M3 9h18M7 6.5h.01M10 6.5h.01"/>',
  users: '<circle cx="9" cy="8" r="3.2"/><path d="M3 20v-1.5a6 6 0 0 1 12 0V20M16 5a3 3 0 0 1 0 6M21 20v-1.5a6 6 0 0 0-3-5.2"/>',
  keys: '<circle cx="8" cy="15" r="4"/><path d="m11 12 9-9M17 6l3 3M14 9l2 2"/>',
  usage: '<path d="M4 20V11M10 20V5M16 20v-6M21 20H3"/>',
  models: '<path d="M12 3 3 8l9 5 9-5zM3 13l9 5 9-5M3 17.5l9 5 9-5"/>',
  accounts: '<path d="M4 7a8 3 0 0 0 16 0 8 3 0 0 0-16 0v10a8 3 0 0 0 16 0V7M4 12a8 3 0 0 0 16 0"/>',
  'access-requests': '<path d="M4 5h16v11H8l-4 4z"/><path d="M8 10h8M8 13h5"/>',
  'portal-access': '<path d="M12 3 4 6v6c0 4.5 3.4 8.3 8 9 4.6-.7 8-4.5 8-9V6z"/><path d="m9 12 2 2 4-4"/>',
  audit: '<path d="M8 4h8l4 4v12H4V4z"/><path d="M8 10h8M8 14h8M8 18h5"/>',
  settings: '<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.8l.1.1a2 2 0 1 1-2.8 2.8l-.1-.1a1.7 1.7 0 0 0-1.8-.3 1.7 1.7 0 0 0-1 1.5V21a2 2 0 1 1-4 0v-.1a1.7 1.7 0 0 0-1.1-1.5 1.7 1.7 0 0 0-1.8.3l-.1.1a2 2 0 1 1-2.8-2.8l.1-.1a1.7 1.7 0 0 0 .3-1.8 1.7 1.7 0 0 0-1.5-1H3a2 2 0 1 1 0-4h.1a1.7 1.7 0 0 0 1.5-1.1 1.7 1.7 0 0 0-.3-1.8l-.1-.1a2 2 0 1 1 2.8-2.8l.1.1a1.7 1.7 0 0 0 1.8.3H9a1.7 1.7 0 0 0 1-1.5V3a2 2 0 1 1 4 0v.1a1.7 1.7 0 0 0 1 1.5 1.7 1.7 0 0 0 1.8-.3l.1-.1a2 2 0 1 1 2.8 2.8l-.1.1a1.7 1.7 0 0 0-.3 1.8V9a1.7 1.7 0 0 0 1.5 1H21a2 2 0 1 1 0 4h-.1a1.7 1.7 0 0 0-1.5 1z"/>',
  bell: '<path d="M6 8a6 6 0 1 1 12 0c0 7 3 9 3 9H3s3-2 3-9"/><path d="M10.3 21a1.9 1.9 0 0 0 3.4 0"/>',
  send: '<path d="M22 2 11 13"/><path d="M22 2 15 22l-4-9-9-4 20-7z"/>',
  cost: '<circle cx="12" cy="12" r="9"/><path d="M15 9.5c-.5-1-1.6-1.5-3-1.5-1.7 0-3 .9-3 2s1 1.7 3 2 3 .9 3 2-1.3 2-3 2c-1.4 0-2.5-.5-3-1.5M12 6v2M12 16v2"/>',
  requests: '<path d="M4 7h14l-3-3M20 17H6l3 3"/>',
  tokens: '<path d="M4 6h16M4 12h10M4 18h13"/>',
  check: '<path d="m5 12 4 4L19 6"/>',
  clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  plus: '<path d="M12 5v14M5 12h14"/>',
  refresh: '<path d="M20 11a8 8 0 1 0-2.3 5.7M20 5v6h-6"/>',
  up: '<path d="m6 15 6-6 6 6"/>',
  chevron: '<path d="m9 6 6 6-6 6"/>',
  download: '<path d="M12 4v11M7 10l5 5 5-5M5 20h14"/>',
  down: '<path d="m6 9 6 6 6-6"/>',
  x: '<path d="M6 6l12 12M18 6 6 18"/>',
  copy: '<rect x="8" y="8" width="12" height="12" rx="2"/><path d="M16 8V5a1 1 0 0 0-1-1H5a1 1 0 0 0-1 1v10a1 1 0 0 0 1 1h3"/>',
  download: '<path d="M12 4v11M7 10l5 5 5-5M5 20h14"/>',
  print: '<path d="M7 9V3h10v6M7 17H4v-7h16v7h-3M7 14h10v7H7z"/>',
  more: '<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>',
};
const icon = name => `<svg viewBox="0 0 24 24" aria-hidden="true">${icons[name] ?? icons.apps}</svg>`;
const NAV = [
  ['overview', 'Overview'], ['usage', 'Usage'], ['apps', 'Apps'], ['users', 'Users'], ['keys', 'API keys'], ['access-requests', 'Requests'],
  ['models', 'Models'], ['accounts', 'Upstream accounts'], ['docs', 'Docs'], ['portal-access', 'Portal access'], ['audit', 'Audit log'], ['settings', 'Settings'],
];
const NAV_GROUPS = { overview: 'Monitor', apps: 'Access', models: 'Routing', docs: 'Reference', 'portal-access': 'Admin' };
const PROVIDERS = { anthropic: 'Anthropic', openai: 'OpenAI' };
const providerName = p => PROVIDERS[p] ?? p ?? '—';

let state = null, csrf = '', page = 'overview', loadSeq = 0, toastTimer;
// Docs: Markdown guides served by the gateway. #docs opens the API guide,
// #docs/<id> any other guide added to this map.
const GUIDES = {
  api: { label: 'API guide', src: '/platform/docs.md', file: 'sluice-api-guide.md', sub: 'Client guide for the gateway API. Share it with anyone integrating an app.' },
};
const docsMarkdown = {}, docsLoading = {};
let docGuide = 'api', chartMetric = 'requests';
const DRILL_FILTERS = ['day', 'app_id', 'user_id', 'key_id', 'model', 'upstream_model', 'provider', 'account_id', 'status', 'error_code'];
const noDrill = () => Object.fromEntries(DRILL_FILTERS.map(k => [k, '']));
let filters = { days: '30', ...noDrill(), offset: '0' };
// Usage page: which breakdown is shown.
let usageDim = 'app';
let draftTargets = [];
// Upstream model catalog (GET /models), fetched when needed; the server caches it.
let catalog = null, catalogLoading = null;
const modal = $('#modal');

function toast(text, kind = '') {
  clearTimeout(toastTimer);
  const el = $('#toast');
  el.textContent = text; el.className = `toast ${kind}`; el.hidden = false;
  toastTimer = setTimeout(() => { el.hidden = true; }, 4500);
}

async function api(path, options = {}) {
  const method = options.method ?? 'GET';
  const res = await fetch(`/admin/api${path}`, {
    credentials: 'same-origin', cache: 'no-store', ...options,
    headers: { ...(options.body ? { 'content-type': 'application/json' } : {}), ...(method !== 'GET' ? { 'x-csrf-token': csrf } : {}) },
  });
  const text = await res.text();
  let data = {};
  try { data = text ? JSON.parse(text) : {}; } catch { data = {}; }
  if (!res.ok) {
    const error = new Error(data.error?.message ?? `Request failed (${res.status}).`);
    error.status = res.status; error.param = data.error?.param;
    throw error;
  }
  return data;
}
const send = (path, method, body) => api(path, { method, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
const query = () => new URLSearchParams(Object.entries(filters).filter(([, v]) => v && v !== '0')).toString();

async function load() {
  const seq = ++loadSeq;
  try {
    const data = await api(`/state?${query()}`);
    if (seq !== loadSeq) return;
    state = normState(data); csrf = state.csrf || csrf;
    $('#auth-screen').hidden = true; $('#workspace').hidden = false;
    render();
  } catch (error) {
    if (seq !== loadSeq) return;
    if (error.status === 401) {
      state = null; csrf = '';
      $('#workspace').hidden = true; $('#auth-screen').hidden = false;
      await configureAuth();
    } else toast(error.message, 'error');
  }
}

function loadCatalog(refresh = false) {
  if (catalogLoading && !refresh) return catalogLoading;
  catalogLoading = api(`/models${refresh ? '?refresh=1' : ''}`).then(d => {
    catalog = { models: list(d.models), errors: list(d.errors), fetchedAt: d.fetched_at ?? 0 };
  }).catch(error => {
    catalog = { models: catalog?.models ?? [], errors: [], fetchedAt: catalog?.fetchedAt ?? 0, failed: error.message };
  }).finally(() => {
    catalogLoading = null;
    if (page === 'models' && !modal.open) render();
    if ($('#target-list')) { syncTargets(); $('#target-list').innerHTML = targetRows(); }
    if ($('#f-model-pick')) $('#f-model-pick').innerHTML = pricePickOptions();
  });
  return catalogLoading;
}
const priceOf = model => state.prices.find(p => p.model === model);
const priceText = p => p ? `${rate(p.input)} in · ${rate(p.output)} out` : 'no price';
const catalogModels = (provider, kind) => (catalog?.models ?? []).filter(m => m.provider === provider && (!kind || m.kind === kind)).map(m => m.model);

// The sign-in screen has two shapes: the first visitor to a new gateway
// creates the owner account; after that it is email and password, plus a
// single sign-on button when the owner has set a provider up.
const AUTH_COPY = {
  setup: { title: 'Create the owner account', sub: 'This gateway has no accounts yet. The first account owns it: upstream accounts, model routing and who else gets in.', submit: 'Create account',
    status: 'Only the first visitor sees this step. Use a password you do not use anywhere else.' },
  login: { title: 'Sign in to the console', sub: 'Manage apps, API keys, model routing, upstream accounts and spend.', submit: 'Sign in',
    status: 'No account? Ask the gateway owner for access. Forgot your password? The owner can set a new one.' },
};
async function configureAuth() {
  const form = $('#auth-form'), status = $('#login-status');
  let data;
  try {
    const res = await fetch('/admin/api/auth/status', { cache: 'no-store' });
    if (!res.ok) throw new Error(String(res.status));
    data = await res.json();
  } catch {
    status.textContent = 'Could not reach the gateway. Refresh the page to try again.';
    return;
  }
  const mode = data.setup_required ? 'setup' : 'login', copy = AUTH_COPY[mode];
  form.dataset.mode = mode;
  $('#auth-title').textContent = copy.title; $('#auth-sub').textContent = copy.sub;
  $('#auth-submit').textContent = copy.submit; status.textContent = copy.status;
  $('#auth-password').autocomplete = mode === 'setup' ? 'new-password' : 'current-password';
  $('#auth-password').minLength = mode === 'setup' ? 10 : 0;
  $('#auth-password-hint').hidden = mode !== 'setup';
  $('#auth-confirm-field').hidden = mode !== 'setup';
  $('#auth-confirm').disabled = mode !== 'setup'; $('#auth-confirm').required = mode === 'setup';
  const sso = mode === 'login' && data.oidc?.enabled;
  $('#login-sso').hidden = !sso;
  if (sso) $('#login-button').textContent = data.oidc.label || 'Continue with SSO';
  if (!document.activeElement || document.activeElement === document.body) $('#auth-email').focus();
}

$('#auth-form').addEventListener('submit', async event => {
  event.preventDefault();
  const form = event.currentTarget, setup = form.dataset.mode === 'setup';
  const submit = $('#auth-submit'), errorEl = $('#login-error');
  const v = Object.fromEntries(new FormData(form));
  errorEl.textContent = '';
  if (setup && v.password !== v.confirm) { errorEl.textContent = 'The two passwords do not match.'; return; }
  submit.disabled = true;
  try {
    const res = await fetch(setup ? '/admin/auth/setup' : '/admin/auth/password', {
      method: 'POST', credentials: 'same-origin', cache: 'no-store', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ email: String(v.email ?? '').trim(), password: v.password ?? '' }),
    });
    if (!res.ok) {
      const data = await res.json().catch(() => ({}));
      // Someone else finished the setup first: show the sign-in form.
      if (data.error?.code === 'setup_complete') await configureAuth();
      throw new Error(data.error?.message ?? `Sign-in failed (${res.status}).`);
    }
    form.reset();
    await load();
    if (setup && state) toast('Owner account created. Add an upstream account next.');
  } catch (error) {
    errorEl.textContent = error.message;
    $('#auth-password').value = ''; $('#auth-confirm').value = '';
    $('#auth-password').focus();
  } finally { submit.disabled = false; }
});

// ---------------------------------------------------------------------------
// Lookups and shared fragments
// ---------------------------------------------------------------------------
const appById = id => state.apps.find(a => a.id === id);
const appName = id => appById(id)?.name ?? state.catalog.find(a => a.id === id)?.name ?? 'Unknown app';
const userName = id => id ? state.users.find(u => u.id === id)?.name ?? 'Unknown user' : 'App service';
const chatAliases = () => state.aliases.filter(a => a.kind !== 'embedding');
const isSuper = () => state.portalUser.role === 'superadmin';
const isMember = () => state.portalUser.role === 'member';
// Upstream accounts, aliases, prices and portal access are the owner's alone;
// admins see them read-only. The server enforces the same split.
const canOwn = () => isSuper();
const OWNER_ONLY = 'Only the superadmin can change this.';
const ROLE_LABEL = { superadmin: 'Superadmin', admin: 'Admin', member: 'Member (read-only)' };
const isExpired = k => k.expires_at != null && k.expires_at <= Date.now();
const keyStatus = k => k.revoked_at ? badge('Revoked', 'off') : isExpired(k) ? badge('Expired', 'warn') : badge('Active', 'ok');
const expiryText = k => k.expires_at == null ? '<span class="muted">Never</span>'
  : `<span class="nowrap" title="${esc(fullTime(k.expires_at))}">${new Date(k.expires_at).toLocaleDateString(undefined, { day: 'numeric', month: 'short', year: 'numeric' })}</span>`;
const rowFor = (rows, id) => rows.find(r => r.id === id);

const badge = (text, tone = 'ok', dot = true) => `<span class="badge ${tone}">${dot ? '<i class="dot"></i>' : ''}${esc(text)}</span>`;
const tag = (text, tone = '') => `<span class="tag ${tone}">${esc(text)}</span>`;
const pageHead = (title, sub, actions = '') => `<div class="page-head"><div><h1>${esc(title)}</h1><p>${sub}</p></div><div class="head-actions">${actions}</div></div>`;
const button = (action, text, { tone = '', ico = '', id = '', extra = '', small = false } = {}) =>
  `<button type="button" class="button ${tone} ${small ? 'small' : ''}" data-action="${action}" ${id ? `data-id="${esc(id)}"` : ''} ${extra}>${ico ? icon(ico) : ''}<span>${text}</span></button>`;
// Overflow menu for secondary row actions; positioned on open (see the toggle listener).
const menuItem = (action, text, { id = '', tone = '', extra = '' } = {}) =>
  `<button type="button" class="menu-item ${tone}" data-action="${action}" ${id ? `data-id="${esc(id)}"` : ''} ${extra}>${text}</button>`;
const menu = (items, label = 'More actions') => items ? `<details class="menu"><summary class="icon-button bordered" aria-label="${esc(label)}" title="${esc(label)}">${icon('more')}</summary><div class="menu-pop" role="menu">${items}</div></details>` : '';
const empty = (title, text, action = '') => `<div class="empty"><div class="empty-mark" aria-hidden="true">${icon('overview')}</div><h3>${esc(title)}</h3><p>${text}</p>${action}</div>`;
const panel = (title, sub, body, aside = '') => `<section class="panel"><div class="panel-head"><div><h2>${title}</h2>${sub ? `<p>${sub}</p>` : ''}</div>${aside}</div>${body}</section>`;
const note = html => `<p class="info-note">${html}</p>`;
const bar = (fraction, tone = '') => `<span class="bar ${tone}"><span data-w="${Math.max(0, Math.min(100, fraction * 100)).toFixed(1)}"></span></span>`;
const modelList = models => !models.length ? '<span class="muted">All models</span>' : models.map(m => tag(m, 'mono')).join(' ');
const budgetText = (v, suffix = '/mo') => v == null ? '<span class="muted">Unlimited</span>' : `${usd(v)}<span class="muted">${suffix}</span>`;
const rpmText = v => v == null ? '<span class="muted">—</span>' : `${fmt(v)}<span class="muted">/min</span>`;

// Tables collapse into labelled cards on small screens via data-label.
function table(cols, rows, cls = '') {
  return `<div class="table-wrap"><table class="data ${cls}"><thead><tr>${cols.map(c => `<th class="${c.cls ?? ''}" scope="col">${c.label}</th>`).join('')}</tr></thead>
    <tbody>${rows.map(r => `<tr>${cols.map(c => `<td class="${c.cls ?? ''}" data-label="${esc(c.label)}"><div class="cell">${c.render(r)}</div></td>`).join('')}</tr>`).join('')}</tbody></table></div>`;
}

function select(name, options, value, label, extra = '') {
  return `<select class="filter" data-filter="${name}" aria-label="${esc(label)}" ${extra}>${options.map(([v, t]) => `<option value="${esc(v)}" ${String(value) === String(v) ? 'selected' : ''}>${esc(t)}</option>`).join('')}</select>`;
}
const RANGE_LABEL = { 1: 'Last 24 hours', 7: 'Last 7 days', 30: 'Last 30 days', 90: 'Last 90 days' };
const rangeSelect = () => select('days', Object.entries(RANGE_LABEL), filters.days, 'Date range', filters.day ? 'disabled title="Showing one day; clear the day filter to change the range"' : '');
const dayLabel = day => new Date(`${day}T12:00:00Z`).toLocaleDateString(undefined, { weekday: 'short', month: 'short', day: 'numeric', timeZone: 'UTC' });
const rangeText = () => filters.day ? `${dayLabel(filters.day)} (UTC)` : RANGE_LABEL[filters.days] ?? `Last ${filters.days} days`;

// ---------------------------------------------------------------------------
// Overview
// ---------------------------------------------------------------------------
function metrics() {
  const s = state.usage.summary;
  const ok = s.requests ? (s.requests - s.errors) / s.requests * 100 : null;
  const cells = [
    ['Spend', usd(s.cost, '$0.00'), `${rangeText()} · upstream cost${s.web_searches ? ` · ${fmt(s.web_searches)} web searches` : ''}`, 'cost'],
    ['Requests', fmt(s.requests), `${fmt(s.errors)} failed`, 'requests'],
    ['Tokens', compact(s.total_tokens), `${compact(s.input_tokens)} in · ${compact(s.output_tokens)} out${s.cached_tokens ? ` · ${compact(s.cached_tokens)} cached` : ''}`, 'tokens'],
    ['Success rate', ok == null ? '—' : `${ok.toFixed(1)}%`, s.unknown_usage_requests ? `${fmt(s.unknown_usage_requests)} without token counts` : 'Of all recorded requests', 'check'],
    ['Avg latency', s.requests ? duration(s.avg_duration_ms) : '—', 'End to end, incl. failover', 'clock'],
  ];
  return `<div class="metrics">${cells.map(([name, value, sub, ico]) => `<div class="metric"><div class="metric-label">${icon(ico)}<span>${name}</span></div><div class="metric-value">${value}</div><div class="metric-note">${esc(sub)}</div></div>`).join('')}</div>`;
}

// Credit left per provider, summed over every account with a known balance.
function credits() {
  const cell = (name, accts) => {
    const known = accts.filter(a => a.credit_left != null);
    const left = known.reduce((sum, a) => sum + a.credit_left, 0);
    const reconnect = accts.filter(a => a.console && a.console.status !== 'connected').length;
    const notes = [`${known.length} of ${accts.length} account${accts.length === 1 ? '' : 's'} tracked`];
    if (reconnect) notes.push(`${reconnect} need${reconnect === 1 ? 's' : ''} reconnect`);
    const per = known.map(a => `${a.name}: ${usd(a.credit_left)}`).join('\n');
    return `<div class="metric${left < 0 ? ' negative' : ''}" title="${esc(per)}"><div class="metric-label">${icon('cost')}<span>${esc(name)}</span></div><div class="metric-value">${known.length ? usd(left) : '—'}</div><div class="metric-note">${esc(notes.join(' · '))}</div></div>`;
  };
  const by = p => state.accounts.filter(a => a.provider === p);
  return `<div class="metrics credits">${cell('Anthropic credit left', by('anthropic'))}${cell('OpenAI credit left', by('openai'))}${cell('Total credit left', state.accounts.filter(a => ['anthropic', 'openai'].includes(a.provider)))}</div>`;
}

// Activity buckets: UTC days, or the 24 UTC hours of one day (or of the last
// 24 hours). Day bars are clickable and zoom into that day.
function chartBuckets() {
  const pad = n => String(n).padStart(2, '0');
  const hourKey = d => `${d.toISOString().slice(0, 10)}T${pad(d.getUTCHours())}`;
  if (state.usage.bucket === 'hour') {
    const start = filters.day ? new Date(`${filters.day}T00:00:00Z`) : new Date(Math.floor(Date.now() / 3_600_000) * 3_600_000 - 23 * 3_600_000);
    return Array.from({ length: 24 }, (_, i) => { const d = new Date(start.getTime() + i * 3_600_000); return { key: hourKey(d), label: `${pad(d.getUTCHours())}:00`, title: `${d.toISOString().slice(0, 10)} ${pad(d.getUTCHours())}:00 UTC` }; });
  }
  const count = Number(filters.days);
  return Array.from({ length: count }, (_, i) => { const d = new Date(); d.setUTCDate(d.getUTCDate() - count + 1 + i); const key = d.toISOString().slice(0, 10); return { key, label: new Date(`${key}T12:00:00Z`).toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' }), title: key, drill: true }; });
}

function chart() {
  const buckets = chartBuckets(), byKey = new Map(state.usage.daily.map(d => [d.day, d]));
  const values = buckets.map(b => ({ ...b, value: Number(byKey.get(b.key)?.[chartMetric] ?? 0), errors: Number(byKey.get(b.key)?.errors ?? 0) }));
  const count = values.length, peak = Math.max(...values.map(v => v.value));
  // Round the axis to a 1/2/2.5/5 x 10^n step so tick labels read cleanly.
  const raw = peak > 0 ? peak / 3 : 1 / 3, mag = 10 ** Math.floor(Math.log10(raw));
  const max = 3 * mag * ([1, 2, 2.5, 5, 10].find(f => f * mag >= raw) ?? 10);
  const W = 640, H = 200, L = 52, R = 8, T = 12, B = 26, plotW = W - L - R, plotH = H - T - B, step = plotW / count;
  const label = v => chartMetric === 'cost' ? usd(v) : compact(v);
  const grid = [0, 1, 2, 3].map(i => { const y = T + plotH * i / 3; return `<line class="gridline" x1="${L}" y1="${y}" x2="${W - R}" y2="${y}"/><text class="axis" x="${L - 8}" y="${y + 4}" text-anchor="end">${esc(label(max * (3 - i) / 3))}</text>`; }).join('');
  const bars = values.map((v, i) => {
    const h = v.value / max * plotH, x = L + i * step + step * 0.15, w = Math.max(1, step * 0.7);
    const eh = chartMetric === 'requests' && v.value ? v.errors / max * plotH : 0;
    const drill = v.drill && v.value ? ` data-action="chart-day" data-id="${v.key}" class="hit drill"` : ' class="hit"';
    return `<g><rect class="col" x="${x.toFixed(1)}" y="${(T + plotH - h).toFixed(1)}" width="${w.toFixed(1)}" height="${h.toFixed(1)}" rx="2"/>${eh ? `<rect class="col-err" x="${x.toFixed(1)}" y="${(T + plotH - eh).toFixed(1)}" width="${w.toFixed(1)}" height="${eh.toFixed(1)}" rx="1"/>` : ''}<rect${drill} x="${(L + i * step).toFixed(1)}" y="${T}" width="${step.toFixed(1)}" height="${plotH}"><title>${esc(v.title)}: ${esc(chartMetric === 'cost' ? usd(v.value) : fmt(v.value))} ${chartMetric}${chartMetric === 'requests' && v.errors ? ` (${v.errors} failed)` : ''}${v.drill && v.value ? ' · click to see this day by hour' : ''}</title></rect></g>`;
  }).join('');
  const ticks = [...new Set([0, Math.floor((count - 1) / 2), count - 1])].map(i => `<text class="axis" x="${(L + i * step + step / 2).toFixed(1)}" y="${H - 6}" text-anchor="middle">${esc(values[i].label)}</text>`).join('');
  const tabs = ['requests', 'cost', 'tokens'].map(m => `<button type="button" class="seg ${chartMetric === m ? 'on' : ''}" data-action="chart-metric" data-id="${m}" aria-pressed="${chartMetric === m}">${m[0].toUpperCase() + m.slice(1)}</button>`).join('');
  return { tabs: `<div class="segmented" role="group" aria-label="Chart metric">${tabs}</div>`,
    sub: state.usage.bucket === 'hour' ? 'UTC hours' : 'UTC days · click a day for its hours',
    svg: `<div class="chart-wrap"><svg class="chart" viewBox="0 0 ${W} ${H}" role="img" aria-label="${state.usage.bucket === 'hour' ? 'Hourly' : 'Daily'} ${chartMetric}, UTC">${grid}${bars}${ticks}</svg>${!state.usage.summary.requests ? '<div class="chart-empty"><strong>No traffic yet</strong><span>Activity appears here once apps send requests.</span></div>' : ''}</div>` };
}

function accountState(a) {
  if (!a.enabled) return { tone: 'off', label: 'Disabled', detail: 'Turned off by an admin' };
  if (a.status === 'disabled') return { tone: 'error', label: 'Disabled', detail: a.status_reason || 'Upstream rejected the key' };
  if (a.status === 'exhausted') {
    const passed = a.status_until && a.status_until <= Date.now();
    return { tone: passed ? 'warn' : 'error', label: 'Exhausted', detail: `${a.status_reason || 'Credit or spend limit reached'}${a.status_until ? ` · ${passed ? 'retrying now' : `until ${time(a.status_until)}`}` : ''}` };
  }
  if (a.cooldown_until && a.cooldown_until > Date.now()) return { tone: 'warn', label: 'Cooldown', detail: `Rate limited or unavailable · resumes ${relative(a.cooldown_until)}` };
  if (a.budget != null && a.month_spend != null && a.month_spend >= a.budget) return { tone: 'warn', label: 'At budget', detail: 'Monthly budget reached; skipped until next month' };
  return { tone: 'ok', label: 'Healthy', detail: a.last_used_at ? `Last used ${relative(a.last_used_at)}` : 'Not used yet' };
}

// Where the remaining credit comes from: a balance read from the provider,
// an entered balance minus the provider's own cost report, or an entered
// balance minus the cost the gateway tracked (the only option without an admin key).
const CREDIT_BASIS = { console_balance: ['billing session · estimated between reads', 'info'], provider_balance: ['from provider', 'ok'], provider_spend: ['provider spend', 'info'], gateway: ['gateway estimate', ''] };
const basisTag = a => tag(...(CREDIT_BASIS[a.credit_basis] ?? CREDIT_BASIS.gateway));
const syncLine = a => (a.credit_synced_at ? `<div class="cell-sub">Synced ${relative(a.credit_synced_at)}</div>` : '') +
  (a.credit_sync_error ? `<div class="cell-sub wrap warn-text" title="${esc(a.credit_sync_error)}">${esc(a.credit_sync_error)}</div>` : '');
function creditCell(a) {
  if (a.credit == null) return `<span class="muted">Not set</span><div class="cell-sub">${a.console ? 'Waiting for the first billing read' : 'Import a billing session (⋯) or enter it under Edit'}</div>${syncLine(a)}`;
  const left = a.credit > 0 ? a.credit_left / a.credit : 0;
  const how = ['provider_balance', 'console_balance'].includes(a.credit_basis) ? 'read' : 'entered';
  return `<div class="credit-cell"><div class="spend">${bar(left, left <= 0.1 ? 'error' : '')}<span>${usd(a.credit_left)} left</span></div>${basisTag(a)}</div>
    <div class="cell-sub">${usd(a.credit)} ${how} ${relative(a.credit_set_at)} · ${usd(a.credit_spent, '$0.00')} used since</div>${syncLine(a)}`;
}

const CONSOLE_ERRORS = { blocked: 'The provider\'s bot protection blocked the server read. Last good balance retained.', login_required: 'Session expired or signed out. Import a fresh billing session.', organization_mismatch: 'The session belongs to another organization. Import one for this organization.', invalid_import: 'The saved session is not usable. Import a fresh billing session.', layout_changed: 'The provider\'s billing format changed. Last good balance retained.', timeout: 'Billing read timed out. Last good balance retained.', unavailable: 'Billing page could not be read. Last good balance retained.' };
const CONSOLE_STATUS = { connected: ['Connected', 'ok'], needs_reconnect: ['Reconnect needed', 'warn'], error: ['Sync error · using last balance', 'warn'] };
function consoleStatus(a) {
  const c = a.console;
  if (!c) return '';
  const [label, tone] = CONSOLE_STATUS[c.status] ?? CONSOLE_STATUS.error;
  const last = c.last_success_at ? `Last read ${relative(c.last_success_at)}${c.status === 'connected' && a.console_stale ? ' · stale' : ''}` : 'No successful read yet';
  const grants = list(c.snapshot?.promotions).map(g => `<div class="cell-sub wrap">${esc(g.name)}: ${usd(g.remaining_micros / 1e6)}${g.expires_at ? ` · expires ${time(g.expires_at)}` : ''}${!g.api_eligible ? ' · restricted, excluded from balance' : g.expires_at && g.expires_at <= Date.now() ? ' · expired, excluded' : ''}</div>`).join('');
  return `<div class="console-status">${badge(label, c.status === 'connected' && a.console_stale ? 'warn' : tone)}
    <div class="cell-sub wrap">Billing session · ${last}</div>
    ${c.error_code ? `<div class="cell-sub wrap warn-text">${esc(CONSOLE_ERRORS[c.error_code] || 'Billing read failed. Last good balance retained.')}</div>` : ''}
    ${c.snapshot ? `<div class="cell-sub">Purchased: ${usd(c.snapshot.purchased_micros / 1e6)} · unpaid: ${usd(c.snapshot.unpaid_micros / 1e6)} (separate)</div>${grants}` : ''}</div>`;
}

function accountHealthList() {
  if (!state.accounts.length) return empty('No upstream accounts', canOwn() ? 'Add an Anthropic or OpenAI API key so the gateway can serve requests.' : 'The superadmin adds the Anthropic and OpenAI keys the gateway serves requests with.', canOwn() ? button('new-account', 'Add account', { tone: 'primary', ico: 'plus' }) : '');
  return `<ul class="health-list">${state.accounts.map(a => {
    const s = accountState(a);
    return `<li><span class="prov ${esc(a.provider)}">${esc(providerName(a.provider)[0])}</span><div class="health-main"><div class="health-title"><strong>${esc(a.name)}</strong>${badge(s.label, s.tone)}</div><div class="health-sub">${esc(s.detail)}</div>
      ${a.budget != null ? `<div class="health-budget">${bar((a.month_spend ?? 0) / a.budget, (a.month_spend ?? 0) >= a.budget ? 'error' : '')}<span>${usd(a.month_spend ?? 0)} of ${usd(a.budget)}</span></div>` : ''}
      ${a.credit != null ? `<div class="health-sub">Credit left: <strong>${usd(a.credit_left)}</strong> of ${usd(a.credit)} ${basisTag(a)}</div>` : ''}
      ${a.credit_sync_error ? `<div class="health-sub warn-text">${esc(a.credit_sync_error)}</div>` : ''}</div></li>`;
  }).join('')}</ul>`;
}

function breakdown(rows, nameOf, empty = 'No data in this range.') {
  if (!rows.length) return `<p class="muted pad">${empty}</p>`;
  const top = [...rows].sort((a, b) => b.cost - a.cost || b.requests - a.requests).slice(0, 6);
  const max = Math.max(...top.map(r => r.cost || 0)) || 1;
  return `<ul class="breakdown">${top.map(r => `<li><div class="bd-row"><span class="bd-name">${nameOf(r)}</span><span class="bd-val">${usd(r.cost)}</span></div>${bar(r.cost / max)}<div class="bd-sub">${fmt(r.requests)} requests · ${compact(r.tokens)} tokens</div></li>`).join('')}</ul>`;
}

function eventsTable(events, full = false) {
  if (!events.length) return empty('No requests yet', isMember() ? 'Requests made with your keys show up here.' : 'Create an API key, point a client at the gateway and send a request. Activity shows up here.', full || isMember() ? '' : button('new-key', 'Create API key', { tone: 'primary', ico: 'plus' }));
  const cols = [
    { label: 'App / user', render: e => `<div class="cell-title">${esc(e.app_name || appName(e.app_id))}</div><div class="cell-sub">${esc(e.user_name || (e.user_id ? 'Deleted user' : 'App service'))}</div>` },
    { label: 'Model', render: e => `<div class="mono">${esc(e.model ?? '—')}</div>${e.upstream_model ? `<div class="cell-sub mono">${esc(providerName(e.provider))} · ${esc(e.upstream_model)}</div>` : ''}` },
    { label: 'Status', render: e => `${badge(String(e.status ?? '—'), Number(e.status) >= 400 ? 'error' : 'ok', false)}${e.attempts > 1 ? ` ${tag(`${e.attempts} attempts`, 'warn')}` : ''}${e.error_code ? `<div class="error-code" title="${esc(e.error_code)}">${esc(e.error_code)}</div>` : ''}` },
    { label: 'Tokens', cls: 'num', render: e => e.total_tokens == null ? '<span class="muted">Not reported</span>' : `${fmt(e.total_tokens)}<div class="cell-sub">${fmt(e.input_tokens)} in · ${fmt(e.output_tokens)} out${e.cached_tokens ? ` · ${fmt(e.cached_tokens)} cached` : ''}${e.web_searches ? ` · ${fmt(e.web_searches)} ${e.web_searches === 1 ? 'search' : 'searches'}` : ''}</div>` },
    { label: 'Cost', cls: 'num', render: e => e.cost == null ? '<span class="muted">—</span>' : usd(e.cost) },
    { label: 'Latency', cls: 'num', render: e => `${duration(e.duration_ms)}${e.stream ? '<div class="cell-sub">stream</div>' : ''}` },
    { label: 'Time', render: e => `<span class="nowrap" title="${esc(fullTime(e.started_at))}">${time(e.started_at)}</span>` },
  ];
  if (full) cols.push(
    { label: 'Account', render: e => esc(e.account_name || e.account_id || '—') },
    { label: 'Key', render: e => esc(e.key_name || e.key_id || 'Unknown key') },
    { label: '', cls: 'actions', render: e => button('event-detail', 'Details', { small: true, id: e.id }) },
  );
  return table(cols, events, 'events');
}

function overview() {
  const c = chart();
  const noKeys = !state.keys.some(k => !k.revoked_at);
  return pageHead('Overview', 'Traffic, spend and upstream health across every app.', `${rangeSelect()}${button('new-app', 'Create app', { tone: 'primary', ico: 'plus' })}`) +
    (noKeys ? `<div class="setup-strip"><div><strong>Connect your first app</strong><p>Create an API key, set your client's base URL to <code>${esc(state.baseUrl)}</code> and use a model alias such as <code>balanced</code>.</p></div>${button('new-key', 'Create API key', { tone: 'primary' })}</div>` : '') +
    credits() + metrics() +
    `<div class="grid-2">${panel('Activity', c.sub, c.svg, c.tabs)}${panel('Upstream accounts', 'Failover pool health', accountHealthList(), '<a class="text-link" href="#accounts">Manage</a>')}</div>` +
    `<div class="grid-2 even">${panel('Spend by model', 'Client-facing alias', breakdown(state.usage.byModel, r => `<span class="mono">${esc(r.name || r.id)}</span>`))}${panel('Spend by app', '', breakdown(state.usage.byApp, r => esc(r.name || appName(r.id))))}</div>` +
    panel('Recent requests', 'Latest activity', eventsTable(state.usage.events.slice(0, 8)), '<a class="text-link" href="#usage">View all</a>');
}

// ---------------------------------------------------------------------------
// Apps, users, keys
// ---------------------------------------------------------------------------
const appFilter = () => select('app_id', [['', 'All apps'], ...state.apps.map(a => [a.id, a.name])], filters.app_id, 'Filter by app');

function appsPage() {
  const cols = [
    { label: 'Application', render: a => `<div class="cell-title with-icon"><span class="cell-icon">${esc((a.name[0] ?? '?').toUpperCase())}</span><span>${esc(a.name)}<span class="cell-sub truncate" title="${esc(a.description)}">${esc(a.description || 'No description')}</span></span></div>` },
    { label: 'Default model', render: a => `<span class="mono">${esc(a.default_model)}</span>` },
    { label: 'Allowed models', render: a => modelList(a.allowed_models) },
    { label: 'Budget', cls: 'num', render: a => budgetText(a.budget) },
    { label: 'RPM', cls: 'num', render: a => rpmText(a.rpm_limit) },
    { label: `Spend (${filters.days}d)`, cls: 'num', render: a => { const r = rowFor(state.usage.byApp, a.id); return `${usd(r?.cost ?? 0)}<div class="cell-sub">${fmt(r?.requests ?? 0)} req</div>`; } },
    { label: 'Status', render: a => badge(a.active ? 'Active' : 'Paused', a.active ? 'ok' : 'off') },
    { label: '', cls: 'actions', render: a => `<div class="row-actions">${button('app-usage', 'Usage', { id: a.id, small: true })}${button('edit-app', 'Edit', { id: a.id, small: true })}</div>` },
  ];
  return pageHead('Apps', 'Each app has its own keys, default model, model allowlist and limits.', button('new-app', 'Create app', { tone: 'primary', ico: 'plus' })) +
    panel(`Applications <span class="count">${state.apps.length}</span>`, `${state.apps.filter(a => a.active).length} active`, state.apps.length ? table(cols, state.apps) : empty('No apps yet', 'Create an app to issue keys.')) +
    note('Clients that send <code>model: "default"</code> get the app\'s default model. Budgets are calendar-month (UTC) spend caps; a request over budget is rejected with <code>429 budget_exceeded</code>. An empty allowlist permits every alias.');
}

function usersPage() {
  const users = state.users.filter(u => !filters.app_id || u.app_id === filters.app_id);
  const cols = [
    { label: 'User', render: u => `<div class="cell-title with-icon"><span class="avatar sm">${esc(u.name.slice(0, 2).toUpperCase())}</span><span>${esc(u.name)}<span class="cell-sub">${esc(u.email || 'No email')}</span></span></div>` },
    { label: 'App', render: u => esc(appName(u.app_id)) },
    { label: 'External ID', render: u => `<span class="mono">${esc(u.external_id)}</span>` },
    { label: 'Budget', cls: 'num', render: u => budgetText(u.budget) },
    { label: `Spend (${filters.days}d)`, cls: 'num', render: u => { const r = rowFor(state.usage.byUser, u.id); return `${usd(r?.cost ?? 0)}<div class="cell-sub">${compact(r?.tokens ?? 0)} tokens</div>`; } },
    { label: 'Status', render: u => badge(u.active ? 'Active' : 'Disabled', u.active ? 'ok' : 'off') },
    { label: '', cls: 'actions', render: u => `<div class="row-actions">${button('user-usage', 'Usage', { id: u.id, small: true })}${button('edit-user', 'Edit', { id: u.id, small: true })}</div>` },
  ];
  return pageHead('Users', 'End users of your apps, for attribution, personal keys and per-user budgets.', button('new-user', 'Add user', { tone: 'primary', ico: 'plus' })) +
    `<div class="filters">${appFilter()}</div>` +
    panel(`App users <span class="count">${users.length}</span>`, '', users.length ? table(cols, users) : empty('No users', 'Add users to attribute usage and give people their own keys.', button('new-user', 'Add user', { tone: 'primary', ico: 'plus' }))) +
    note('A user key is tied to one person. With an app service key, send a registered external ID in the standard <code>user</code> field to attribute a request. A user the owner added under Portal access with the same email (or who joined through single sign-on on an allowed domain) signs in here as a read-only member to see their own keys and usage.');
}

function keysPage() {
  const keys = state.keys.filter(k => !filters.app_id || k.app_id === filters.app_id)
    .sort((a, b) => Boolean(a.revoked_at) - Boolean(b.revoked_at) || (b.created_at ?? 0) - (a.created_at ?? 0));
  const cols = [
    { label: 'Name / key', render: k => `<div class="cell-title">${esc(k.name)}</div><div class="cell-sub mono">${esc(k.prefix)}…</div>` },
    { label: 'App', render: k => esc(appName(k.app_id)) },
    { label: 'Owner', render: k => esc(userName(k.user_id)) },
    { label: 'Models', render: k => k.allowed_models == null ? '<span class="muted">Inherit app</span>' : modelList(k.allowed_models) },
    { label: 'Budget', cls: 'num', render: k => budgetText(k.budget) },
    { label: 'RPM', cls: 'num', render: k => rpmText(k.rpm_limit) },
    { label: 'Last used', render: k => `<span class="nowrap" title="${esc(fullTime(k.last_used_at))}">${time(k.last_used_at)}</span>` },
    { label: 'Expires', render: expiryText },
    { label: 'Status', render: keyStatus },
    { label: '', cls: 'actions', render: k => k.revoked_at ? '' : `<div class="row-actions">${button('edit-key', 'Edit', { id: k.id, small: true })}${button('revoke-key', 'Revoke', { id: k.id, small: true, tone: 'danger' })}</div>` },
  ];
  return pageHead('API keys', 'Scoped credentials per app or per person, each with optional limits.', button('new-key', 'Create API key', { tone: 'primary', ico: 'plus' })) +
    `<div class="filters">${appFilter()}</div>` +
    panel(`Keys <span class="count">${keys.filter(k => !k.revoked_at).length} active</span>`, '', keys.length ? table(cols, keys) : empty('No keys', 'Create a key for an app or one of its users. The secret is shown once.', button('new-key', 'Create API key', { tone: 'primary', ico: 'plus' }))) +
    note('Keys are stored as SHA-256 hashes and cannot be shown again. Revoking blocks new requests at once; running requests finish. An expired key is rejected with <code>401 key_expired</code>; edit it to extend the date. Key limits apply on top of the app and user limits.');
}

// ---------------------------------------------------------------------------
// Usage
// ---------------------------------------------------------------------------
// Breakdown dimensions: tab id, label, the filter a row drills into, the
// report rows and how a row is named. Rows with no id (no user, not routed)
// cannot be filtered on.
const USAGE_DIMS = [
  { id: 'app', label: 'Apps', filter: 'app_id', rows: u => u.byApp, name: r => r.name || r.id || 'Unknown app' },
  { id: 'user', label: 'Users', filter: 'user_id', rows: u => u.byUser, name: r => r.id ? r.name || r.id : 'App service (no user)' },
  { id: 'key', label: 'Keys', filter: 'key_id', rows: u => u.byKey, name: r => { const k = state.keys.find(x => x.id === r.id); return r.id ? `${r.name || r.id}${k ? ` · ${k.prefix}…` : ''}` : 'Unknown key'; } },
  { id: 'model', label: 'Aliases', filter: 'model', rows: u => u.byModel, name: r => r.id || 'No model', mono: true },
  { id: 'upstream', label: 'Upstream models', filter: 'upstream_model', rows: u => u.byUpstreamModel, name: r => r.id || 'Not routed', mono: true },
  { id: 'provider', label: 'Providers', filter: 'provider', rows: u => u.byProvider, name: r => r.id ? providerName(r.id) : 'Not routed' },
  { id: 'account', label: 'Accounts', filter: 'account_id', rows: u => u.byAccount, name: r => r.id ? r.name || r.id : 'Not routed' },
  { id: 'error', label: 'Errors', filter: 'error_code', rows: u => u.byError, name: r => r.id || 'No error code', mono: true },
];
const usageDimOf = id => USAGE_DIMS.find(d => d.id === id) ?? USAGE_DIMS[0];

// What an active drill-down filter reads as in its chip.
function filterLabel(k, v) {
  switch (k) {
    case 'day': return ['Day', dayLabel(v)];
    case 'app_id': return ['App', appName(v)];
    case 'user_id': return ['User', state.users.find(x => x.id === v)?.name ?? v];
    case 'key_id': { const x = state.keys.find(y => y.id === v); return ['Key', x ? `${x.name} (${x.prefix}…)` : v]; }
    case 'model': return ['Alias', v];
    case 'upstream_model': return ['Upstream model', v];
    case 'provider': return ['Provider', providerName(v)];
    case 'account_id': return ['Account', state.accounts.find(a => a.id === v)?.name ?? v];
    case 'status': return ['Status', v === 'error' ? 'Failed' : 'Succeeded'];
    case 'error_code': return ['Error', v];
  }
  return [k, v];
}

function filterChips() {
  const set = DRILL_FILTERS.filter(k => filters[k]);
  if (!set.length) return '';
  return `<div class="drill-chips" aria-label="Active filters"><span class="drill-lead">Drilled into</span>${set.map(k => { const [label, value] = filterLabel(k, filters[k]);
    return `<span class="drill-chip"><span class="drill-k">${esc(label)}</span><span class="drill-v">${esc(value)}</span><button type="button" class="drill-x" data-action="clear-filter" data-id="${k}" aria-label="Remove ${esc(label)} filter">${icon('x')}</button></span>`; }).join('')}${button('clear-filters', 'Clear all', { small: true, tone: 'ghost' })}</div>`;
}

function breakdownTable(dim) {
  const u = state.usage, rows = dim.rows(u);
  if (!rows.length) return empty('Nothing in this range', dim.id === 'error' ? 'No failed requests match these filters.' : 'No requests match these filters.');
  const total = rows.reduce((n, r) => n + r.cost, 0), totalReq = rows.reduce((n, r) => n + r.requests, 0);
  const searches = rows.some(r => r.web_searches);
  const pinned = Boolean(filters[dim.filter]);
  const cols = [
    { label: dim.label.replace(/s$/, ''), render: r => { const text = `<span class="${dim.mono ? 'mono' : ''}">${esc(dim.name(r))}</span>`;
      return r.id && !pinned ? `<button type="button" class="drill-link" data-action="drill" data-id="${esc(`${dim.id}|${r.id}`)}" title="Show only this">${text}${icon('chevron')}</button>` : text; } },
    { label: 'Requests', cls: 'num', render: r => `${fmt(r.requests)}<div class="cell-sub">${totalReq ? `${(r.requests / totalReq * 100).toFixed(1)}%` : ''}</div>` },
    { label: 'Failed', cls: 'num', render: r => r.errors ? `<span class="${r.errors / r.requests >= 0.05 ? 'warn-text' : ''}">${fmt(r.errors)}</span><div class="cell-sub">${(r.errors / r.requests * 100).toFixed(1)}%</div>` : '<span class="muted">0</span>' },
    { label: 'Tokens', cls: 'num', render: r => `${compact(r.tokens)}<div class="cell-sub">${compact(r.input_tokens)} in · ${compact(r.output_tokens)} out</div>` },
    ...(searches ? [{ label: 'Searches', cls: 'num', render: r => r.web_searches ? fmt(r.web_searches) : '<span class="muted">0</span>' }] : []),
    { label: 'Avg latency', cls: 'num', render: r => duration(r.avg_duration_ms) },
    { label: 'Last request', render: r => r.last_at ? `<span class="nowrap" title="${esc(fullTime(r.last_at))}">${esc(relative(r.last_at))}</span>` : '<span class="muted">—</span>' },
    { label: 'Cost', cls: 'num', render: r => `<div class="share-cell"><span>${usd(r.cost, '$0.00')}</span>${bar(total ? r.cost / total : 0)}<span class="cell-sub">${total ? `${(r.cost / total * 100).toFixed(1)}% of spend` : ''}</span></div>` },
  ];
  return table(cols, rows, 'breakdown-table');
}

function usagePage() {
  const u = state.usage, offset = Number(filters.offset) || 0;
  const users = state.users.filter(x => !filters.app_id || x.app_id === filters.app_id);
  const keys = state.keys.filter(x => !filters.app_id || x.app_id === filters.app_id);
  const models = [...new Set([...state.aliases.map(a => a.alias), ...u.byModel.map(r => r.id), filters.model].filter(Boolean))];
  const f = [
    appFilter(),
    select('user_id', [['', 'All users'], ...users.map(x => [x.id, x.name])], filters.user_id, 'Filter by user'),
    select('key_id', [['', 'All keys'], ...keys.map(x => [x.id, `${x.name} (${x.prefix}…)`])], filters.key_id, 'Filter by key'),
    select('model', [['', 'All aliases'], ...models.map(m => [m, m])], filters.model, 'Filter by alias'),
    select('provider', [['', 'All providers'], ...Object.entries(PROVIDERS)], filters.provider, 'Filter by provider'),
    select('account_id', [['', 'All accounts'], ...state.accounts.map(a => [a.id, `${a.name} (${providerName(a.provider)})`])], filters.account_id, 'Filter by account'),
    select('status', [['', 'Any status'], ['ok', 'Succeeded'], ['error', 'Failed']], filters.status, 'Filter by status'),
  ].join('');
  const dim = usageDimOf(usageDim);
  const dimTabs = `<div class="segmented dim-tabs" role="tablist" aria-label="Break down by">${USAGE_DIMS.map(d => { const n = d.rows(u).length;
    return `<button type="button" role="tab" class="seg ${d.id === dim.id ? 'on' : ''}" aria-selected="${d.id === dim.id}" data-action="usage-dim" data-id="${d.id}">${d.label}${n ? ` <span class="seg-count">${n}</span>` : ''}</button>`; }).join('')}</div>`;
  const c = chart();
  const pager = (offset > 0 || u.hasMore) ? `<div class="pagination"><span>Rows ${fmt(offset + 1)}–${fmt(offset + u.events.length)}</span><div class="row-actions">${button('page-prev', 'Previous', { small: true, extra: offset === 0 ? 'disabled' : '' })}${button('page-next', 'Next', { small: true, extra: u.hasMore ? '' : 'disabled' })}</div></div>` : '';
  return pageHead('Usage', 'Every request, from app and user to alias, upstream model, account and cost. Click any row, bar or request to drill in.',
      `${rangeSelect()}${button('export-usage', 'Export CSV', { ico: 'download', extra: 'title="Download every request matching these filters"' })}${button('refresh', 'Refresh', { ico: 'refresh' })}`) +
    `<div class="filters">${f}</div>` + filterChips() + metrics() +
    (u.summary.unknown_usage_requests ? `<div class="banner warn">${fmt(u.summary.unknown_usage_requests)} request(s) did not report token usage, so token and cost totals only include reported counts.</div>` : '') +
    panel('Activity', `${esc(rangeText())} · ${c.sub}`, c.svg, `${filters.day ? button('clear-day', `Back to ${esc(RANGE_LABEL[filters.days] ?? 'range')}`, { small: true }) : ''}${c.tabs}`) +
    panel('Breakdown', 'Sorted by cost. Click a name to filter everything on this page to it.', `<div class="dim-bar">${dimTabs}</div>${breakdownTable(dim)}`) +
    panel('Request log', 'Metadata only. Prompts and responses are never stored. Click Details for the full record.', eventsTable(u.events, true) + pager, `<span class="summary-inline">${fmt(u.summary.requests)} requests · ${usd(u.summary.cost, '$0.00')}</span>`);
}

function eventModal(id) {
  const e = state.usage.events.find(x => x.id === id);
  if (!e) return;
  const kv = (label, value) => `<div><span class="kv-label">${esc(label)}</span>${value}</div>`;
  const drill = (dim, v, label) => v ? button('event-drill', label, { small: true, id: `${dim}|${v}` }) : '';
  const n = v => v == null ? '<span class="muted">—</span>' : fmt(v);
  const failed = Number(e.status) >= 400;
  showModal(`Request <span class="mono">${esc(e.id)}</span>`, `${esc(fullTime(e.started_at))} · ${failed ? 'failed' : 'succeeded'} in ${duration(e.duration_ms)}`,
    `<div class="kv detail-kv">
      ${kv('App', esc(e.app_name || appName(e.app_id)))}${kv('User', esc(e.user_name || (e.user_id ? 'Deleted user' : 'App service')))}
      ${kv('Key', esc(e.key_name || e.key_id || 'Unknown key'))}${kv('Alias', `<span class="mono">${esc(e.model ?? '—')}</span>`)}
      ${kv('Upstream', e.upstream_model ? `<span class="mono">${esc(providerName(e.provider))} · ${esc(e.upstream_model)}</span>` : '<span class="muted">Not routed</span>')}
      ${kv('Account', esc(e.account_name || e.account_id || '—'))}
      ${kv('Status', `${badge(String(e.status ?? '—'), failed ? 'error' : 'ok', false)}${e.error_code ? ` <span class="mono">${esc(e.error_code)}</span>` : ''}`)}
      ${kv('Attempts', `${fmt(e.attempts)}${e.attempts > 1 ? ' <span class="cell-sub">failed over</span>' : ''}`)}
      ${kv('Mode', e.stream ? 'Streaming' : 'Non-streaming')}${kv('Latency', duration(e.duration_ms))}
      ${kv('Input tokens', n(e.input_tokens))}${kv('Output tokens', n(e.output_tokens))}
      ${kv('Cached read', n(e.cached_tokens))}${kv('Cache write', n(e.cache_write_tokens))}
      ${kv('Reasoning', n(e.reasoning_tokens))}${kv('Total tokens', e.total_tokens == null ? '<span class="muted">Not reported</span>' : fmt(e.total_tokens))}
      ${kv('Web searches', n(e.web_searches))}${kv('Cost', e.cost == null ? '<span class="muted">—</span>' : usd(e.cost))}
    </div>
    <p class="detail-lead">Show every request with the same…</p>
    <div class="row-actions wrap">${drill('app', e.app_id, 'App')}${drill('user', e.user_id, 'User')}${drill('key', e.key_id, 'Key')}${drill('model', e.model, 'Alias')}${drill('upstream', e.upstream_model, 'Upstream model')}${drill('account', e.account_id, 'Account')}${drill('error', e.error_code, 'Error code')}</div>
    <div class="modal-footer">${button('copy-event-id', 'Copy request ID', { ico: 'copy', id: e.id })}<button type="button" class="button primary" data-action="close-modal">Close</button></div>`, true);
}

// Drill into one value of a breakdown: filter the whole page to it and move
// the breakdown to the next dimension that is not filtered yet.
async function drillInto(id) {
  const [dimId, ...rest] = id.split('|');
  const dim = usageDimOf(dimId), value = rest.join('|');
  filters[dim.filter] = value; filters.offset = '0';
  if (dim.filter === 'user_id') filters.app_id = state.users.find(x => x.id === value)?.app_id ?? filters.app_id;
  if (dim.filter === 'key_id') filters.app_id = state.keys.find(x => x.id === value)?.app_id ?? filters.app_id;
  if (dim.filter === 'error_code') filters.status = 'error';
  const next = USAGE_DIMS.slice(USAGE_DIMS.indexOf(dim) + 1).concat(USAGE_DIMS).find(d => !filters[d.filter] && d.id !== 'error');
  if (next) usageDim = next.id;
  if (page !== 'usage') location.hash = 'usage';
  await load();
}

// ---------------------------------------------------------------------------
// Models: aliases + prices
// ---------------------------------------------------------------------------
function modelsPage() {
  const priced = new Set(state.prices.map(p => p.model));
  const aliasCols = [
    { label: 'Alias', render: a => `<div class="cell-title mono">${esc(a.alias)}</div>${a.description ? `<div class="cell-sub">${esc(a.description)}</div>` : ''}` },
    { label: 'Kind', render: a => tag(a.kind, a.kind === 'embedding' ? 'info' : '') },
    { label: 'Targets (in failover order)', render: a => `<ol class="targets">${a.targets.map(t => `<li><span class="prov ${esc(t.provider)} xs">${esc(providerName(t.provider)[0])}</span><span class="mono">${esc(t.model)}</span>${priced.has(t.model) ? '' : tag('no price', 'warn')}</li>`).join('')}</ol>` },
    { label: 'Used by', render: a => { const n = state.apps.filter(x => x.default_model === a.alias).length; return n ? `${n} app${n === 1 ? '' : 's'}` : '<span class="muted">—</span>'; } },
    { label: '', cls: 'actions', render: a => `<div class="row-actions">${a.builtin ? tag('built-in') : ''}${canOwn() ? button('edit-alias', 'Edit', { id: a.alias, small: true }) + button('delete-alias', 'Delete', { id: a.alias, small: true, tone: 'danger' }) : ''}</div>` },
  ];
  const priceCols = [
    { label: 'Upstream model', render: p => `<div class="cell-title mono">${esc(p.model)}</div><div class="cell-sub">${esc(providerName(p.provider))}</div>` },
    { label: 'Input', cls: 'num', render: p => rate(p.input) },
    { label: 'Cached read', cls: 'num', render: p => rate(p.cache_read) },
    { label: 'Cache write', cls: 'num', render: p => rate(p.cache_write) },
    { label: 'Output', cls: 'num', render: p => rate(p.output) },
    { label: 'Long context', render: p => p.long_threshold ? `<span class="nowrap">&gt; ${compact(p.long_threshold)} tokens</span><div class="cell-sub">${rate(p.long_input)} in · ${rate(p.long_output)} out</div>` : '<span class="muted">—</span>' },
    ...(canOwn() ? [{ label: '', cls: 'actions', render: p => `<div class="row-actions">${button('edit-price', 'Edit', { id: p.model, small: true })}${button('delete-price', 'Delete', { id: p.model, small: true, tone: 'danger' })}</div>` }] : []),
  ];
  if (!catalog && !catalogLoading) void loadCatalog();
  const usedIn = m => state.aliases.filter(a => a.targets.some(t => t.provider === m.provider && t.model === m.model)).map(a => a.alias);
  const acctName = id => state.accounts.find(a => a.id === id)?.name ?? id;
  const availCols = [
    { label: 'Upstream model', render: m => `<div class="cell-title mono">${esc(m.model)}</div><div class="cell-sub">${esc(m.display_name || providerName(m.provider))}</div>` },
    { label: 'Kind', render: m => tag(m.kind, m.kind === 'embedding' ? 'info' : '') },
    { label: 'Price per 1M (in · out)', render: m => { const p = priceOf(m.model); return p ? `<span class="nowrap">${rate(p.input)} · ${rate(p.output)}</span>` : canOwn() ? button('price-for', 'Set price', { id: `${m.provider}|${m.model}`, small: true }) : tag('no price', 'warn'); } },
    { label: 'Accounts', render: m => `<span title="${esc(list(m.accounts).map(acctName).join(', '))}">${list(m.accounts).length === state.accounts.filter(a => a.provider === m.provider && a.enabled).length ? 'All' : list(m.accounts).map(acctName).map(esc).join(', ')}</span>` },
    { label: 'In aliases', render: m => { const u = usedIn(m); return u.length ? u.map(a => `<span class="mono">${esc(a)}</span>`).join(', ') : '<span class="muted">—</span>'; } },
  ];
  const avail = (catalog?.models ?? []).slice().sort((a, b) => a.provider.localeCompare(b.provider) || a.kind.localeCompare(b.kind) || a.model.localeCompare(b.model));
  const catErrors = [...(catalog?.failed ? [catalog.failed] : []), ...(catalog?.errors ?? []).map(e => `${acctName(e.account_id)}: ${e.message}`)];
  const availBody = !catalog ? empty('Loading models…', 'Asking each upstream account which models its key can call.')
    : (catErrors.length ? `<div class="callout warn">${catErrors.map(e => `<div>${esc(e)}</div>`).join('')}</div>` : '') +
      (avail.length ? table(availCols, avail) : empty('No models found', 'Add an enabled upstream account with a working key.'));
  return pageHead('Models', 'Aliases clients call, the upstream models behind them, and what each token costs.', canOwn() ? `${button('new-price', 'Add price', { ico: 'plus' })}${button('new-alias', 'Add alias', { tone: 'primary', ico: 'plus' })}` : tag('Read-only')) +
    panel(`Model aliases <span class="count">${state.aliases.length}</span>`, 'The first target is preferred; the gateway fails over down the list.', state.aliases.length ? table(aliasCols, state.aliases) : empty('No aliases', 'Add an alias so clients have a model to call.')) +
    panel(`Available upstream models <span class="count">${avail.length}</span>`, `What your accounts' keys can call right now${catalog?.fetchedAt ? `, checked ${relative(catalog.fetchedAt)}` : ''}.`, availBody, button('refresh-models', 'Refresh', { small: true, ico: 'refresh' })) +
    panel(`Price table <span class="count">${state.prices.length}</span>`, 'USD per 1M tokens. Above the long-context threshold the whole request is billed at long rates.', state.prices.length ? table(priceCols, state.prices) : empty('No prices', 'Requests to unpriced models are recorded with zero cost.')) +
    note(`Clients may also call <code>anthropic/&lt;model&gt;</code> or <code>openai/&lt;model&gt;</code> directly when an app or key allowlist contains that ref or <code>&lt;provider&gt;/*</code>. A model missing from the price table costs $0.${canOwn() ? '' : ` ${OWNER_ONLY} Ask them to add an alias or price.`}`);
}

// ---------------------------------------------------------------------------
// Upstream accounts
// ---------------------------------------------------------------------------
function accountsPage() {
  const cols = [
    { label: 'Account', render: a => `<div class="cell-title with-icon"><span class="prov ${esc(a.provider)}">${esc(providerName(a.provider)[0])}</span><span>${esc(a.name)} ${a.managed === 'env' ? tag('env', 'info') : ''}<span class="cell-sub">${esc(providerName(a.provider))}${a.base_url ? ` · <span class="mono">${esc(a.base_url)}</span>` : ''}</span></span></div>` },
    { label: 'Priority', cls: 'num', render: a => fmt(a.priority) },
    { label: 'Status', render: a => { const s = accountState(a); return `${badge(s.label, s.tone)}<div class="cell-sub wrap">${esc(s.detail)}</div>`; } },
    { label: 'Month spend', render: a => a.budget != null ? `<div class="spend">${bar((a.month_spend ?? 0) / a.budget, (a.month_spend ?? 0) >= a.budget ? 'error' : '')}<span>${usd(a.month_spend ?? 0)} / ${usd(a.budget)}</span></div>` : `${usd(a.month_spend, '$0.00')}<div class="cell-sub">No budget</div>` },
    { label: 'Credit left', render: a => creditCell(a) + consoleStatus(a) },
    { label: 'Last error', render: a => a.last_error ? `<div class="error-code wrap" title="${esc(a.last_error)}">${esc(a.last_error)}</div><div class="cell-sub">${time(a.last_error_at)}</div>` : '<span class="muted">None</span>' },
    ...(!canOwn() ? [] : [{ label: '', cls: 'actions', render: a => `<div class="row-actions">${a.status !== 'ok' || a.cooldown_until > Date.now() ? button('reset-account', 'Reset', { id: a.id, small: true }) : ''}${button('test-account', 'Test', { id: a.id, small: true })}${button('sync-credit', 'Sync', { id: a.id, small: true, ico: 'refresh', extra: 'title="Fetch credit and spend from the provider now"' })}${menu(
      (['anthropic', 'openai'].includes(a.provider) ? menuItem('import-billing', a.console ? 'Re-import billing session' : 'Import billing session', { id: a.id, extra: 'title="Paste a billing request copied from your own signed-in browser"' }) : '') +
      (a.console ? menuItem('disconnect-console', 'Disconnect billing session', { id: a.id }) : '') +
      menuItem('edit-account', 'Edit account', { id: a.id }) +
      (a.managed === 'env' ? '' : menuItem('delete-account', 'Delete account', { id: a.id, tone: 'danger' })))}</div>` }]),
  ];
  const counts = state.accounts.reduce((acc, a) => { const t = accountState(a).tone; acc[t] = (acc[t] ?? 0) + 1; return acc; }, {});
  const summary = [['ok', 'healthy'], ['warn', 'degraded'], ['error', 'failing'], ['off', 'off']].filter(([t]) => counts[t]).map(([t, l]) => badge(`${counts[t]} ${l}`, t)).join(' ');
  const add = canOwn() ? button('new-account', 'Add account', { tone: 'primary', ico: 'plus' }) : '';
  return pageHead('Upstream accounts', 'API keys the gateway owns, tried in priority order (lower first) with automatic failover.', add || tag('Read-only')) +
    panel(`Accounts <span class="count">${state.accounts.length}</span>`, summary, state.accounts.length ? table(cols, state.accounts) : empty('No upstream accounts', 'Add an Anthropic or OpenAI API key. Keys from SLUICE_ANTHROPIC_API_KEYS and SLUICE_OPENAI_API_KEYS appear here automatically.', add)) +
    (canOwn() ? '' : note(`${OWNER_ONLY} Accounts, their keys and billing sessions are managed by the gateway owner; tell them when an account is failing.`)) +
    note('Keys are encrypted at rest and never shown again. <strong>Cooldown</strong> follows a rate limit or outage and clears by itself. <strong>Exhausted</strong> means credit or a spend cap ran out; it is retried after the date shown. <strong>Disabled</strong> means the provider rejected the key. <strong>Reset</strong> clears all three. Accounts badged <code>env</code> take their key from the server environment; everything else can be changed here. <strong>Import billing session</strong> works for Anthropic and OpenAI: sign in in your own browser, copy one billing request as cURL, and the gateway reads the balance (including Anthropic grants and expiry dates) with that session every sync interval until the provider ends it; <strong>Reconnect needed</strong> then asks for a fresh import and the last good balance stays. <strong>Credit left</strong> is estimated between successful reads. <strong>From provider</strong> means OpenAI returned the balance itself. <strong>Provider spend</strong> means you entered the balance and the gateway subtracts the cost the provider reports for the whole organization, read with an admin key; reports are daily and lag a few hours, so the gateway\'s own tracking covers the gap. <strong>Gateway estimate</strong> subtracts only the cost this gateway tracked, so spend made elsewhere with the same account is missed; add an admin key or re-enter the balance from the console to correct it.');
}

// ---------------------------------------------------------------------------
// Portal access
// ---------------------------------------------------------------------------
// Page-local view state: which role tab and the search text.
let access = { tab: 'all', q: '' };
const ROLE_ORDER = { superadmin: 0, admin: 1, member: 2 };
const ACCESS_TABS = [['all', 'Everyone'], ['admin', 'Admins'], ['member', 'Members'], ['removed', 'Removed']];
const inTab = (u, tab) => tab === 'all' ? true : tab === 'removed' ? !u.active : u.active && (tab === 'admin' ? u.role !== 'member' : u.role === 'member');
const initials = email => email.split('@')[0].split(/[._-]+/).filter(Boolean).slice(0, 2).map(w => w[0]).join('').toUpperCase() || '?';

function roleCell(u) {
  if (u.role === 'superadmin') return tag('Superadmin', 'info');
  if (!canOwn() || !u.active) return u.role === 'admin' ? tag('Admin', 'ok') : tag('Member · read-only');
  // The superadmin switches roles right here, in one click.
  return `<div class="segmented role-switch" role="group" aria-label="Role of ${esc(u.email)}">${[['member', 'Member'], ['admin', 'Admin']].map(([r, t]) =>
    `<button type="button" class="seg ${u.role === r ? 'on' : ''}" aria-pressed="${u.role === r}" ${u.role === r ? 'disabled' : ''} data-action="set-portal-role" data-email="${esc(u.email)}" data-role="${r}">${t}</button>`).join('')}</div>`;
}

function portalAccessPage() {
  const all = [...state.portalUsers].sort((a, b) => (b.active - a.active) || (ROLE_ORDER[a.role] - ROLE_ORDER[b.role]) || (b.last_login_at ?? 0) - (a.last_login_at ?? 0) || a.email.localeCompare(b.email));
  const q = access.q.trim().toLowerCase();
  const users = all.filter(u => inTab(u, access.tab) && (!q || u.email.toLowerCase().includes(q)));
  const me = state.portalUser.email;
  const cols = [
    { label: 'Person', render: u => `<div class="cell-title with-icon"><span class="avatar sm">${esc(initials(u.email))}</span><span>${esc(u.email)}${u.email === me ? ` ${tag('You')}` : ''}<span class="cell-sub">${u.last_login_at ? `Signed in ${esc(relative(u.last_login_at))}` : 'Never signed in'}</span></span></div>` },
    { label: 'Role', render: roleCell },
    { label: 'Signs in with', render: signInCell },
    { label: 'Status', render: u => badge(u.active ? 'Active' : 'Removed', u.active ? 'ok' : 'off') },
    ...(!canOwn() ? [] : [{ label: '', cls: 'actions', render: u => u.role === 'superadmin' ? '<span class="muted">Owner</span>'
      : `<div class="row-actions">${button('set-portal-password', u.hasPassword ? 'Reset password' : 'Set password', { small: true, extra: `data-email="${esc(u.email)}"` })}${u.active ? button('remove-portal-user', 'Remove', { small: true, tone: 'danger', extra: `data-email="${esc(u.email)}"` })
        : button('restore-portal-user', 'Restore', { small: true, extra: `data-email="${esc(u.email)}"` })}</div>` }]),
  ];
  const counts = Object.fromEntries(ACCESS_TABS.map(([t]) => [t, all.filter(u => inTab(u, t)).length]));
  const tabs = `<div class="segmented" role="group" aria-label="Show">${ACCESS_TABS.map(([t, label]) =>
    `<button type="button" class="seg ${access.tab === t ? 'on' : ''}" aria-pressed="${access.tab === t}" data-action="access-tab" data-id="${t}">${label} <span class="seg-count">${counts[t]}</span></button>`).join('')}</div>`;
  const search = `<input class="filter search" type="search" placeholder="Search email" aria-label="Search people" value="${esc(access.q)}" data-access-search>`;
  const body = users.length ? table(cols, users, 'portal-users')
    : all.length ? empty('Nobody here', q ? `No one matches “${esc(access.q)}”.` : 'No one in this group yet.')
    : empty('No portal users', 'The owner account is created on the first visit to this console.');
  if (canOwn() && !si.loaded && !si.loading) void loadSignIn();
  return pageHead('Portal access', 'Who can sign in to this console, and what they can do.',
      canOwn() ? button('add-admin', 'Add person', { tone: 'primary', ico: 'plus' }) : tag('Read-only')) +
    `<div class="role-summary">${roleCard('admin', counts.admin, 'Approve requests, manage apps, users and keys. Upstream accounts, models and prices are read-only.')}${roleCard('member', counts.member, 'Read-only. See their own keys and usage, and file requests. People who join through single sign-on start here.')}</div>` +
    `<div class="filters">${tabs}${search}</div>` +
    panel(`People <span class="count">${users.length}</span>`, '', body) +
    note('Only you (the superadmin) decide who is an admin. A role change applies at once, even to open sessions. Removing access or resetting a password signs that person out immediately. Every change is recorded in the audit log.');
}

function signInCell(u) {
  const ways = [u.hasPassword ? 'Password' : '', u.sso ? 'Single sign-on' : ''].filter(Boolean);
  return ways.length ? esc(ways.join(' · ')) : '<span class="muted">Single sign-on only</span>';
}

function roleCard(role, n, text) {
  return `<div class="role-card"><div class="role-card-head"><strong>${role === 'admin' ? 'Admins' : 'Members'}</strong><span class="role-card-n">${fmt(n)}</span></div><p>${esc(text)}</p></div>`;
}

const PASSWORD_HINT = '10 to 256 characters.';
const passwordInput = (label, name, { hint = '', required = true, autocomplete = 'new-password', min = true, generate = false } = {}) =>
  `<div class="field"><label for="f-${name}">${label}</label><input id="f-${name}" name="${name}" type="password" ${required ? 'required' : ''} ${min ? 'minlength="10"' : ''} maxlength="256" autocomplete="${autocomplete}">${hint ? `<small>${hint}</small>` : ''}${generate ? `<div class="row-actions">${button('generate-password', 'Generate a password', { small: true })}</div>` : ''}</div>`;

// randomPassword draws 20 characters from letters and digits that are hard to
// confuse (no 0/O, 1/l/I), about 115 bits. Bytes that would bias the choice
// are thrown away.
const PASSWORD_ALPHABET = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789';
function randomPassword(length = 20) {
  const n = PASSWORD_ALPHABET.length, limit = 256 - (256 % n);
  let out = '';
  while (out.length < length) {
    for (const b of crypto.getRandomValues(new Uint8Array(length * 2))) {
      if (b < limit && out.length < length) out += PASSWORD_ALPHABET[b % n];
    }
  }
  return out;
}

function addAdminModal() {
  const members = state.portalUsers.filter(u => u.role === 'member' && u.active);
  const sso = Boolean(si.data?.enabled);
  showModal('Add a person', 'Give someone access to this console, or change the role of someone who already has it.', `<form data-form="portal-user">
    <div class="field"><label for="f-email">Email</label><input id="f-email" name="email" type="email" required maxlength="254" placeholder="name@example.com" autocomplete="off" list="member-emails">
      <datalist id="member-emails">${members.map(u => `<option value="${esc(u.email)}"></option>`).join('')}</datalist>
      ${members.length ? `<small>Start typing to pick one of ${members.length} member${members.length === 1 ? '' : 's'}.</small>` : ''}</div>
    ${members.length ? `<div class="field"><span class="field-label">Or promote a member</span><div class="pick-list">${members.slice(0, 8).map(u =>
      `<button type="button" class="pick" data-action="pick-email" data-email="${esc(u.email)}"><span class="avatar sm">${esc(initials(u.email))}</span>${esc(u.email)}</button>`).join('')}</div></div>` : ''}
    <fieldset class="field role-choice"><legend>Role</legend>
      <label class="choice"><input type="radio" name="role" value="admin" checked><span><strong>Admin</strong><small>Approves requests and manages apps, users and keys.</small></span></label>
      <label class="choice"><input type="radio" name="role" value="member"><span><strong>Member</strong><small>Read-only access to their own keys and usage.</small></span></label>
    </fieldset>
    ${passwordInput('Starting password', 'password', { required: false, generate: true, hint: `${PASSWORD_HINT} Tell it to them yourself; they can change it after signing in. ${sso ? 'Leave blank if they will use single sign-on.' : 'Needed for someone new.'} Blank keeps the password of someone who already has access.` })}
    ${footer('Save access')}</form>`);
}

function portalPasswordModal(email) {
  const u = state.portalUsers.find(x => x.email === email);
  showModal(u?.hasPassword ? 'Reset password' : 'Set a password', `For <strong>${esc(email)}</strong>. They are signed out everywhere and sign in with the new password.`, `<form data-form="portal-password" data-id="${esc(email)}">
    ${passwordInput('New password', 'password', { generate: true, hint: `${PASSWORD_HINT} Tell it to them yourself; the gateway does not send it.` })}
    ${passwordInput('Confirm password', 'confirm')}
    ${footer('Set password')}</form>`);
}

// ---------------------------------------------------------------------------
// Settings: Telegram approvals bot and browser notifications (admins)
// ---------------------------------------------------------------------------
let tg = { loaded: false, loading: false, error: '', data: null, link: null };

let tgSeq = 0;
async function loadTelegram() {
  const seq = ++tgSeq;
  tg.loading = true; tg.error = '';
  try {
    const data = await api('/telegram');
    if (seq !== tgSeq) return;
    tg.data = data;
  } catch (error) {
    if (seq !== tgSeq) return;
    tg.error = error.message;
  }
  tg.loading = false; tg.loaded = true;
  if (page === 'settings' && !modal.open) render();
}

function telegramStatus(bot) {
  if (bot.last_error) return `${badge('Not receiving', 'error')}<div class="cell-sub">${esc(bot.last_error)}${bot.last_error_at ? ` · ${esc(relative(bot.last_error_at))}` : ''}</div>`;
  if (bot.last_ok_at) return `${badge('Connected', 'ok')}<div class="cell-sub">Last contact ${esc(relative(bot.last_ok_at))}</div>`;
  return `${badge('Starting', 'warn')}<div class="cell-sub">Waiting for the first contact with Telegram.</div>`;
}

function telegramCard() {
  if (!tg.loaded) return panel('Telegram approvals', '', `<p class="muted pad">${tg.loading ? 'Loading…' : ''}</p>`);
  if (tg.error) return panel('Telegram approvals', '', `<div class="banner error">${esc(tg.error)}</div>`);
  const { available, bot, bot_url: botUrl, links } = tg.data;
  if (!available) return panel('Telegram approvals', '', note('The Telegram bot is not available in this gateway build.'));
  const me = state.portalUser.email.toLowerCase();
  const mine = links.filter(l => l.email.toLowerCase() === me);
  const sub = 'Get a message for every new access request, approve or reject it from Telegram, and get the API key back there to share.';
  let body = '';
  if (!bot) {
    body = canOwn()
      ? `<ol class="steps"><li>In Telegram, open <a class="text-link" href="https://t.me/BotFather" target="_blank" rel="noopener noreferrer">@BotFather</a>, send <code>/newbot</code> and follow the prompts.</li><li>Paste the token it gives you below. The gateway checks it with Telegram, stores it encrypted and never shows it again.</li></ol>
        <form class="inline-form" data-form="telegram-bot"><div class="field grow"><label for="tg-token">Bot token</label><input id="tg-token" name="token" type="password" required maxlength="128" placeholder="123456789:AA…" autocomplete="off" spellcheck="false"></div><button class="button primary" type="submit">Connect bot</button><p id="telegram-error" class="error-text" role="alert"></p></form>`
      : empty('No bot connected', 'The owner (superadmin) connects a Telegram bot here first. You can then link your own Telegram chat.');
  } else {
    body = `<div class="kv"><div><span class="kv-label">Bot</span><a class="text-link mono" href="${esc(botUrl)}" target="_blank" rel="noopener noreferrer">@${esc(bot.username)}</a>${bot.name ? `<div class="cell-sub">${esc(bot.name)}</div>` : ''}</div>
      <div><span class="kv-label">Status</span>${telegramStatus(bot)}</div>
      <div><span class="kv-label">Connected by</span>${esc(bot.configured_by)}<div class="cell-sub">${esc(time(bot.configured_at))}</div></div></div>`;
    body += `<div class="tg-link"><div><h3>Your Telegram</h3><p class="muted">${mine.length ? `Linked: ${mine.map(l => esc(l.tg_username ? `@${l.tg_username}` : l.tg_name || String(l.chat_id))).join(', ')}. New requests arrive there.` : 'Link your private chat with the bot to get requests there.'}</p></div>${button('telegram-link', mine.length ? 'Link another chat' : 'Link my Telegram', { tone: mine.length ? '' : 'primary', ico: 'send' })}</div>`;
    if (tg.link) body += `<div class="banner info" id="telegram-link-banner">Open <a class="text-link" href="${esc(tg.link.url)}" target="_blank" rel="noopener noreferrer">this link</a> on the phone or computer where you use Telegram and press <strong>Start</strong>. It works once and expires ${esc(relative(tg.link.expires_at))}.</div>`;
    const cols = [
      { label: 'Admin', render: l => `<div class="cell-title">${esc(l.email)}</div><div class="cell-sub">${esc(ROLE_LABEL[l.role] ?? 'No portal access')}</div>` },
      { label: 'Telegram', render: l => `${l.tg_username ? `<span class="mono">@${esc(l.tg_username)}</span>` : esc(l.tg_name || '—')}<div class="cell-sub mono">chat ${esc(String(l.chat_id))}</div>` },
      { label: 'Linked', render: l => time(l.linked_at) },
      { label: 'Gets requests', render: l => (l.active && (l.role === 'admin' || l.role === 'superadmin')) ? badge('Yes', 'ok') : badge('No, not an admin', 'off') },
      { label: '', cls: 'actions', render: l => `<div class="row-actions">${button('telegram-unlink', 'Unlink', { id: String(l.chat_id), small: true, tone: 'danger' })}</div>` },
    ];
    body += links.length ? `<h3 class="sub-head">${canOwn() ? 'Linked chats' : 'Your linked chats'} <span class="count">${links.length}</span></h3>${table(cols, links)}` : '';
    if (canOwn()) body += `<details class="tg-replace"><summary>Replace or disconnect the bot</summary>
      <form class="inline-form" data-form="telegram-bot"><div class="field grow"><label for="tg-token">New bot token</label><input id="tg-token" name="token" type="password" required maxlength="128" placeholder="123456789:AA…" autocomplete="off" spellcheck="false"><small>A new token for @${esc(bot.username)} keeps every linked chat. A different bot unlinks everyone.</small></div><button class="button" type="submit">Replace token</button><p id="telegram-error" class="error-text" role="alert"></p></form>
      <div class="row-actions">${button('telegram-disconnect', 'Disconnect bot', { tone: 'danger' })}</div></details>`;
  }
  return panel('Telegram approvals', sub, body, bot ? tag(bot.last_error ? 'Attention' : 'On', bot.last_error ? 'warn' : 'ok') : '') +
    note('Only admins and the superadmin can link a chat, and every button press is checked against their current role. Keys sent in Telegram are hidden behind a spoiler and the message deletes itself after 30 minutes; the requester always sees the key on their Requests page. Every Telegram decision is in the audit log, marked <em>via Telegram</em>.');
}

// Approval emails (through SMTP or Azure Communication Services), configured on the server.
let em = { loaded: false, loading: false, error: '', data: null };
async function loadEmail() {
  if (em.loading) return;
  em.loading = true; em.error = '';
  try { em.data = await api('/email'); } catch (error) { em.error = error.message; }
  em.loading = false; em.loaded = true;
  if ((page === 'settings' || page === 'access-requests') && !modal.open) render();
}
function emailRecipients(requester) {
  const cc = [...new Set([em.data?.superadmin, state.portalUser.email].filter(Boolean).map(x => x.toLowerCase()))].filter(x => x !== requester.toLowerCase());
  return `${esc(requester)}${cc.length ? `, cc ${esc(cc.join(', '))}` : ''}`;
}
function emailCard() {
  const title = 'Approval emails';
  if (!em.loaded) return panel(title, '', `<p class="muted pad">${em.loading ? 'Loading…' : ''}</p>`);
  if (em.error) return panel(title, '', `<div class="banner error">${esc(em.error)}</div>`);
  const sub = 'When a request is approved, here or from Telegram, the requester gets the key by email, with the owner and the approving admin copied.';
  if (!em.data.enabled) return panel(title, sub, note('Email is off. The owner sets <code>SLUICE_EMAIL_FROM</code> and a mail server, <code>SLUICE_SMTP_URL</code> (any SMTP server) or <code>SLUICE_ACS_CONNECTION_STRING</code> (Azure Communication Services), in the gateway environment.'), tag('Off', 'off'));
  const cc = em.data.cc.length ? em.data.cc.map(esc).join(', ') : '—';
  const via = { smtp: 'SMTP', acs: 'Azure Communication Services' }[em.data.transport] ?? em.data.transport ?? '';
  const body = `<div class="kv"><div><span class="kv-label">From</span><span class="mono">${esc(em.data.from)}</span><div class="cell-sub" data-email-transport="${esc(em.data.transport ?? '')}">Sent through ${esc(via)}</div></div>
    <div><span class="kv-label">To</span>The requester</div>
    <div><span class="kv-label">Copied when you approve</span>${cc}</div></div>
    ${canOwn() ? `<div class="tg-link"><div><p class="muted">Send a test email to ${esc(state.portalUser.email)} to check delivery.</p></div><div class="row-actions">${button('email-test', 'Send a test email', { ico: 'send' })}</div></div>` : ''}`;
  return panel(title, sub, body, tag('On', 'ok')) +
    note('The email carries the full key, so anyone who can read those inboxes can use it. Each email is in the audit log (<em>email.key_sent</em> or <em>email.key_failed</em>), without the key.');
}

function notificationsCard() {
  const supported = 'Notification' in window;
  const perm = supported ? Notification.permission : 'unsupported';
  const on = notifyEnabled();
  let status, action = '';
  if (!supported) status = badge('Not supported in this browser', 'off');
  else if (perm === 'denied') status = `${badge('Blocked', 'error')}<div class="cell-sub">Allow notifications for this site in your browser settings, then reload.</div>`;
  else if (on && perm === 'granted') { status = badge('On', 'ok'); action = button('notify-off', 'Turn off') + button('notify-test', 'Send a test', { ico: 'bell' }); }
  else { status = badge('Off', 'off'); action = button('notify-on', 'Turn on', { tone: 'primary', ico: 'bell' }); }
  return panel('Browser notifications', 'A desktop notification when a new access request comes in, while this console is open in a tab (even in the background).',
    `<div class="tg-link"><div>${status}</div><div class="row-actions">${action}</div></div>`) ;
}

// Sign-in: the owner sets up single sign-on through an OpenID Connect provider.
let si = { loaded: false, loading: false, error: '', data: null, test: null };
async function loadSignIn() {
  if (si.loading) return;
  si.loading = true; si.error = '';
  try { si.data = await api('/signin'); } catch (error) { si.error = error.message; }
  si.loading = false; si.loaded = true;
  if ((page === 'settings' || page === 'portal-access') && !modal.open) render();
}

// Everyone, members included, changes their own password from the sidebar.
function changePasswordModal() {
  showModal('Change your password', 'You stay signed in here. Every other browser signed in as you is signed out.', `<form data-form="change-password">
    ${passwordInput('Current password', 'current', { autocomplete: 'current-password', min: false })}
    ${passwordInput('New password', 'new', { hint: PASSWORD_HINT })}
    ${passwordInput('Confirm new password', 'confirm')}
    ${footer('Change password')}</form>`);
}

const signInTestResult = () => !si.test ? '' : `<div class="banner ${si.test.ok ? 'info' : 'error'}" id="signin-test-result" role="status">${si.test.ok
  ? `The issuer answered. Its sign-in page is <span class="mono">${esc(si.test.authorization_endpoint)}</span>.`
  : `The issuer did not work: ${esc(si.test.error)}`}</div>`;

function signInCard() {
  const title = 'Single sign-on';
  if (!si.loaded) return panel(title, '', `<p class="muted pad">${si.loading ? 'Loading…' : ''}</p>`);
  if (si.error) return panel(title, '', `<div class="banner error">${esc(si.error)}</div>`);
  const d = si.data, on = d.enabled;
  const sub = 'Optional. Let people sign in through an OpenID Connect provider (Google, Microsoft Entra, Okta, Keycloak, Authentik and others). Passwords keep working.';
  const body = `<ol class="steps"><li>Register this gateway with your provider as a web application (confidential client).</li>
      <li>Give it this redirect URI: <code id="signin-redirect">${esc(d.redirect_uri)}</code> ${button('copy-code', 'Copy', { id: 'signin-redirect', small: true })}</li>
      <li>Paste the issuer URL, client ID and client secret below. The secret is stored encrypted and never shown again.</li></ol>
    <form class="inline-form" data-form="signin">
      <div class="field grow"><label for="f-issuer">Issuer URL</label><input id="f-issuer" name="issuer" type="url" required maxlength="500" value="${esc(d.issuer)}" placeholder="https://accounts.example.com" autocomplete="off" spellcheck="false"><small>Its <span class="mono">/.well-known/openid-configuration</span> must answer.</small></div>
      <div class="field grow"><label for="f-client_id">Client ID</label><input id="f-client_id" name="client_id" required maxlength="255" value="${esc(d.client_id)}" autocomplete="off" spellcheck="false"><small>From the provider's app registration.</small></div>
      <div class="field grow"><label for="f-client_secret">Client secret</label><input id="f-client_secret" name="client_secret" type="password" maxlength="1024" ${d.has_secret ? '' : 'required'} placeholder="${d.has_secret ? 'Saved' : ''}" autocomplete="off" spellcheck="false"><small>${d.has_secret ? 'Blank keeps the saved secret. A new issuer needs it again.' : 'Write-only.'}</small></div>
      <div class="field grow"><label for="f-label">Button label</label><input id="f-label" name="label" maxlength="40" value="${esc(d.label)}" placeholder="Continue with SSO"><small>Shown on the sign-in screen.</small></div>
      <div class="field grow"><label for="f-allowed_domains">Email domains that may join</label><input id="f-allowed_domains" name="allowed_domains" maxlength="2000" value="${esc(d.allowed_domains.join(', '))}" placeholder="example.com, example.org" autocomplete="off" spellcheck="false"><small>Anyone signing in with one of these domains becomes a read-only member. Blank: only people you added under Portal access.</small></div>
      <div class="row-actions">${button('signin-test', 'Test issuer')}<button class="button primary" type="submit">${on ? 'Save' : 'Turn on'}</button>${on ? button('signin-disable', 'Turn off', { tone: 'danger' }) : ''}</div>
      <p class="error-text" role="alert"></p></form>${signInTestResult()}`;
  return panel(title, sub, body, tag(on ? 'On' : 'Off', on ? 'ok' : 'off')) +
    note('The provider must send a verified email address. The first single sign-on links that person to their account here, so a later sign-in with the same email but another identity is refused. Every sign-in and every change here is in the audit log.');
}

function settingsPage() {
  if (!tg.loaded && !tg.loading) void loadTelegram();
  if (!em.loaded && !em.loading) void loadEmail();
  if (canOwn() && !si.loaded && !si.loading) void loadSignIn();
  return pageHead('Settings', 'How people sign in, where new access requests reach you, and how approved keys reach requesters.') +
    (canOwn() ? signInCard() : '') + telegramCard() + emailCard() + notificationsCard();
}

// ---------- new-request notifications ----------
// Admins poll a tiny summary every 30 s (also in background tabs) and get a
// browser notification for each newer pending request. The newest request
// already seen is remembered per browser, so several open tabs or a reload
// do not repeat it.
const NOTIFY_KEY = 'gateway-notify', SEEN_KEY = 'gateway-notified-request';
const prefs = {
  get: k => { try { return localStorage.getItem(k); } catch { return null; } },
  set: (k, v) => { try { localStorage.setItem(k, v); } catch { /* storage blocked */ } },
};
const notifyEnabled = () => prefs.get(NOTIFY_KEY) === 'on';
let notifyPrimed = false;

async function pollPending() {
  if (!state || isMember()) return;
  let sum;
  try { sum = await api('/requests/pending-summary'); } catch { return; }
  const newest = sum.newest;
  const first = !notifyPrimed;
  notifyPrimed = true;
  if (!newest) return;
  const seen = prefs.get(SEEN_KEY) ?? '', mark = `${newest.created_at}|${newest.id}`;
  if (mark === seen || newest.created_at < Number(seen.split('|')[0] || 0)) return;
  prefs.set(SEEN_KEY, mark);
  // What was already pending when this tab opened is on the Requests page;
  // only requests that arrive while it is open raise a notification.
  if (first) return;
  if (notifyEnabled() && 'Notification' in window && Notification.permission === 'granted') showRequestNotification(newest, sum.count);
  if (!document.hidden && !modal.open && !palette.open) void load();
}

function showRequestNotification(r, count) {
  const what = r.kind === 'app' ? `a new app “${r.app_name}”` : `a key on ${r.app_name}`;
  const more = count > 1 ? ` · ${count} open requests` : '';
  try {
    const n = new Notification('New access request', { body: `${r.email} asks for ${what}${r.reason ? `: “${r.reason}”` : ''}${more}`, tag: `request-${r.id}`, icon: '/platform/icon.svg' });
    n.onclick = () => { window.focus(); location.hash = 'access-requests'; n.close(); };
  } catch { /* some browsers only allow notifications from a service worker */ }
}

// ---------------------------------------------------------------------------
// Audit log (admins and the superadmin; append-only on the server)
// ---------------------------------------------------------------------------
const AUDIT_ACTIONS = [['', 'All actions'], ['auth.', 'Sign-ins'], ['request.', 'Access requests'], ['app.', 'Apps'], ['user.', 'App users'], ['key.', 'API keys'],
  ['account.', 'Upstream accounts'], ['alias.', 'Model aliases'], ['price.', 'Prices'], ['portal_user.', 'Portal access'], ['telegram.', 'Telegram']];
const VIA_LABEL = { portal: 'console', telegram: 'Telegram', cli: 'server CLI', system: 'system' };
let audit = { events: [], hasMore: false, nextBefore: 0, actor: '', action: '', loaded: false, loading: false, error: '' };

let auditSeq = 0;
async function loadAudit(more = false) {
  if (more && audit.loading) return;
  const seq = ++auditSeq;
  audit.loading = true; audit.error = '';
  const q = new URLSearchParams({ limit: '50' });
  if (audit.actor) q.set('actor', audit.actor);
  if (audit.action) q.set('action', audit.action);
  if (more && audit.nextBefore) q.set('before', String(audit.nextBefore));
  try {
    const res = await api(`/audit?${q}`);
    if (seq !== auditSeq) return;
    audit.events = more ? [...audit.events, ...res.events] : res.events;
    audit.hasMore = res.has_more; audit.nextBefore = res.next_before ?? 0;
  } catch (error) {
    if (seq !== auditSeq) return;
    audit.error = error.message;
  }
  audit.loading = false; audit.loaded = true;
  if (page === 'audit') render();
}

// Starts the audit log over (new filters, page visit or refresh).
function resetAudit() {
  Object.assign(audit, { events: [], hasMore: false, nextBefore: 0, loaded: false, loading: false, error: '' });
  return loadAudit();
}

function auditDetails(e) {
  const d = e.details;
  if (d == null || (typeof d === 'object' && !Object.keys(d).length)) return '';
  return `<details class="audit-details"><summary>Details</summary><pre>${esc(JSON.stringify(d, null, 2))}</pre></details>`;
}

function auditPage() {
  if (!audit.loaded && !audit.loading) void loadAudit();
  const actors = [...new Set([...state.portalUsers.map(u => u.email), ...audit.events.map(e => e.actor_email).filter(Boolean)])].sort();
  const cols = [
    { label: 'When', render: e => `<span class="nowrap" title="${esc(fullTime(e.at))}">${time(e.at)}</span><div class="cell-sub">${esc(relative(e.at))}</div>` },
    { label: 'Who', render: e => `<div class="cell-title">${e.actor_email ? esc(e.actor_email) : '<span class="muted">No portal user</span>'}</div><div class="cell-sub">${esc([ROLE_LABEL[e.actor_role] ?? e.actor_role, `via ${VIA_LABEL[e.via] ?? e.via}`].filter(Boolean).join(' · '))}</div>` },
    { label: 'Action', render: e => tag(e.action, e.action === 'auth.denied' ? 'warn' : 'mono') },
    { label: 'What', render: e => `<div class="audit-what">${esc(e.summary)}</div>${e.target_id ? `<div class="cell-sub mono">${esc(e.target_id)}</div>` : ''}${auditDetails(e)}` },
    { label: 'From', render: e => e.ip ? `<span class="mono">${esc(e.ip)}</span>${e.user_agent ? `<div class="cell-sub truncate" title="${esc(e.user_agent)}">${esc(e.user_agent)}</div>` : ''}` : '<span class="muted">—</span>' },
  ];
  const f = select('audit-actor', [['', 'Anyone'], ...actors.map(a => [a, a])], audit.actor, 'Who', 'data-audit="actor"') +
    select('audit-action', AUDIT_ACTIONS, audit.action, 'Action', 'data-audit="action"');
  const body = audit.error ? `<div class="banner error">${esc(audit.error)}</div>`
    : !audit.loaded ? empty('Loading the audit log…', 'Reading the most recent changes.')
    : audit.events.length ? table(cols, audit.events, 'audit') : empty('Nothing recorded yet', audit.actor || audit.action ? 'No changes match these filters.' : 'Sign-ins and every change made in the console show up here.');
  const pager = audit.hasMore ? `<div class="pagination"><span>${fmt(audit.events.length)} shown</span>${button('audit-more', audit.loading ? 'Loading…' : 'Load older', { small: true, extra: audit.loading ? 'disabled' : '' })}</div>` : '';
  return pageHead('Audit log', 'Who changed what, and when. Entries cannot be edited or deleted.', button('refresh-audit', 'Refresh', { ico: 'refresh' })) +
    `<div class="filters">${f}</div>` +
    panel(`Events${audit.loaded ? ` <span class="count">${fmt(audit.events.length)}${audit.hasMore ? '+' : ''}</span>` : ''}`, '', body + pager) +
    note('Secrets never enter the log: API keys, provider keys and billing sessions are recorded only as their prefix or as “replaced”. Refused sign-ins are recorded once the identity provider has answered. Entries are kept for ever; usage retention does not remove them.');
}

// ---------------------------------------------------------------------------
// Docs (tiny markdown renderer: headings, fences, tables, lists, quotes)
// ---------------------------------------------------------------------------
function docsPage() {
  const tabs = `<nav class="segmented docs-tabs" aria-label="Guides">${Object.entries(GUIDES).map(([id, g]) =>
    `<a class="seg ${id === docGuide ? 'on' : ''}" href="#docs${id === 'api' ? '' : `/${id}`}" ${id === docGuide ? 'aria-current="page"' : ''}>${esc(g.label)}</a>`).join('')}</nav>`;
  return pageHead('Documentation', GUIDES[docGuide].sub,
    `${button('copy-endpoint', esc(state.baseUrl), { ico: 'copy', extra: 'title="Copy API base URL"' })}${button('download-docs', 'Markdown', { ico: 'download' })}${button('print-docs', 'Print / PDF', { ico: 'print' })}`) +
    (Object.keys(GUIDES).length > 1 ? `<div class="docs-tabs-row">${tabs}</div>` : '') +
    '<div class="docs-shell"><nav class="docs-toc" id="docs-toc" aria-label="On this page"></nav><article class="docs-content" id="docs-content" role="status">Loading the guide…</article></div>';
}
const slug = text => text.toLowerCase().replace(/`/g, '').replace(/[^a-z0-9\s-]/g, '').trim().replace(/\s+/g, '-');
function mdInline(value) {
  const parts = String(value).split(/(`[^`]+`)/g);
  return parts.map(part => {
    if (/^`[^`]+`$/.test(part)) return `<code>${esc(part.slice(1, -1))}</code>`;
    return esc(part).replace(/&lt;(https?:\/\/[^\s&]+)&gt;/g, '<a href="$1" target="_blank" rel="noopener noreferrer">$1</a>').replace(/\*\*(.+?)\*\*/g, '<strong>$1</strong>').replace(/(^|[\s(])_([^_]+)_(?=[\s).,;:]|$)/g, '$1<em>$2</em>')
      .replace(/\[([^\]]+)\]\((https?:\/\/[^)\s]+|#[^)\s]+)\)/g, (_m, text, href) => href.startsWith('#')
        ? `<a href="#doc-${href.slice(1)}" data-doc-link>${text}</a>`
        : `<a href="${href}" target="_blank" rel="noopener noreferrer">${text}</a>`);
  }).join('');
}
const mdCells = line => line.trim().replace(/^\|/, '').replace(/\|$/, '').split(/(?<!\\)\|/).map(c => c.trim().replace(/\\\|/g, '|'));
// A relative image path resolves against the guide's folder; anything that
// is not a plain path inside it (another host, ../, a scheme) is dropped.
const IMG_LINE = /^\s*!\[([^\]]*)\]\(([^)\s]+)\)\s*$/;
const imgSrc = (src, base) => /^[A-Za-z0-9_-][A-Za-z0-9_./-]*$/.test(src) && !src.split('/').includes('..') && base ? base + src : '';
function renderMarkdown(source, base = '') {
  const lines = source.replaceAll('\r\n', '\n').split('\n'), html = [], toc = [];
  let i = 0, n = 0;
  const isTable = k => lines[k]?.includes('|') && /^\s*\|?\s*:?-{3,}/.test(lines[k + 1] ?? '');
  const isBlock = k => /^\s*```|^#{1,6}\s|^\s*(?:[-*+]\s+|\d+\.\s+|>\s?)|^\s*---+\s*$/.test(lines[k] ?? '') || IMG_LINE.test(lines[k] ?? '') || isTable(k);
  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) { i++; continue; }
    const fence = /^\s*```([^\s`]*)/.exec(line);
    if (fence) {
      const code = []; i++;
      while (i < lines.length && !/^\s*```/.test(lines[i])) code.push(lines[i++]);
      i++;
      const id = `code-${++n}`;
      html.push(`<div class="code-block"><div class="code-head"><span>${esc(fence[1] || 'text')}</span><button type="button" class="button small ghost" data-action="copy-code" data-id="${id}">${icon('copy')}<span>Copy</span></button></div><pre><code id="${id}">${esc(code.join('\n'))}</code></pre></div>`);
      continue;
    }
    const h = /^(#{1,6})\s+(.+)$/.exec(line);
    if (h) {
      const depth = h[1].length, id = `doc-${slug(h[2])}`;
      if (depth === 2 || depth === 3) toc.push(`<a class="toc-${depth}" href="#${id}" data-doc-link>${esc(h[2].replace(/`/g, ''))}</a>`);
      html.push(`<h${depth} id="${id}">${mdInline(h[2])}</h${depth}>`); i++; continue;
    }
    if (/^\s*---+\s*$/.test(line)) { html.push('<hr>'); i++; continue; }
    const img = IMG_LINE.exec(line);
    if (img) {
      const src = imgSrc(img[2], base);
      if (src) html.push(`<figure class="doc-figure"><a href="${esc(src)}" target="_blank" rel="noopener"><img src="${esc(src)}" alt="${esc(img[1])}" loading="lazy"></a>${img[1] ? `<figcaption>${esc(img[1])}</figcaption>` : ''}</figure>`);
      i++; continue;
    }
    if (isTable(i)) {
      const head = mdCells(lines[i]); i += 2;
      const rows = [];
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) rows.push(mdCells(lines[i++]));
      html.push(`<div class="table-wrap"><table class="md">${head.some(c => c) ? `<thead><tr>${head.map(c => `<th>${mdInline(c)}</th>`).join('')}</tr></thead>` : ''}<tbody>${rows.map(r => `<tr>${head.map((_c, k) => `<td>${mdInline(r[k] ?? '')}</td>`).join('')}</tr>`).join('')}</tbody></table></div>`);
      continue;
    }
    const li = /^\s*(?:[-*+]|(\d+)\.)\s+(.+)$/.exec(line);
    if (li) {
      const ordered = Boolean(li[1]), items = [];
      while (i < lines.length) {
        const m = /^\s*(?:[-*+]|(\d+)\.)\s+(.+)$/.exec(lines[i]);
        if (!m || Boolean(m[1]) !== ordered) break;
        let text = m[2]; i++;
        while (i < lines.length && /^\s{2,}\S/.test(lines[i]) && !/^\s*(?:[-*+]|\d+\.)\s+/.test(lines[i])) text += ` ${lines[i++].trim()}`;
        items.push(`<li>${mdInline(text)}</li>`);
      }
      html.push(`<${ordered ? 'ol' : 'ul'}>${items.join('')}</${ordered ? 'ol' : 'ul'}>`); continue;
    }
    if (/^\s*>/.test(line)) {
      const q = [];
      while (i < lines.length && /^\s*>/.test(lines[i])) q.push(lines[i++].replace(/^\s*>\s?/, ''));
      const paras = q.join('\n').split(/\n\s*\n/).map(t => `<p>${mdInline(t.replace(/\n/g, ' '))}</p>`);
      html.push(`<blockquote>${paras.join('')}</blockquote>`); continue;
    }
    const para = [line]; i++;
    while (i < lines.length && lines[i].trim() && !isBlock(i)) para.push(lines[i++]);
    html.push(`<p>${mdInline(para.join(' '))}</p>`);
  }
  return { html: html.join('\n'), toc: toc.join('') };
}
const docsText = (id = docGuide) => docsMarkdown[id].replaceAll('{{SLUICE_BASE_URL}}', state?.baseUrl ?? `${location.origin}/v1`);
async function loadDocs(force = false) {
  const id = docGuide, guide = GUIDES[id];
  if (!$('#docs-content')) return;
  if (docsMarkdown[id] === undefined || force) {
    docsLoading[id] ??= fetch(guide.src, { cache: 'no-cache' }).then(async res => {
      if (!res.ok) throw new Error(`Could not load the guide (${res.status}).`);
      docsMarkdown[id] = await res.text();
    }).finally(() => { delete docsLoading[id]; });
    try { await docsLoading[id]; } catch (error) {
      if (docGuide === id) $('#docs-content').innerHTML = `<div class="banner error"><strong>The guide could not be loaded.</strong> ${esc(error.message)} ${button('retry-docs', 'Try again', { small: true })}</div>`;
      return;
    }
  }
  const target = $('#docs-content');
  if (!target || docGuide !== id) return;
  const out = renderMarkdown(docsText(id), guide.base ?? '');
  target.removeAttribute('role');
  target.innerHTML = out.html;
  $('#docs-toc').innerHTML = `<p class="toc-title">On this page</p>${out.toc}`;
}

// ---------------------------------------------------------------------------
// Render
// ---------------------------------------------------------------------------
// Members get a read-only view of their own keys and usage.
const MEMBER_NAV = [['overview', 'My usage'], ['keys', 'My keys'], ['access-requests', 'Requests'], ['docs', 'Docs']];
function memberOverview() {
  const c = chart();
  return pageHead('My usage', 'Requests, tokens and spend of the app users registered under your email.', rangeSelect()) +
    metrics() +
    `<div class="grid-2">${panel('Activity', c.sub, c.svg, c.tabs)}${panel('Spend by model', 'Client-facing alias', breakdown(state.usage.byModel, r => `<span class="mono">${esc(r.name || r.id)}</span>`))}</div>` +
    panel('Recent requests', 'Latest activity', eventsTable(state.usage.events.slice(0, 20)));
}
function memberKeys() {
  const cols = [
    { label: 'Name / key', render: k => `<div class="cell-title">${esc(k.name)}</div><div class="cell-sub mono">${esc(k.prefix)}…</div>` },
    { label: 'App', render: k => esc(appName(k.app_id)) },
    { label: 'Models', render: k => k.allowed_models == null ? '<span class="muted">App default</span>' : modelList(k.allowed_models) },
    { label: 'Budget', cls: 'num', render: k => budgetText(k.budget) },
    { label: 'Last used', render: k => `<span class="nowrap" title="${esc(fullTime(k.last_used_at))}">${time(k.last_used_at)}</span>` },
    { label: 'Expires', render: expiryText },
    { label: 'Status', render: keyStatus },
  ];
  const keys = [...state.keys].sort((a, b) => Boolean(a.revoked_at) - Boolean(b.revoked_at) || (b.created_at ?? 0) - (a.created_at ?? 0));
  return pageHead('My keys', `Use them with base URL <code>${esc(state.baseUrl)}</code>.`) +
    panel(`Keys <span class="count">${keys.filter(k => !k.revoked_at && !isExpired(k)).length} active</span>`, '', keys.length ? table(cols, keys) : empty('No keys yet', 'Request a key for one of the shared apps; it appears here once an admin approves it.', button('new-request', 'Request a key', { tone: 'primary', ico: 'plus' }))) +
    note('You have read-only access. Keys issued for your requests can be shown again on the <a href="#access-requests">Requests</a> page until they expire. Ask an admin for a later expiry date, or file a new request.');
}

// ---------- access requests ----------
const pendingCount = () => state.requests.filter(r => r.status === 'pending').length;
const REQUEST_STATUS = { pending: ['Pending', 'warn'], approved: ['Approved', 'ok'], rejected: ['Rejected', 'error'], cancelled: ['Withdrawn', 'off'] };
const requestStatus = r => badge(...(REQUEST_STATUS[r.status] ?? [r.status, 'off']));
const requestWhat = r => r.kind === 'app'
  ? `<div class="cell-title">New app: ${esc(r.app_name)}</div>${r.status === 'approved' && r.app_id ? `<div class="cell-sub">Created as ${esc(appName(r.app_id))}</div>` : ''}`
  : `<div class="cell-title">Key for ${esc(r.app_id ? appName(r.app_id) : r.app_name)}</div>`;
const requestKey = r => {
  const k = r.key_id && state.keys.find(x => x.id === r.key_id);
  if (!k) return r.status === 'approved' ? '<span class="muted">Key removed</span>' : '<span class="muted">—</span>';
  return `<div class="cell-title mono">${esc(k.prefix)}…</div><div class="cell-sub">${keyStatus(k)} · expires ${expiryText(k)}</div>`;
};
function memberRequestsPage() {
  const cols = [
    { label: 'Request', render: r => `${requestWhat(r)}${r.reason ? `<div class="cell-sub wrap">${esc(r.reason)}</div>` : ''}` },
    { label: 'Filed', render: r => `<span class="nowrap">${time(r.created_at)}</span>` },
    { label: 'Status', render: r => `${requestStatus(r)}${r.note ? `<div class="cell-sub wrap">${esc(r.note)}</div>` : ''}` },
    { label: 'Key', render: requestKey },
    { label: '', cls: 'actions', render: r => {
      const k = r.key_id && state.keys.find(x => x.id === r.key_id);
      if (r.status === 'pending') return button('cancel-request', 'Withdraw', { id: r.id, small: true });
      return k && !k.revoked_at && !isExpired(k) ? button('show-request-key', 'Show key', { id: r.id, small: true, ico: 'keys' }) : '';
    } },
  ];
  return pageHead('Requests', 'Ask for an API key on a shared app, or for a new app. An admin approves it and the key shows up here with its expiry.',
    `${button('new-app-request', 'Request new app')}${button('new-request', 'Request a key', { tone: 'primary', ico: 'plus' })}`) +
    panel(`My requests <span class="count">${state.requests.length}</span>`, '', state.requests.length ? table(cols, state.requests)
      : empty('No requests yet', 'Pick an app everyone shares and ask for a key, or ask for a new app.', button('new-request', 'Request a key', { tone: 'primary', ico: 'plus' })));
}
function requestsPage() {
  if (!em.loaded && !em.loading) void loadEmail();
  const pending = state.requests.filter(r => r.status === 'pending'), done = state.requests.filter(r => r.status !== 'pending');
  const base = [
    { label: 'Requester', render: r => `<div class="cell-title">${esc(r.email)}</div><div class="cell-sub nowrap">${time(r.created_at)}</div>` },
    { label: 'Request', render: r => `${requestWhat(r)}${r.reason ? `<div class="cell-sub wrap">${esc(r.reason)}</div>` : ''}` },
  ];
  const open = [...base, { label: '', cls: 'actions', render: r => `<div class="row-actions">${button('reject-request', 'Reject', { id: r.id, small: true, tone: 'danger' })}${button('approve-request', 'Approve', { id: r.id, small: true, tone: 'primary' })}</div>` }];
  const history = [...base,
    { label: 'Decision', render: r => `${requestStatus(r)}<div class="cell-sub">${r.decided_by ? `${esc(r.decided_by)} · ` : ''}${time(r.decided_at)}</div>${r.note ? `<div class="cell-sub wrap">${esc(r.note)}</div>` : ''}` },
    { label: 'Key', render: requestKey }];
  return pageHead('Requests', 'Members ask for keys on shared apps, or for new apps. Approving issues a key owned by the requester, who can read it on their Requests page.') +
    panel(`Pending <span class="count">${pending.length}</span>`, '', pending.length ? table(open, pending) : empty('Nothing waiting', 'New requests from members appear here.')) +
    (done.length ? panel(`History <span class="count">${done.length}</span>`, 'Latest 500', table(history, done)) : '') +
    note('Members are people the owner added under Portal access, or who joined through single sign-on on an allowed email domain. A member is read-only and can file up to 5 pending requests. Approving a key request adds the requester as an app user (matched by email) and issues a key with the expiry and limits you choose. Approving a new-app request creates the app, or puts the key on an existing app you pick. The requester can show the key again until it is revoked or expires.');
}
function requestModal(kind) {
  if (kind === 'app') {
    showModal('Request a new app', 'An admin creates it, or points you to an existing app, and issues you a key.', `<form data-form="access-request" data-id="app">
      ${field('App name', 'app_name', '', { placeholder: 'Tutor bot', extra: 'required maxlength="120"' })}
      <div class="field"><label for="f-reason">What is it for?</label><textarea id="f-reason" name="reason" rows="3" maxlength="500" placeholder="Feature, expected traffic, models you need"></textarea></div>${footer('Send request')}</form>`);
    return;
  }
  if (!state.catalog.length) { toast('There are no shared apps yet. Request a new app instead.', 'error'); return requestModal('app'); }
  showModal('Request an API key', 'Apps are shared by the whole team. The key is issued to you and counts toward your usage.', `<form data-form="access-request" data-id="key">
    <div class="field"><label for="f-app_id">App</label><select id="f-app_id" name="app_id" required>${optionList(state.catalog.map(a => [a.id, `${a.name}${a.description ? ` — ${a.description}` : ''}`]), state.catalog[0].id)}</select><small>Not listed? <button type="button" class="link-button" data-action="new-app-request">Request a new app</button>.</small></div>
    <div class="field"><label for="f-reason">Reason</label><textarea id="f-reason" name="reason" rows="3" maxlength="500" placeholder="What you will use it for"></textarea></div>${footer('Send request')}</form>`);
}
function approveModal(id) {
  const r = state.requests.find(x => x.id === id);
  const defaults = chatAliases().map(a => [a.alias, a.alias]);
  const appChoice = r.kind === 'app'
    ? `<div class="field"><label for="f-target">Fulfil with</label><select id="f-target" name="target">${optionList([['new', `Create app “${r.app_name}”`], ...state.apps.filter(a => a.active).map(a => [a.id, `Existing: ${a.name}`])], 'new')}</select></div>
      <div id="new-app-fields"><div class="field-row">${field('App name', 'new_app_name', r.app_name, { extra: 'maxlength="120"' })}
      <div class="field"><label for="f-new_app_model">Default model</label><select id="f-new_app_model" name="new_app_model">${optionList(defaults, defaults.some(([v]) => v === 'balanced') ? 'balanced' : defaults[0]?.[0])}</select></div></div></div>`
    : `<div class="field"><label for="f-target">App</label><select id="f-target" name="target">${optionList(state.apps.filter(a => a.active || a.id === r.app_id).map(a => [a.id, a.name]), r.app_id)}</select></div>`;
  showModal('Approve request', `${esc(r.email)}${r.reason ? ` · “${esc(r.reason)}”` : ''}`, `<form data-form="approve-request" data-id="${esc(id)}">${appChoice}
    ${field('Key name', 'key_name', '', { placeholder: `${r.email.split('@')[0]} · app name`, extra: 'maxlength="120"', hint: 'Blank = requester and app name.' })}
    ${keyLimits(null)}
    ${field('Note to requester', 'note', '', { extra: 'maxlength="500"', placeholder: 'Optional' })}
    ${em.data?.enabled ? `<p class="muted approve-email">The key will be emailed to ${emailRecipients(r.email)}.</p>` : ''}${footer('Approve and issue key')}</form>`, true);
}
function rejectModal(id) {
  const r = state.requests.find(x => x.id === id);
  showModal('Reject request', esc(r.email), `<form data-form="reject-request" data-id="${esc(id)}">
    <div class="field"><label for="f-note">Reason (shown to the requester)</label><textarea id="f-note" name="note" rows="3" maxlength="500" placeholder="e.g. Use the shared Tutor app instead"></textarea></div>${footer('Reject')}</form>`);
}
function requestSecretModal(r, secret) {
  const k = state.keys.find(x => x.id === r.key_id);
  showModal('Your API key', `${esc(appName(k?.app_id ?? r.app_id))} · expires ${k ? expiryText(k) : '—'}`, `<p class="confirm-text">Use it from a backend with base URL <code>${esc(state.baseUrl)}</code>. Keep it out of browsers and source control.</p>
    <code id="new-secret" class="secret-box">${esc(secret)}</code>
    <p class="key-guide-link"><a class="text-link" href="#docs" data-action="close-modal">How to use this key →</a></p>
    <div class="modal-footer">${button('copy-secret', 'Copy key', { ico: 'copy' })}<button type="button" class="button primary" data-action="close-modal">Done</button></div>`);
}
// route reads a hash such as "keys" or "docs/<guide>" into page and docGuide.
function route(hash) {
  const [name, sub] = hash.split('/');
  page = PAGES[name] ? name : 'overview';
  if (page === 'docs') docGuide = GUIDES[sub] ? sub : 'api';
}
const PAGES = { overview, docs: docsPage, 'access-requests': requestsPage, apps: appsPage, users: usersPage, keys: keysPage, usage: usagePage, models: modelsPage, accounts: accountsPage, 'portal-access': portalAccessPage, audit: auditPage, settings: settingsPage };
const MEMBER_PAGES = { overview: memberOverview, keys: memberKeys, 'access-requests': memberRequestsPage, docs: docsPage };
const visibleNav = () => isMember() ? MEMBER_NAV : NAV;

function applyWidths(root = document) {
  for (const el of root.querySelectorAll('[data-w]')) el.style.width = `${el.dataset.w}%`;
}

function render() {
  if (!state) return;
  const navItems = visibleNav();
  if (!navItems.some(([id]) => id === page)) page = 'overview';
  const title = navItems.find(([id]) => id === page)[1];
  document.title = `${title} · Sluice`;
  const failing = state.accounts.filter(a => ['error', 'warn'].includes(accountState(a).tone)).length;
  $('#nav').innerHTML = navItems.map(([id, name]) => `${NAV_GROUPS[id] ? `<p class="nav-label">${NAV_GROUPS[id]}</p>` : ''}<a class="nav-item ${page === id ? 'active' : ''}" href="#${id}" ${page === id ? 'aria-current="page"' : ''}>${icon(id)}<span>${name}</span>${id === 'accounts' && failing ? `<span class="nav-count warn">${failing}</span>` : ''}${id === 'access-requests' && pendingCount() ? `<span class="nav-count">${pendingCount()}</span>` : ''}</a>`).join('');
  $('#breadcrumb-page').textContent = (isMember() ? MEMBER_NAV : NAV).find(([id]) => id === page)?.[1] ?? page;
  $('#endpoint-label').textContent = state.baseUrl.replace(/^https?:\/\//, '');
  $('#account-email').textContent = state.portalUser.email;
  $('#account-role').textContent = `${ROLE_LABEL[state.portalUser.role] ?? 'Admin'} · Sign out`;
  $('#account-avatar').textContent = (state.portalUser.email[0] ?? 'S').toUpperCase();
  // An account that signs in through single sign-on only has no password to change.
  $('#change-password').hidden = !state.portalUser.hasPassword;
  const main = $('#main');
  const pages = isMember() ? MEMBER_PAGES : PAGES;
  main.innerHTML = (pages[page] ?? pages.overview)();
  applyWidths(main);
  if (page === 'docs') void loadDocs();
}

// ---------------------------------------------------------------------------
// Forms and modals
// ---------------------------------------------------------------------------
function showModal(title, description, content, wide = false) {
  $('#modal-content').innerHTML = `<div class="modal-head"><div><h2 id="modal-title">${title}</h2>${description ? `<p>${description}</p>` : ''}</div><button type="button" class="icon-button" data-action="close-modal" aria-label="Close">${icon('x')}</button></div><div class="modal-body">${content}</div>`;
  modal.classList.toggle('wide', wide);
  if (!modal.open) modal.showModal();
  modal.querySelector('input:not([type=hidden]):not([disabled]), select:not([disabled]), textarea')?.focus();
}
const field = (label, name, value = '', { placeholder = '', type = 'text', extra = '', hint = '', cls = '' } = {}) =>
  `<div class="field ${cls}"><label for="f-${name}">${label}</label><input id="f-${name}" name="${name}" type="${type}" value="${esc(value ?? '')}" placeholder="${esc(placeholder)}" ${extra}>${hint ? `<small>${hint}</small>` : ''}</div>`;
const moneyField = (label, name, value, hint = 'Blank = unlimited. Calendar month, UTC.') =>
  field(label, name, value ?? '', { type: 'number', placeholder: 'Unlimited', extra: 'min="0" step="0.01" inputmode="decimal"', hint });
const rpmField = (value, hint = 'Requests per minute. Blank = no limit.') =>
  field('Rate limit (RPM)', 'rpm_limit', value ?? '', { type: 'number', placeholder: 'No limit', extra: 'min="1" step="1" inputmode="numeric"', hint });
const footer = label => `<p class="error-text" id="form-error" role="alert"></p><div class="modal-footer"><button class="button" type="button" data-action="close-modal">Cancel</button><button class="button primary" type="submit">${label}</button></div>`;
const check = (name, label, checked, extra = '') => `<label class="check"><input type="checkbox" name="${name}" ${checked ? 'checked' : ''} ${extra}><span>${label}</span></label>`;
const optionList = (options, selected) => options.map(([v, t]) => `<option value="${esc(v)}" ${String(v) === String(selected) ? 'selected' : ''}>${esc(t)}</option>`).join('');
function appSelect(selected, disabled = false) {
  return `<div class="field"><label for="f-app_id">App</label><select id="f-app_id" name="app_id" ${disabled ? 'disabled' : ''}>${optionList(state.apps.map(a => [a.id, `${a.name}${a.active ? '' : ' (paused)'}`]), selected)}</select></div>`;
}

// Allowlist picker: alias checkboxes plus free-form direct refs (anthropic/*, openai/gpt-…).
function modelPicker(selected, { legend = 'Allowed models', hint = 'None selected = every alias is allowed.', name = 'allowed_models' } = {}) {
  const aliasNames = new Set(state.aliases.map(a => a.alias));
  const extras = selected.filter(m => !aliasNames.has(m));
  return `<fieldset class="field picker" data-picker="${name}"><legend>${legend}</legend><div class="chips">${state.aliases.map(a =>
    `<label class="chip"><input type="checkbox" name="${name}" value="${esc(a.alias)}" ${selected.includes(a.alias) ? 'checked' : ''}><span class="mono">${esc(a.alias)}</span>${a.kind === 'embedding' ? '<small>emb</small>' : ''}</label>`).join('')}</div>
    <input name="${name}_refs" aria-label="Direct model refs" placeholder="Direct refs, comma separated: anthropic/*, openai/gpt-6-luna" value="${esc(extras.join(', '))}"><small>${hint}</small></fieldset>`;
}
const pickedModels = (form, name = 'allowed_models') => {
  const fd = new FormData(form);
  const refs = String(fd.get(`${name}_refs`) ?? '').split(',').map(s => s.trim()).filter(Boolean);
  return [...new Set([...fd.getAll(name).map(String), ...refs])];
};
const numOrNull = v => v === '' || v == null ? null : Number(v);

function appModal(id) {
  const app = state.apps.find(a => a.id === id);
  const defaults = chatAliases().map(a => [a.alias, `${a.alias}${a.description ? ` — ${a.description}` : ''}`]);
  const current = app?.default_model ?? (defaults.find(([v]) => v === 'balanced')?.[0] ?? defaults[0]?.[0] ?? '');
  if (current && !defaults.some(([v]) => v === current)) defaults.unshift([current, current]);
  showModal(app ? `Edit ${esc(app.name)}` : 'Create an app', 'Keys issued for this app inherit its model access and limits.', `<form data-form="app" data-id="${esc(id ?? '')}">
    ${field('Name', 'name', app?.name, { placeholder: 'Lesson planner', extra: 'required maxlength="120"' })}
    <div class="field"><label for="f-description">Description <span class="muted">(optional)</span></label><textarea id="f-description" name="description" maxlength="500" rows="2" placeholder="What does this app do?">${esc(app?.description)}</textarea></div>
    <div class="field"><label for="f-default_model">Default model</label><select id="f-default_model" name="default_model" required>${optionList(defaults, current)}</select><small>Used when a client sends <code>model: "default"</code>.</small></div>
    ${modelPicker(app?.allowed_models ?? [])}
    <div class="field-row">${moneyField('Monthly budget (USD)', 'monthly_budget_usd', app?.budget)}${rpmField(app?.rpm_limit)}</div>
    ${app ? check('active', 'App is active', app.active) : ''}${footer(app ? 'Save changes' : 'Create app')}</form>`, true);
}

function userModal(id) {
  const user = state.users.find(u => u.id === id);
  showModal(user ? 'Edit user' : 'Add a user', 'A user belongs to one app and can hold personal keys.', `<form data-form="user" data-id="${esc(id ?? '')}">
    ${appSelect(user?.app_id ?? (filters.app_id || state.apps[0]?.id), Boolean(user))}
    ${field('Name', 'name', user?.name, { placeholder: 'Nina Park', extra: 'required maxlength="120"' })}
    <div class="field-row">${field('External ID', 'external_id', user?.external_id, { placeholder: 'user_123', extra: 'required maxlength="128"', hint: 'Your app\'s user id, sent as <code>user</code>.' })}
    ${field('Email', 'email', user?.email, { type: 'email', placeholder: 'nina@example.com', extra: 'maxlength="254"', hint: 'Optional.' })}</div>
    ${moneyField('Monthly budget (USD)', 'monthly_budget_usd', user?.budget)}
    ${user ? check('active', 'User is active', user.active) : ''}${footer(user ? 'Save changes' : 'Add user')}</form>`);
}

const ownerOptions = appId => optionList([['', 'App service key'], ...state.users.filter(u => u.app_id === appId && u.active).map(u => [u.id, `${u.name} · ${u.external_id}`])], '');
const EXPIRY_DAYS = [[30, '30 days'], [90, '90 days'], [180, '180 days'], [365, '1 year'], ['never', 'Never']];
function expiryField(key) {
  const opts = key ? [['keep', key.expires_at == null ? 'Keep: never expires' : `Keep: ${isExpired(key) ? 'expired' : 'expires'} ${new Date(key.expires_at).toLocaleDateString()}`],
    ...EXPIRY_DAYS.map(([d, t]) => [d, d === 'never' ? 'Never expires' : `${t} from today`])] : EXPIRY_DAYS.map(([d, t]) => [d, d === 'never' ? 'Never expires' : t]);
  return `<div class="field"><label for="f-expiry">Expires</label><select id="f-expiry" name="expiry">${optionList(opts, key ? 'keep' : 90)}</select><small>After this date the key is rejected with 401 key_expired.</small></div>`;
}
const expiryValue = v => v === 'keep' ? undefined : v === 'never' ? null : Date.now() + Number(v) * 86_400_000;
function keyLimits(key) {
  const restricted = key?.allowed_models != null;
  return `${expiryField(key)}<div class="field-row">${moneyField('Monthly budget (USD)', 'monthly_budget_usd', key?.budget)}${rpmField(key?.rpm_limit)}</div>
    <div class="field"><label class="check"><input type="checkbox" name="restrict_models" data-action="toggle-restrict" ${restricted ? 'checked' : ''}><span>Restrict models for this key</span></label><small>Off = inherit the app's allowlist.</small></div>
    <div id="key-models" ${restricted ? '' : 'hidden'}>${modelPicker(key?.allowed_models ?? [], { legend: 'Key allowlist', hint: 'Replaces the app allowlist for this key.' })}</div>`;
}
function keyModal() {
  const selected = filters.app_id || state.apps.find(a => a.active)?.id || state.apps[0]?.id;
  showModal('Create an API key', 'The key only works for the selected app.', `<form data-form="key">${appSelect(selected)}
    ${field('Key name', 'name', '', { placeholder: 'Production backend', extra: 'required maxlength="120"' })}
    <div class="field"><label for="f-user_id">Owner</label><select id="f-user_id" name="user_id">${ownerOptions(selected)}</select><small>A user key attributes every request to that person.</small></div>
    ${keyLimits(null)}${footer('Create key')}</form>`, true);
}
function keyEditModal(id) {
  const key = state.keys.find(k => k.id === id);
  showModal(`Edit ${esc(key.name)}`, `${esc(appName(key.app_id))} · <span class="mono">${esc(key.prefix)}…</span>`, `<form data-form="key-limits" data-id="${esc(id)}">${keyLimits(key)}${footer('Save key')}</form>`, true);
}

const OTHER = '__other__';
// The model picker lists what the provider's accounts can call, each with its price.
function modelSelect(t, i) {
  if (t.custom) return `<input name="t_model" aria-label="Model ${i + 1}" value="${esc(t.model)}" placeholder="upstream model id" required autocomplete="off">`;
  const models = catalogModels(t.provider, $('#f-kind')?.value);
  const opts = models.map(m => [m, `${m} — ${priceText(priceOf(m))}`]);
  if (t.model && !models.includes(t.model)) opts.unshift([t.model, `${t.model} — ${catalog ? 'not listed by any account' : priceText(priceOf(t.model))}`]);
  const head = !catalog ? '<option value="" disabled selected>Loading models…</option>'
    : t.model ? '' : `<option value="" disabled selected>${opts.length ? 'Choose a model' : 'No models found on your accounts'}</option>`;
  return `<select name="t_model" aria-label="Model ${i + 1}" required>${head}${optionList(opts, t.model)}<option value="${OTHER}">Other (type an id)…</option></select>`;
}
function targetPrice(t) {
  if (!t.model) return '<small class="muted">&nbsp;</small>';
  const p = priceOf(t.model);
  return p ? `<small class="muted">${priceText(p)} per 1M tokens</small>` : '<small class="warn-text">No price set: usage is recorded at $0.</small>';
}
function targetRows() {
  return draftTargets.map((t, i) => `<li class="target-row" data-index="${i}"><span class="target-n">${i + 1}</span>
    <select name="t_provider" aria-label="Provider ${i + 1}">${optionList(Object.entries(PROVIDERS), t.provider)}</select>
    <div class="target-model">${modelSelect(t, i)}${targetPrice(t)}</div>
    <span class="target-actions"><button type="button" class="icon-button" data-action="target-up" data-id="${i}" aria-label="Move up" ${i === 0 ? 'disabled' : ''}>${icon('up')}</button><button type="button" class="icon-button" data-action="target-down" data-id="${i}" aria-label="Move down" ${i === draftTargets.length - 1 ? 'disabled' : ''}>${icon('down')}</button><button type="button" class="icon-button danger" data-action="target-remove" data-id="${i}" aria-label="Remove target" ${draftTargets.length === 1 ? 'disabled' : ''}>${icon('x')}</button></span></li>`).join('');
}
function syncTargets() {
  draftTargets = $$('#target-list .target-row').map(row => {
    const m = row.querySelector('[name=t_model]');
    return { provider: row.querySelector('[name=t_provider]').value, model: m.value === OTHER ? '' : m.value.trim(), custom: m.tagName === 'INPUT' };
  });
}
function aliasModal(name) {
  const alias = state.aliases.find(a => a.alias === name);
  draftTargets = alias ? alias.targets.map(t => ({ ...t })) : [{ provider: 'anthropic', model: '' }];
  if (!catalog) void loadCatalog();
  showModal(alias ? `Edit alias <span class="mono">${esc(alias.alias)}</span>` : 'Add a model alias', 'Clients send the alias as <code>model</code>. Targets are tried top to bottom.', `<form data-form="alias" data-id="${esc(name ?? '')}">
    <div class="field-row">${field('Alias', 'alias', alias?.alias, { placeholder: 'reasoning', extra: `required maxlength="64" pattern="[A-Za-z0-9][A-Za-z0-9._:/-]*" ${alias ? 'readonly' : ''}`, cls: 'mono-input' })}
    <div class="field"><label for="f-kind">Kind</label><select id="f-kind" name="kind">${optionList([['chat', 'Chat / Responses'], ['embedding', 'Embeddings']], alias?.kind ?? 'chat')}</select></div></div>
    ${field('Description', 'description', alias?.description, { placeholder: 'Shown to admins and in /v1/models tooling', extra: 'maxlength="200"' })}
    <fieldset class="field"><legend>Targets in failover order</legend><ol id="target-list" class="target-list">${targetRows()}</ol>
    ${button('target-add', 'Add target', { small: true, ico: 'plus' })}</fieldset>${footer(alias ? 'Save alias' : 'Add alias')}</form>`, true);
}

// Unpriced catalog models first, then the rest; picking one fills model and provider.
function pricePickOptions() {
  const models = catalog?.models ?? [];
  const unpriced = models.filter(m => !priceOf(m.model)), priced = models.filter(m => priceOf(m.model));
  const opt = m => `<option value="${esc(m.provider)}|${esc(m.model)}">${esc(m.model)}</option>`;
  return `<option value="">${catalog ? 'Pick a model from your accounts…' : 'Loading models…'}</option>` +
    (unpriced.length ? `<optgroup label="No price yet">${unpriced.map(opt).join('')}</optgroup>` : '') +
    (priced.length ? `<optgroup label="Already priced">${priced.map(opt).join('')}</optgroup>` : '');
}
function priceModal(model, provider) {
  const p = state.prices.find(x => x.model === model);
  if (!p && !model && !catalog) void loadCatalog();
  const rateField = (label, name, value, required = true) => field(label, name, value ?? '', { type: 'number', placeholder: required ? '0.00' : '—', extra: `min="0" step="any" inputmode="decimal" ${required ? 'required' : ''}` });
  showModal(p ? `Price for <span class="mono">${esc(p.model)}</span>` : 'Add a model price', 'USD per 1M tokens. Changes apply to new requests.', `<form data-form="price" data-id="${esc(model ?? '')}">
    ${p || model ? '' : `<div class="field"><label for="f-model-pick">From your accounts</label><select id="f-model-pick">${pricePickOptions()}</select><small>Or type any model id below.</small></div>`}
    <div class="field-row">${field('Upstream model id', 'model', p?.model ?? model, { placeholder: 'claude-sonnet-5-5', extra: `required maxlength="128" ${p || model ? 'readonly' : ''}`, cls: 'mono-input' })}
    <div class="field"><label for="f-provider">Provider</label><select id="f-provider" name="provider">${optionList(Object.entries(PROVIDERS), p?.provider ?? provider ?? 'anthropic')}</select></div></div>
    <div class="field-row four">${rateField('Input', 'input_usd', p?.input)}${rateField('Cached read', 'cache_read_usd', p?.cache_read)}${rateField('Cache write', 'cache_write_usd', p?.cache_write)}${rateField('Output', 'output_usd', p?.output)}</div>
    <details class="advanced" ${p?.long_threshold ? 'open' : ''}><summary>Long-context tier</summary><p class="muted">When the prompt (including cached tokens) exceeds the threshold, the whole request is billed at these rates.</p>
    ${field('Threshold (prompt tokens)', 'long_threshold', p?.long_threshold ?? '', { type: 'number', placeholder: 'e.g. 272000', extra: 'min="1" step="1"' })}
    <div class="field-row four">${rateField('Input', 'long_input_usd', p?.long_input, false)}${rateField('Cached read', 'long_cache_read_usd', p?.long_cache_read, false)}${rateField('Cache write', 'long_cache_write_usd', p?.long_cache_write, false)}${rateField('Output', 'long_output_usd', p?.long_output, false)}</div></details>
    ${footer(p ? 'Save price' : 'Add price')}</form>`, true);
}

const ADMIN_KEY_HELP = { anthropic: 'Anthropic: Console → Settings → Admin keys (organization accounts only).', openai: 'OpenAI: Platform → Settings → Admin keys.' };
const adminKeyHelp = provider => ADMIN_KEY_HELP[provider] ?? `${ADMIN_KEY_HELP.anthropic} ${ADMIN_KEY_HELP.openai}`;
function accountModal(id) {
  const a = state.accounts.find(x => x.id === id), env = a?.managed === 'env';
  const lock = env ? 'disabled' : '';
  showModal(a ? `Edit ${esc(a.name)}` : 'Add an upstream account', env ? 'The key and base URL come from the server environment; everything else can change here.' : 'An API key the gateway uses to call the provider. It is encrypted at rest.', `<form data-form="account" data-id="${esc(id ?? '')}">
    <div class="field-row"><div class="field"><label for="f-provider">Provider</label><select id="f-provider" name="provider" ${a ? 'disabled' : ''}>${optionList(Object.entries(PROVIDERS), a?.provider ?? 'anthropic')}</select></div>
    ${field('Name', 'name', a?.name, { placeholder: 'Anthropic prod', extra: 'required maxlength="80"' })}</div>
    ${env ? '' : field(a ? 'Replace API key' : 'API key', 'api_key', '', { type: 'password', placeholder: a ? (a.has_key ? 'Saved. Enter a new key to replace it' : 'No key saved') : 'sk-…', extra: `autocomplete="new-password" maxlength="500" ${a ? '' : 'required'}` })}
    ${field('Base URL', 'base_url', a?.base_url, { type: 'url', placeholder: 'Official API (leave blank)', extra: `maxlength="500" ${lock}`, hint: 'Only for testing against a compatible endpoint.' })}
    <div class="field-row">${field('Priority', 'priority', a?.priority ?? 100, { type: 'number', extra: 'min="0" max="10000" step="1" required', hint: 'Lower is tried first.' })}
    ${moneyField('Monthly budget (USD)', 'monthly_budget_usd', a?.budget, 'Skipped once this month\'s spend reaches it.')}</div>
    ${a?.console
      ? `<div class="field"><span class="field-label">Billing session balance</span><p class="field-static">${a.credit_left == null ? 'Waiting for first read' : `${usd(a.credit_left)} left`}</p><small>Read from the imported billing session. No manual balance is needed.</small></div>`
      : a?.credit_basis === 'provider_balance'
      ? `<div class="field"><span class="field-label">Credit balance</span><p class="field-static">${usd(a.credit_left)} left ${basisTag(a)}</p><small>Read automatically from OpenAI${a.credit_synced_at ? `, last synced ${relative(a.credit_synced_at)}` : ''}.</small></div>`
      : field('Credit balance now (USD)', 'credit_usd', '', { type: 'number', placeholder: a?.credit != null ? 'Keep current' : 'Not tracked', extra: 'min="0" step="0.01" inputmode="decimal"', hint: a?.credit != null ? `Currently ${usd(a.credit_left)} left (${esc(CREDIT_BASIS[a.credit_basis]?.[0] ?? 'gateway estimate')}). Enter the balance from the provider console to reset it; leave blank to keep counting down.` : 'Copy it from the provider console (Billing). The gateway counts it down as it spends. Blank = not tracked.' })}
    ${a?.credit_sync_error ? `<p class="callout warn">${esc(a.credit_sync_error)}</p>` : ''}
    ${field(a?.has_admin_key ? 'Replace admin key (optional)' : 'Admin key (optional)', 'admin_key', '', { type: 'password', placeholder: a?.has_admin_key ? 'Saved. Enter a new key to replace it' : 'Not set', extra: 'autocomplete="new-password" maxlength="500"', hint: `Lets the gateway fetch the real spend from the provider automatically, including spend made outside the gateway. ${adminKeyHelp(a?.provider)}` })}
    ${a?.has_admin_key ? check('clear_admin_key', 'Remove admin key') : ''}
    ${check('enabled', 'Use this account for traffic', a?.enabled ?? true)}${footer(a ? 'Save account' : 'Add account')}</form>`, true);
}

const IMPORT_STEPS = {
  anthropic: ['Sign in at <code>platform.claude.com</code> in your normal browser and open <strong>Settings → Billing</strong> for this organization.',
    'Open DevTools (<kbd>⌥⌘I</kbd> / <kbd>Ctrl+Shift+I</kbd>) → <strong>Network</strong>, then reload the page.',
    'Right-click the billing document request (the first one, named <code>billing</code>, from <code>platform.claude.com</code>) → <strong>Copy → Copy as cURL (bash)</strong> (not Copy response), and paste it below. It starts with <code>curl</code> and contains your sign-in cookie, so paste it only here.'],
  openai: ['Sign in at <code>platform.openai.com</code> in your normal browser and open <strong>Settings → Billing</strong>.',
    'Open DevTools → <strong>Network</strong>, reload, and filter for <code>dashboard</code>.',
    'Right-click any request to <code>api.openai.com</code> under <code>/dashboard/</code> (for example <code>credit_grants</code>) → <strong>Copy → Copy as cURL (bash)</strong>, and paste it below. It carries your <code>sess-…</code> session token, so paste it only here.'],
};
function importBillingModal(id) {
  const a = state.accounts.find(x => x.id === id);
  const anthropic = a.provider === 'anthropic';
  showModal('Import billing session', `Reads the ${anthropic ? 'Anthropic Console' : 'OpenAI Platform'} balance for ${esc(a.name)} from the server, using a session you signed in to yourself.`,
    `<form data-form="billing-import" data-id="${esc(id)}">${field('Organization ID', 'organization_id', a.console?.organization_id || '', { extra: 'required autocomplete="off" spellcheck="false"', hint: anthropic ? 'UUID from Console → Settings → Organization.' : 'org-… from Platform → Settings → Organization → General.' })}
    <ol class="steps">${IMPORT_STEPS[a.provider].map(s => `<li>${s}</li>`).join('')}</ol>
    <div class="field"><label for="f-curl">Request copied as cURL</label><textarea id="f-curl" name="curl" rows="6" required spellcheck="false" autocomplete="off" placeholder="curl 'https://…' -H '…'"></textarea>
    <small>It contains your session cookie. It goes only to this server, is verified by reading the balance, and only then stored encrypted; it is never shown again. A failed import keeps the current connection. Signing out in that browser ends the session, so close the tab instead.</small></div>${footer('Verify and connect')}</form>`, true);
}
function confirmModal(title, body, action, id, label, data = {}, tone = 'danger') {
  const extra = Object.entries(data).map(([k, v]) => `data-${k}="${esc(v)}"`).join(' ');
  showModal(title, '', `<p class="confirm-text">${body}</p><div class="modal-footer"><button type="button" class="button" data-action="close-modal">Cancel</button>${button(action, label, { tone, id, extra })}</div>`);
}

function secretModal(result) {
  const key = normKey(result.key ?? {});
  showModal('Your API key is ready', 'Copy it now. It will not be shown again.', `<p class="confirm-text">For <strong>${esc(appName(key.app_id))}</strong>${key.user_id ? ` · ${esc(userName(key.user_id))}` : ''}. Use it from a backend with base URL <code>${esc(state.baseUrl)}</code>.</p>
    <code id="new-secret" class="secret-box">${esc(result.secret)}</code>
    <p class="key-guide-link"><a class="text-link" href="#docs" data-action="close-modal">How to use this key →</a></p>
    <div class="modal-footer">${button('copy-secret', 'Copy key', { ico: 'copy' })}<button type="button" class="button primary" data-action="close-modal">I've saved it</button></div>`);
}

async function submitForm(form) {
  const kind = form.dataset.form, id = form.dataset.id;
  const v = Object.fromEntries(new FormData(form));
  const enc = encodeURIComponent;
  switch (kind) {
    case 'app': {
      const body = { name: v.name, description: v.description ?? '', default_model: v.default_model, allowed_models: pickedModels(form),
        monthly_budget_usd: numOrNull(v.monthly_budget_usd), rpm_limit: numOrNull(v.rpm_limit) };
      if (id) body.active = v.active === 'on';
      await send(id ? `/apps/${enc(id)}` : '/apps', id ? 'PATCH' : 'POST', body);
      return id ? 'App saved.' : 'App created. Create a key to connect it.';
    }
    case 'user': {
      const user = state.users.find(u => u.id === id);
      const body = { app_id: user?.app_id ?? v.app_id, name: v.name, external_id: v.external_id, email: v.email ?? '', monthly_budget_usd: numOrNull(v.monthly_budget_usd) };
      if (id) body.active = v.active === 'on';
      await send(id ? `/users/${enc(id)}` : '/users', id ? 'PATCH' : 'POST', body);
      return id ? 'User saved.' : 'User added.';
    }
    case 'key': case 'key-limits': {
      const limits = { monthly_budget_usd: numOrNull(v.monthly_budget_usd), rpm_limit: numOrNull(v.rpm_limit), allowed_models: v.restrict_models === 'on' ? pickedModels(form) : null };
      const expires = expiryValue(v.expiry);
      if (expires !== undefined) limits.expires_at = expires;
      if (kind === 'key-limits') { await send(`/keys/${enc(id)}`, 'PATCH', limits); return 'Key saved.'; }
      const result = await send('/keys', 'POST', { app_id: v.app_id, ...(v.user_id ? { user_id: v.user_id } : {}), name: v.name, ...limits });
      secretModal(result);
      return null;
    }
    case 'alias': {
      syncTargets();
      const targets = draftTargets.filter(t => t.model);
      if (!targets.length) throw new Error('Add at least one target.');
      const alias = id || v.alias.trim();
      await send(`/aliases/${enc(alias)}`, 'PUT', { description: v.description ?? '', kind: v.kind, targets });
      return id ? 'Alias saved.' : 'Alias added.';
    }
    case 'price': {
      const model = id || v.model.trim();
      const body = { provider: v.provider, long_threshold: numOrNull(v.long_threshold) };
      for (const f of PRICE_FIELDS) { body[`${f}_usd`] = Number(v[`${f}_usd`] || 0); body[`long_${f}_usd`] = body.long_threshold ? numOrNull(v[`long_${f}_usd`]) : null; }
      await send(`/prices/${enc(model)}`, 'PUT', body);
      return 'Price saved.';
    }
    case 'account': {
      const a = state.accounts.find(x => x.id === id);
      const body = { name: v.name, priority: Number(v.priority), enabled: v.enabled === 'on', monthly_budget_usd: numOrNull(v.monthly_budget_usd) };
      if ((v.credit_usd ?? '').trim() !== '') body.credit_usd = Number(v.credit_usd);
      // Write-only: blank keeps the saved admin key.
      if (v.clear_admin_key === 'on') body.clear_admin_key = true; else if (v.admin_key) body.admin_key = v.admin_key;
      if (a?.managed !== 'env') Object.assign(body, { base_url: v.base_url ?? '', ...(v.api_key ? { api_key: v.api_key } : {}) });
      if (!a) body.provider = v.provider;
      await send(id ? `/accounts/${enc(id)}` : '/accounts', id ? 'PATCH' : 'POST', body);
      return id ? 'Account saved.' : 'Account added. Use Test to check the key.';
    }
    case 'billing-import': {
      const pasted = (v.curl ?? '').trim();
      if (!/^curl\s/i.test(pasted)) throw new Error(/^</.test(pasted)
        ? 'This is the page response, not the request. In DevTools right-click the request → Copy → Copy as cURL (bash).'
        : 'Paste the request copied with Copy → Copy as cURL (bash); it starts with "curl".');
      await send(`/accounts/${enc(id)}/console/import`, 'POST', { organization_id: v.organization_id, curl: v.curl });
      return 'Billing session verified. The server will keep this balance updated.';
    }
    case 'access-request':
      await send('/requests', 'POST', id === 'app' ? { kind: 'app', app_name: v.app_name, reason: v.reason ?? '' } : { kind: 'key', app_id: v.app_id, reason: v.reason ?? '' });
      return 'Request sent. An admin will review it.';
    case 'approve-request': {
      const body = { key_name: v.key_name ?? '', note: v.note ?? '', monthly_budget_usd: numOrNull(v.monthly_budget_usd), rpm_limit: numOrNull(v.rpm_limit),
        allowed_models: v.restrict_models === 'on' ? pickedModels(form) : null };
      const expires = expiryValue(v.expiry);
      if (expires !== undefined) body.expires_at = expires;
      if (v.target === 'new') body.new_app = { name: v.new_app_name, default_model: v.new_app_model };
      else body.app_id = v.target;
      const result = await send(`/requests/${enc(id)}/approve`, 'POST', body);
      await load();
      const key = state.keys.find(k => k.id === result.request.key_id);
      secretModal({ key: key ?? { app_id: result.request.app_id }, secret: result.secret });
      const mailed = result.emailed_to ?? [];
      toast(mailed.length
        ? `Approved. Emailing the key to ${mailed[0]}${mailed.length > 1 ? `, cc ${mailed.slice(1).join(', ')}` : ''}.`
        : `Approved. ${result.request.email} can now see the key on their Requests page.`);
      return null;
    }
    case 'reject-request':
      await send(`/requests/${enc(id)}/reject`, 'POST', { note: v.note ?? '' });
      return 'Request rejected.';
    case 'portal-user': {
      const email = (v.email ?? '').trim().toLowerCase(), role = v.role || 'admin';
      const before = state.portalUsers.find(u => u.email === email);
      await send('/portal-users', 'POST', { email, role, ...(v.password ? { password: v.password } : {}) });
      modal.close();
      return before ? (before.role === role && before.active ? `${email} is already ${role === 'admin' ? 'an admin' : 'a member'}.` : `${email} is now ${role === 'admin' ? 'an admin' : 'a member'}.`)
        : `${email} can now sign in as ${role === 'admin' ? 'an admin' : 'a member'}.`;
    }
    case 'portal-password':
      if (v.password !== v.confirm) throw new Error('The two passwords do not match.');
      await send('/portal-users', 'PATCH', { email: id, password: v.password });
      return `Password set for ${id}. Their sessions were ended.`;
    case 'change-password':
      if (v.new !== v.confirm) throw new Error('The two new passwords do not match.');
      await send('/password', 'POST', { current: v.current, new: v.new });
      return 'Password changed. Your other sessions were signed out.';
    case 'signin': {
      const was = si.data?.enabled;
      si.data = await send('/signin', 'PUT', { issuer: (v.issuer ?? '').trim(), client_id: (v.client_id ?? '').trim(), client_secret: v.client_secret ?? '',
        label: (v.label ?? '').trim(), allowed_domains: (v.allowed_domains ?? '').split(',').map(d => d.trim()).filter(Boolean) });
      si.test = null;
      return was ? 'Single sign-on settings saved.' : 'Single sign-on is on. Try it in a private window before you rely on it.';
    }
    case 'telegram-bot': {
      const bot = await send('/telegram/bot', 'PUT', { token: (v.token ?? '').trim() });
      form.reset(); tg.link = null;
      await loadTelegram();
      return `Telegram bot @${bot.username} connected. Now link your own chat.`;
    }
  }
  throw new Error('Unknown form.');
}

document.addEventListener('submit', async event => {
  const form = event.target;
  if (!(form instanceof HTMLFormElement) || !form.dataset.form) return;
  event.preventDefault();
  const submit = form.querySelector('[type=submit]');
  const errorEl = form.querySelector('.error-text');
  if (errorEl) errorEl.textContent = '';
  submit.disabled = true;
  try {
    const message = await submitForm(form);
    if (message !== null) { if (modal.open) modal.close(); toast(message); }
    await load();
  } catch (error) {
    if (errorEl) errorEl.textContent = error.message; else toast(error.message, 'error');
  } finally { submit.disabled = false; }
});

// ---------------------------------------------------------------------------
// Actions
// ---------------------------------------------------------------------------
const copy = async (text, message) => { await navigator.clipboard.writeText(text); toast(message); };
const setNav = open => { $('#sidebar').classList.toggle('open', open); $('#scrim').hidden = !open; };

const actions = {
  'open-palette': () => openPalette(),
  'toggle-theme': () => setTheme(document.documentElement.dataset.theme === 'light' ? 'dark' : 'light'),
  'open-nav': () => setNav(true),
  'close-nav': () => setNav(false),
  'close-modal': () => modal.close(),
  'new-app': () => appModal(), 'edit-app': id => appModal(id),
  'new-user': () => userModal(), 'edit-user': id => userModal(id),
  'new-key': () => keyModal(), 'edit-key': id => keyEditModal(id),
  'new-request': () => requestModal('key'), 'new-app-request': () => requestModal('app'),
  'approve-request': id => approveModal(id), 'reject-request': id => rejectModal(id),
  'cancel-request': async id => { await send(`/requests/${encodeURIComponent(id)}/cancel`, 'POST', {}); await load(); toast('Request withdrawn.'); },
  'show-request-key': async id => { const r = state.requests.find(x => x.id === id); const { secret } = await api(`/requests/${encodeURIComponent(id)}/secret`); requestSecretModal(r, secret); },
  'refresh-audit': () => { const p = resetAudit(); render(); return p; },
  'telegram-link': async () => {
    tg.link = await send('/telegram/link', 'POST', {});
    render();
    window.open(tg.link.url, '_blank', 'noopener,noreferrer');
  },
  'telegram-unlink': async id => {
    const l = tg.data?.links.find(x => String(x.chat_id) === id);
    confirmModal('Unlink this Telegram chat?', `${esc(l?.tg_username ? `@${l.tg_username}` : 'This chat')} stops getting access requests for ${esc(l?.email ?? '')}. It can be linked again from this page.`, 'confirm-telegram-unlink', id, 'Unlink');
  },
  'confirm-telegram-unlink': async id => { await send(`/telegram/links/${encodeURIComponent(id)}`, 'DELETE'); modal.close(); await loadTelegram(); toast('Telegram chat unlinked.'); },
  'telegram-disconnect': () => confirmModal('Disconnect the Telegram bot?', 'Deletes the stored token, unlinks every admin chat, and deletes any key messages the bot still shows. Requests keep working in the console.', 'confirm-telegram-disconnect', '', 'Disconnect'),
  'confirm-telegram-disconnect': async () => { await send('/telegram/bot', 'DELETE'); modal.close(); tg.link = null; await loadTelegram(); toast('Telegram bot disconnected.'); },
  'notify-on': async () => {
    const perm = await Notification.requestPermission();
    if (perm === 'granted') { prefs.set(NOTIFY_KEY, 'on'); toast('Browser notifications on.'); } else toast('The browser did not allow notifications.', 'error');
    render();
  },
  'notify-off': () => { prefs.set(NOTIFY_KEY, 'off'); render(); toast('Browser notifications off.'); },
  'email-test': async () => { const r = await send('/email/test', 'POST', {}); toast(`Test email sent to ${r.sent_to}. Check the inbox (and spam).`); },
  'notify-test': () => showRequestNotification({ id: 'test', kind: 'key', email: 'someone@example.com', app_name: 'Test app', reason: 'This is a test' }, 1),
  'audit-more': () => loadAudit(true),
  'new-alias': () => aliasModal(), 'edit-alias': id => aliasModal(id),
  'new-price': () => priceModal(), 'edit-price': id => priceModal(id),
  'price-for': id => { const [provider, ...rest] = id.split('|'); priceModal(rest.join('|'), provider); },
  'refresh-models': async () => { await loadCatalog(true); toast('Model list refreshed.'); },
  'new-account': () => accountModal(), 'edit-account': id => accountModal(id),
  'import-billing': id => importBillingModal(id),
  'disconnect-console': id => confirmModal('Disconnect billing session?', 'Deletes the stored session and stops balance reads for this account. Request routing continues. Sign out in that browser too if you no longer need the session there.', 'confirm-disconnect-console', id, 'Disconnect'),
  'confirm-disconnect-console': async id => { await send(`/accounts/${encodeURIComponent(id)}/console`, 'DELETE'); modal.close(); await load(); toast('Billing session disconnected.'); },
  'chart-metric': id => { chartMetric = id; render(); },
  'copy-endpoint': () => copy(state.baseUrl, 'API base URL copied.'),
  'copy-secret': () => copy($('#new-secret').textContent, 'Secret copied. Store it somewhere safe.'),
  'copy-code': id => copy(document.getElementById(id).textContent, 'Code copied.'),
  'toggle-restrict': (_id, el) => { $('#key-models').hidden = !el.checked; },
  'target-add': () => { syncTargets(); const last = draftTargets.at(-1); draftTargets.push({ provider: last?.provider === 'anthropic' ? 'openai' : 'anthropic', model: '' }); $('#target-list').innerHTML = targetRows(); $$('#target-list [name=t_model]').at(-1)?.focus(); },
  'target-remove': id => { syncTargets(); draftTargets.splice(Number(id), 1); $('#target-list').innerHTML = targetRows(); },
  'target-up': id => { syncTargets(); const i = Number(id); [draftTargets[i - 1], draftTargets[i]] = [draftTargets[i], draftTargets[i - 1]]; $('#target-list').innerHTML = targetRows(); },
  'target-down': id => { syncTargets(); const i = Number(id); [draftTargets[i + 1], draftTargets[i]] = [draftTargets[i], draftTargets[i + 1]]; $('#target-list').innerHTML = targetRows(); },
  'refresh': async () => { await load(); toast('Refreshed.'); },
  'clear-filters': async () => { filters = { ...filters, ...noDrill(), offset: '0' }; await load(); },
  'clear-filter': async id => { filters[id] = ''; if (id === 'app_id') { filters.user_id = ''; filters.key_id = ''; } if (id === 'status') filters.error_code = ''; filters.offset = '0'; await load(); },
  'clear-day': async () => { filters.day = ''; filters.offset = '0'; await load(); },
  'chart-day': async id => { filters.day = id; filters.offset = '0'; if (page !== 'usage') location.hash = 'usage'; await load(); },
  'usage-dim': id => { usageDim = id; render(); },
  'drill': id => drillInto(id),
  'event-detail': id => eventModal(id),
  'event-drill': async id => { modal.close(); await drillInto(id); },
  'copy-event-id': id => copy(id, 'Request ID copied.'),
  'export-usage': () => {
    const q = new URLSearchParams(Object.entries(filters).filter(([k, v]) => v && k !== 'offset')).toString();
    const a = document.createElement('a'); a.href = `/admin/api/usage/export?${q}`; a.download = ''; document.body.append(a); a.click(); a.remove();
    toast('Export started. Up to 100,000 requests, newest first.');
  },
  'page-prev': async () => { filters.offset = String(Math.max(0, Number(filters.offset) - PAGE_SIZE)); await load(); },
  'page-next': async () => { filters.offset = String(Number(filters.offset) + PAGE_SIZE); await load(); },
  'app-usage': async id => { Object.assign(filters, { app_id: id, user_id: '', key_id: '', offset: '0' }); location.hash = 'usage'; await load(); },
  'user-usage': async id => { Object.assign(filters, { app_id: state.users.find(u => u.id === id)?.app_id ?? '', user_id: id, key_id: '', offset: '0' }); location.hash = 'usage'; await load(); },
  'revoke-key': id => { const k = state.keys.find(x => x.id === id); confirmModal('Revoke this key?', `<strong>${esc(k.name)}</strong> (<span class="mono">${esc(k.prefix)}…</span>) stops working for new requests. This cannot be undone.`, 'confirm-revoke', id, 'Revoke key'); },
  'confirm-revoke': async id => { await send(`/keys/${encodeURIComponent(id)}`, 'DELETE'); modal.close(); await load(); toast('Key revoked.'); },
  'delete-alias': id => { const n = state.apps.filter(a => a.default_model === id).length; confirmModal('Delete this alias?', `Clients calling <code>${esc(id)}</code> will get <code>404 model_not_found</code>.${n ? ` It is the default model of ${n} app${n === 1 ? '' : 's'}; change those first.` : ''}`, 'confirm-delete-alias', id, 'Delete alias'); },
  'confirm-delete-alias': async id => { await send(`/aliases/${encodeURIComponent(id)}`, 'DELETE'); modal.close(); await load(); toast('Alias deleted.'); },
  'delete-price': id => confirmModal('Delete this price?', `Requests served by <code>${esc(id)}</code> will be recorded at $0 until a price is added again.`, 'confirm-delete-price', id, 'Delete price'),
  'confirm-delete-price': async id => { await send(`/prices/${encodeURIComponent(id)}`, 'DELETE'); modal.close(); await load(); toast('Price deleted.'); },
  'delete-account': id => { const a = state.accounts.find(x => x.id === id); confirmModal('Delete this account?', `<strong>${esc(a.name)}</strong> and its encrypted key are removed. Traffic fails over to the remaining ${esc(providerName(a.provider))} accounts.`, 'confirm-delete-account', id, 'Delete account'); },
  'confirm-delete-account': async id => { await send(`/accounts/${encodeURIComponent(id)}`, 'DELETE'); modal.close(); await load(); toast('Account deleted.'); },
  'test-account': async (id, el) => {
    el.querySelector('span').textContent = 'Testing…';
    const r = await send(`/accounts/${encodeURIComponent(id)}/test`, 'POST', {});
    if (r.ok) toast(`Key works · ${fmt(r.latency_ms)} ms`); else toast(`Test failed: ${r.error?.message ?? 'unknown error'}`, 'error');
    await load();
  },
  'sync-credit': async (id, el) => {
    const label = el.querySelector('span');
    label.textContent = 'Syncing…';
    let r;
    try { r = await send(`/accounts/${encodeURIComponent(id)}/sync-credit`, 'POST', {}); } finally { label.textContent = 'Sync now'; }
    const a = normAccount(r.account ?? r);
    if (a.console?.status === 'connected' && !a.console.error_code) toast(`Balance read · ${usd(a.credit_left)} left`);
    else if (a.console) toast(CONSOLE_ERRORS[a.console.error_code] || 'Billing read failed. Last good balance retained.', 'error');
    else if (a.credit_sync_error) toast(a.credit_sync_error, 'error');
    else toast(a.credit != null ? `Credit synced · ${usd(a.credit_left)} left (${CREDIT_BASIS[a.credit_basis]?.[0] ?? 'gateway estimate'})` : 'Synced. No balance from the provider; enter it under Edit.');
    await load();
  },
  'reset-account': async id => { await send(`/accounts/${encodeURIComponent(id)}/reset`, 'POST', {}); await load(); toast('Account reset. It will receive traffic again.'); },
  'add-admin': () => addAdminModal(),
  'set-portal-password': (_id, el) => portalPasswordModal(el.dataset.email),
  'change-password': () => { setNav(false); changePasswordModal(); },
  // Fills the form's password (and its confirmation) and shows it, so the
  // owner can pass it on: nothing else will ever display it.
  'generate-password': (_id, el) => {
    const form = el.closest('form'), pw = randomPassword();
    for (const name of ['password', 'confirm']) {
      const input = form.elements[name];
      if (input) { input.value = pw; input.type = 'text'; }
    }
    form.elements.password.select();
    toast('Password generated. Copy it now: it is not shown again after you save.');
  },
  'signin-test': async (_id, el) => {
    const issuer = el.closest('form').elements.issuer.value.trim();
    if (!issuer) throw new Error('Enter an issuer URL to test.');
    si.test = await send('/signin/test', 'POST', { issuer });
    // Keep what is typed in the form: only the result line is replaced.
    $('#signin-test-result')?.remove();
    el.closest('form').insertAdjacentHTML('afterend', signInTestResult());
  },
  'signin-disable': async () => {
    // Counted now: people may have joined since the page was opened.
    const n = (await api('/signin')).passwordless_users;
    confirmModal('Turn off single sign-on?', `People sign in with their email and password only.${n ? ` <strong>${n} ${n === 1 ? 'person has' : 'people have'} no password</strong> and cannot sign in until you set one under Portal access.` : ''} The saved client secret is deleted.`, 'confirm-signin-disable', '', 'Turn off');
  },
  'confirm-signin-disable': async () => { si.data = await send('/signin', 'DELETE'); si.test = null; modal.close(); await load(); toast('Single sign-on is off.'); },
  'pick-email': (_id, el) => { const input = $('#f-email'); input.value = el.dataset.email; input.focus(); $$('.pick').forEach(b => b.classList.toggle('on', b === el)); },
  'access-tab': id => { access.tab = id; render(); },
  'set-portal-role': (_id, el) => {
    const { email, role } = el.dataset;
    if (role === 'admin') return confirmModal('Make admin?', `<strong>${esc(email)}</strong> will be able to approve requests and manage apps, users and keys. Upstream accounts, models and prices stay read-only for them.`, 'confirm-portal-role', '', 'Make admin', { email, role }, 'primary');
    return confirmModal('Make member?', `<strong>${esc(email)}</strong> loses admin rights at once and becomes read-only.`, 'confirm-portal-role', '', 'Make member', { email, role });
  },
  'confirm-portal-role': async (_id, el) => { await send('/portal-users', 'PATCH', { email: el.dataset.email, role: el.dataset.role }); modal.close(); await load(); toast(el.dataset.role === 'member' ? `${el.dataset.email} is now a read-only member.` : `${el.dataset.email} is now an admin.`); },
  'remove-portal-user': (_id, el) => confirmModal('Remove access?', `<strong>${esc(el.dataset.email)}</strong> is signed out now and cannot sign in again until you restore them.`, 'confirm-remove-portal-user', '', 'Remove access', { email: el.dataset.email }),
  'confirm-remove-portal-user': async (_id, el) => { await send('/portal-users', 'PATCH', { email: el.dataset.email, active: false }); modal.close(); await load(); toast('Access removed.'); },
  'restore-portal-user': async (_id, el) => { await send('/portal-users', 'PATCH', { email: el.dataset.email, active: true }); await load(); toast('Access restored.'); },
  'download-docs': async () => {
    if (!docsMarkdown[docGuide]) await loadDocs();
    if (!docsMarkdown[docGuide]) throw new Error('The guide is not loaded yet.');
    const url = URL.createObjectURL(new Blob([docsText()], { type: 'text/markdown;charset=utf-8' }));
    const a = document.createElement('a'); a.href = url; a.download = GUIDES[docGuide].file; a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  },
  'print-docs': () => window.print(),
  'retry-docs': () => { delete docsMarkdown[docGuide]; return loadDocs(true); },
  'logout': async () => { await send('/logout', 'POST'); state = null; csrf = ''; si = { loaded: false, loading: false, error: '', data: null, test: null }; location.hash = ''; await load(); },
};

// ---------------------------------------------------------------------------
// Theme, command palette, keyboard shortcuts, build status
// ---------------------------------------------------------------------------
function setTheme(theme, save = true) {
  if (theme === 'light') document.documentElement.dataset.theme = 'light';
  else document.documentElement.dataset.theme = 'dark';
  if (save) try { localStorage.setItem('sluice-theme', theme); } catch { /* storage blocked */ }
}
try { setTheme(localStorage.getItem('sluice-theme') ?? 'light', false); } catch { /* storage blocked */ }
const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
$('#palette-kbd').textContent = isMac ? '⌘K' : 'Ctrl K';

// `g` then a letter jumps to a page.
const JUMP = { o: 'overview', u: 'usage', a: 'apps', s: 'users', k: 'keys', q: 'access-requests', m: 'models', c: 'accounts', d: 'docs', p: 'portal-access', l: 'audit', t: 'settings' };
const jumpKey = id => Object.keys(JUMP).find(k => JUMP[k] === id);
const palette = $('#palette');
let paletteItems = [], paletteIndex = 0;

function paletteCommands() {
  const go = visibleNav().map(([id, name]) => ({ group: 'Go to', label: name, ico: id, hint: jumpKey(id) ? `g ${jumpKey(id)}` : '', run: () => { location.hash = id; } }));
  const admin = isMember() ? [
    { label: 'Request an API key', ico: 'keys', run: () => actions['new-request']() },
    { label: 'Request a new app', ico: 'apps', run: () => actions['new-app-request']() },
  ] : [
    { label: 'Create app', ico: 'apps', run: () => actions['new-app']() },
    { label: 'Create API key', ico: 'keys', run: () => actions['new-key']() },
    { label: 'Add app user', ico: 'users', run: () => actions['new-user']() },
    ...(canOwn() ? [
      { label: 'Add upstream account', ico: 'accounts', run: () => actions['new-account']() },
      { label: 'Add model alias', ico: 'models', run: () => actions['new-alias']() },
    ] : []),
  ];
  const general = [
    { label: 'Copy API base URL', ico: 'copy', run: () => actions['copy-endpoint']() },
    { label: 'Toggle light / dark theme', ico: 'overview', run: () => actions['toggle-theme']() },
    { label: 'Refresh data', ico: 'refresh', hint: 'r', run: () => load() },
    ...(state.portalUser.hasPassword ? [{ label: 'Change password', ico: 'keys', run: () => actions['change-password']() }] : []),
    { label: 'Sign out', ico: 'x', run: () => actions.logout() },
  ];
  return [...go, ...admin.map(c => ({ ...c, group: 'Create' })), ...general.map(c => ({ ...c, group: 'Commands' }))];
}

function renderPalette() {
  const q = $('#palette-input').value.trim().toLowerCase();
  paletteItems = paletteCommands().filter(c => !q || `${c.group} ${c.label}`.toLowerCase().includes(q));
  paletteIndex = Math.min(paletteIndex, Math.max(0, paletteItems.length - 1));
  let group = '';
  $('#palette-list').innerHTML = paletteItems.length ? paletteItems.map((c, i) => {
    const head = c.group !== group ? `<li class="palette-group" role="presentation">${esc(group = c.group)}</li>` : '';
    return `${head}<li class="palette-item ${i === paletteIndex ? 'on' : ''}" role="option" aria-selected="${i === paletteIndex}" data-palette="${i}">${icon(c.ico)}<span>${esc(c.label)}</span>${c.hint ? `<span class="hint">${esc(c.hint)}</span>` : ''}</li>`;
  }).join('') : '<li class="palette-empty">No matching commands</li>';
  $('#palette-list .palette-item.on')?.scrollIntoView({ block: 'nearest' });
}
function openPalette() {
  if (!state || modal.open) return;
  $('#palette-input').value = ''; paletteIndex = 0;
  renderPalette();
  if (!palette.open) palette.showModal();
  $('#palette-input').focus();
}
async function runPalette(i) {
  const c = paletteItems[i];
  if (!c) return;
  palette.close();
  try { await c.run(); } catch (error) { toast(error.message, 'error'); }
}
$('#palette-input').addEventListener('input', () => { paletteIndex = 0; renderPalette(); });
document.addEventListener('input', event => {
  const el = event.target;
  if (!el.matches?.('[data-access-search]')) return;
  access.q = el.value;
  const pos = el.selectionStart;
  render();
  const again = $('[data-access-search]');
  if (again) { again.focus(); again.setSelectionRange(pos, pos); }
});
$('#palette-input').addEventListener('keydown', event => {
  if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
    event.preventDefault();
    const n = paletteItems.length;
    if (n) { paletteIndex = (paletteIndex + (event.key === 'ArrowDown' ? 1 : n - 1)) % n; renderPalette(); }
  } else if (event.key === 'Enter') { event.preventDefault(); void runPalette(paletteIndex); }
});
$('#palette-list').addEventListener('click', event => { const li = event.target.closest('[data-palette]'); if (li) void runPalette(Number(li.dataset.palette)); });
palette.addEventListener('click', event => { if (event.target === palette) palette.close(); });

// Menus live inside scrolling tables, so the popover is placed with fixed positioning.
document.addEventListener('toggle', event => {
  const d = event.target;
  if (!(d instanceof HTMLDetailsElement) || !d.classList.contains('menu') || !d.open) return;
  const r = d.querySelector('summary').getBoundingClientRect(), pop = d.querySelector('.menu-pop');
  const below = window.innerHeight - r.bottom > pop.offsetHeight + 12;
  pop.style.top = `${below ? r.bottom + 4 : Math.max(8, r.top - pop.offsetHeight - 4)}px`;
  pop.style.left = `${Math.max(8, r.right - pop.offsetWidth)}px`;
}, true);
window.addEventListener('scroll', () => { for (const d of $$('details.menu[open]')) d.open = false; }, { passive: true });

let pendingG = 0;
document.addEventListener('keydown', event => {
  if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
    event.preventDefault();
    if (palette.open) palette.close(); else openPalette();
    return;
  }
  const typing = event.target.closest?.('input, textarea, select, [contenteditable]');
  if (typing || event.metaKey || event.ctrlKey || event.altKey || !state || modal.open || palette.open) return;
  if (event.key === '/') { event.preventDefault(); openPalette(); return; }
  if (event.key === 'r' && !pendingG) { void load(); return; }
  if (event.key === 'g') { pendingG = Date.now(); return; }
  if (pendingG && Date.now() - pendingG < 1200 && JUMP[event.key] && visibleNav().some(([id]) => id === JUMP[event.key])) location.hash = JUMP[event.key];
  pendingG = 0;
});

async function buildStatus() {
  const el = $('#build-status');
  try {
    const h = await (await fetch('/health', { cache: 'no-store' })).json();
    const ok = h.status === 'ok';
    el.innerHTML = `<i class="dot ${ok ? 'ok' : 'error'}"></i><span>${ok ? 'operational' : esc(h.status || 'degraded')}${h.version ? ` · ${esc(String(h.version).slice(0, 7))}` : ''}${h.active_requests ? ` · ${fmt(h.active_requests)} live` : ''}</span>`;
    el.title = h.version ? `Sluice ${h.version}` : 'Sluice health';
  } catch {
    el.innerHTML = '<i class="dot error"></i><span>unreachable</span>';
  }
}

document.addEventListener('click', async event => {
  const docLink = event.target.closest('a[data-doc-link]');
  if (docLink) {
    event.preventDefault();
    document.getElementById(docLink.getAttribute('href').slice(1))?.scrollIntoView({ behavior: 'smooth', block: 'start' });
    return;
  }
  if (event.target.closest('#nav a')) setNav(false);
  for (const d of $$('details.menu[open]')) if (!d.contains(event.target) || event.target.closest('.menu-item')) d.open = false;
  const el = event.target.closest('[data-action]');
  if (!el || !actions[el.dataset.action]) return;
  if (el.type === 'checkbox') { actions[el.dataset.action](el.dataset.id, el); return; }
  const busy = el.tagName === 'BUTTON' && !['close-modal', 'open-nav', 'close-nav'].includes(el.dataset.action);
  if (busy) el.disabled = true;
  try { await actions[el.dataset.action](el.dataset.id, el); } catch (error) { toast(error.message, 'error'); } finally { if (busy && el.isConnected) el.disabled = false; }
});

document.addEventListener('change', async event => {
  const el = event.target;
  if (el.dataset.audit) {
    audit[el.dataset.audit] = el.value;
    const p = resetAudit(); render(); await p;
  } else if (el.dataset.filter) {
    filters[el.dataset.filter] = el.value; filters.offset = '0';
    if (el.dataset.filter === 'app_id') { filters.user_id = ''; filters.key_id = ''; }
    await load();
  } else if (el.name === 'target' && $('#new-app-fields')) {
    $('#new-app-fields').hidden = el.value !== 'new';
  } else if (el.name === 'app_id' && el.closest('[data-form=key]')) {
    $('#f-user_id').innerHTML = ownerOptions(el.value);
  } else if (el.name === 't_provider' || el.name === 't_model' || (el.id === 'f-kind' && $('#target-list'))) {
    syncTargets();
    const i = Number(el.closest('.target-row')?.dataset.index);
    if (el.name === 't_provider') draftTargets[i] = { provider: el.value, model: '', custom: false };
    if (el.name === 't_model' && el.value === OTHER) draftTargets[i] = { ...draftTargets[i], model: '', custom: true };
    $('#target-list').innerHTML = targetRows();
    if (el.name === 't_model' && el.value === OTHER) $$('#target-list [name=t_model]')[i]?.focus();
  } else if (el.id === 'f-model-pick' && el.value) {
    const [provider, ...rest] = el.value.split('|');
    $('#f-model').value = rest.join('|'); $('#f-provider').value = provider;
  }
});

document.addEventListener('keydown', event => { if (event.key === 'Escape' && $('#sidebar').classList.contains('open')) setNav(false); });
modal.addEventListener('close', () => { $('#modal-content').replaceChildren(); draftTargets = []; });
window.addEventListener('hashchange', () => {
  const next = location.hash.slice(1);
  if (next.startsWith('doc-')) return;
  route(next);
  if (page === 'audit') void resetAudit();
  if (page === 'settings') void loadTelegram();
  render();
  $('#main').focus({ preventScroll: true });
  window.scrollTo(0, 0);
});

// A failed single sign-on comes back as ?auth_error=<code>.
const AUTH_ERRORS = {
  unconfigured: 'Single sign-on is not set up on this gateway. Sign in with your email and password.',
  rate_limited: 'Too many sign-in attempts. Wait a few minutes and try again.',
  unavailable: 'The sign-in provider could not be reached. Try again shortly, or sign in with your password.',
  no_email: 'The sign-in provider did not send an email address for you.',
  email_unverified: 'The sign-in provider has not verified your email address. Verify it there, then try again.',
  no_access: 'That account does not have access to this console. Ask the gateway owner to add you.',
  identity_mismatch: 'That email is linked to a different single sign-on identity here. Ask the gateway owner for help.',
};
const authError = new URLSearchParams(location.search).get('auth_error');
if (authError) {
  $('#login-error').textContent = AUTH_ERRORS[authError] ?? 'Single sign-on failed. Try again, or sign in with your password.';
  history.replaceState(null, '', `/platform${location.hash}`);
}
route(location.hash.slice(1));
await load();
void buildStatus();
void pollPending();
setInterval(() => { if (state && !document.hidden && !modal.open && !palette.open && !$('#main form:focus-within')) void load(); if (!document.hidden) void buildStatus(); void pollPending(); }, 30_000);
