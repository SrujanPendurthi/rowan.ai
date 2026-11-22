import {expect,test,vi} from 'vitest';
import {screen,fireEvent,waitFor} from '@testing-library/react';
import {fakeApi,renderApp,json,sessionRoutes} from './fakeApi.ts';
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

test('no fit blocks export',async()=>{
 const calls=fakeApi({...sessionRoutes,'GET /api/v1/buy-boxes':list});
 renderApp('/exports?buy_box='+id);await screen.findByRole('option',{name:'FL Trades'});
 fireEvent.click(screen.getByLabelText('match'));fireEvent.click(screen.getByRole('button',{name:'Export CSV'}));
 expect(screen.getByText('Select at least one fit.')).toBeVisible();
 expect(calls.some(c=>c.method==='POST')).toBe(false);
});
