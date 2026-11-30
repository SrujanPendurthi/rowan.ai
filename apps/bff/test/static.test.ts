import assert from 'node:assert/strict';
import test from 'node:test';
import { mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import pg from 'pg';
import { loadConfig } from '../src/config.ts';
import { startApp } from './helpers/server.ts';

test('static files, SPA fallback, traversal containment, and API exclusion', async (t) => {
  const dist = await mkdtemp(join(tmpdir(), 'rowan-static-'));
  t.after(() => rm(dist, {recursive:true, force:true}));
  await mkdir(join(dist, 'assets'));
  await writeFile(join(dist, 'index.html'), '<div id="root">desk</div>');
  await writeFile(join(dist, 'assets/app-abc.js'), 'export {}');
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const config = loadConfig({DATABASE_URL:'postgres://x:x@localhost/x', ROWAN_CORE_URL:'http://localhost:8080',
    ROWAN_WEB_ORIGIN:'http://localhost:5173', ROWAN_WEB_DIST:dist});
  const client = await startApp(t, {pool, config});
  for (const path of ['/', '/buy-boxes/123', '/..%2f..%2fetc/passwd', '/assets/../../x']) {
    const res = await client.request('GET', path);
    assert.ok(res.status === 200 || res.status === 404);
    assertSecurityHeaders(res);
    const text = await res.text();
    if (res.status === 200) {
      assert.equal(text, '<div id="root">desk</div>');
      assert.equal(res.headers.get('cache-control'), 'no-cache');
    }
    if (path === '/' || path === '/buy-boxes/123') assert.equal(res.status, 200);
  }
  const asset = await client.request('GET', '/assets/app-abc.js');
  assert.equal(asset.headers.get('content-type'), 'text/javascript');
  assert.equal(asset.headers.get('cache-control'), 'public, max-age=31536000, immutable');
  assertSecurityHeaders(asset);
  for (const path of ['/forgot', '/reset', '/verify', '/forgot/', '/reset/', '/verify/', '/VERIFY/']) {
    const response = await client.request('GET', path);
    assert.equal(response.status, 200);
    assert.equal(response.headers.get('cache-control'), 'no-store');
    assert.equal(response.headers.get('referrer-policy'), 'no-referrer');
    assert.equal(await response.text(), '<div id="root">desk</div>');
  }
  for (const resource of ['/', '/assets/app-abc.js', '/buy-boxes/123']) {
    const head = await client.request('HEAD', resource);
    assert.equal(head.status, 200);
    assertSecurityHeaders(head);
    assert.equal(head.headers.get('content-length'), String(Buffer.byteLength(resource.includes('app-abc')?'export {}':'<div id="root">desk</div>')));
    assert.equal(await head.text(), '');
  }
  const api = await client.request('GET', '/api/nope');
  assert.equal(api.status, 404);
  assert.match(api.headers.get('content-type') ?? '', /json/);
  const plain = await startApp(t, {pool, config:loadConfig({DATABASE_URL:'postgres://x:x@localhost/x',
    ROWAN_CORE_URL:'http://localhost:8080', ROWAN_WEB_ORIGIN:'http://localhost:5173'})});
  const root = await plain.request('GET','/');
  assert.equal(root.status,404);
  assert.match(root.headers.get('content-type') ?? '', /json/);
});

test('production web dist serves the React root when built', async (t) => {
  const { existsSync } = await import('node:fs');
  const { fileURLToPath } = await import('node:url');
  const dist = fileURLToPath(new URL('../../web/dist/', import.meta.url));
  if (!existsSync(join(dist, 'index.html'))) { t.skip('web dist has not been built'); return; }
  const pool = new pg.Pool();
  t.after(() => pool.end());
  const config = loadConfig({DATABASE_URL:'postgres://x:x@localhost/x', ROWAN_CORE_URL:'http://localhost:8080',
    ROWAN_WEB_ORIGIN:'http://localhost:8081', ROWAN_WEB_DIST:dist});
  const client = await startApp(t,{pool,config});
  const response = await client.request('GET','/');
  assert.equal(response.status,200);
  assert.match(response.headers.get('content-type') ?? '', /text\/html/);
  assertSecurityHeaders(response);
  const html = await response.text();
  assert.ok(html.includes('<div id="root">'));
  assert.doesNotMatch(html, /<style\b|\sstyle=|\son\w+=/i);
  const scripts = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)];
  assert.ok(scripts.length > 0);
  for (const script of scripts) {
    assert.match(script[1] ?? '', /type="module"/);
    assert.equal(script[2]?.trim(), '');
  }
  for (const match of html.matchAll(/(?:src|href)="(\/assets\/[^"]+)"/g)) {
    const asset = await client.request('GET', match[1]!);
    assert.equal(asset.status, 200);
    assertSecurityHeaders(asset);
    assert.match(asset.headers.get('content-type') ?? '', /text\/(javascript|css)/);
  }
});

function assertSecurityHeaders(response: Response) {
  assert.equal(response.headers.get('x-content-type-options'), 'nosniff');
  assert.equal(response.headers.get('x-frame-options'), 'DENY');
  assert.equal(response.headers.get('referrer-policy'), 'same-origin');
  assert.equal(response.headers.get('content-security-policy'), "default-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'");
}
