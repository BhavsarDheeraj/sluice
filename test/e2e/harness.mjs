// Shared e2e harness: builds the gateway and the fake upstream, boots them on
// an empty temp data dir, and provisions an app, a user and API keys through
// the admin JSON API. The fake also stands in for the providers' billing
// consoles, so imported billing sessions are read from it too.
import { execFile, spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { rmSync } from 'node:fs';
import { mkdtemp, rm } from 'node:fs/promises';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { promisify } from 'node:util';

const run = promisify(execFile);
export const root = resolve(import.meta.dirname, '../..');
export const adminEmail = 'e2e-admin@example.com';

let binDir;
// buildBinaries compiles each binary once per test process.
export async function buildBinaries() {
  if (binDir) return binDir;
  const dir = await mkdtemp(join(tmpdir(), 'gw-e2e-bin-'));
  process.once('exit', () => rmSync(dir, { recursive: true, force: true }));
  const env = { ...process.env, CGO_ENABLED: '0' };
  await Promise.all([
    run('go', ['build', '-ldflags', `-X main.version=${process.env.SLUICE_BUILD_VERSION ?? 'e2e'}`, '-o', join(dir, 'sluice'), './cmd/sluice'], { cwd: root, env }),
    run('go', ['build', '-o', join(dir, 'fakeupstream'), './cmd/fakeupstream'], { cwd: root, env }),
    run('go', ['build', '-o', join(dir, 'mksession'), './test/e2e/mksession'], { cwd: root, env }),
  ]);
  return (binDir = dir);
}

function freePort() {
  return new Promise((ok, fail) => {
    const s = createServer().listen(0, '127.0.0.1', () => {
      const { port } = s.address();
      s.close(() => ok(port));
    }).on('error', fail);
  });
}

// spawnUntil starts cmd and resolves once a stdout/stderr line matches re.
function spawnUntil(cmd, args, env, re, logs) {
  return new Promise((ok, fail) => {
    const child = spawn(cmd, args, { env, stdio: ['ignore', 'pipe', 'pipe'] });
    let done = false;
    const onData = (buf) => {
      const text = buf.toString();
      logs.push(text);
      const m = text.match(re);
      if (m && !done) { done = true; ok({ child, match: m }); }
    };
    child.stdout.on('data', onData);
    child.stderr.on('data', onData);
    child.on('exit', (code) => { if (!done) { done = true; fail(new Error(`${cmd} exited ${code}:\n${logs.join('')}`)); } });
    setTimeout(() => { if (!done) { done = true; child.kill(); fail(new Error(`${cmd} did not start:\n${logs.join('')}`)); } }, 20_000);
  });
}

async function waitHealthy(base) {
  for (let i = 0; i < 100; i++) {
    try {
      const r = await fetch(`${base}/health`);
      if (r.ok) return r.json();
    } catch {}
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error('gateway never became healthy');
}

/**
 * Boot the fake upstream and the gateway on an empty temp data dir.
 * @param {{anthropicKeys?: string[], openaiKeys?: string[], env?: Record<string,string>, noSession?: boolean, port?: number,
 *   adminEmail?: string, seed?: (dataDir: string, fakeURL: string, bin: string) => Promise<void>}} opts
 *   noSession leaves the database without an owner, as a new install is: stack.session is null and stack.admin cannot be used.
 *   seed fills the data dir before the gateway starts; the gateway then uses the key file it finds there.
 */
export async function startStack(opts = {}) {
  const bin = await buildBinaries();
  const dataDir = await mkdtemp(join(tmpdir(), 'gw-e2e-data-'));
  const logs = [];
  const fake = await spawnUntil(join(bin, 'fakeupstream'), ['-port', '0'], { PATH: process.env.PATH },
    /fakeupstream listening on (\S+)/, logs);
  const fakeURL = fake.match[1];
  const port = opts.port ?? await freePort();
  if (opts.seed) await opts.seed(dataDir, fakeURL, bin);
  // A seeded data dir holds its own key file; an empty one gets a key from the environment.
  const encKey = opts.seed ? '' : randomBytes(32).toString('base64');
  // A clean env: nothing from the developer's shell (ANTHROPIC_API_KEY etc.) leaks in.
  const env = {
    PATH: process.env.PATH,
    SLUICE_PORT: String(port),
    SLUICE_DATA_DIR: dataDir,
    ...(encKey && { SLUICE_PROVIDER_ENCRYPTION_KEY: encKey }),
    SLUICE_ANTHROPIC_API_KEYS: (opts.anthropicKeys ?? ['sk-ant-e2e-1']).join(','),
    SLUICE_OPENAI_API_KEYS: (opts.openaiKeys ?? ['sk-e2e-openai-1']).join(','),
    SLUICE_ANTHROPIC_BASE_URL: fakeURL,
    SLUICE_OPENAI_BASE_URL: fakeURL,
    SLUICE_BILLING_ANTHROPIC_ORIGIN: fakeURL,
    SLUICE_BILLING_OPENAI_ORIGIN: fakeURL,
    SLUICE_FIRST_BYTE_TIMEOUT_MS: '5000',
    SLUICE_LOG_LEVEL: 'debug',
    ...opts.env,
  };
  const gw = await spawnUntil(join(bin, 'sluice'), ['serve'], env, /gateway listening/, logs);
  const base = `http://127.0.0.1:${port}`;
  const health = await waitHealthy(base);

  let session = null;
  if (!opts.noSession) {
    const { stdout } = await run(join(bin, 'mksession'), ['-data', dataDir, '-email', opts.adminEmail ?? adminEmail],
      { env: { PATH: process.env.PATH, SLUICE_PROVIDER_ENCRYPTION_KEY: encKey } });
    session = JSON.parse(stdout);
  }

  const stack = {
    base, fakeURL, dataDir, health, session, logs,
    /** Mint a portal session for email (role superadmin, admin or member). */
    async mintSession(email, role = 'member') {
      const { stdout } = await run(join(bin, 'mksession'), ['-data', dataDir, '-email', email, '-role', role],
        { env: { PATH: process.env.PATH, SLUICE_PROVIDER_ENCRYPTION_KEY: encKey } });
      return JSON.parse(stdout);
    },
    v1: `${base}/v1`,
    /** Call the admin JSON API with the injected portal session. */
    async admin(method, path, body) {
      const r = await fetch(`${base}/admin/api/${path}`, {
        method,
        headers: {
          cookie: `sluice_admin=${session.token}`,
          'x-csrf-token': session.csrf,
          ...(body !== undefined && { 'content-type': 'application/json' }),
        },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const text = await r.text();
      const json = text ? JSON.parse(text) : null;
      if (!r.ok) throw new Error(`${method} ${path} → ${r.status}: ${text}`);
      return json;
    },
    /** Queue a scripted reply on the fake upstream. */
    async script(provider, script) {
      const r = await fetch(`${fakeURL}/_script`, {
        method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ provider, script }),
      });
      if (r.status !== 204) throw new Error(`script: ${r.status} ${await r.text()}`);
    },
    async requests(provider = '') {
      return (await fetch(`${fakeURL}/_requests?provider=${provider}`)).json();
    },
    /**
     * Configure the fake billing console of one provider (replaces its state).
     * @param {'anthropic'|'openai'} provider
     * @param {{organization: string, session: string, balance_usd: number, rotate?: boolean, challenge?: boolean}} state
     */
    async billingSession(provider, state) {
      const r = await fetch(`${fakeURL}/_billing_session`, {
        method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ provider, ...state }),
      });
      if (r.status !== 204) throw new Error(`billing session: ${r.status} ${await r.text()}`);
    },
    async resetFake() { await fetch(`${fakeURL}/_reset`, { method: 'POST' }); },
    async stop() {
      for (const c of [gw.child, fake.child]) {
        if (c.exitCode === null) {
          const exited = new Promise((r) => c.once('exit', r));
          c.kill('SIGTERM');
          await exited;
        }
      }
      await rm(dataDir, { recursive: true, force: true });
    },
  };
  stack.gatewayProcess = gw.child;
  return stack;
}

/** Create an app plus a service key; returns {app, key, secret}. */
export async function provision(stack, appBody = {}, keyBody = {}) {
  const app = await stack.admin('POST', 'apps', { name: `e2e-${randomBytes(3).toString('hex')}`, default_model: 'balanced', ...appBody });
  const { key, secret } = await stack.admin('POST', 'keys', { app_id: app.id, name: 'service', ...keyBody });
  return { app, key, secret };
}
