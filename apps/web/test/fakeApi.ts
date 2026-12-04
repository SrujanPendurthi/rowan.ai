import { vi } from 'vitest';
import { render } from '@testing-library/react';
import { createElement } from 'react';
import { MemoryRouter } from 'react-router';
import { App } from '../src/App.tsx';
export function fakeApi(
  routes: Record<string, (req: Request) => Response | Promise<Response>>,
  {ignoreAbort = false} = {},
) {
  const calls: Request[] = [];
  vi.stubGlobal('fetch', vi.fn(async (input: string | URL | Request, init?: RequestInit) => {
    const req = new Request(new URL(String(input), 'http://localhost'), init);
    calls.push(req);
    const handler = routes[req.method + ' ' + new URL(req.url).pathname];
    if (!handler) throw new Error('Unhandled request: ' + req.method + ' ' + req.url);
    const signal = init?.signal;
    if (!signal || ignoreAbort) return handler(req);
    signal.throwIfAborted();
    let rejectOnAbort: () => void = () => {};
    const aborted = new Promise<never>((_resolve, reject) => {
      rejectOnAbort = () => reject(signal.reason);
      signal.addEventListener('abort', rejectOnAbort, {once: true});
    });
    try {
      const response = Promise.resolve().then(() => handler(req));
      return await Promise.race([aborted, response]);
    } finally {
      signal.removeEventListener('abort', rejectOnAbort);
    }
  }));
  return calls;
}
export function renderApp(path: string) {
  return render(createElement(MemoryRouter, {initialEntries:[path]}, createElement(App)));
}
export const account = {user:{id:'00000000-0000-4000-8000-000000000001',email:'a@example.com'},
  workspace:{id:'00000000-0000-4000-8000-000000000002',name:'Desk',tier:'solo'}};
export const json = (body: unknown, status = 200) => Response.json(body, {status});
export const apiError = (status: number, code: string, message: string) => json({error: {code, message}}, status);
export function deferredResponse() {
  let resolve!: (response: Response) => void;
  const response = new Promise<Response>(finish => { resolve = finish; });
  return {response, resolve};
}
export const sessionRoutes = {
  'GET /api/v1/buy-boxes': () => json({buy_boxes:[]}),
  'GET /api/v1/review-queue': () => json({candidates:[]}),
  'POST /api/v1/companies/names': () => json({names:{}}),
  'GET /api/me': () => json(account),
  'GET /api/v1/credits': () => json({available:{rollover:0,included:0,topup:100},total:100,month_to_date:{spent:0,cap:100}}),
};
