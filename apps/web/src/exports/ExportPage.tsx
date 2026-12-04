import {useEffect,useRef,useState} from 'react';
import {useSearchParams} from 'react-router';
import {BuyBoxListSchema,type BuyBoxList} from '../../../bff/src/core/schemas.ts';
import {api,apiRaw,readResponseText,shouldKeepIdempotencyKey} from '../api/client.ts';
import {fitLabels} from '../ui/Badges.tsx';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
const allowed=['legal_name','dba','naics','state','zip','address','city','domain','phone','principal','revenue_cents','headcount','contract_value_cents'];
export function ExportPage(){
 const [params]=useSearchParams();const [list,setList]=useState<BuyBoxList>();const [id,setId]=useState(params.get('buy_box')??'');
 const [columns,setColumns]=useState(['legal_name','state','naics']);const [fit,setFit]=useState(['match']);
 const [error,setError]=useState<unknown>();const [validation,setValidation]=useState('');
 const [redacted,setRedacted]=useState('');const [busy,setBusy]=useState(false);const key=useRef<string|null>(null);
 useEffect(()=>{void api('/v1/buy-boxes',BuyBoxListSchema).then(value=>{setList(value);setId(current=>current||value.buy_boxes[0]?.id||'');}).catch(setError);},[]);
 function changed(){key.current=null;setRedacted('');}
 return <><h1>Export center</h1><form onSubmit={async e=>{e.preventDefault();if(busy)return;
 if(!fit.length){setValidation('Select at least one fit.');return;}
 if(!columns.length){setValidation('Select at least one column.');return;}if(!id){setValidation('Select a Buy-Box.');return;}
 setValidation('');setError(undefined);setRedacted('');setBusy(true);key.current??=crypto.randomUUID();
 try{
  const exportColumns = columns.filter(column => column !== 'city');
  if (columns.includes('city')) {
   const address = exportColumns.indexOf('address');
   exportColumns.splice(address === -1 ? columns.indexOf('city') : address + 1, 0, 'city');
  }
  const res=await apiRaw('/v1/exports',{method:'POST',body:{buy_box_id:id,columns:exportColumns,fit},idempotencyKey:key.current});
  const csv=await readResponseText(res);
  const fields=res.headers.get('X-Rowan-Redacted-Fields')?.split(',').map(f=>f.trim()).filter(Boolean).join(', ')??'';
  const url=URL.createObjectURL(new Blob([csv],{type:'text/csv'}));
  const link=document.createElement('a');link.href=url;
  const name=list?.buy_boxes.find(b=>b.id===id)?.name??'leads';
  const slug=name.toLowerCase().replace(/[^a-z0-9]+/g,'-').replace(/^-|-$/g,'')||'leads';
  link.download='rowan-'+slug+'-'+new Date(Date.now()).toISOString().slice(0,10)+'.csv';
  document.body.append(link);link.click();link.remove();URL.revokeObjectURL(url);
  setRedacted(fields);key.current=null;
 }catch(err){if(!shouldKeepIdempotencyKey(err))key.current=null;setError(err);}finally{setBusy(false);}
 }}>
 <label>Buy-Box<select disabled={busy} value={id} onChange={e=>{setId(e.target.value);changed();}}>
 <option value="">Select a Buy-Box</option>{list?.buy_boxes.map(b=><option key={b.id} value={b.id}>{b.name}</option>)}</select></label>
 <fieldset disabled={busy}><legend>Fit</legend>{Object.entries(fitLabels).map(([f,label])=><label key={f}><input type="checkbox" checked={fit.includes(f)}
 onChange={()=>{setFit(fit.includes(f)?fit.filter(v=>v!==f):[...fit,f]);changed();}}/>{label}</label>)}</fieldset>
 <fieldset disabled={busy}><legend>Columns</legend>{allowed.map(c=><label key={c}><input type="checkbox" checked={columns.includes(c)}
 onChange={()=>{setColumns(columns.includes(c)?columns.filter(v=>v!==c):[...columns,c]);changed();}}/>{c}</label>)}</fieldset>
 {validation&&<p role="alert">{validation}</p>}<ErrorPanel error={error}/><button disabled={busy}>Export CSV</button>
 </form>{redacted&&<p role="status">Redacted for your tier: {redacted}</p>}</>;
}
