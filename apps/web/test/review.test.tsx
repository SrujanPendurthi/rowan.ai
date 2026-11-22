import {expect,test} from 'vitest';
import {screen,fireEvent,waitFor} from '@testing-library/react';
import {fakeApi,renderApp,json,sessionRoutes} from './fakeApi.ts';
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
