import {expect,test} from 'vitest';
import {screen,fireEvent,waitFor,within} from '@testing-library/react';
import {fakeApi,renderApp,json,apiError,sessionRoutes} from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
const candidate={id,canonical_company_id:id,source_record_id:id,source_system:'filing',external_ref:'ref1',score:.7,match_reasons:['name']};
test.each([['Merge','merge'],['Keep separate','reject']])('%s resolves with key and removes row',async(label,action)=>{
 const calls=fakeApi({...sessionRoutes,'GET /api/v1/review-queue':()=>json({candidates:[candidate]}),
 ['POST /api/v1/review-queue/'+id+'/resolve']:()=>json({candidate_id:id,status:action==='merge'?'merged':'rejected'})});
 renderApp('/review');await screen.findByText('ref1');expect(screen.getByText('0.70')).toBeVisible();
 fireEvent.click(screen.getByRole('button',{name:label}));
 await screen.findByText('Nothing to review.');
 const req=calls.find(c=>c.method==='POST')!;expect(await req.json()).toEqual({action});
 expect(req.headers.get('Idempotency-Key')).toBeTruthy();
});
test('empty review queue',async()=>{
 fakeApi({...sessionRoutes,'GET /api/v1/review-queue':()=>json({candidates:[]})});
 renderApp('/review');await screen.findByText('Nothing to review.');
});
test('review retries a 502 with the same key and clears the key on a different 409', async () => {
 const responses = [apiError(502, 'core_unavailable', 'Core unavailable'),
  apiError(409, 'do_not_merge', 'Cannot merge'), apiError(409, 'do_not_merge', 'Still cannot merge')];
 const calls = fakeApi({...sessionRoutes, 'GET /api/v1/review-queue': () => json({candidates: [candidate]}),
  ['POST /api/v1/review-queue/' + id + '/resolve']: () => responses.shift()!,
 });
 renderApp('/review');
 await screen.findByText('ref1');
 for (const message of ['Core unavailable', 'Cannot merge', 'Still cannot merge']) {
  fireEvent.click(screen.getByRole('button', {name: 'Merge'}));
  await screen.findByText(message);
 }
 const keys = calls.filter(c => c.method === 'POST').map(c => c.headers.get('Idempotency-Key'));
 expect(keys[0]).toBeTruthy();
 expect(keys[1]).toBe(keys[0]);
 expect(keys[2]).toBeTruthy();
 expect(keys[2]).not.toBe(keys[1]);
});

test('review retries a 502 followed by a 429 with the original key and body', async () => {
 const responses = [
  apiError(502, 'core_unavailable', 'Core unavailable'),
  apiError(429, 'rate_limited', 'Too many requests'),
  json({candidate_id: id, status: 'merged'}),
 ];
 const calls = fakeApi({...sessionRoutes, 'GET /api/v1/review-queue': () => json({candidates: [candidate]}),
  ['POST /api/v1/review-queue/' + id + '/resolve']: () => responses.shift()!,
 });
 renderApp('/review');
 await screen.findByText('ref1');
 for (const message of ['Core unavailable', 'Too many requests']) {
  fireEvent.click(screen.getByRole('button', {name: 'Merge'}));
  await screen.findByText(message);
 }
 fireEvent.click(screen.getByRole('button', {name: 'Merge'}));
 await screen.findByText('Nothing to review.');
 const posts = calls.filter(c => c.method === 'POST');
 const key = posts[0]!.headers.get('Idempotency-Key');
 expect(key).toBeTruthy();
 expect(posts.map(c => c.headers.get('Idempotency-Key'))).toEqual([key, key, key]);
 expect(await Promise.all(posts.map(c => c.json()))).toEqual(Array(3).fill({action: 'merge'}));
});

test('a pending review key survives working on another item and is scoped to its action', async () => {
 const second = '00000000-0000-4000-8000-000000000011';
 const calls = fakeApi({...sessionRoutes,
  'GET /api/v1/review-queue': () => json({candidates: [candidate, {...candidate, id: second, external_ref: 'ref2'}]}),
  ['POST /api/v1/review-queue/' + id + '/resolve']: () => { throw new TypeError('offline'); },
  ['POST /api/v1/review-queue/' + second + '/resolve']: () => json({candidate_id: second, status: 'merged'}),
 });
 renderApp('/review');
 const firstRow = within((await screen.findByText('ref1')).closest('section')!);
 const secondRow = within(screen.getByText('ref2').closest('section')!);
 fireEvent.click(firstRow.getByRole('button', {name: 'Merge'}));
 await screen.findByText('Network error. Please retry.');
 fireEvent.click(secondRow.getByRole('button', {name: 'Merge'}));
 await waitFor(() => expect(screen.queryByText('ref2')).not.toBeInTheDocument());
 fireEvent.click(firstRow.getByRole('button', {name: 'Keep separate'}));
 await screen.findByText('Network error. Please retry.');
 fireEvent.click(firstRow.getByRole('button', {name: 'Merge'}));
 await screen.findByText('Network error. Please retry.');
 const [merge, reject, retry] = calls.filter(c => c.url.endsWith('/' + id + '/resolve'));
 expect(reject!.headers.get('Idempotency-Key')).not.toBe(merge!.headers.get('Idempotency-Key'));
 expect(retry!.headers.get('Idempotency-Key')).toBe(merge!.headers.get('Idempotency-Key'));
 expect(await retry!.json()).toEqual({action: 'merge'});
});
