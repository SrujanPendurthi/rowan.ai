import { z } from 'zod';
import { ErrorBodySchema } from '../../../bff/src/core/schemas.ts';
export class ApiError extends Error {
  status: number;
  code: string;
  constructor(status: number, code: string, message: string) {
    super(message); this.status=status; this.code=code;
  }
}
type Options = {method?:string; body?:unknown; idempotencyKey?:string};
let unauthorized = () => {};
export function setUnauthorizedHandler(fn:()=>void):void { unauthorized=fn; }
function unexpected(error: unknown): never {
  console.error(error);
  throw new ApiError(0,'unexpected_response','Unexpected response from the server.');
}
export async function apiRaw(path: string, opts: Options = {}): Promise<Response> {
  const headers: Record<string,string> = {};
  if (opts.body !== undefined) headers['Content-Type']='application/json';
  if (opts.idempotencyKey) headers['Idempotency-Key']=opts.idempotencyKey;
  let response: Response;
  try {
    response = await fetch('/api'+path,{method:opts.method ?? 'GET', credentials:'same-origin',headers,
      ...(opts.body !== undefined ? {body:JSON.stringify(opts.body)} : {})});
  } catch { throw new ApiError(0,'network_error','Network error. Please retry.'); }
  if (response.status===401 && path!=='/auth/login' && path!=='/me') unauthorized();
  if (!response.ok) {
    let body: unknown;
    try { body=await response.json(); } catch(error) { return unexpected(error); }
    const parsed=ErrorBodySchema.safeParse(body);
    if (!parsed.success) return unexpected(parsed.error);
    throw new ApiError(response.status,parsed.data.error.code,parsed.data.error.message);
  }
  return response;
}
export async function api<T>(path: string, schema: z.ZodType<T>, opts?: Options): Promise<T> {
  const response=await apiRaw(path,opts);
  let body:unknown;
  try { body=response.status===204 ? undefined : await response.json(); } catch(error) { return unexpected(error); }
  const parsed=schema.safeParse(body);
  if (!parsed.success) return unexpected(parsed.error);
  return parsed.data;
}
