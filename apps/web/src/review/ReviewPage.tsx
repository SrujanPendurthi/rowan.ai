import {useEffect,useRef,useState} from 'react';
import {Link} from 'react-router';
import {z} from 'zod';
import {ReviewQueueSchema,type ReviewQueue} from '../../../bff/src/core/schemas.ts';
import {api,shouldKeepIdempotencyKey} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
type ReviewAction = 'merge' | 'reject';
type ReviewRecord = ReviewQueue['candidates'][number]['source_record'];

function RecordDetails({record}: {record: ReviewRecord}) {
 const fields = [
  ['Name', record.name], ['Address', record.address], ['City', record.city],
  ['State', record.state], ['Principal', record.principal],
  ['Source', record.source_system], ['Source ID', record.external_ref],
 ];
 return <dl className="review-record">{fields.map(([label, value]) => <div key={label}>
  <dt>{label}</dt><dd>{value || '—'}</dd>
 </div>)}</dl>;
}

export function ReviewPage(){
 const [queue,setQueue]=useState<ReviewQueue>();const [error,setError]=useState<unknown>();const [busy,setBusy]=useState<string|null>(null);
 const submissions = useRef(new Map<string, Partial<Record<ReviewAction, string>>>());
 useEffect(()=>{void api('/v1/review-queue',ReviewQueueSchema).then(setQueue).catch(setError);},[]);
 async function resolve(id:string,action:ReviewAction){
  if(busy)return;setBusy(id);setError(undefined);
  const keys = submissions.current.get(id) ?? {};
  const key = keys[action] ??= crypto.randomUUID();
  submissions.current.set(id, keys);
  try{
   await api('/v1/review-queue/'+id+'/resolve',z.object({candidate_id:z.uuid(),status:z.enum(['merged','rejected'])}),
    {method:'POST',body:{action},idempotencyKey:key});
   submissions.current.delete(id);
   setQueue(q=>q?{candidates:q.candidates.filter(c=>c.id!==id)}:q);
   window.dispatchEvent(new Event('rowan:review'));
  } catch (err) {
   if (!shouldKeepIdempotencyKey(err)) {
    delete keys[action];
    if (!keys.merge && !keys.reject) submissions.current.delete(id);
   }
   setError(err);
  } finally {
   setBusy(null);
  }
 }
 return <><h1>Possible Match / Needs Review</h1><ErrorPanel error={error}/>{queue?.candidates.length===0&&<p>Nothing to review.</p>}
 {queue?.candidates.map(c=><section key={c.id} className="review-card">
  <div className="review-comparison">
   <div role="group" aria-label="Incoming record">
    <h2>Incoming record</h2>
    <RecordDetails record={c.source_record}/>
   </div>
   <div role="group" aria-label="Canonical company records">
    <h2><Link to={'/companies/'+c.canonical_company_id}>Canonical company records</Link></h2>
    {c.target_records.length === 0 && <p>No active source records.</p>}
    {c.target_records.map(record => <RecordDetails key={record.id} record={record}/>)}
   </div>
  </div>
  <p>Match score <strong>{c.score.toFixed(2)}</strong></p>
  <p>{c.match_reasons.join(', ')}</p>
  <button disabled={busy!==null} onClick={()=>void resolve(c.id,'merge')}>Merge</button>
  <button disabled={busy!==null} onClick={()=>void resolve(c.id,'reject')}>Keep separate</button>
 </section>)}</>;
}
