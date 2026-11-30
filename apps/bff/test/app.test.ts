import { tmpdir } from 'node:os';
import { join } from 'node:path';
import assert from 'node:assert/strict';
import { createServer, IncomingMessage, request, ServerResponse } from 'node:http';
import { Socket } from 'node:net';
import { setImmediate } from 'node:timers/promises';
import test from 'node:test';
import { mkdtemp, mkdir, writeFile, rm, readdir } from 'node:fs/promises';
import { z } from 'zod';
import { once } from 'node:events';
import pg from 'pg';
import { createApp } from '../src/app.ts';
import { loadConfig } from '../src/config.ts';
import { BadRequestError, getCookie, parseJSON, PayloadTooLargeError, readBody } from '../src/http.ts';
import { newTestDB } from './helpers/db.ts';
import { startApp } from './helpers/server.ts';

const env = {
  DATABASE_URL: 'postgres://rowan:rowan@localhost:54329/rowan',
  ROWAN_CORE_URL: 'http://localhost:8080/',
  ROWAN_WEB_ORIGIN: 'http://localhost:3000/',
};

test('readiness requires both the database and core and exposes only status', async (t) => {
  const pool = await newTestDB(t);
  const config = loadConfig(env);
  let calls = 0;
  let coreStatus = 200;
  let now = 0;
  const fetchCore: typeof fetch = async (input, init) => {
    calls++;
    assert.equal(input, 'http://localhost:8080/healthz');
    assert.equal(init?.headers, undefined);
    return new Response('private details', { status: coreStatus });
  };
  const client = await startApp(t, { pool, config, now: () => new Date(now), fetch: fetchCore });
  assert.equal((await client.request('GET', '/healthz', { origin: null })).status, 200);
  assert.equal(calls, 0);
  for (const status of [200, 503, 200]) {
    coreStatus = status;
    const result = await client.request('GET', '/readyz', { origin: null });
    assert.equal(result.status, status);
    assert.equal(result.headers.get('cache-control'), 'no-store');
    assert.deepEqual(await result.json(), { ok: status === 200 });
    const head = await client.request('HEAD', '/readyz', { origin: null });
    assert.equal(head.status, status);
    assert.equal(head.headers.get('cache-control'), 'no-store');
    assert.equal(await head.text(), '');
    now += 1000;
  }
  // A 200 is reused by its HEAD probe. A 503 is not, so its HEAD re-checks core: 1 + 2 + 1.
  assert.equal(calls, 4);

  const closedPool = new pg.Pool();
  await closedPool.end();
  const broken = await startApp(t, { pool: closedPool, config, fetch: fetchCore });
  const result = await broken.request('GET', '/readyz', { origin: null });
  assert.equal(result.status, 503);
  assert.deepEqual(await result.json(), { ok: false });
});

test('concurrent readiness probes share one query and reuse the result for one second', async (t) => {
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const query = Promise.withResolvers<pg.QueryResult>();
  const queryDatabase = t.mock.method(pool, 'query', () => query.promise);
  const fetchCore = t.mock.fn(async () => new Response(null, { status: 200 }));
  let now = 0;
  const app = createApp({ pool, config: loadConfig(env), now: () => new Date(now), fetch: fetchCore });
  const probe = () => {
    const req = new IncomingMessage(new Socket());
    req.method = 'GET';
    req.url = '/readyz';
    const res = new ServerResponse(req);
    const response = Promise.withResolvers<number>();
    t.mock.method(res, 'end', () => {
      response.resolve(res.statusCode);
      return res;
    });
    app(req, res);
    return response.promise;
  };

  const responses = Array.from({ length: 20 }, probe);
  await Promise.resolve();
  assert.equal(queryDatabase.mock.callCount(), 1);
  // Advance past the cache duration while the initial check is still pending.
  now += 1500;
  responses.push(probe());
  query.resolve({ command: 'SELECT', rowCount: 1, oid: 0, fields: [], rows: [] });
  for (const status of await Promise.all(responses)) assert.equal(status, 200);
  now += 999;
  assert.equal(await probe(), 200);
  assert.equal(queryDatabase.mock.callCount(), 1);
  assert.equal(fetchCore.mock.callCount(), 1);

  now += 1;
  assert.equal(await probe(), 200);
  assert.equal(queryDatabase.mock.callCount(), 2);
  assert.equal(fetchCore.mock.callCount(), 2);
});

test('a failed readiness result is not reused once it settles', async (t) => {
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const queryDatabase = t.mock.method(pool, 'query', async () => ({
    command: 'SELECT', rowCount: 1, oid: 0, fields: [], rows: [],
  }) as pg.QueryResult);
  let status = 503;
  const client = await startApp(t, {
    pool, config: loadConfig(env), now: () => new Date(0),
    fetch: async () => new Response(null, { status }),
  });
  const down = await client.request('GET', '/readyz', { origin: null });
  assert.equal(down.status, 503);
  await down.text();
  // The clock has not moved, so only a reused result would still be 503.
  status = 200;
  const up = await client.request('GET', '/readyz', { origin: null });
  assert.equal(up.status, 200);
  assert.equal(queryDatabase.mock.callCount(), 2);
});

test('a readiness query can reject after the probe times out', { timeout: 5000 }, async (t) => {
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const query = Promise.withResolvers<pg.QueryResult>();
  t.mock.method(pool, 'query', () => query.promise);
  const client = await startApp(t, {
    pool,
    config: loadConfig(env),
    fetch: async () => new Response(null, { status: 200 }),
  });

  const result = await client.request('GET', '/readyz', { origin: null });
  assert.equal(result.status, 503);
  assert.deepEqual(await result.json(), { ok: false });
  query.reject(new Error('late database failure'));
  // Give the test runner a turn to report an unhandled rejection.
  await setImmediate();
});

test('health, missing routes, and origin guard', async (t) => {
  const pool = await newTestDB(t);
  const client = await startApp(t, { pool, config: loadConfig(env) });
  const health = await client.request('GET', '/healthz');
  assert.equal(health.status, 200);
  assert.deepEqual(await health.json(), { ok: true });
  const healthHead = await client.request('HEAD', '/healthz', { origin: null });
  assert.equal(healthHead.status, 200);
  assert.equal(healthHead.headers.get('cache-control'), 'no-store');
  assert.equal(await healthHead.text(), '');
  const missing = await client.request('GET', '/nope');
  assert.equal(missing.status, 404);
  assert.equal(missing.headers.get('cache-control'), 'no-store');
  assert.deepEqual(await missing.json(), { error: { code: 'not_found', message: 'not found' } });
  for (const origin of [null, 'https://evil.example']) {
    const denied = await client.request('POST', '/api/anything', { origin });
    assert.equal(denied.status, 403);
    assert.deepEqual(await denied.json(), { error: { code: 'origin_forbidden', message: 'origin forbidden' } });
  }
  assert.equal((await client.request('POST', '/api/anything')).status, 404);
  assert.equal((await client.request('POST', '/api', { origin: null })).status, 403);
  assert.equal((await client.request('HEAD', '/api/anything', { origin: null })).status, 404);
  assert.equal((await client.request('POST', '/apiculture', { origin: null })).status, 404);

  const files = (await readdir(new URL('../../../migrations/', import.meta.url))).filter((f) => f.endsWith('.sql')).sort();
  const ledger = await pool.query<{ version: string }>('SELECT version FROM schema_migrations ORDER BY version');
  assert.deepEqual(ledger.rows.map((row) => row.version), files);
  assert.equal((await pool.query('SELECT * FROM users')).rowCount, 0);

  const logged = t.mock.method(console, 'error', () => {});
  const broken = await startApp(t, {
    pool,
    config: {
      ...loadConfig(env),
      get webOrigin(): string { throw new Error('private database details'); },
    },
  });
  const failure = await broken.request('POST', '/api/anything', { origin: 'http://localhost:3000' });
  assert.equal(failure.status, 500);
  assert.deepEqual(await failure.json(), { error: { code: 'internal', message: 'internal error' } });
  assert.equal(logged.mock.callCount(), 1);
});

test('config validates env and applies defaults', () => {
  assert.throws(() => loadConfig({}), /DATABASE_URL/);
  assert.throws(() => loadConfig({ ...env, ROWAN_CORE_URL: 'ftp://x' }), /ROWAN_CORE_URL/);
  assert.throws(() => loadConfig({ ...env, ROWAN_WEB_ORIGIN: 'not a URL' }), /ROWAN_WEB_ORIGIN/);
  for (const PORT of ['0', '65536', 'bad', '']) {
    assert.throws(() => loadConfig({ ...env, PORT }), /PORT/);
  }
  assert.throws(() => loadConfig({ ...env, ROWAN_COOKIE_SECURE: 'no' }), /ROWAN_COOKIE_SECURE/);
  const config = loadConfig(env);
  assert.equal(config.port, 8081);
  assert.equal(config.cookieSecure, true);
  assert.equal(config.coreUrl, 'http://localhost:8080');
  assert.equal(config.webOrigin, 'http://localhost:3000');
  assert.equal(loadConfig({ ...env, ROWAN_COOKIE_SECURE: 'false' }).cookieSecure, false);
});

test('HTTP helpers validate JSON, cookies, and body size boundary', async () => {
  const schema = z.object({ name: z.string() });
  assert.deepEqual(parseJSON(Buffer.from('{"name":"Rowan"}'), schema), { name: 'Rowan' });
  assert.throws(() => parseJSON(Buffer.from('{'), schema), BadRequestError);
  assert.throws(() => parseJSON(Buffer.from('{"name":1}'), schema), /name/);
  const req = new IncomingMessage(new Socket());
  req.headers.cookie = 'other=x; rowan_session=rk_sess_abc';
  assert.equal(getCookie(req, 'rowan_session'), 'rk_sess_abc');
  assert.equal(getCookie(req, 'missing'), undefined);
  for (const size of [0, 1_048_576, 1_048_577]) {
    const bodyReq = new IncomingMessage(new Socket());
    const result = readBody(bodyReq);
    bodyReq.push(Buffer.alloc(size));
    bodyReq.push(null);
    if (size > 1_048_576) await assert.rejects(result, PayloadTooLargeError);
    else assert.equal((await result).length, size);
  }
});

test('GET // returns not_found for an invalid request URL', async (t) => {
  const pool = await newTestDB(t);
  const server = createServer(createApp({ pool, config: loadConfig(env) }));
  t.after(() => new Promise<void>((resolve) => server.close(() => resolve())));
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const address = server.address();
  assert.ok(address && typeof address !== 'string');
  const response = await new Promise<{ status: number | undefined; body: string }>((resolve, reject) => {
    const req = request({ host: '127.0.0.1', port: address.port, path: '//', method: 'GET' }, (res) => {
      let body = '';
      res.setEncoding('utf8');
      res.on('data', (chunk: string) => { body += chunk; });
      res.on('end', () => resolve({ status: res.statusCode, body }));
    });
    req.on('error', reject);
    req.end();
  });
  assert.equal(response.status, 404);
  assert.deepEqual(JSON.parse(response.body), { error: { code: 'not_found', message: 'not found' } });
});

test('web origin rejects paths and noncanonical origins while core URL permits paths', () => {
  for (const ROWAN_WEB_ORIGIN of ['http://localhost:3000/app', 'HTTP://Localhost:3000']) {
    assert.throws(() => loadConfig({ ...env, ROWAN_WEB_ORIGIN }), /ROWAN_WEB_ORIGIN/);
  }
  assert.equal(loadConfig({ ...env, ROWAN_CORE_URL: 'http://localhost:8080/app/' }).coreUrl, 'http://localhost:8080/app');
});

test('web dist config requires absolute directory containing index.html', async (t) => {
  const dist = await mkdtemp(join(tmpdir(), 'rowan-config-'));
  t.after(() => rm(dist, {recursive:true,force:true}));
  for (const ROWAN_WEB_DIST of ['relative/dist', join(dist,'missing'), dist]) {
    assert.throws(() => loadConfig({...env,ROWAN_WEB_DIST}), /ROWAN_WEB_DIST/);
  }
  await mkdir(join(dist,'index.html'));
  assert.throws(() => loadConfig({...env,ROWAN_WEB_DIST:dist}), /ROWAN_WEB_DIST/);
  await rm(join(dist,'index.html'),{recursive:true});
  await writeFile(join(dist,'index.html'), '<div id="root"></div>');
  assert.throws(() => loadConfig({...env,ROWAN_WEB_DIST:join(dist,'index.html')}), /ROWAN_WEB_DIST/);
  assert.equal(loadConfig({...env,ROWAN_WEB_DIST:dist}).webDist, dist);
});
