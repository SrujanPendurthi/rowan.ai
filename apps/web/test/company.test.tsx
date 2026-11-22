import {render} from '@testing-library/react';
import {Link,MemoryRouter,Routes,Route} from 'react-router';
import {CompanyPage} from '../src/company/CompanyPage.tsx';
import {SplitDialog} from '../src/company/SplitDialog.tsx';
import {expect,test} from 'vitest';
import {screen,fireEvent,waitFor} from '@testing-library/react';
import {fakeApi,renderApp,json,sessionRoutes} from './fakeApi.ts';
import type {Company} from '../../bff/src/core/schemas.ts';
const id='00000000-0000-4000-8000-000000000010';
const second='00000000-0000-4000-8000-000000000011';
const date='2026-11-21T00:00:00Z';
const citation={field_name:'revenue_cents',field_value:150000050,origin_type:'raw_source' as const,
 data_quality_status:'commercial_estimate' as const,export_policy:'deal_team_plus' as const,source_system:'registry',source_ref:'filing1',retrieved_at:date};
const company:Company={id,display_name:'Acme',pending_review:true,created_at:date,updated_at:date,proxy_summary:null,
 citations:[citation,{...citation,field_name:'license',field_value:'123',data_quality_status:'verified_filing',export_policy:'allow'},
 {...citation,field_name:'phone',field_value:null,data_quality_status:'missing',export_policy:'display_only'},
 {...citation,field_name:'headcount',field_value:20,export_policy:'fund_only'}],
 links:[id,second].map(source_record_id=>({source_record_id,merge_confidence_score:.9,match_reasons:['name'],merge_mode:'auto',status:'active'}))};
function routes(value=company){return {...sessionRoutes,['GET /api/v1/companies/'+id]:()=>json(value)};}
test('citation quality, currency, export words, no advisory copy',async()=>{
 fakeApi(routes());renderApp('/companies/'+id);await screen.findByText('$1,500,000.50');
 const row=screen.getByText('$1,500,000.50').closest('tr')!;
 expect(row).toHaveTextContent('Commercial estimate');expect(row).not.toHaveTextContent('Verified filing');
 expect(screen.getByText('Verified filing')).toBeVisible();expect(screen.getByText('Missing')).toBeVisible();
 for(const text of ['Exportable','Deal Team tier and above','Fund tier only','Display only'])expect(screen.getAllByText(text).length).toBeGreaterThan(0);
 expect(document.body.textContent).not.toMatch(/recommended|invest|buy now|deal-ready/i);
});
test.each(['post_sale_proxy','confirmed_transfer',null] as const)('proxy label %s',async label=>{
 fakeApi(routes({...company,proxy_summary:label?{label,in_window:true,window_start:date,window_end:date,signal_count:0,signals:[]}:null}));
 renderApp('/companies/'+id);
 await screen.findByText(label==='post_sale_proxy'?'Post-sale proxy (inferred, not a confirmed transfer)':label==='confirmed_transfer'?'Confirmed transfer':'No post-sale signals in the current window.');
});
test('split requires selection, remaining source, reason, and posts with key',async()=>{
 const calls=fakeApi({...routes(),['GET /api/v1/companies/'+second]:()=>json({...company,id:second,display_name:'Split entity'}),
 ['POST /api/v1/companies/'+id+'/split']:()=>json({new_canonical_id:second})});
 renderApp('/companies/'+id);await screen.findByText('Acme');
 expect(screen.getByRole('button',{name:'Split selected…'})).toBeDisabled();
 const checks=screen.getAllByRole('checkbox');fireEvent.click(checks[0]!);fireEvent.click(checks[1]!);
 await screen.findByText('At least one active source record must remain.');
 expect(screen.getByRole('button',{name:'Split selected…'})).toBeDisabled();
 fireEvent.click(checks[1]!);fireEvent.click(screen.getByRole('button',{name:'Split selected…'}));
 fireEvent.click(screen.getByRole('button',{name:'Confirm split'}));
 expect(calls.some(c=>c.method==='POST')).toBe(false);
 fireEvent.change(screen.getByLabelText('Reason'),{target:{value:'Separate entities'}});
 fireEvent.click(screen.getByRole('button',{name:'Confirm split'}));
 await screen.findByText('Split entity');
 await screen.findByText('Split complete. The original company keeps the unselected records.');
 const req=calls.find(c=>c.method==='POST')!;
 expect(await req.json()).toEqual({source_record_ids:[id],reason:'Separate entities'});
 expect(req.headers.get('Idempotency-Key')).toBeTruthy();
});

test('company navigation closes stale split dialog',async()=>{
 fakeApi({...routes(),['GET /api/v1/companies/'+second]:()=>json({...company,id:second,display_name:'Other company'})});
 render(<MemoryRouter initialEntries={['/companies/'+id]}><Link to={'/companies/'+second}>Other company link</Link><Routes><Route path="/companies/:id" element={<CompanyPage/>}/></Routes></MemoryRouter>);
 await screen.findByText('Acme');fireEvent.click(screen.getAllByRole('checkbox')[0]!);
 fireEvent.click(screen.getByRole('button',{name:'Split selected…'}));expect(screen.getByRole('dialog')).toBeVisible();
 fireEvent.click(screen.getByText('Other company link'));await screen.findByText('Other company');
 expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
});
test('split dialog refuses empty source records',async()=>{
 const calls=fakeApi(sessionRoutes);
 render(<MemoryRouter><SplitDialog companyId={id} sourceRecordIds={[]} onClose={()=>{}}/></MemoryRouter>);
 fireEvent.change(screen.getByLabelText('Reason'),{target:{value:'Separate'}});
 fireEvent.submit(screen.getByRole('button',{name:'Confirm split'}).closest('form')!);
 expect(calls).toHaveLength(0);expect(screen.getByRole('button',{name:'Confirm split'})).toBeDisabled();
});
