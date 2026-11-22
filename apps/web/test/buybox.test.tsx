import { expect,test } from 'vitest';
import { screen,fireEvent,waitFor } from '@testing-library/react';
import { fakeApi,renderApp,json,sessionRoutes } from './fakeApi.ts';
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
test('detail shows unverified badge and filter re-queries discovery',async()=>{
 const calls=fakeApi({...sessionRoutes,['GET /api/v1/buy-boxes/'+id]:()=>json(box),
 'POST /api/v1/discovery/search':()=>json({buy_box_id:id,results:[{id,display_name:'Acme',pending_review:true,fit:'partial_unverified',
 overall_score:.5,evaluated_at:box.created_at,criteria_breakdown:[{criterion:'revenue_min_cents',status:'UNVERIFIED_LOW_CONFIDENCE',data_quality_status:'commercial_estimate'}]}]})});
 renderApp('/buy-boxes/'+id);await screen.findByText('Unverified');
 fireEvent.click(screen.getByLabelText('fail'));
 await waitFor(()=>expect(calls.filter(c=>c.method==='POST')).toHaveLength(2));
 expect(await calls.filter(c=>c.method==='POST')[1]!.json()).toMatchObject({fit:['match','partial_unverified','fail']});
 fireEvent.click(screen.getByLabelText('fail'));
 await waitFor(()=>expect(calls.filter(c=>c.method==='POST')).toHaveLength(3));
});
