import {useRef,useState} from 'react';
import {useNavigate} from 'react-router';
import {z} from 'zod';
import {api,shouldKeepIdempotencyKey} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
export function SplitDialog({companyId,sourceRecordIds,onClose}:{companyId:string;sourceRecordIds:string[];onClose:()=>void}){
 const [reason,setReason]=useState('');const [busy,setBusy]=useState(false);const [error,setError]=useState<unknown>();
 const submission = useRef<{request: string; key: string} | null>(null);const navigate=useNavigate();
 return <div role="dialog" aria-modal="true" aria-labelledby="split-title"><h2 id="split-title">Split source records</h2>
 <form onSubmit={async e=>{e.preventDefault();if(busy||!sourceRecordIds.length||!reason.trim()||reason.trim().length>500)return;
 const path = '/v1/companies/' + companyId + '/split';
 const body = {source_record_ids: sourceRecordIds, reason: reason.trim()};
 const request = JSON.stringify([path, body]);
 if (submission.current?.request !== request) submission.current = {request, key: crypto.randomUUID()};
 setBusy(true);
 try {
  const result = await api(path, z.object({new_canonical_id: z.uuid()}), {
   method: 'POST', body, idempotencyKey: submission.current.key,
  });
  submission.current = null;
  window.dispatchEvent(new Event('rowan:review'));
  onClose();
  navigate('/companies/' + result.new_canonical_id, {
   state: {notice: 'Split complete. The original company keeps the unselected records.'},
  });
 } catch (err) {
  if (!shouldKeepIdempotencyKey(err)) submission.current = null;
  setError(err);
 } finally {
  setBusy(false);
 }}}>
 <label>Reason<input autoFocus required maxLength={500} disabled={busy} value={reason} onChange={e=>{setReason(e.target.value);submission.current=null;}}/></label>
 <ErrorPanel error={error}/><button disabled={busy||!sourceRecordIds.length||!reason.trim()}>Confirm split</button>
 <button type="button" disabled={busy} onClick={onClose}>Cancel</button></form></div>;
}
