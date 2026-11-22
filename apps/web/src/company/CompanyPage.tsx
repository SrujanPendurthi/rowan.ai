import {useEffect,useState} from 'react';
import {useLocation,useParams} from 'react-router';
import {z} from 'zod';
import {CompanySchema,type Company} from '../../../bff/src/core/schemas.ts';
import {api} from '../api/client.ts';
import {QualityBadge} from '../ui/Badges.tsx';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
import {money} from '../buybox/criteria.ts';
import {SplitDialog} from './SplitDialog.tsx';
const policies={allow:'Exportable',deal_team_plus:'Deal Team tier and above',fund_only:'Fund tier only',display_only:'Display only'};
export function CompanyPage(){
 const {id}=useParams();const location=useLocation();const notice=z.object({notice:z.string()}).safeParse(location.state);
 const [company,setCompany]=useState<Company>();const [error,setError]=useState<unknown>();const [selected,setSelected]=useState<string[]>([]);
 const [dialog,setDialog]=useState(false);
 useEffect(()=>{let active=true;setCompany(undefined);setSelected([]);setDialog(false);setError(undefined);
 void api('/v1/companies/'+id,CompanySchema).then(c=>{if(active)setCompany(c);}).catch(e=>{if(active)setError(e);});
 return()=>{active=false;};},[id]);
 const proxy=company?.proxy_summary;const activeCount=company?.links.filter(l=>l.status==='active').length??0;
 return <><ErrorPanel error={error}/>{notice.success&&<p role="status">{notice.data.notice}</p>}
 <h1>{company?.display_name??'Company'}</h1>{company?.pending_review&&<p>Needs review</p>}
 {company&&<><section><h2>Post-sale signals</h2>
 {!proxy||proxy.label==='none'?<p>No post-sale signals in the current window.</p>:<>
 <h3>{proxy.label==='post_sale_proxy'?'Post-sale proxy (inferred, not a confirmed transfer)':'Confirmed transfer'}</h3>
 <p>{proxy.window_start} – {proxy.window_end}</p>
 <ul>{proxy.signals.map((s,i)=><li key={i}>{s.type.replaceAll('_',' ')} — {s.observed_at} — {s.citation.source_system} — {s.citation.source_ref}
 <QualityBadge status={s.citation.data_quality_status}/></li>)}</ul></>}</section>
 <section><h2>Citation inspector</h2><table><thead><tr><th>Field</th><th>Value</th><th>Quality</th><th>Origin</th><th>Source</th><th>Retrieved</th><th>Export policy</th></tr></thead>
 <tbody>{[...company.citations].sort((a,b)=>a.field_name.localeCompare(b.field_name)).map((c,i)=><tr key={i}>
 <th>{c.field_name}</th><td>{c.field_name.endsWith('_cents')&&typeof c.field_value==='number'?money(c.field_value):JSON.stringify(c.field_value)}</td>
 <td><QualityBadge status={c.data_quality_status}/></td><td>{c.origin_type==='raw_source'?'Raw source':'Derived enrichment'}</td>
 <td>{c.source_system}<p>{c.source_ref}</p>{c.table_name&&<p>Table: {c.table_name}</p>}{c.row_key&&<p>Row: {c.row_key}</p>}{c.page_or_span&&<p>Page/span: {c.page_or_span}</p>}</td>
 <td>{c.retrieved_at}</td><td>{policies[c.export_policy]}</td></tr>)}</tbody></table></section>
 <section><h2>Source records</h2><table><thead><tr><th>Select</th><th>Record</th><th>Confidence</th><th>Reasons</th><th>Mode</th><th>Status</th></tr></thead>
 <tbody>{company.links.map(l=><tr key={l.source_record_id}><td>{l.status==='active'&&<label>Select {l.source_record_id.slice(0,8)}
 <input type="checkbox" checked={selected.includes(l.source_record_id)} onChange={()=>setSelected(selected.includes(l.source_record_id)?selected.filter(v=>v!==l.source_record_id):[...selected,l.source_record_id])}/></label>}</td>
 <td title={l.source_record_id}>{l.source_record_id.slice(0,8)}</td><td>{l.merge_confidence_score.toFixed(2)}</td><td>{l.match_reasons.join(', ')}</td><td>{l.merge_mode}</td><td>{l.status}</td></tr>)}</tbody></table>
 {selected.length>0&&selected.length===activeCount&&<p>At least one active source record must remain.</p>}
 <button disabled={selected.length===0||selected.length===activeCount} onClick={()=>setDialog(true)}>Split selected…</button>
 {dialog&&<SplitDialog companyId={company.id} sourceRecordIds={selected} onClose={()=>setDialog(false)}/>}</section></>}</>;
}
