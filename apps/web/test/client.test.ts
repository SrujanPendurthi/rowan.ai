import { expect, test, vi } from 'vitest';
import { z } from 'zod';
import { ApiError, api, apiRaw, isIdempotencyOutcomeUnknown, setUnauthorizedHandler, shouldKeepIdempotencyKey } from '../src/api/client.ts';
test('success parses; idempotency and JSON headers reach fetch', async () => {
  const fetcher = vi.fn().mockResolvedValue(Response.json({value:1,extra:true}));
  vi.stubGlobal('fetch', fetcher);
  expect(await api('/x',z.object({value:z.number()}),{method:'POST',body:{a:1},idempotencyKey:'one'})).toEqual({value:1});
  expect(fetcher.mock.calls[0]?.[1]).toMatchObject({credentials:'same-origin',headers:{'Idempotency-Key':'one','Content-Type':'application/json'}});
});
test('API error keeps status code and message', async () => {
  vi.stubGlobal('fetch',vi.fn().mockResolvedValue(Response.json({error:{code:'bad',message:'wrong'}},{status:400})));
  await expect(api('/x',z.string())).rejects.toMatchObject({status:400,code:'bad',message:'wrong'});
});
test('network failure becomes network_error',async () => {
  vi.stubGlobal('fetch',vi.fn().mockRejectedValue(new Error('offline')));
  await expect(api('/x',z.string())).rejects.toMatchObject({status:0,code:'network_error'});
});
test('schema mismatch logs and becomes unexpected_response',async () => {
  const logged = vi.spyOn(console,'error').mockImplementation(()=>{});
  vi.stubGlobal('fetch',vi.fn().mockResolvedValue(Response.json({new_status:'unknown'})));
  await expect(api('/x',z.string())).rejects.toMatchObject({status:0,code:'unexpected_response'});
  expect(logged).toHaveBeenCalled();
});
test('401 calls handler except on login',async () => {
  const handler = vi.fn(); setUnauthorizedHandler(handler);
  vi.stubGlobal('fetch',vi.fn().mockImplementation(()=>Promise.resolve(Response.json({error:{code:'unauthorized',message:'expired'}},{status:401}))));
  await expect(api('/v1/credits',z.string())).rejects.toThrow();
  expect(handler).toHaveBeenCalledTimes(1);
  await expect(api('/auth/login',z.string())).rejects.toThrow();
  expect(handler).toHaveBeenCalledTimes(1);
});

test('initial me 401 does not call expiry handler',async()=>{
 const handler=vi.fn();setUnauthorizedHandler(handler);
 vi.stubGlobal('fetch',vi.fn().mockResolvedValue(Response.json({error:{code:'unauthorized',message:'authentication required'}},{status:401})));
 await expect(api('/me',z.string())).rejects.toThrow();expect(handler).not.toHaveBeenCalled();
});

test('one 401 expires the epoch and later 401s from that epoch only reject their callers', async () => {
  const late = Promise.withResolvers<Response>();
  const deny = () => Response.json({error: {code: 'unauthorized', message: 'Expired'}}, {status: 401});
  const handler = vi.fn();
  setUnauthorizedHandler(handler);
  vi.stubGlobal('fetch', vi.fn().mockReturnValueOnce(late.promise).mockResolvedValueOnce(deny()));
  const earlierRequest = apiRaw('/late').catch(error => error);

  await expect(apiRaw('/current')).rejects.toMatchObject({status: 401});
  expect(handler).toHaveBeenCalledTimes(1);
  late.resolve(deny());
  expect(await earlierRequest).toMatchObject({status: 401});
  expect(handler).toHaveBeenCalledTimes(1);
});

test('an aborted request that resolves with 401 does not expire the session', async () => {
  const late = Promise.withResolvers<Response>();
  const controller = new AbortController();
  const handler = vi.fn();
  setUnauthorizedHandler(handler);
  vi.stubGlobal('fetch', vi.fn().mockReturnValue(late.promise));
  const request = apiRaw('/v1/credits', {signal: controller.signal});
  const rejected = expect(request).rejects.toMatchObject({name: 'AbortError'});

  controller.abort();
  late.resolve(Response.json({error: {code: 'unauthorized', message: 'Expired'}}, {status: 401}));
  await rejected;
  expect(handler).not.toHaveBeenCalled();
});


test('a 401 leaves the key available for replay', () => {
  expect(shouldKeepIdempotencyKey(new ApiError(401, 'unauthorized', 'Authentication required'))).toBe(true);
});

test('an abort leaves the mutation outcome unknown and keeps the key', () => {
  const error = new DOMException('Aborted', 'AbortError');
  expect(isIdempotencyOutcomeUnknown(error)).toBe(true);
  expect(shouldKeepIdempotencyKey(error)).toBe(true);
});
