import { z } from 'zod';
import { ErrorBodySchema } from '../../../bff/src/core/schemas.ts';
export class ApiError extends Error {
  status: number;
  code: string;
  constructor(status: number, code: string, message: string) {
    super(message); this.status=status; this.code=code;
  }
}
export function isIdempotencyOutcomeUnknown(error: unknown): boolean {
  if (typeof error === 'object' && error !== null && 'name' in error && error.name === 'AbortError') return true;
  return error instanceof ApiError && (
    error.code === 'network_error' ||
    error.code === 'unexpected_response' ||
    error.status >= 500 ||
    (error.status === 409 && error.code === 'request_in_progress')
  );
}
export function shouldKeepIdempotencyKey(error: unknown): boolean {
  // Authentication and rate limits can reject a replay before the key is looked up.
  return isIdempotencyOutcomeUnknown(error) ||
    (error instanceof ApiError && (error.status === 401 || error.status === 429));
}
type Options = {method?:string; body?:unknown; idempotencyKey?:string; signal?:AbortSignal; referrerPolicy?:ReferrerPolicy};
let unauthorized = () => {};
let authEpoch = 0;
export function setUnauthorizedHandler(fn:()=>void):void { unauthorized=fn; }
export function advanceAuthEpoch(): void { authEpoch++; }
function unexpected(error: unknown, status = 0): never {
  console.error(error);
  throw new ApiError(status,'unexpected_response','Unexpected response from the server.');
}
export function readResponseText(response: Response): Promise<string> {
  return response.text().catch(unexpected);
}
export async function apiRaw(path: string, opts: Options = {}): Promise<Response> {
  const requestAuthEpoch = authEpoch;
  const headers: Record<string,string> = {};
  if (opts.body !== undefined) headers['Content-Type']='application/json';
  if (opts.idempotencyKey) headers['Idempotency-Key']=opts.idempotencyKey;
  let response: Response;
  try {
    response = await fetch('/api'+path,{method:opts.method ?? 'GET', credentials:'same-origin',headers,signal:opts.signal,
      referrerPolicy:opts.referrerPolicy,
      ...(opts.body !== undefined ? {body:JSON.stringify(opts.body)} : {})});
  } catch {
    opts.signal?.throwIfAborted();
    throw new ApiError(0,'network_error','Network error. Please retry.');
  }
  opts.signal?.throwIfAborted();
  // Other in-flight requests belong to an older epoch once this session expires.
  if (response.status === 401 && requestAuthEpoch === authEpoch && path !== '/auth/login' && path !== '/me') {
    advanceAuthEpoch();
    unauthorized();
  }
  if (!response.ok) {
    let body: unknown;
    try { body=await response.json(); } catch(error) {
      opts.signal?.throwIfAborted();
      return unexpected(error, response.status);
    }
    opts.signal?.throwIfAborted();
    const parsed=ErrorBodySchema.safeParse(body);
    if (!parsed.success) return unexpected(parsed.error, response.status);
    throw new ApiError(response.status,parsed.data.error.code,parsed.data.error.message);
  }
  return response;
}
export async function api<T>(path: string, schema: z.ZodType<T>, opts?: Options): Promise<T> {
  const response=await apiRaw(path,opts);
  let body:unknown;
  try { body=response.status===204 ? undefined : await response.json(); } catch(error) {
    opts?.signal?.throwIfAborted();
    return unexpected(error);
  }
  opts?.signal?.throwIfAborted();
  const parsed=schema.safeParse(body);
  if (!parsed.success) return unexpected(parsed.error);
  return parsed.data;
}
