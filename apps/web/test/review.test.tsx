import {expect,test} from 'vitest';
import {screen,fireEvent,waitFor,within} from '@testing-library/react';
import {fakeApi,renderApp,json,apiError,sessionRoutes} from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
const source = {id, source_system: 'fl_dbpr', external_ref: 'ref1', name: 'Acme HVAC', address: '1 Main St',
 city: 'Tampa', state: 'FL', principal: 'Jean Ray'};
const target = {...source, id: '00000000-0000-4000-8000-000000000020', source_system: 'fl_sunbiz', external_ref: 'filing-1',
 name: 'ACME HVAC', address: '2 Oak St', city: 'Dover', state: 'FL', principal: 'Jane Doe'};
const candidate = {id, canonical_company_id: id, source_record_id: id, source_system: source.source_system,
 external_ref: source.external_ref, score: .7, match_reasons: ['name_state'], source_record: source, target_records: [target]};

test('review shows identity evidence from both records alongside the score and reasons', async () => {
 fakeApi({...sessionRoutes, 'GET /api/v1/review-queue': () => json({candidates: [candidate]})});
 renderApp('/review');
 const incoming = await screen.findByRole('group', {name: 'Incoming record'});
 const existing = screen.getByRole('group', {name: 'Canonical company records'});
 for (const [group, record] of [[incoming, source], [existing, target]] as const) {
  for (const value of [record.name, record.address, record.city, record.state, record.principal, record.source_system, record.external_ref]) {
   expect(within(group).getByText(value)).toBeVisible();
  }
 }
 expect(screen.getByText('0.70')).toBeVisible();
 expect(screen.getByText('The business names and states match.')).toBeVisible();
});

test('review explains every kind of resolver reason and preserves unknown codes', async () => {
 const reasons = {
  name_zip_contact: 'The business names and ZIP codes match, along with a website or phone number.',
  name_principal_state: 'The business names, principals, and states match.',
  name_state: 'The business names and states match.',
  dba_legal_state: 'One record’s trade name matches the other’s legal name in the same state.',
  address_suite_mismatch: 'The street address and ZIP code match when suite or unit numbers are ignored.',
  shared_agent_or_pobox: 'The records share a registered agent or PO box in the same state.',
  hard_id_conflict: 'The records have different values for the same type of official identifier.',
  'hard_id:license:fl': 'The records share an official identifier.',
  seed: 'This record started the company profile.',
  new_reason: 'new_reason',
 };
 fakeApi({...sessionRoutes, 'GET /api/v1/review-queue': () =>
  json({candidates: [{...candidate, match_reasons: Object.keys(reasons)}]})});
 renderApp('/review');
 await screen.findByText('0.70');
 for (const description of Object.values(reasons)) expect(screen.getByText(description)).toBeVisible();
});

const mismatched = {
 ...candidate, score: .6, match_reasons: ['address_suite_mismatch'],
 source_record: {...source, source_system: 'fl_sunbiz', name: 'BAY ELECTRIC INC'},
 target_records: [
  {...source, id: target.id, name: 'BAY ELECTRIC, INC.'},
  {...source, id: '00000000-0000-4000-8000-000000000030', name: 'BAY BUILDERS LLC'},
 ],
};

test.each(['merge', 'reject'] as const)('review requires confirmation only to merge a mismatch (%s)', async action => {
 const calls = fakeApi({...sessionRoutes, 'GET /api/v1/review-queue': () => json({candidates: [mismatched]}),
  ['POST /api/v1/review-queue/' + id + '/resolve']: () => json({candidate_id: id, status: action === 'merge' ? 'merged' : 'rejected'}),
 });
 renderApp('/review');
 const warning = await screen.findByRole('alert');
 expect(warning).toHaveTextContent(/Different legal names.*BAY ELECTRIC INC vs BAY BUILDERS LLC/);
 expect(warning).toHaveTextContent('Same owner or address can mean two separate businesses.');
 expect(screen.getByText('0.60')).toBeVisible();
 const merge = screen.getByRole('button', {name: 'Merge'});
 const keepSeparate = screen.getByRole('button', {name: 'Keep separate'});
 const confirmation = screen.getByRole('checkbox', {name: 'These are the same business'});
 expect(confirmation).not.toBeChecked();
 expect(merge).toBeDisabled();
 fireEvent.click(merge);
 expect(calls.some(call => call.method === 'POST')).toBe(false);
 expect(keepSeparate).toBeEnabled();
 if (action === 'merge') {
  fireEvent.click(confirmation);
  expect(merge).toBeEnabled();
  fireEvent.click(confirmation);
  expect(merge).toBeDisabled();
  fireEvent.click(confirmation);
  fireEvent.click(merge);
 } else {
  fireEvent.click(keepSeparate);
 }
 await screen.findByText('Nothing to review.');
 const posts = calls.filter(call => call.method === 'POST');
 expect(posts).toHaveLength(1);
 expect(await posts[0]!.json()).toEqual({action});
});

test.each([
 ['Acme HVAC P.A.', 'ACME HVAC, P.L.L.C.', 'Different entity types'],
 ['Acme HVAC LLC', 'Acme Plumbing LLC', 'Different legal names'],
 ['Acme HVAC LLC', 'Acme HVAC', 'Different entity types'],
 ['Acme HVAC, L. L. C.', 'ACME HVAC LLC', ''],
 ['Acme HVAC, Incorporated', 'ACME HVAC Inc.', ''],
 ['[REDACTED]', 'ACME HVAC LLC', ''],
 ['Acme HVAC LLC', '', ''],
])('review compares available names and suffixes for %s and %s', async (incoming, existing, warning) => {
 fakeApi({...sessionRoutes, 'GET /api/v1/review-queue': () => json({candidates: [{
  ...candidate, source_record: {...source, name: incoming}, target_records: [{...target, name: existing}],
 }]})});
 renderApp('/review');
 const merge = await screen.findByRole('button', {name: 'Merge'});
 if (warning) {
  expect(screen.getByRole('alert')).toHaveTextContent(warning);
  expect(merge).toBeDisabled();
 } else {
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(merge).toBeEnabled();
 }
});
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
  'GET /api/v1/review-queue': () => json({candidates: [candidate, {...candidate, id: second, external_ref: 'ref2',
   source_record: {...source, id: second, external_ref: 'ref2'}}]}),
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
