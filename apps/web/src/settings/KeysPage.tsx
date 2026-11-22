import {useEffect,useState} from 'react';
import {z} from 'zod';
import {ApiKeyListSchema,CreatedKeySchema, type ApiKeySchema} from '../api/bff.ts';
import {api,ApiError} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
const formSchema=z.object({label:z.string().trim().min(1).max(100),monthly_spend_cap:z.number().int().min(0).max(1000000),rate_per_minute:z.number().int().min(1).max(600)});
export function KeysPage(){
 const [keys,setKeys]=useState<z.infer<typeof ApiKeySchema>[]>([]);const [label,setLabel]=useState('');const [cap,setCap]=useState('0');
 const [rate,setRate]=useState('120');const [token,setToken]=useState<string>();const [error,setError]=useState<unknown>();
 const [validation,setValidation]=useState('');const [busy,setBusy]=useState(false);
 useEffect(()=>{void api('/keys',ApiKeyListSchema).then(r=>setKeys(r.keys)).catch(setError);},[]);
 async function revoke(id:string){
  if(busy||!window.confirm('Revoke this API key?'))return;setBusy(true);setError(undefined);
  try{await api('/keys/'+id,z.undefined(),{method:'DELETE'});
   setKeys(rows=>rows.map(k=>k.id===id?{...k,revoked_at:new Date().toISOString()}:k));
  }catch(err){setError(err);}finally{setBusy(false);}
 }
 return <><h1>Agent API keys</h1><ErrorPanel error={error}/>
 <table><thead><tr><th>Label</th><th>Monthly cap</th><th>Rate/min</th><th>Created</th><th>Status</th><th>Action</th></tr></thead>
 <tbody>{keys.map(k=><tr key={k.id}><td>{k.label}</td><td>{k.monthly_spend_cap}</td><td>{k.rate_per_minute}</td><td>{k.created_at}</td>
 <td>{k.revoked_at?'Revoked':'Active'}</td><td>{!k.revoked_at&&<button disabled={busy} onClick={()=>void revoke(k.id)}>Revoke</button>}</td></tr>)}</tbody></table>
 <form onSubmit={async e=>{e.preventDefault();if(busy)return;
 const parsed=formSchema.safeParse({label,monthly_spend_cap:Number(cap),rate_per_minute:Number(rate)});
 if(!parsed.success||!cap.trim()||!rate.trim()){setValidation('Label, cap (0–1,000,000), and rate (1–600) are required.');return;}
 setValidation('');setError(undefined);setToken(undefined);setBusy(true);
 try{const created=await api('/keys',CreatedKeySchema,{method:'POST',body:parsed.data});setKeys(rows=>[created.key,...rows]);setToken(created.token);setLabel('');}
 catch(err){setError(err);}finally{setBusy(false);}
 }}>
 <label>Label<input required maxLength={100} disabled={busy} value={label} onChange={e=>setLabel(e.target.value)}/></label>
 <label>Monthly spend cap<input type="number" required min={0} max={1000000} step={1} disabled={busy} value={cap} onChange={e=>setCap(e.target.value)}/></label>
 <label>Rate per minute<input type="number" required min={1} max={600} step={1} disabled={busy} value={rate} onChange={e=>setRate(e.target.value)}/></label>
 {validation&&<p role="alert">{validation}</p>}<button disabled={busy}>Create key</button></form>
 {token&&<section><p>This key is shown once. Store it now.</p><label>New API key<input readOnly value={token}/></label>
 <button onClick={async()=>{
   try {
    const copying=navigator.clipboard?.writeText(token);
    if(!copying)throw new Error('Clipboard unavailable');
    await copying;setError(undefined);
   }catch{setError(new ApiError(0,'clipboard_unavailable','Copy failed — select the key and copy it manually.'));}
 }}>Copy</button></section>}</>;
}
