import {useEffect,useRef,useState} from 'react';
import {Link} from 'react-router';
import {z} from 'zod';
import {ReviewQueueSchema,type ReviewQueue} from '../../../bff/src/core/schemas.ts';
import {api,shouldKeepIdempotencyKey} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
type ReviewAction = 'merge' | 'reject';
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
 {queue?.candidates.map(c=><section key={c.id}><h2>{c.source_system}</h2><p>{c.external_ref}</p><p>{c.score.toFixed(2)}</p>
 <p>{c.match_reasons.join(', ')}</p><Link to={'/companies/'+c.canonical_company_id}>Canonical company</Link>
 <button disabled={busy!==null} onClick={()=>void resolve(c.id,'merge')}>Merge</button>
 <button disabled={busy!==null} onClick={()=>void resolve(c.id,'reject')}>Keep separate</button></section>)}</>;
}
