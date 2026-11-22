import {expect,test} from 'vitest';
import {screen,fireEvent,waitFor} from '@testing-library/react';
import {fakeApi,renderApp,json,sessionRoutes} from './fakeApi.ts';
const id='00000000-0000-4000-8000-000000000010';
const quote={candidate_count:2,already_enriched:0,billable:2,credits_required:2,credits_available:100,shortfall:0,overage_estimate_cents:0};
const result={run_id:id,reservation_id:id,hits:1,zero_hits:0,failed:0,cached:0,unprocessed:1,status:'partial',credits_committed:1,credits_refunded:1,companies:[id]};
async function getQuote(){
 await screen.findByLabelText('Candidates CSV');
 fireEvent.change(screen.getByLabelText('Candidates CSV'),{target:{value:'legal_name,state\nAcme,FL\nOther,GA'}});
 fireEvent.click(screen.getByRole('button',{name:'Get quote'}));
 await screen.findByRole('button',{name:'Run enrichment'});
}
test('quote numbers render and shortfall blocks run',async()=>{
 fakeApi({...sessionRoutes,'POST /api/v1/enrichment/quote':()=>json({...quote,credits_available:0,shortfall:2})});
 renderApp('/buy-boxes/'+id+'/enrich');await getQuote();
 expect(screen.getByRole('button',{name:'Run enrichment'})).toBeDisabled();
 expect(screen.getByText('Not enough credits — 2 short')).toBeVisible();
 expect(screen.getByText('Credits required: 2')).toBeVisible();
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
 await waitFor(()=>expect(calls.filter(c=>c.url.endsWith('/credits'))).toHaveLength(2));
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
