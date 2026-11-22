import {useRef,useState} from 'react';
import {useNavigate} from 'react-router';
import {z} from 'zod';
import {api,ApiError} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
export function SplitDialog({companyId,sourceRecordIds,onClose}:{companyId:string;sourceRecordIds:string[];onClose:()=>void}){
 const [reason,setReason]=useState('');const [busy,setBusy]=useState(false);const [error,setError]=useState<unknown>();
 const key=useRef<string|null>(null);const navigate=useNavigate();
 return <div role="dialog" aria-modal="true" aria-labelledby="split-title"><h2 id="split-title">Split source records</h2>
 <form onSubmit={async e=>{e.preventDefault();if(busy||!sourceRecordIds.length||!reason.trim()||reason.trim().length>500)return;
 setBusy(true);key.current??=crypto.randomUUID();try{
  const result=await api('/v1/companies/'+companyId+'/split',z.object({new_canonical_id:z.uuid()}),
   {method:'POST',body:{source_record_ids:sourceRecordIds,reason:reason.trim()},idempotencyKey:key.current});
  key.current=null;onClose();navigate('/companies/'+result.new_canonical_id,{state:{notice:'Split complete. The original company keeps the unselected records.'}});
 }catch(err){if(!(err instanceof ApiError&&err.code==='network_error'))key.current=null;setError(err);}finally{setBusy(false);}}}>
 <label>Reason<input autoFocus required maxLength={500} disabled={busy} value={reason} onChange={e=>{setReason(e.target.value);key.current=null;}}/></label>
 <ErrorPanel error={error}/><button disabled={busy||!sourceRecordIds.length||!reason.trim()}>Confirm split</button>
 <button type="button" disabled={busy} onClick={onClose}>Cancel</button></form></div>;
}
