import { expect,test } from 'vitest';
import { screen,fireEvent,waitFor,act,within } from '@testing-library/react';
import { fakeApi,renderApp,json,apiError,sessionRoutes } from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
export const box={id,name:'FL trades',criteria:{},thesis_notes:'Research',created_at:'2026-11-21T00:00:00Z',updated_at:'2026-11-21T00:00:00Z'};
test('list renders names in server order',async()=>{
 fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':()=>json({buy_boxes:[box,{...box,id:id.replace('010','011'),name:'Older'}]})});
 renderApp('/buy-boxes');await screen.findByText('Older');
 expect(screen.getAllByRole('link').map(x=>x.textContent).filter(x=>x==='FL trades'||x==='Older')).toEqual(['FL trades','Older']);
});
test('empty state',async()=>{
 fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':()=>json({buy_boxes:[]})});
 renderApp('/buy-boxes');await screen.findByText('No Buy-Boxes yet.');
});
test('form sends parsed criteria and idempotency key then detail',async()=>{
 const calls=fakeApi({...sessionRoutes,
  ['GET /api/v1/buy-boxes/'+id]:()=>json(box),
  'POST /api/v1/buy-boxes':()=>json(box,201),
  'POST /api/v1/discovery/search':()=>json({buy_box_id:id,results:[]})});
 renderApp('/buy-boxes/new');await screen.findByLabelText('Name');
 fireEvent.change(screen.getByLabelText('Name'),{target:{value:'FL trades'}});
 fireEvent.change(screen.getByLabelText('States'),{target:{value:'fl, ga'}});
 fireEvent.change(screen.getByLabelText('Minimum revenue ($)'),{target:{value:'1500000.50'}});
 fireEvent.click(screen.getByRole('button',{name:'Create Buy-Box'}));
 await screen.findByText('Add candidates');
 const req=calls.find(c=>c.method==='POST'&&c.url.endsWith('/buy-boxes'))!;
 expect(await req.json()).toEqual({name:'FL trades',criteria:{states_in:['FL','GA'],revenue_min_cents:150000050},thesis_notes:''});
 expect(req.headers.get('Idempotency-Key')).toBeTruthy();
});
test('validation blocks request',async()=>{
 const calls=fakeApi(sessionRoutes);renderApp('/buy-boxes/new');await screen.findByLabelText('Name');
 fireEvent.change(screen.getByLabelText('Name'),{target:{value:'X'}});
 fireEvent.change(screen.getByLabelText('States'),{target:{value:'Florida'}});
 fireEvent.click(screen.getByRole('button',{name:'Create Buy-Box'}));
 await screen.findByText(/Use two-letter/);
 expect(calls.some(c=>c.method==='POST')).toBe(false);
});
test('create retries a 502 with the same key and clears the key on a 400', async () => {
 const responses = [apiError(502, 'core_unavailable', 'Core unavailable'),
  apiError(400, 'invalid_request', 'Invalid Buy-Box'), apiError(400, 'invalid_request', 'Still invalid')];
 const calls = fakeApi({...sessionRoutes, 'POST /api/v1/buy-boxes': () => responses.shift()!});
 renderApp('/buy-boxes/new');
 fireEvent.change(await screen.findByLabelText('Name'), {target: {value: 'FL trades'}});
 for (const message of ['Core unavailable', 'Invalid Buy-Box', 'Still invalid']) {
  fireEvent.click(screen.getByRole('button', {name: 'Create Buy-Box'}));
  await screen.findByText(message);
 }
 const keys = calls.filter(c => c.method === 'POST').map(c => c.headers.get('Idempotency-Key'));
 expect(keys[0]).toBeTruthy();
 expect(keys[1]).toBe(keys[0]);
 expect(keys[2]).toBeTruthy();
 expect(keys[2]).not.toBe(keys[1]);
});
test('detail groups unverified criteria by quality and keeps verified decisions separate', async () => {
 fakeApi({...sessionRoutes, ['GET /api/v1/buy-boxes/'+id]: () => json(box),
  'POST /api/v1/discovery/search': () => json({...result('Acme'), results: [{
   ...result('Acme').results[0], fit: 'partial_unverified',
   criteria_breakdown: [
    {criterion: 'naics_in', status: 'MET', data_quality_status: 'verified_filing'},
    {criterion: 'revenue_min_cents', status: 'UNVERIFIED_LOW_CONFIDENCE', data_quality_status: 'missing'},
    {criterion: 'headcount_max', status: 'UNVERIFIED_LOW_CONFIDENCE', data_quality_status: 'commercial_estimate'},
    {criterion: 'exclude_naics', status: 'NOT_MET', data_quality_status: 'verified_filing'},
    {criterion: 'revenue_max_cents', status: 'UNVERIFIED_LOW_CONFIDENCE', data_quality_status: 'missing'},
    {criterion: 'headcount_min', status: 'UNVERIFIED_LOW_CONFIDENCE', data_quality_status: 'scraped_web'},
   ],
  }]})});
 renderApp('/buy-boxes/' + id);
 const row = within((await screen.findByRole('link', {name: 'Acme'})).closest('tr')!);
 expect(row.getByRole('cell', {name: 'Partial (unverified)'})).toBeVisible();
 expect(row.getByText('NAICS').parentElement).toHaveTextContent(/NAICS\s*Met\s*Verified filing/);
 expect(row.getByText('Excluded NAICS').parentElement).toHaveTextContent(/Excluded NAICS\s*Not met\s*Verified filing/);
 const summary = within(row.getByText('Unverified').parentElement!);
 expect(summary.getByText('Missing').parentElement).toHaveTextContent('Minimum revenue ($), Maximum revenue ($)');
 expect(summary.getByText('Commercial estimate').parentElement).toHaveTextContent('Maximum headcount');
 expect(summary.getByText('Scraped web').parentElement).toHaveTextContent('Minimum headcount');
 expect(row.getAllByText('Unverified')).toHaveLength(1);
 expect(row.queryByText(/naics_in|exclude_naics|revenue_min_cents/)).not.toBeInTheDocument();
});
test('detail fit filters send enum values and re-query discovery',async()=>{
 const calls=fakeApi({...sessionRoutes,['GET /api/v1/buy-boxes/'+id]:()=>json(box),
 'POST /api/v1/discovery/search':()=>json({buy_box_id:id,results:[{id,display_name:'Acme',pending_review:true,fit:'partial_unverified',
 individual_licensee:false,overall_score:.5,evaluated_at:box.created_at,criteria_breakdown:[{criterion:'revenue_min_cents',status:'UNVERIFIED_LOW_CONFIDENCE',data_quality_status:'commercial_estimate'}]}]})});
 renderApp('/buy-boxes/'+id);await screen.findByText('Unverified');
 fireEvent.click(screen.getByLabelText('Fail'));
 await waitFor(()=>expect(calls.filter(c=>c.method==='POST')).toHaveLength(2));
 expect(await calls.filter(c=>c.method==='POST')[1]!.json()).toMatchObject({fit:['match','partial_unverified','fail']});
 fireEvent.click(screen.getByLabelText('Fail'));
 await waitFor(()=>expect(calls.filter(c=>c.method==='POST')).toHaveLength(3));
});

const result=(name:string)=>({buy_box_id:id,results:[{id,display_name:name,pending_review:false,fit:'match',individual_licensee:false,overall_score:1,evaluated_at:box.created_at,criteria_breakdown:[]}]});
test('lead list tags individual licensees and hides scores', async () => {
 const person = {...result('SMITH JANE M').results[0], individual_licensee: true, overall_score: .83};
 const business = {...result('Acme').results[0], id: '00000000-0000-4000-8000-000000000002'};
 fakeApi({...sessionRoutes, ['GET /api/v1/buy-boxes/' + id]: () => json(box),
  'POST /api/v1/discovery/search': () => json({buy_box_id: id, results: [person, business]})});
 renderApp('/buy-boxes/' + id);
 const personCell = (await screen.findByRole('link', {name: 'SMITH JANE M'})).closest('td')!;
 expect(within(personCell).getByText('Individual licensee')).toBeVisible();
 const businessCell = screen.getByRole('link', {name: 'Acme'}).closest('td')!;
 expect(within(businessCell).queryByText('Individual licensee')).not.toBeInTheDocument();
 expect(screen.queryByRole('columnheader', {name: 'Score'})).not.toBeInTheDocument();
 expect(screen.queryByText('0.83')).not.toBeInTheDocument();
});
test('zero fits clears leads and skips discovery',async()=>{
 const calls=fakeApi({...sessionRoutes,['GET /api/v1/buy-boxes/'+id]:()=>json(box),
 'POST /api/v1/discovery/search':()=>json(result('Acme'))});
 renderApp('/buy-boxes/'+id);await screen.findByText('Acme');
 fireEvent.click(screen.getByLabelText('Match'));await waitFor(()=>expect(calls.filter(c=>c.method==='POST')).toHaveLength(2));
 fireEvent.click(screen.getByLabelText('Partial (unverified)'));
 expect(screen.getByText('Select at least one fit.')).toBeVisible();expect(screen.queryByText('Acme')).not.toBeInTheDocument();
 expect(calls.filter(c=>c.method==='POST')).toHaveLength(2);
});
test('discovery error preserves loaded buy box header',async()=>{
 fakeApi({...sessionRoutes,['GET /api/v1/buy-boxes/'+id]:()=>json(box),
 'POST /api/v1/discovery/search':()=>json({error:{code:'unavailable',message:'Discovery unavailable'}},503)});
 renderApp('/buy-boxes/'+id);await screen.findByText('Discovery unavailable');
 expect(await screen.findByRole('heading',{name:'FL trades'})).toBeVisible();expect(screen.getByText('Research')).toBeVisible();
});
test('slow old discovery cannot overwrite newer filter results',async()=>{
 let resolveFirst!:(r:Response)=>void;let count=0;
 fakeApi({...sessionRoutes,['GET /api/v1/buy-boxes/'+id]:()=>json(box),
 'POST /api/v1/discovery/search':()=>++count===1?new Promise<Response>(resolve=>{resolveFirst=resolve;}):json(result('New lead'))});
 renderApp('/buy-boxes/'+id);await screen.findByRole('heading',{name:'FL trades'});
 fireEvent.click(screen.getByLabelText('Fail'));await screen.findByText('New lead');
 await act(async()=>{resolveFirst(json(result('Old lead')));});
 expect(screen.queryByText('Old lead')).not.toBeInTheDocument();expect(screen.getByText('New lead')).toBeVisible();
});
test('buy box and discovery errors stay separate',async()=>{
 fakeApi({...sessionRoutes,['GET /api/v1/buy-boxes/'+id]:()=>json({error:{code:'unavailable',message:'Box unavailable'}},503),
 'POST /api/v1/discovery/search':()=>json({error:{code:'unavailable',message:'Discovery unavailable'}},503)});
 renderApp('/buy-boxes/'+id);await screen.findByText('Discovery unavailable');expect(screen.getByText('Box unavailable')).toBeVisible();
});
test('credits and review errors stay separate',async()=>{
 fakeApi({...sessionRoutes,'GET /api/v1/credits':()=>json({error:{code:'unavailable',message:'Credits unavailable'}},503),
 'GET /api/v1/review-queue':()=>json({error:{code:'unavailable',message:'Review unavailable'}},503)});
 renderApp('/buy-boxes');await screen.findByText('Review unavailable');expect(screen.getByText('Credits unavailable')).toBeVisible();
});
