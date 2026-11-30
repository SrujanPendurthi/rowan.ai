import { serveStatic } from './static.ts';
import type http from 'node:http';
import { authRoutes } from './auth/routes.ts';
import { accountRoutes } from './auth/reset.ts';
import { keysRoutes } from './keys/routes.ts';
import { proxyRoutes, stripeWebhookForward } from './proxy.ts';
import type pg from 'pg';
import type { Config } from './config.ts';
import type { Mailer } from './mail.ts';
import { BadRequestError, checkOrigin, PayloadTooLargeError, sendError, sendJSON } from './http.ts';

export type Deps = { pool: pg.Pool; config: Config; now?: () => Date; fetch?: typeof fetch; mailer?: Mailer; mailTimeoutMs?: number;
  hashPassword?: (password: string) => Promise<string>; webhookReadTimeoutMs?: number };

type Route = {
  method: string;
  pattern: RegExp;
  noReferrer?: boolean;
  handler: (req: http.IncomingMessage, res: http.ServerResponse) => void | Promise<void>;
};

const readinessTimeoutMs = 2_000;
const readinessTtlMs = 1_000;

async function isReady(deps: Deps): Promise<boolean> {
  const controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    const deadline = new Promise<false>((resolve) => {
      timer = setTimeout(() => {
        controller.abort();
        resolve(false);
      }, readinessTimeoutMs);
    });
    const query = { text: 'SELECT 1', query_timeout: readinessTimeoutMs };
    const database = Promise.resolve().then(() => deps.pool.query(query));
    const core = Promise.resolve().then(async () => {
      const response = await (deps.fetch ?? globalThis.fetch)(`${deps.config.coreUrl}/healthz`, {
        signal: controller.signal, redirect: 'error',
      });
      void response.body?.cancel().catch(() => {});
      return response.ok;
    });
    const checks = Promise.all([database, core]).then(([, ok]) => ok);
    return await Promise.race([checks, deadline]);
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
    controller.abort();
  }
}

export function createApp(deps: Deps): http.RequestListener {
  const now = deps.now ?? (() => new Date());
  let readiness: Promise<boolean> | undefined;
  let readinessExpiresAt = 0;
  function readinessResult(): Promise<boolean> {
    if (readiness && now().getTime() < readinessExpiresAt) return readiness;
    // Start the cache lifetime when the shared check settles.
    readinessExpiresAt = Infinity;
    readiness = isReady(deps).then((ok) => {
      // Only a success is reused. A failure is retried by the next probe.
      readinessExpiresAt = ok ? now().getTime() + readinessTtlMs : 0;
      return ok;
    });
    return readiness;
  }

  const routes: Route[] = [
    ...authRoutes(deps),
    ...accountRoutes(deps),
    ...keysRoutes(deps),
    ...proxyRoutes(deps),
  ];
  const webhook = stripeWebhookForward(deps);
  return (req, res) => {
    void (async () => {
      // Match the raw path so URL normalization cannot open another route.
      if (req.method === 'POST' && req.url?.split('?', 1)[0] === '/stripe/webhook') {
        await webhook(req, res);
        return;
      }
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
          const ok = await readinessResult();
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
