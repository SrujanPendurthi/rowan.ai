import assert from 'node:assert/strict';
import { once } from 'node:events';
import http from 'node:http';
import { Socket } from 'node:net';
import type { TestContext } from 'node:test';
import test from 'node:test';
import pg from 'pg';
import { createApp } from '../src/app.ts';
import { loadConfig } from '../src/config.ts';
import { stripeWebhookForward } from '../src/proxy.ts';
import { startApp } from './helpers/server.ts';

const cookie = { Cookie: 'other=secret; rowan_session=rk_sess_proxy' };
const config = loadConfig({
  DATABASE_URL: 'postgres://unused:unused@127.0.0.1:1/unused',
  ROWAN_CORE_URL: 'http://127.0.0.1:1',
  ROWAN_WEB_ORIGIN: 'http://localhost:3000',
});

type Recorded = { method: string | undefined; url: string | undefined; headers: http.IncomingHttpHeaders; body: Buffer };

async function fakeCore(t: TestContext, status = 200, body: string | Buffer = '', headers: Record<string, string> = {}) {
  const requests: Recorded[] = [];
  const server = http.createServer(async (req, res) => {
    const chunks: Buffer[] = [];
    for await (const chunk of req) {
      const value: unknown = chunk;
      assert.ok(Buffer.isBuffer(value));
      chunks.push(value);
    }
    requests.push({ method: req.method, url: req.url, headers: req.headers, body: Buffer.concat(chunks) });
    res.writeHead(status, headers);
    res.end(body);
  });
  t.after(() => new Promise<void>((resolve, reject) => {
    if (!server.listening) { resolve(); return; }
    server.close((error) => error ? reject(error) : resolve());
    server.closeAllConnections();
  }));
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const address = server.address();
  assert.ok(address && typeof address !== 'string');
  return { requests, server, url: `http://127.0.0.1:${address.port}` };
}

async function clientFor(t: TestContext, coreUrl: string, fetchImpl?: typeof fetch, billingEnabled = false) {
  // No connection is opened. Any accidental DB lookup fails against the unused port.
  const pool = new pg.Pool({ connectionString: config.databaseUrl });
  t.after(() => pool.end());
  return startApp(t, { pool, config: { ...config, coreUrl, billingEnabled }, ...(fetchImpl ? { fetch: fetchImpl } : {}) });
}

test('proxy preserves path, query, JSON bytes, status, and allowed headers only', async (t) => {
  const body = '{ "error": {"code":"conflict"} }\n';
  const core = await fakeCore(t, 409, body, {
    'Content-Type': 'application/json', 'Idempotent-Replay': 'true', 'Retry-After': '12',
    'WWW-Authenticate': 'Bearer', 'X-Internal': '1', 'Set-Cookie': 'secret=1',
    'Access-Control-Allow-Origin': '*',
  });
  const client = await clientFor(t, core.url);
  const input = '{ "company_id": "123" }\n';
  const response = await client.request('POST', '/api/v1/enrichment/run?x=1&name=a%2Fb', {
    body: input,
    headers: { ...cookie, 'Idempotency-Key': 'k1', Accept: 'application/json',
      Authorization: 'Bearer client-token', 'X-Secret': 'private', 'X-Forwarded-For': '1.2.3.4' },
  });
  assert.equal(response.status, 409);
  assert.equal(await response.text(), body);
  assert.equal(response.headers.get('Content-Type'), 'application/json');
  assert.equal(response.headers.get('Idempotent-Replay'), 'true');
  assert.equal(response.headers.get('Retry-After'), '12');
  assert.equal(response.headers.get('WWW-Authenticate'), 'Bearer');
  for (const name of ['X-Internal', 'Set-Cookie', 'Access-Control-Allow-Origin']) assert.equal(response.headers.get(name), null);
  assert.equal(core.requests.length, 1);
  const request = core.requests[0]!;
  assert.equal(request.method, 'POST');
  assert.equal(request.url, '/v1/enrichment/run?x=1&name=a%2Fb');
  assert.deepEqual(request.body, Buffer.from(input));
  assert.equal(request.headers.authorization, 'Bearer rk_sess_proxy');
  assert.equal(request.headers['idempotency-key'], 'k1');
  assert.equal(request.headers['content-type'], 'application/json');
  assert.equal(request.headers.accept, 'application/json');
  for (const name of ['cookie', 'origin', 'x-secret', 'x-forwarded-for']) assert.equal(request.headers[name], undefined);
});

test('proxy passes CSV and binary bytes unchanged', async (t) => {
  const bytes = Buffer.from('name,value\r\n"Rowan",42\r\n');
  const core = await fakeCore(t, 200, bytes, {
    'Content-Type': 'text/csv', 'Content-Disposition': 'attachment; filename="export.csv"',
  });
  const client = await clientFor(t, core.url);
  const response = await client.request('PUT', '/api/v1/exports', {
    headers: { ...cookie, 'Content-Type': 'text/csv' }, body: bytes,
  });
  assert.equal(response.status, 200);
  assert.equal(response.headers.get('Content-Type'), 'text/csv');
  assert.equal(response.headers.get('Content-Disposition'), 'attachment; filename="export.csv"');
  assert.deepEqual(Buffer.from(await response.arrayBuffer()), bytes);
  assert.deepEqual(core.requests[0]!.body, bytes);
  assert.equal(core.requests[0]!.headers['content-type'], 'text/csv');
});

test('proxy rejects absent session, oversized body, and foreign or missing Origin before core calls', async (t) => {
  const core = await fakeCore(t);
  const client = await clientFor(t, core.url);
  const unauthorized = await client.request('GET', '/api/v1/credits', { headers: { Authorization: 'Bearer ignored' } });
  assert.equal(unauthorized.status, 401);
  assert.deepEqual(await unauthorized.json(), { error: { code: 'unauthorized', message: 'authentication required' } });
  const oversized = await client.request('POST', '/api/v1/enrichment/run', {
    headers: cookie, body: Buffer.alloc(1_048_577),
  });
  assert.equal(oversized.status, 413);
  assert.deepEqual(await oversized.json(), { error: { code: 'payload_too_large', message: 'payload too large' } });
  for (const origin of ['https://evil.example', null]) {
    const forbidden = await client.request('POST', '/api/v1/enrichment/run', { headers: cookie, origin });
    assert.equal(forbidden.status, 403);
    assert.deepEqual(await forbidden.json(), { error: { code: 'origin_forbidden', message: 'origin forbidden' } });
  }
  assert.equal(core.requests.length, 0);
});

test('proxy accepts exact body limit and GET, HEAD, PATCH, DELETE, OPTIONS methods', async (t) => {
  const core = await fakeCore(t, 200, 'ok');
  const client = await clientFor(t, core.url);
  const boundary = Buffer.alloc(1_048_576, 0xff);
  const response = await client.request('POST', '/api/v1/data', { headers: cookie, body: boundary });
  assert.equal(response.status, 200);
  await response.text();
  assert.deepEqual(core.requests[0]!.body, boundary);
  for (const method of ['GET', 'HEAD', 'PATCH', 'DELETE', 'OPTIONS']) {
    const response = await client.request(method, '/api/v1/data', { headers: cookie });
    assert.equal(response.status, 200);
    await response.text();
    const recorded = core.requests.at(-1)!;
    assert.equal(recorded.method, method);
    assert.equal(recorded.body.length, 0);
  }
});

test('closed core port returns fixed 502 and logs internal error', async (t) => {
  const core = await fakeCore(t);
  await new Promise<void>((resolve, reject) => core.server.close((error) => error ? reject(error) : resolve()));
  const logged = t.mock.method(console, 'error', () => {});
  const client = await clientFor(t, core.url);
  const response = await client.request('GET', '/api/v1/credits', { headers: cookie });
  assert.equal(response.status, 502);
  const body = await response.text();
  assert.doesNotMatch(body, /ECONNREFUSED/);
  assert.deepEqual(JSON.parse(body), { error: { code: 'core_unavailable', message: 'core service unavailable' } });
  assert.equal(logged.mock.callCount(), 1);
});

test('proxy uses injected fetch and 30 second timeout', async (t) => {
  const logged = t.mock.method(console, 'error', () => {});
  const timeout = t.mock.method(AbortSignal, 'timeout', (milliseconds: number) => {
    assert.equal(milliseconds, 30000);
    return AbortSignal.abort(new DOMException('private timeout details', 'TimeoutError'));
  });
  const fetchImpl: typeof fetch = async (_input, init) => {
    assert.ok(init?.signal);
    init.signal.throwIfAborted();
    throw new Error('unreachable');
  };
  const client = await clientFor(t, config.coreUrl, fetchImpl);
  const response = await client.request('GET', '/api/v1/credits', { headers: cookie });
  assert.equal(response.status, 502);
  assert.deepEqual(await response.json(), { error: { code: 'core_unavailable', message: 'core service unavailable' } });
  assert.equal(timeout.mock.callCount(), 1);
  assert.equal(logged.mock.callCount(), 1);
});

test('proxy preserves redirect status without following Location or copying it', async (t) => {
  const core = await fakeCore(t, 307, 'redirect', { Location: '/elsewhere' });
  const client = await clientFor(t, core.url);
  const response = await client.request('GET', '/api/v1/data', { headers: cookie });
  assert.equal(response.status, 307);
  assert.equal(await response.text(), 'redirect');
  assert.equal(response.headers.get('Location'), null);
  assert.equal(core.requests.length, 1);
});


test('proxy forwards normalized absolute request targets and retains the query', async (t) => {
  const core = await fakeCore(t, 200, 'ok');
  const pool = new pg.Pool({ connectionString: config.databaseUrl });
  t.after(() => pool.end());
  const server = http.createServer(createApp({ pool, config: { ...config, coreUrl: core.url } }));
  t.after(() => new Promise<void>((resolve, reject) => {
    server.close((error) => error ? reject(error) : resolve());
    server.closeAllConnections();
  }));
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const address = server.address();
  assert.ok(address && typeof address !== 'string');
  // Raw HTTP preserves the absolute target and dot segments that fetch normalizes locally.
  await new Promise<void>((resolve, reject) => {
    const request = http.request({ host: '127.0.0.1', port: address.port, method: 'GET',
      path: 'http://localhost/api/v1/unused/../credits?x=1&name=a%2Fb', headers: cookie }, (response) => {
      assert.equal(response.statusCode, 200);
      response.resume();
      response.on('end', resolve);
      response.on('error', reject);
    });
    request.on('error', reject);
    request.end();
  });
  assert.equal(core.requests[0]!.url, '/v1/credits?x=1&name=a%2Fb');
});

test('proxy passes redacted fields header', async (t) => {
  const core = await fakeCore(t, 200, 'csv', {'X-Rowan-Redacted-Fields':'revenue_cents'});
  const client = await clientFor(t, core.url);
  const response = await client.request('GET', '/api/v1/exports', {headers:cookie});
  assert.equal(response.headers.get('X-Rowan-Redacted-Fields'), 'revenue_cents');
});

const webhookHeaders = {
  'Stripe-Signature': 't=1800000000,v1=fake',
  'Content-Type': 'application/json; charset=UTF-8',
};

test('Stripe webhook is off by default and only test mode opts in', async (t) => {
  const disabled = await clientFor(t, config.coreUrl, async () => {
    assert.fail('disabled billing must not contact core');
  });
  const response = await disabled.request('POST', '/stripe/webhook', { origin: null, body: '{ }', headers: webhookHeaders });
  assert.equal(response.status, 503);
  assert.deepEqual(await response.json(), { error: { code: 'billing_unavailable', message: 'billing unavailable' } });
  assert.equal(config.billingEnabled, false);
  for (const mode of ['off', 'live', 'test']) {
    const cfg = loadConfig({
      DATABASE_URL: config.databaseUrl, ROWAN_CORE_URL: config.coreUrl, ROWAN_WEB_ORIGIN: config.webOrigin,
      ROWAN_BILLING: mode,
    });
    assert.equal(cfg.billingEnabled, mode === 'test');
  }
});

test('Stripe webhook forwards raw bytes and only required headers without session or Origin', async (t) => {
  const core = await fakeCore(t, 400, '{"error":{"code":"invalid_request"}}', {
    'Content-Type': 'application/json', 'Set-Cookie': 'unexpected=1',
  });
  const client = await clientFor(t, core.url, undefined, true);
  const raw = Buffer.concat([Buffer.from(' { "amount" : 1 }\r\n'), Buffer.from([0xff, 0x00])]);
  const response = await client.request('POST', '/stripe/webhook', {
    origin: null, body: raw, headers: webhookHeaders,
  });
  assert.equal(response.status, 400);
  assert.equal(await response.text(), '{"error":{"code":"invalid_request"}}');
  assert.equal(response.headers.get('set-cookie'), null);
  assert.equal(core.requests.length, 1);
  const request = core.requests[0]!;
  assert.equal(request.method, 'POST');
  assert.equal(request.url, '/stripe/webhook');
  assert.deepEqual(request.body, raw);
  assert.equal(request.headers['stripe-signature'], webhookHeaders['Stripe-Signature']);
  assert.equal(request.headers['content-type'], webhookHeaders['Content-Type']);
  const extra = await client.request('POST', '/stripe/webhook?ignored=1', {
    origin: 'https://foreign.example', body: raw,
    headers: { ...webhookHeaders, ...cookie, Authorization: 'Bearer private', 'Idempotency-Key': 'private' },
  });
  assert.equal(extra.status, 400);
  const extraForward = core.requests[1]!;
  assert.equal(extraForward.url, '/stripe/webhook');
  for (const name of ['authorization', 'cookie', 'origin', 'idempotency-key']) {
    assert.equal(extraForward.headers[name], undefined);
  }
});

test('Stripe webhook rejects aliases, other methods and unsigned requests while browser guards still apply', async (t) => {
  const core = await fakeCore(t);
  const client = await clientFor(t, core.url, undefined, true);
  for (const path of ['/stripe/webhook/', '/stripe/%77ebhook', '/api/stripe/webhook']) {
    const response = await client.request('POST', path, { headers: webhookHeaders, origin: null });
    assert.equal(response.status, path.startsWith('/api/') ? 403 : 404);
  }
  for (const method of ['GET', 'HEAD', 'PUT', 'OPTIONS']) {
    assert.equal((await client.request(method, '/stripe/webhook', { headers: webhookHeaders, origin: null })).status, 404);
  }
  const unsigned = await client.request('POST', '/stripe/webhook', { origin: null });
  assert.equal(unsigned.status, 400);
  assert.deepEqual(await unsigned.json(), { error: { code: 'invalid_request', message: 'invalid request' } });
  assert.equal((await client.request('POST', '/api/v1/exports', { headers: webhookHeaders })).status, 401);
  for (const origin of [null, 'https://foreign.example']) {
    assert.equal((await client.request('POST', '/api/v1/exports', { headers: { ...webhookHeaders, ...cookie }, origin })).status, 403);
  }
  assert.equal(core.requests.length, 0);
});

test('Stripe webhook enforces the 256 KiB body limit for both declared and streamed lengths', async (t) => {
  const core = await fakeCore(t);
  const client = await clientFor(t, core.url, undefined, true);
  const limit = 256 * 1024;
  const boundary = Buffer.alloc(limit, 0xff);
  const accepted = await client.request('POST', '/stripe/webhook', { headers: webhookHeaders, body: boundary, origin: null });
  assert.equal(accepted.status, 200);
  assert.deepEqual(core.requests[0]!.body, boundary);
  const oversized = await client.request('POST', '/stripe/webhook', { headers: webhookHeaders, body: Buffer.alloc(limit + 1) });
  assert.equal(oversized.status, 413);
  assert.deepEqual(await oversized.json(), { error: { code: 'payload_too_large', message: 'payload too large' } });

  const pool = new pg.Pool();
  t.after(() => pool.end());
  const app = createApp({ pool, config: { ...config, billingEnabled: true }, fetch: async () => {
    assert.fail('oversized chunked request must not contact core');
  } });
  const req = new http.IncomingMessage(new Socket());
  req.method = 'POST';
  req.url = '/stripe/webhook';
  req.headersDistinct = { 'stripe-signature': [webhookHeaders['Stripe-Signature']], 'transfer-encoding': ['chunked'] };
  const res = new http.ServerResponse(req);
  const ended = Promise.withResolvers<number>();
  t.mock.method(res, 'end', () => { ended.resolve(res.statusCode); return res; });
  app(req, res);
  req.push(boundary);
  req.push(Buffer.alloc(1));
  req.push(null);
  assert.equal(await ended.promise, 413);
  assert.equal(core.requests.length, 1);
});

test('Stripe webhook rejects dot segments, double slashes, absolute-form URLs and signature controls', { timeout: 5000 }, async (t) => {
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const app = createApp({ pool, config: { ...config, billingEnabled: true }, fetch: async () => {
    assert.fail('a normalized path must not dispatch the webhook');
  } });
  const cases = [
    { url: '/alias/../stripe/webhook', suffix: '', status: 404 },
    { url: '/stripe//webhook', suffix: '', status: 404 },
    { url: 'http://localhost/stripe/webhook', suffix: '', status: 404 },
    ...['\t', '\0', '\r', '\n', '\x7f'].map((char) => ({ url: '/stripe/webhook', suffix: `,extra=a${char}b`, status: 400 })),
  ];
  for (const { url, suffix, status } of cases) {
    const req = new http.IncomingMessage(new Socket());
    req.method = 'POST';
    req.url = url;
    req.headersDistinct = { 'stripe-signature': [webhookHeaders['Stripe-Signature'] + suffix] };
    req.push(null);
    const res = new http.ServerResponse(req);
    const ended = Promise.withResolvers<number>();
    t.mock.method(res, 'end', () => { ended.resolve(res.statusCode); return res; });
    app(req, res);
    assert.equal(await ended.promise, status);
  }
});

test('Stripe webhook abandons a slow upload without forwarding partial bytes', { timeout: 5000 }, async (t) => {
  const pool = new pg.Pool();
  t.after(() => pool.end());
  let forwards = 0;
  const forward = stripeWebhookForward({
    pool, config: { ...config, billingEnabled: true }, webhookReadTimeoutMs: 25,
    fetch: async () => { forwards++; return new Response(null); },
  });
  const handled = Promise.withResolvers<void>();
  const server = http.createServer((req, res) => {
    void forward(req, res).then(handled.resolve, handled.reject);
  });
  t.after(() => { server.close(); server.closeAllConnections(); });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const address = server.address();
  assert.ok(address && typeof address !== 'string');
  const request = http.request({ host: '127.0.0.1', port: address.port, method: 'POST',
    path: '/stripe/webhook', headers: { ...webhookHeaders, 'Content-Length': '2' } });
  t.after(() => { request.destroy(); });
  const disconnected = once(request, 'error');
  request.write('{');
  await Promise.all([handled.promise, disconnected]);
  assert.equal(forwards, 0);
});

test('Stripe webhook forward has a deadline and suppresses sensitive fetch errors', async (t) => {
  const log = t.mock.method(console, 'error', () => {});
  const timeout = t.mock.method(AbortSignal, 'timeout', (ms: number) => {
    assert.equal(ms, 30_000);
    return AbortSignal.abort(new Error('private webhook payload and signature'));
  });
  const client = await clientFor(t, config.coreUrl, async (_input, init) => {
    assert.equal(init?.redirect, 'error');
    assert.ok(init?.signal?.aborted);
    init.signal.throwIfAborted();
    throw new Error('unreachable');
  }, true);
  const response = await client.request('POST', '/stripe/webhook', { headers: webhookHeaders, body: '{ }' });
  assert.equal(response.status, 502);
  assert.deepEqual(await response.json(), { error: { code: 'core_unavailable', message: 'core service unavailable' } });
  assert.equal(timeout.mock.callCount(), 1);
  assert.equal(log.mock.callCount(), 0);
});

test('Stripe webhook limits in-flight forwards and releases slots', { timeout: 5000 }, async (t) => {
  const full = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  t.after(() => release.resolve());
  let calls = 0;
  const client = await clientFor(t, config.coreUrl, async () => {
    if (++calls === 16) full.resolve();
    await release.promise;
    return new Response(null, { status: 200 });
  }, true);
  const send = () => client.request('POST', '/stripe/webhook', { headers: webhookHeaders, origin: null });
  const admitted = Promise.all(Array.from({ length: 16 }, send));
  await full.promise;
  const overflow = await send();
  assert.equal(overflow.status, 429);
  assert.equal(overflow.headers.get('retry-after'), '1');
  assert.equal(calls, 16);
  release.resolve();
  for (const response of await admitted) assert.equal(response.status, 200);
  assert.equal((await send()).status, 200);
});

test('billing uses the generic proxy and retains no-store', async (t) => {
  const body = '{"url":"https://checkout.stripe.com/c/pay/cs_test_fake"}';
  const core = await fakeCore(t, 200, body, { 'Cache-Control': 'no-store', 'Content-Type': 'application/json' });
  const client = await clientFor(t, core.url);
  const path = '/api/v1/billing/checkout';
  const payload = { price_id: 'price_team' };
  const headers = { ...cookie, 'Idempotency-Key': 'billing-retry' };
  assert.equal((await client.request('POST', path, { headers, body: payload, origin: 'https://untrusted.example' })).status, 403);
  assert.equal((await client.request('POST', path, { body: payload })).status, 401);
  const res = await client.request('POST', path, { headers, body: payload });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get('Cache-Control'), 'no-store');
  assert.equal(await res.text(), body);
  assert.equal(core.requests.length, 1);
  const request = core.requests[0]!;
  assert.equal(request.url, '/v1/billing/checkout');
  assert.equal(request.headers.authorization, 'Bearer rk_sess_proxy');
  assert.equal(request.headers['idempotency-key'], 'billing-retry');
  assert.equal(request.body.toString(), JSON.stringify(payload));
});
