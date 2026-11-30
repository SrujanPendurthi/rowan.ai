import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import { mkdtemp, readdir, readFile, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test, { type TestContext } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import pg from 'pg';
import { z } from 'zod';
import { AccountLimiter } from '../src/auth/limiter.ts';
import { createSession } from '../src/auth/sessions.ts';
import { hashToken } from '../src/auth/tokens.ts';
import { loadConfig } from '../src/config.ts';
import { newTestDB } from './helpers/db.ts';
import { startApp, type Client } from './helpers/server.ts';

const env = {
  DATABASE_URL: 'postgres://rowan:rowan@localhost:54329/rowan',
  ROWAN_CORE_URL: 'http://localhost:8080',
  ROWAN_WEB_ORIGIN: 'http://localhost:5173',
};
const mailConfig = (directory: string) => loadConfig({
  ...env, ROWAN_MAIL: 'file', ROWAN_MAIL_DIR: directory, ROWAN_COOKIE_SECURE: 'false',
});
const email = 'founder@example.com';
const password = 'correct horse battery staple';
const replacement = 'a different strong password';
const start = new Date('2026-11-30T12:00:00Z');
const minute = 60_000;
const post = (client: Client, route: string, body: unknown) =>
  client.request('POST', '/api/auth/' + route, { body });

async function mailDirectory(t: TestContext): Promise<string> {
  const directory = await mkdtemp(join(tmpdir(), 'rowan-mail-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  return directory;
}

async function nextMail(directory: string, seen: Set<string>, purpose: 'reset' | 'verify'): Promise<string> {
  for (let attempt = 0; attempt < 100; attempt++) {
    for (const name of await readdir(directory)) {
      if (seen.has(name)) continue;
      const file = join(directory, name);
      const text = await readFile(file, 'utf8');
      const match = text.match(/\n(http[^\s]+#[^\s]+)\n$/);
      if (!match) continue;
      seen.add(name);
      assert.equal((await stat(file)).mode & 0o777, 0o600);
      assert.ok(text.startsWith(`To: ${email}\nSubject: ${purpose === 'reset' ? 'Reset' : 'Verify'} your Rowan `));
      const link = new URL(match[1]!);
      assert.equal(link.origin, env.ROWAN_WEB_ORIGIN);
      assert.equal(link.pathname, '/' + purpose);
      assert.equal(link.search, '');
      const token = new URLSearchParams(link.hash.slice(1)).get('token') ?? '';
      assert.match(token, /^[A-Za-z0-9_-]{43}$/);
      assert.equal(Buffer.from(token, 'base64url').length, 32);
      return token;
    }
    await delay(20);
  }
  throw new Error('expected a message in the file outbox');
}

async function invalid(response: Response): Promise<void> {
  assert.equal(response.status, 400);
  assert.deepEqual(await response.json(), { error: { code: 'invalid_token', message: 'This link is invalid or expired.' } });
}

async function signup(client: Client): Promise<void> {
  assert.equal((await post(client, 'signup', { email, password, workspace_name: 'Desk' })).status, 201);
}

test('mail is off by default, and file mode requires insecure cookies and a directory', async (t) => {
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const config = loadConfig(env);
  assert.deepEqual(config.mail, { mode: 'off' });
  assert.throws(() => loadConfig({ ...env, ROWAN_MAIL: 'file', ROWAN_MAIL_DIR: '/tmp/mail' }), /ROWAN_COOKIE_SECURE=false/);
  assert.throws(() => loadConfig({ ...env, ROWAN_MAIL: 'file', ROWAN_COOKIE_SECURE: 'false' }), /ROWAN_MAIL_DIR/);
  assert.throws(() => loadConfig({ ...env, ROWAN_MAIL: 'smtp' }), /ROWAN_MAIL/);

  const client = await startApp(t, { pool, config });
  const capability = await client.request('GET', '/api/auth/mail');
  assert.deepEqual(await capability.json(), { available: false });
  for (const route of ['forgot', 'reset', 'request-verification', 'verify']) {
    const response = await post(client, route, {});
    assert.equal(response.status, 503);
    assert.equal(response.headers.get('cache-control'), 'no-store');
    assert.equal(response.headers.get('referrer-policy'), 'no-referrer');
    assert.deepEqual(await response.json(), { error: { code: 'mail_unavailable', message: 'email is unavailable' } });
    const csrf = await client.request('POST', '/api/auth/' + route, { origin: null, body: {} });
    assert.equal(csrf.status, 403);
    assert.equal(csrf.headers.get('referrer-policy'), 'no-referrer');
  }
});

test('reset links are private, expire, supersede earlier links and revoke sessions exactly once', async (t) => {
  const pool = await newTestDB(t);
  const directory = await mailDirectory(t);
  let now = start;
  const client = await startApp(t, { pool, config: mailConfig(directory), now: () => now });
  const capability = await client.request('GET', '/api/auth/mail');
  assert.equal(capability.status, 200);
  assert.deepEqual(await capability.json(), { available: true });
  await signup(client);
  const agent = await client.request('POST', '/api/keys', { body: { label: 'Agent' } });
  assert.equal(agent.status, 201);
  const agentToken = z.object({ token: z.string().startsWith('rk_live_') }).parse(await agent.json()).token;
  const login = () => post(client, 'login', { email, password });
  assert.equal((await client.request('GET', '/api/me')).status, 200);
  const firstSession = await login();
  const secondSession = await login();
  assert.deepEqual([firstSession.status, secondSession.status], [200, 200]);
  const user = (await pool.query<{ id: string; workspace_id: string; password_hash: string }>(
    'SELECT id, workspace_id, password_hash FROM users WHERE email = $1', [email],
  )).rows[0]!;
  const unknown = await post(client, 'forgot', { email: 'unknown@example.com' });
  const known = await post(client, 'forgot', { email: email.toUpperCase() });
  assert.equal(unknown.status, known.status);
  assert.equal(known.status, 202);
  assert.equal(await unknown.text(), await known.text());
  const seen = new Set<string>();
  const first = await nextMail(directory, seen, 'reset');
  const stored = (await pool.query<{ token_hash: Buffer; expires_at: Date }>(
    "SELECT token_hash, expires_at FROM account_tokens WHERE purpose = 'reset'",
  )).rows[0]!;
  assert.deepEqual(stored.token_hash, hashToken(first));
  assert.equal(stored.expires_at.getTime(), now.getTime() + 30 * minute);
  const issue = async () => {
    assert.equal((await post(client, 'forgot', { email })).status, 202);
    return nextMail(directory, seen, 'reset');
  };
  const reset = (token: string, newPassword = replacement) => post(client, 'reset', { token, password: newPassword });
  assert.equal((await post(client, 'forgot', { email })).status, 202);
  // The accepted request supersedes the first link even if delivery is still pending.
  await invalid(await reset(first));
  const second = await nextMail(directory, seen, 'reset');
  assert.notEqual(first, second);
  await invalid(await reset((second.startsWith('a') ? 'b' : 'a') + second.slice(1)));
  now = new Date(now.getTime() + 30 * minute);
  await invalid(await reset(second));

  const third = await issue();
  now = new Date(now.getTime() + 30 * minute - 1);
  for (const bad of ['a'.repeat(11), 'a'.repeat(257)]) {
    const response = await reset(third, bad);
    assert.equal(response.status, 400);
    assert.match(await response.text(), /invalid_request/);
  }
  const responses = await Promise.all([reset(third), reset(third)]);
  assert.deepEqual(responses.map(({ status }) => status).sort(), [200, 400]);
  await invalid(responses.find(({ status }) => status === 400)!);
  await invalid(await reset(third));
  for (const session of [firstSession, secondSession]) {
    const cookie = session.headers.get('set-cookie')!.split(';')[0]!;
    assert.equal((await client.request('GET', '/api/me', { headers: { Cookie: cookie } })).status, 401);
  }
  const keys = (await pool.query<{ kind: string; revoked_at: Date | null }>(
    'SELECT kind, revoked_at FROM api_keys WHERE user_id = $1 ORDER BY kind', [user.id],
  )).rows;
  assert.equal(keys.length, 4);
  assert.deepEqual(keys[0], { kind: 'agent', revoked_at: null });
  for (const key of keys.slice(1)) assert.deepEqual(key, { kind: 'session', revoked_at: now });
  assert.deepEqual((await pool.query(
    "SELECT revoked_at FROM api_keys WHERE key_hash = $1 AND kind = 'agent'", [hashToken(agentToken)],
  )).rows, [{ revoked_at: null }]);
  assert.equal(await createSession(pool, user.id, user.workspace_id, now, user.password_hash), null);
  assert.equal((await login()).status, 401);
  assert.equal((await post(client, 'login', { email, password: replacement })).status, 200);
  assert.equal((await readdir(directory)).length, 3);
});

test('verification preserves login and only records the verification timestamp', async (t) => {
  const pool = await newTestDB(t);
  const directory = await mailDirectory(t);
  let now = start;
  const client = await startApp(t, { pool, config: mailConfig(directory), now: () => now });
  await signup(client);
  assert.equal((await post(client, 'login', { email, password })).status, 200);
  const unknown = await post(client, 'request-verification', { email: 'unknown@example.com' });
  const known = await post(client, 'request-verification', { email });
  assert.equal(unknown.status, known.status);
  assert.equal(known.status, 202);
  assert.equal(await unknown.text(), await known.text());
  const seen = new Set<string>();
  const first = await nextMail(directory, seen, 'verify');
  const issue = async () => {
    assert.equal((await post(client, 'request-verification', { email })).status, 202);
    return nextMail(directory, seen, 'verify');
  };
  const second = await issue();
  const verify = (token: string) => client.request('POST', '/api/auth/verify', { body: { token }, headers: { Cookie: '' } });
  await invalid(await verify(first));
  await invalid(await post(client, 'reset', { token: second, password: replacement }));
  now = new Date(now.getTime() + 24 * 60 * minute);
  await invalid(await verify(second));
  const fresh = await issue();
  const before = (await pool.query<{ email_verified_at: Date | null }>('SELECT * FROM users')).rows[0]!;
  assert.equal(before.email_verified_at, null);
  const responses = await Promise.all([verify(fresh), verify(fresh)]);
  assert.deepEqual(responses.map(({ status }) => status).sort(), [200, 400]);
  await invalid(responses.find(({ status }) => status === 400)!);
  await invalid(await verify(fresh));
  assert.deepEqual((await pool.query('SELECT * FROM users')).rows[0], { ...before, email_verified_at: now });
  assert.equal((await client.request('GET', '/api/me')).status, 200);
  assert.equal((await readdir(directory)).length, 3);
});

test('account limits normalize email, use socket IP and bound the number of keys', async (t) => {
  const limiter = new AccountLimiter(1, 2);
  assert.equal(limiter.take('a', start), 0);
  assert.equal(limiter.take('b', start), 0);
  assert.equal(limiter.take('c', start), 900);
  assert.equal(limiter.take('a', start), 900);
  assert.equal(limiter.take('c', new Date(start.getTime() + 15 * minute)), 0);

  const pool = await newTestDB(t);
  const directory = await mailDirectory(t);
  const client = await startApp(t, { pool, config: mailConfig(directory), now: () => start });
  for (let i = 0; i < 5; i++) assert.equal((await post(client, 'forgot', { email })).status, 202);
  const blocked = await post(client, 'forgot', { email: email.toUpperCase() });
  assert.equal(blocked.status, 429);
  assert.equal(blocked.headers.get('retry-after'), '900');
  for (let i = 6; i <= 20; i++) {
    const response = await client.request('POST', '/api/auth/forgot', {
      body: { email: `other${i}@example.com` }, headers: { 'X-Forwarded-For': `198.51.100.${i}` },
    });
    assert.equal(response.status, i === 20 ? 429 : 202);
  }
  for (let i = 0; i <= 20; i++) {
    const response = await client.request('POST', '/api/auth/reset', {
      body: { token: randomBytes(32).toString('base64url'), password },
      headers: { 'X-Forwarded-For': `198.51.100.${i}` },
    });
    if (i === 20) assert.equal(response.status, 429);
    else await invalid(response);
  }
});

test('delivery failure leaves the accepted response and logs only a fixed message', { timeout: 10_000 }, async (t) => {
  const pool = await newTestDB(t);
  const directory = await mailDirectory(t);
  const blocked = join(directory, 'not-a-directory');
  await writeFile(blocked, '');
  const client = await startApp(t, { pool, config: mailConfig(blocked) });
  await signup(client);
  const logged = Promise.withResolvers<void>();
  const error = t.mock.method(console, 'error', () => logged.resolve());
  const response = await post(client, 'forgot', { email });
  assert.equal(response.status, 202);
  assert.deepEqual(await response.json(), { ok: true });
  await logged.promise;
  assert.deepEqual(error.mock.calls.map(call => call.arguments), [['account email delivery failed']]);
});
