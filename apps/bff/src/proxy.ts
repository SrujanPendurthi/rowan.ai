import type { IncomingMessage, ServerResponse } from 'node:http';
import type { Deps } from './app.ts';
import { getCookie, PayloadTooLargeError, readBody, sendError } from './http.ts';

const requestHeaders = ['content-type', 'idempotency-key', 'accept'];
const responseHeaders = ['cache-control', 'content-type', 'content-disposition', 'retry-after', 'idempotent-replay', 'www-authenticate', 'x-rowan-redacted-fields'];

const webhookBodyLimit = 256 * 1024;
const webhookInFlight = 16;
const webhookReadTimeoutMs = 10_000;
const webhookForwardTimeoutMs = 30_000;

export function stripeWebhookForward(deps: Deps) {
  let active = 0;
  return async (req: IncomingMessage, res: ServerResponse): Promise<void> => {
    const reject = (status: number, code: string, message: string, headers?: Record<string, string>) =>
      sendError(res, status, code, message, { Connection: 'close', ...headers });
    if (!deps.config.billingEnabled) {
      reject(503, 'billing_unavailable', 'billing unavailable');
      return;
    }
    if (active >= webhookInFlight) {
      reject(429, 'rate_limited', 'rate limit exceeded', { 'Retry-After': '1' });
      return;
    }
    if (Number(req.headers['content-length']) > webhookBodyLimit) {
      reject(413, 'payload_too_large', 'payload too large');
      return;
    }
    const signatures = req.headersDistinct['stripe-signature'];
    const signature = signatures?.[0];
    if (signatures?.length !== 1 || !signature || signature.length > 4096 || /[\x00-\x1f\x7f]/u.test(signature)) {
      reject(400, 'invalid_request', 'invalid request');
      return;
    }
    active++;
    try {
      let body: Buffer;
      const deadline = setTimeout(() => req.destroy(new Error('webhook upload timed out')),
        deps.webhookReadTimeoutMs ?? webhookReadTimeoutMs);
      try {
        body = await readBody(req, webhookBodyLimit);
      } catch (error: unknown) {
        if (!res.destroyed) {
          if (error instanceof PayloadTooLargeError) reject(413, 'payload_too_large', 'payload too large');
          else reject(400, 'invalid_request', 'invalid request');
        }
        return;
      } finally {
        clearTimeout(deadline);
      }
      const headers = new Headers({ 'Stripe-Signature': signature });
      const contentType = req.headers['content-type'];
      if (contentType !== undefined) headers.set('Content-Type', contentType);
      const upstream = await (deps.fetch ?? globalThis.fetch)(`${deps.config.coreUrl}/stripe/webhook`, {
        method: 'POST',
        headers,
        body: new Uint8Array(body),
        signal: AbortSignal.timeout(webhookForwardTimeoutMs),
        redirect: 'error',
      });
      const bytes = Buffer.from(await upstream.arrayBuffer());
      const copied: Record<string, string> = { 'Cache-Control': 'no-store' };
      for (const name of ['content-type', 'retry-after']) {
        const value = upstream.headers.get(name);
        if (value !== null) copied[name] = value;
      }
      res.writeHead(upstream.status, copied);
      res.end(bytes);
    } catch {
      // Fetch or header errors may contain request data.
      if (res.headersSent) res.destroy();
      else if (!res.destroyed) reject(502, 'core_unavailable', 'core service unavailable');
    } finally {
      active--;
    }
  };
}

export function proxyRoutes(deps: Deps) {
  return [{
    method: '*', pattern: /^\/api\/v1\//,
    async handler(req: IncomingMessage, res: ServerResponse): Promise<void> {
      const token = getCookie(req, 'rowan_session');
      if (!token) {
        sendError(res, 401, 'unauthorized', 'authentication required');
        return;
      }
      const headers = new Headers({ Authorization: `Bearer ${token}` });
      for (const name of requestHeaders) {
        const value = req.headers[name];
        if (typeof value === 'string') headers.set(name, value);
      }
      const method = req.method ?? 'GET';
      // Keep body errors outside the upstream catch so app.ts can map size errors to 413.
      const body = method === 'GET' || method === 'HEAD' ? undefined : new Uint8Array(await readBody(req));
      const url = new URL(req.url ?? '/', 'http://localhost');
      const path = url.pathname.slice('/api'.length) + url.search;
      try {
        const upstream = await (deps.fetch ?? globalThis.fetch)(`${deps.config.coreUrl}${path}`, {
          method, headers, body, signal: AbortSignal.timeout(30000), redirect: 'manual',
        });
        const bytes = Buffer.from(await upstream.arrayBuffer());
        const copied: Record<string, string> = {};
        for (const name of responseHeaders) {
          const value = upstream.headers.get(name);
          if (value !== null) copied[name] = value;
        }
        res.writeHead(upstream.status, copied);
        res.end(bytes);
      } catch (error: unknown) {
        console.error(error);
        sendError(res, 502, 'core_unavailable', 'core service unavailable');
      }
    },
  }];
}
