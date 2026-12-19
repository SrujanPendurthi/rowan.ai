import {expect,test,vi} from 'vitest';
import {screen,fireEvent,waitFor,render} from '@testing-library/react';
import {Link,MemoryRouter,Route,Routes} from 'react-router';
import {EnrichPage} from '../src/enrich/EnrichPage.tsx';
import {fakeApi,renderApp,json,apiError,sessionRoutes} from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
const quote={candidate_count:2,already_enriched:0,billable:2,credits_required:2,credits_available:100,shortfall:0,overage_estimate_cents:0};
const result={run_id:id,reservation_id:id,hits:1,zero_hits:0,failed:0,cached:0,unprocessed:1,status:'partial',credits_committed:1,credits_refunded:1,companies:[id],charged_companies:[id]};
const csv = 'legal_name,state\nAcme,FL\nOther,GA';
const otherCsv = 'legal_name,state\nNew,FL';
async function getQuote(value = csv, button = 'Run enrichment'){
 fireEvent.change(await screen.findByLabelText('Candidates CSV'),{target:{value}});
 fireEvent.click(screen.getByRole('button',{name:'Get quote'}));
 return screen.findByRole('button',{name:button});
}
test('quote numbers render and shortfall blocks run',async()=>{
 fakeApi({...sessionRoutes,'POST /api/v1/enrichment/quote':()=>json({...quote,credits_available:0,shortfall:2})});
 renderApp('/buy-boxes/'+id+'/enrich');await getQuote();
 expect(screen.getByRole('button',{name:'Run enrichment'})).toBeDisabled();
 expect(screen.getByText('Not enough credits — 2 short')).toBeVisible();
 expect(screen.getByText('Up to 2 credits')).toBeVisible();
});
test('double click sends one run; partial refund copy and credits refresh',async()=>{
 let finish:((r:Response)=>void)|undefined;
 const calls=fakeApi({...sessionRoutes,'POST /api/v1/enrichment/quote':()=>json(quote),
 'POST /api/v1/enrichment/run':()=>new Promise<Response>(resolve=>{finish=resolve;})});
 renderApp('/buy-boxes/'+id+'/enrich');await getQuote();
 const button=screen.getByRole('button',{name:'Run enrichment'});
 fireEvent.click(button);fireEvent.click(button);
 await waitFor(()=>expect(calls.filter(c=>c.url.endsWith('/enrichment/run'))).toHaveLength(1));
 finish!(json(result));
 await screen.findByText('Some lookups did not finish; unused credits were refunded.');
 expect(screen.getByText('Credits charged: 1')).toBeVisible();
 expect(screen.getByText('Credits returned: 1')).toBeVisible();
 expect(screen.getByText('A company found in more than one source is charged once.')).toBeVisible();
 await waitFor(()=>expect(calls.filter(c=>c.url.endsWith('/credits'))).toHaveLength(2));
 expect(calls.filter(c=>c.url.endsWith('/review-queue'))).toHaveLength(2);
});

test.each([
 ['409 request in progress', () => apiError(409, 'request_in_progress', 'Still running')],
 ['502 from the proxy', () => apiError(502, 'core_unavailable', 'Core unavailable')],
 ['unexpected response', () => json({invalid: true})],
] as const)('%s retains candidates and the key even after available credits drop', async (label, firstResponse) => {
 if (label === 'unexpected response') vi.spyOn(console, 'error').mockImplementation(() => {});
 let attempts = 0;
 const calls = fakeApi({...sessionRoutes,
  'GET /api/v1/credits': () => json({available: {rollover: 0, included: 0, topup: attempts ? 0 : 100}, total: attempts ? 0 : 100, month_to_date: {spent: 0, cap: 100}}),
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => ++attempts === 1 ? firstResponse() : json(result),
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 await getQuote();
 fireEvent.click(screen.getByRole('button', {name: 'Run enrichment'}));
 const retry = await screen.findByRole('button', {name: 'Retry'});
 expect(screen.getByText(/run may still be in progress/i)).toHaveTextContent(/retrying will not charge you twice/i);
 expect(screen.getByRole('button', {name: 'Get quote'})).toBeDisabled();
 await screen.findByText('Credits: 0');
 expect(retry).toBeEnabled();
 fireEvent.click(retry);
 await screen.findByRole('heading', {name: 'Run result'});
 const [first, second] = calls.filter(c => c.url.endsWith('/enrichment/run'));
 expect(first!.headers.get('Idempotency-Key')).toBeTruthy();
 expect(second!.headers.get('Idempotency-Key')).toBe(first!.headers.get('Idempotency-Key'));
 expect(await second!.text()).toBe(await first!.text());
});

test.each([
 [402, 'insufficient_credits'],
 [409, 'idempotency_key_reuse'],
] as const)('%s %s clears the run key', async (status, code) => {
 let attempts = 0;
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => attempts++ === 0 ? apiError(status, code, 'Run rejected') : json(result),
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 await getQuote();
 fireEvent.click(screen.getByRole('button', {name: 'Run enrichment'}));
 await screen.findByText('Run rejected');
 fireEvent.click(screen.getByRole('button', {name: 'Run enrichment'}));
 await screen.findByRole('heading', {name: 'Run result'});
 const keys = calls.filter(c => c.url.endsWith('/enrichment/run')).map(c => c.headers.get('Idempotency-Key'));
 expect(keys).toHaveLength(2);
 expect(keys[0]).toBeTruthy();
 expect(keys[1]).toBeTruthy();
 expect(keys[1]).not.toBe(keys[0]);
});

test.each([true, false])('rate limiting keeps the run key with prior uncertainty %s', async unknown => {
 const responses = [apiError(429, 'rate_limited', 'Too many requests'), json(result)];
 if (unknown) responses.unshift(apiError(502, 'core_unavailable', 'Core unavailable'));
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => responses.shift()!,
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 fireEvent.click(await getQuote());
 if (unknown) fireEvent.click(await screen.findByRole('button', {name: 'Retry'}));
 await screen.findByText('Too many requests');
 const warning = screen.queryByText(/run may still be in progress/i);
 if (unknown) expect(warning).toBeVisible();
 else expect(warning).not.toBeInTheDocument();
 const retry = screen.getByRole('button', {name: 'Retry'});
 expect(retry).toBeEnabled();
 fireEvent.click(retry);
 await screen.findByRole('heading', {name: 'Run result'});
 const runs = calls.filter(c => c.url.endsWith('/enrichment/run'));
 const key = runs[0]!.headers.get('Idempotency-Key');
 expect(key).toBeTruthy();
 expect(runs.map(c => c.headers.get('Idempotency-Key'))).toEqual(Array(unknown ? 3 : 2).fill(key));
 const bodies = await Promise.all(runs.map(c => c.text()));
 expect(new Set(bodies).size).toBe(1);
});

test('a fresh quote with a shortfall blocks retry after an initial 429', async () => {
 let shortfall = 0;
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json({...quote, shortfall, credits_available: shortfall ? 0 : 100}),
  'POST /api/v1/enrichment/run': () => apiError(429, 'rate_limited', 'Too many requests'),
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 fireEvent.click(await getQuote());
 await screen.findByText('Too many requests');
 expect(screen.getByRole('button', {name: 'Retry'})).toBeEnabled();
 shortfall = 2;
 fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
 expect(await screen.findByText('Not enough credits — 2 short')).toBeVisible();
 const retry = screen.getByRole('button', {name: 'Retry'});
 expect(retry).toBeDisabled();
 fireEvent.click(retry);
 expect(calls.filter(c => c.url.endsWith('/enrichment/run'))).toHaveLength(1);
});

test('alternating between two unknown runs reuses each candidate set’s key', async () => {
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => apiError(502, 'core_unavailable', 'Core unavailable'),
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 for (const [candidates, label] of [[csv, 'Run enrichment'], [otherCsv, 'Run enrichment'], [csv, 'Retry'], [otherCsv, 'Retry']] as const) {
  fireEvent.click(await getQuote(candidates, label));
  await screen.findByText('Core unavailable');
 }
 const runs = calls.filter(c => c.url.endsWith('/enrichment/run'));
 const keys = runs.map(c => c.headers.get('Idempotency-Key'));
 const [first, second] = keys;
 expect(first).toBeTruthy();
 expect(second).toBeTruthy();
 expect(second).not.toBe(first);
 expect(keys).toEqual([first, second, first, second]);
 const [bodyA, bodyB, replayA, replayB] = await Promise.all(runs.map(c => c.text()));
 expect(bodyA).not.toBe(bodyB);
 expect(replayA).toBe(bodyA);
 expect(replayB).toBe(bodyB);
});

test('a successful retry clears the key for a new run with identical candidates', async () => {
 let attempts = 0;
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => attempts++ === 0 ? apiError(502, 'core_unavailable', 'Core unavailable') : json(result),
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 fireEvent.click(await getQuote());
 fireEvent.click(await screen.findByRole('button', {name: 'Retry'}));
 await screen.findByRole('heading', {name: 'Run result'});
 fireEvent.click(await getQuote());
 await waitFor(() => expect(screen.queryByRole('button', {name: 'Run enrichment'})).not.toBeInTheDocument());
 const runs = calls.filter(c => c.url.endsWith('/enrichment/run'));
 expect(runs).toHaveLength(3);
 const [first, retry, next] = runs.map(c => c.headers.get('Idempotency-Key'));
 expect(first).toBeTruthy();
 expect(retry).toBe(first);
 expect(next).toBeTruthy();
 expect(next).not.toBe(first);
 expect(new Set(await Promise.all(runs.map(c => c.text()))).size).toBe(1);
});

test('definite rejection of a retry leaves the other candidate set’s key intact', async () => {
 const responses = [
  apiError(502, 'core_unavailable', 'Core unavailable'),
  apiError(502, 'core_unavailable', 'Core unavailable'),
  apiError(402, 'insufficient_credits', 'Run rejected'),
  json(result),
 ];
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => responses.shift()!,
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 fireEvent.click(await getQuote());
 await screen.findByText('Core unavailable');
 fireEvent.click(await getQuote(otherCsv));
 await screen.findByText('Core unavailable');
 fireEvent.click(screen.getByRole('button', {name: 'Retry'}));
 await screen.findByText('Run rejected');
 expect(screen.getByRole('button', {name: 'Run enrichment'})).toBeEnabled();
 fireEvent.click(await getQuote(csv, 'Retry'));
 await screen.findByRole('heading', {name: 'Run result'});
 const keys = calls.filter(c => c.url.endsWith('/enrichment/run')).map(c => c.headers.get('Idempotency-Key'));
 const [first, second] = keys;
 expect(first).toBeTruthy();
 expect(second).toBeTruthy();
 expect(second).not.toBe(first);
 expect(keys).toEqual([first, second, second, first]);
});

test.each([true, false])('an equivalent CSV replays despite a shortfall after submitting other candidates %s', async submitOther => {
 const responses = [apiError(502, 'core_unavailable', 'Core unavailable'), json(result)];
 if (submitOther) responses.push(json(result));
 let shortfall = 0;
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json({...quote, shortfall, credits_available: shortfall ? 0 : 100}),
  'POST /api/v1/enrichment/run': () => responses.shift()!,
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 fireEvent.click(await getQuote());
 await screen.findByRole('button', {name: 'Retry'});
 if (submitOther) {
  fireEvent.click(await getQuote('legal_name,state\nNew,FL'));
  await screen.findByRole('heading', {name: 'Run result'});
 } else {
  fireEvent.change(screen.getByLabelText('Candidates CSV'), {target: {value: ''}});
 }
 shortfall = 2;
 const retry = await getQuote('legal_name,state\n Acme , FL\nOther,GA\n ', 'Retry');
 expect(screen.getByText('Not enough credits — 2 short')).toBeVisible();
 expect(retry).toBeEnabled();
 fireEvent.click(retry);
 await screen.findByRole('heading', {name: 'Run result'});
 const runs = calls.filter(c => c.url.endsWith('/enrichment/run'));
 expect(runs).toHaveLength(submitOther ? 3 : 2);
 const first = runs[0]!;
 const replay = runs.at(-1)!;
 expect(first.headers.get('Idempotency-Key')).toBeTruthy();
 if (submitOther) {
  expect(runs[1]!.headers.get('Idempotency-Key')).not.toBe(first.headers.get('Idempotency-Key'));
  expect(await runs[1]!.json()).toMatchObject({candidates: [{legal_name: 'New', state: 'FL'}]});
 }
 expect(replay.headers.get('Idempotency-Key')).toBe(first.headers.get('Idempotency-Key'));
 expect(await replay.text()).toBe(await first.text());
});

test('editing candidates after an unknown outcome starts a new run with a new key', async () => {
 let attempts = 0;
 const calls = fakeApi({...sessionRoutes,
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => attempts++ === 0 ? apiError(502, 'core_unavailable', 'Core unavailable') : json(result),
 });
 renderApp('/buy-boxes/' + id + '/enrich');
 await getQuote();
 fireEvent.click(screen.getByRole('button', {name: 'Run enrichment'}));
 await screen.findByRole('button', {name: 'Retry'});
 fireEvent.change(screen.getByLabelText('Candidates CSV'), {target: {value: 'legal_name,state\nNew,FL'}});
 expect(screen.queryByRole('button', {name: 'Retry'})).not.toBeInTheDocument();
 fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
 fireEvent.click(await screen.findByRole('button', {name: 'Run enrichment'}));
 await screen.findByRole('heading', {name: 'Run result'});
 const [first, second] = calls.filter(c => c.url.endsWith('/enrichment/run'));
 expect(second!.headers.get('Idempotency-Key')).toBeTruthy();
 expect(second!.headers.get('Idempotency-Key')).not.toBe(first!.headers.get('Idempotency-Key'));
 expect(await second!.json()).toMatchObject({candidates: [{legal_name: 'New', state: 'FL'}]});
});

test('navigating between enrichment forms cannot reuse a pending key for another Buy-Box', async () => {
 const other = '00000000-0000-4000-8000-000000000011';
 let attempts = 0;
 const calls = fakeApi({
  'POST /api/v1/companies/names': () => json({names: {[id]: 'Acme LLC'}}),
  'POST /api/v1/enrichment/quote': () => json(quote),
  'POST /api/v1/enrichment/run': () => {
   if (attempts++ === 0) throw new TypeError('offline');
   return json(result);
  },
 });
 render(<MemoryRouter initialEntries={['/buy-boxes/' + id + '/enrich']}>
  <Link to={'/buy-boxes/' + other + '/enrich'}>Other Buy-Box</Link>
  <Routes><Route path="/buy-boxes/:id/enrich" element={<EnrichPage/>}/></Routes>
 </MemoryRouter>);
 await getQuote();
 fireEvent.click(screen.getByRole('button', {name: 'Run enrichment'}));
 await screen.findByRole('button', {name: 'Retry'});
 fireEvent.click(screen.getByRole('link', {name: 'Other Buy-Box'}));
 expect(screen.queryByRole('button', {name: 'Retry'})).not.toBeInTheDocument();
 await getQuote();
 fireEvent.click(screen.getByRole('button', {name: 'Run enrichment'}));
 expect(await screen.findByRole('link', {name: 'Acme LLC'})).toHaveAttribute('href', '/companies/' + id);
 const [first, second] = calls.filter(c => c.url.endsWith('/enrichment/run'));
 expect(second!.headers.get('Idempotency-Key')).toBeTruthy();
 expect(second!.headers.get('Idempotency-Key')).not.toBe(first!.headers.get('Idempotency-Key'));
 expect(await second!.json()).toMatchObject({buy_box_id: other});
});
test('network retry reuses key; editing after completion creates new key',async()=>{
 let attempts=0;
 const calls=fakeApi({...sessionRoutes,'POST /api/v1/enrichment/quote':()=>json(quote),
 'POST /api/v1/enrichment/run':()=>{if(++attempts===1)throw new TypeError('offline');return json(result);}});
 renderApp('/buy-boxes/'+id+'/enrich');await getQuote();
 fireEvent.click(screen.getByRole('button',{name:'Run enrichment'}));await screen.findByRole('button',{name:'Retry'});
 fireEvent.click(screen.getByRole('button',{name:'Retry'}));await screen.findByText('Some lookups did not finish; unused credits were refunded.');
 const runs=()=>calls.filter(c=>c.url.endsWith('/enrichment/run'));
 expect(runs()[0]!.headers.get('Idempotency-Key')).toBe(runs()[1]!.headers.get('Idempotency-Key'));
 fireEvent.change(screen.getByLabelText('Candidates CSV'),{target:{value:'legal_name,state\nNew,FL'}});
 fireEvent.click(screen.getByRole('button',{name:'Get quote'}));
 await screen.findByRole('button',{name:'Run enrichment'});
 fireEvent.click(screen.getByRole('button',{name:'Run enrichment'}));
 await waitFor(()=>expect(runs()).toHaveLength(3));
 expect(runs()[2]!.headers.get('Idempotency-Key')).not.toBe(runs()[1]!.headers.get('Idempotency-Key'));
});
