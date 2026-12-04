import {expect,test,vi} from 'vitest';
import {screen,fireEvent,waitFor} from '@testing-library/react';
import {fakeApi,renderApp,json,apiError,sessionRoutes} from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
const list=()=>json({buy_boxes:[{id,name:'FL Trades',criteria:{},thesis_notes:'',created_at:'2026-11-21T00:00:00Z',updated_at:'2026-11-21T00:00:00Z'}]});
test('no column blocks export',async()=>{
 const calls=fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':list});
 renderApp('/exports?buy_box='+id);await screen.findByLabelText('legal_name');
 for(const label of ['legal_name','state','naics'])fireEvent.click(screen.getByLabelText(label));
 fireEvent.click(screen.getByRole('button',{name:'Export CSV'}));
 expect(calls.some(c=>c.method==='POST')).toBe(false);
 expect(screen.getByText('Select at least one column.')).toBeVisible();
});
test.each(['revenue_cents,headcount',''])('download name body key and redactions "%s"',async header=>{
 vi.spyOn(Date,'now').mockReturnValue(new Date('2026-11-21T12:00:00Z').getTime());
 const object=vi.fn(()=> 'blob:export');vi.stubGlobal('URL',Object.assign(URL,{createObjectURL:object,revokeObjectURL:vi.fn()}));
 const click=vi.spyOn(HTMLAnchorElement.prototype,'click').mockImplementation(()=>{});
 const calls=fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':list,
 'POST /api/v1/exports':()=>new Response('legal_name\nAcme',{headers:{'Content-Type':'text/csv','X-Rowan-Redacted-Fields':header}})});
 renderApp('/exports?buy_box='+id);await screen.findByRole('option',{name:'FL Trades'});
 fireEvent.click(screen.getByRole('button',{name:'Export CSV'}));
 await waitFor(()=>expect(object).toHaveBeenCalledTimes(1));
 expect(click.mock.instances[0]).toHaveAttribute('download','rowan-fl-trades-2026-11-21.csv');
 const req=calls.find(c=>c.method==='POST')!;
 expect(await req.json()).toEqual({buy_box_id:id,columns:['legal_name','state','naics'],fit:['match']});
 expect(req.headers.get('Idempotency-Key')).toBeTruthy();
 if(header)await screen.findByText('Redacted for your tier: revenue_cents, headcount');
 else expect(screen.queryByText(/Redacted for your tier/)).not.toBeInTheDocument();
});
test('export 400 message inline',async()=>{
 fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':list,'POST /api/v1/exports':()=>json({error:{code:'invalid_request',message:'unknown export column'}},400)});
 renderApp('/exports?buy_box='+id);await screen.findByRole('option',{name:'FL Trades'});
 fireEvent.click(screen.getByRole('button',{name:'Export CSV'}));await screen.findByText('unknown export column');
});
test('export requests city immediately after address regardless of selection order', async () => {
 const calls = fakeApi({...sessionRoutes, 'GET /api/v1/buy-boxes': list,
  'POST /api/v1/exports': () => apiError(400, 'invalid_request', 'Invalid export'),
 });
 renderApp('/exports?buy_box=' + id);
 await screen.findByRole('option', {name: 'FL Trades'});
 fireEvent.click(screen.getByLabelText('city'));
 fireEvent.click(screen.getByLabelText('zip'));
 fireEvent.click(screen.getByLabelText('address'));
 fireEvent.click(screen.getByRole('button', {name: 'Export CSV'}));
 await screen.findByText('Invalid export');
 const request = calls.find(call => call.method === 'POST')!;
 expect(await request.json()).toMatchObject({columns: ['legal_name', 'state', 'naics', 'zip', 'address', 'city']});
});
test('export retries a 502 with the same key and clears the key on a 400', async () => {
 const responses = [apiError(502, 'core_unavailable', 'Core unavailable'),
  apiError(400, 'invalid_request', 'Invalid export'), apiError(400, 'invalid_request', 'Still invalid')];
 const calls = fakeApi({...sessionRoutes, 'GET /api/v1/buy-boxes': list,
  'POST /api/v1/exports': () => responses.shift()!,
 });
 renderApp('/exports?buy_box=' + id);
 await screen.findByRole('option', {name: 'FL Trades'});
 for (const message of ['Core unavailable', 'Invalid export', 'Still invalid']) {
  fireEvent.click(screen.getByRole('button', {name: 'Export CSV'}));
  await screen.findByText(message);
 }
 const keys = calls.filter(c => c.method === 'POST').map(c => c.headers.get('Idempotency-Key'));
 expect(keys[0]).toBeTruthy();
 expect(keys[1]).toBe(keys[0]);
 expect(keys[2]).toBeTruthy();
 expect(keys[2]).not.toBe(keys[1]);
});

test.each([
 ['Fail', 'fit', ['match', 'fail']],
 ['Partial (unverified)', 'fit', ['match', 'partial_unverified']],
 ['revenue_cents', 'columns', ['legal_name', 'state', 'naics', 'revenue_cents']],
] as const)(
 'changing %s after an unknown outcome sends a different export key', async (label, field, value) => {
  let attempt = 0;
  const calls = fakeApi({...sessionRoutes, 'GET /api/v1/buy-boxes': list,
   'POST /api/v1/exports': () => attempt++ === 0 ? apiError(502, 'core_unavailable', 'Core unavailable') : apiError(400, 'invalid_request', 'Invalid export'),
  });
  renderApp('/exports?buy_box=' + id);
  await screen.findByRole('option', {name: 'FL Trades'});
  fireEvent.click(screen.getByRole('button', {name: 'Export CSV'}));
  await screen.findByText('Core unavailable');
  fireEvent.click(screen.getByLabelText(label));
  fireEvent.click(screen.getByRole('button', {name: 'Export CSV'}));
  await screen.findByText('Invalid export');
  const [first, changed] = calls.filter(c => c.method === 'POST');
  expect(changed!.headers.get('Idempotency-Key')).toBeTruthy();
  expect(changed!.headers.get('Idempotency-Key')).not.toBe(first!.headers.get('Idempotency-Key'));
  expect(await changed!.json()).toMatchObject({[field]: value});
 });

test('export keeps its key if the successful response body cannot be read', async () => {
 vi.spyOn(console, 'error').mockImplementation(() => {});
 const unreadable = new Response(new ReadableStream({start(controller) { controller.error(new TypeError('stream lost')); }}));
 let attempt = 0;
 const calls = fakeApi({...sessionRoutes, 'GET /api/v1/buy-boxes': list,
  'POST /api/v1/exports': () => attempt++ === 0 ? unreadable : apiError(400, 'invalid_request', 'Invalid export'),
 });
 renderApp('/exports?buy_box=' + id);
 await screen.findByRole('option', {name: 'FL Trades'});
 fireEvent.click(screen.getByRole('button', {name: 'Export CSV'}));
 await screen.findByText('Unexpected response from the server.');
 fireEvent.click(screen.getByRole('button', {name: 'Export CSV'}));
 await screen.findByText('Invalid export');
 const [first, retry] = calls.filter(c => c.method === 'POST');
 expect(first!.headers.get('Idempotency-Key')).toBeTruthy();
 expect(retry!.headers.get('Idempotency-Key')).toBe(first!.headers.get('Idempotency-Key'));
});

test('no fit blocks export',async()=>{
 const calls=fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':list});
 renderApp('/exports?buy_box='+id);await screen.findByRole('option',{name:'FL Trades'});
 fireEvent.click(screen.getByLabelText('Match'));fireEvent.click(screen.getByRole('button',{name:'Export CSV'}));
 expect(screen.getByText('Select at least one fit.')).toBeVisible();
 expect(calls.some(c=>c.method==='POST')).toBe(false);
});
