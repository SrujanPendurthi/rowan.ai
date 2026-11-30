import { serveStatic } from './static.ts';
import type http from 'node:http';
import { authRoutes } from './auth/routes.ts';
import { accountRoutes } from './auth/reset.ts';
import { keysRoutes } from './keys/routes.ts';
import { proxyRoutes } from './proxy.ts';
import type pg from 'pg';
import type { Config } from './config.ts';
import { BadRequestError, checkOrigin, PayloadTooLargeError, sendError, sendJSON } from './http.ts';

export type Deps = { pool: pg.Pool; config: Config; now?: () => Date; fetch?: typeof fetch };

type Route = {
  method: string;
  pattern: RegExp;
  noReferrer?: boolean;
  handler: (req: http.IncomingMessage, res: http.ServerResponse) => void | Promise<void>;
};

async function isReady(deps: Deps): Promise<boolean> {
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    const deadline = new Promise<false>((resolve) => {
      timer = setTimeout(() => {
        controller.abort();
        resolve(false);
      }, 2000);
    });
    const query = { text: 'SELECT 1', query_timeout: 2000 };
    const core = (deps.fetch ?? globalThis.fetch)(`${deps.config.coreUrl}/healthz`, {
      signal: controller.signal, redirect: 'error',
    }).then((response) => {
      void response.body?.cancel().catch(() => {});
      return response.ok;
    });
    const checks = Promise.all([deps.pool.query(query), core]).then(([, ok]) => ok);
    return await Promise.race([checks, deadline]);
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
    controller.abort();
  }
}

export function createApp(deps: Deps): http.RequestListener {
  const routes: Route[] = [
    ...authRoutes(deps),
    ...accountRoutes(deps),
    ...keysRoutes(deps),
    ...proxyRoutes(deps),
  ];
  return (req, res) => {
    void (async () => {
      let path: string;
      try {
        path = new URL(req.url ?? '/', 'http://localhost').pathname;
      } catch {
        sendError(res, 404, 'not_found', 'not found');
        return;
      }
      if (req.method === 'GET' || req.method === 'HEAD') {
        if (path === '/healthz') {
          sendJSON(res, 200, { ok: true });
          return;
        }
        if (path === '/readyz') {
          const ok = await isReady(deps);
          sendJSON(res, ok ? 200 : 503, { ok });
          return;
        }
      }
      const route = routes.find((entry) => (entry.method === '*' || entry.method === req.method) && entry.pattern.test(path));
      if (route?.noReferrer) res.setHeader('Referrer-Policy', 'no-referrer');
      if ((path === '/api' || path.startsWith('/api/')) && req.method !== 'GET' && req.method !== 'HEAD'
          && !checkOrigin(req, deps.config.webOrigin)) {
        sendError(res, 403, 'origin_forbidden', 'origin forbidden');
        return;
      }
      if (route) await route.handler(req, res);
      else if (deps.config.webDist && await serveStatic(req, res, deps.config.webDist)) return;
      else sendError(res, 404, 'not_found', 'not found');
    })().catch((error: unknown) => {
      if (res.headersSent) {
        console.error(error);
        res.destroy();
      } else if (error instanceof PayloadTooLargeError) {
        sendError(res, 413, 'payload_too_large', 'payload too large');
      } else if (error instanceof BadRequestError) {
        sendError(res, 400, 'invalid_request', error.message);
      } else {
        console.error(error);
        sendError(res, 500, 'internal', 'internal error');
      }
    });
  };
}
