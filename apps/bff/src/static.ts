import type { IncomingMessage, ServerResponse } from 'node:http';
import { readFile, realpath, stat } from 'node:fs/promises';
import path from 'node:path';

const types: Record<string, string> = {
  '.html':'text/html', '.js':'text/javascript', '.css':'text/css', '.svg':'image/svg+xml',
  '.png':'image/png', '.ico':'image/x-icon', '.woff2':'font/woff2', '.json':'application/json',
  '.map':'application/json',
};

export async function serveStatic(req: IncomingMessage, res: ServerResponse, dist: string): Promise<boolean> {
  const pathname = new URL(req.url ?? '/', 'http://localhost').pathname;
  if (!['GET','HEAD'].includes(req.method ?? '') || pathname === '/api' || pathname.startsWith('/api/')
      || pathname === '/healthz' || pathname === '/readyz') return false;
  res.setHeader('X-Content-Type-Options', 'nosniff');
  res.setHeader('X-Frame-Options', 'DENY');
  res.setHeader('Referrer-Policy', 'same-origin');
  res.setHeader('Content-Security-Policy', "default-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'");
  res.setHeader('Content-Length', '0');
  const root = await realpath(dist);
  let decoded: string;
  try { decoded = decodeURIComponent(pathname); } catch { res.writeHead(404); res.end(); return true; }
  const accountPage = /^\/(forgot|reset|verify)\/*$/i.test(decoded);
  if (accountPage) {
    res.setHeader('Referrer-Policy', 'no-referrer');
    res.setHeader('Cache-Control', 'no-store');
  }
  const inside = (file: string) => file.startsWith(root + path.sep);
  let file = path.resolve(root, '.' + decoded);
  if (file === root) file = path.join(root, 'index.html');
  if (!inside(file)) { res.writeHead(404); res.end(); return true; }
  try {
    file = await realpath(file);
    if (!inside(file)) { res.writeHead(404); res.end(); return true; }
    if (!(await stat(file)).isFile()) file = path.join(root, 'index.html');
  } catch { file = path.join(root, 'index.html'); }
  try {
    file = await realpath(file);
    if (!inside(file)) { res.writeHead(404); res.end(); return true; }
    const body = await readFile(file);
    res.writeHead(200, {'Content-Length':body.length, 'Content-Type':types[path.extname(file)] ?? 'application/octet-stream',
      'Cache-Control':accountPage ? 'no-store' : pathname.startsWith('/assets/') && file !== path.join(root,'index.html')
        ? 'public, max-age=31536000, immutable' : 'no-cache'});
    res.end(req.method === 'HEAD' ? undefined : body);
  } catch { res.writeHead(404); res.end(); }
  return true;
}
