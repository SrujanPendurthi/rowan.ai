import {useEffect,useRef,useState} from 'react';
import {Link} from 'react-router';
import {z} from 'zod';
import {ReviewQueueSchema,type ReviewQueue} from '../../../bff/src/core/schemas.ts';
import {api,shouldKeepIdempotencyKey} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
type ReviewAction = 'merge' | 'reject';
type ReviewCandidate = ReviewQueue['candidates'][number];
type ReviewRecord = ReviewQueue['candidates'][number]['source_record'];

// Match reason codes come from services/core/internal/resolver/score.go.
const matchReasons = new Map([
 ['name_zip_contact', 'The business names and ZIP codes match, along with a website or phone number.'],
 ['name_principal_state', 'The business names, principals, and states match.'],
 ['name_state', 'The business names and states match.'],
 ['dba_legal_state', 'One record’s trade name matches the other’s legal name in the same state.'],
 ['address_suite_mismatch', 'The street address and ZIP code match when suite or unit numbers are ignored.'],
 ['shared_agent_or_pobox', 'The records share a registered agent or PO box in the same state.'],
 ['hard_id_conflict', 'The records have different values for the same type of official identifier.'],
 ['seed', 'This record started the company profile.'],
]);

function describeMatchReason(code: string) {
 if (code.startsWith('hard_id:') && code.length > 'hard_id:'.length) return 'The records share an official identifier.';
 return matchReasons.get(code) ?? code;
}

const suffixes = new Map([
 ['llc', 'LLC'], ['inc', 'INC'], ['incorporated', 'INC'], ['corp', 'CORP'], ['corporation', 'CORP'],
 ['co', 'CO'], ['company', 'CO'], ['lp', 'LP'], ['llp', 'LLP'], ['pa', 'PA'], ['pllc', 'PLLC'],
 ['pc', 'PC'], ['plc', 'PLC'], ['ltd', 'LTD'], ['limited', 'LTD'], ['lllp', 'LLLP'],
]);

function normalizeName(value: string) {
 if (value.trim() === '[REDACTED]') return;
 const name = value.trim().toLowerCase()
  .replace(/\b(?:[a-z]\.\s*)+[a-z]\.?$/u, suffix => suffix.replace(/[.\s]/g, ''))
  .replace(/\p{P}/gu, '').trim().replace(/\s+/g, ' ');
 if (!name) return;
 const suffixStart = name.lastIndexOf(' ') + 1;
 const suffix = suffixes.get(name.slice(suffixStart));
 return {base: suffix ? name.slice(0, suffixStart).trimEnd() : name, suffix};
}

function nameWarnings(candidate: ReviewCandidate) {
 const incomingName = candidate.source_record.name;
 const incoming = normalizeName(incomingName);
 if (!incoming) return [];
 const warnings = new Set<string>();
 for (const record of candidate.target_records) {
  const target = normalizeName(record.name);
  if (!target) continue;
  const comparison = `${incomingName} vs ${record.name}.`;
  if (incoming.base !== target.base) warnings.add(`Different legal names: ${comparison}`);
  else if (incoming.suffix !== target.suffix) warnings.add(`Different entity types: ${comparison}`);
 }
 return [...warnings];
}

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

function ReviewCard({candidate, busy, onResolve}: {
 candidate: ReviewCandidate;
 busy: boolean;
 onResolve: (id: string, action: ReviewAction) => Promise<void>;
}) {
 const [confirmed, setConfirmed] = useState(false);
 const warnings = nameWarnings(candidate);
 const needsConfirmation = warnings.length > 0;
 return <section className="review-card">
  <div className="review-comparison">
   <div role="group" aria-label="Incoming record">
    <h2>Incoming record</h2>
    <RecordDetails record={candidate.source_record}/>
   </div>
   <div role="group" aria-label="Canonical company records">
    <h2><Link to={'/companies/'+candidate.canonical_company_id}>Canonical company records</Link></h2>
    {candidate.target_records.length === 0 && <p>No active source records.</p>}
    {candidate.target_records.map(record => <RecordDetails key={record.id} record={record}/>)}
   </div>
  </div>
  <p>Match score <strong>{candidate.score.toFixed(2)}</strong></p>
  {candidate.match_reasons.map(code => <p key={code}>{describeMatchReason(code)}</p>)}
  {needsConfirmation && <>
   <p role="alert">{warnings.join(' ')} Same owner or address can mean two separate businesses.</p>
   <label><input type="checkbox" checked={confirmed} disabled={busy}
    onChange={event => setConfirmed(event.target.checked)}/> These are the same business</label>
  </>}
  <button disabled={busy || (needsConfirmation && !confirmed)} onClick={() => void onResolve(candidate.id, 'merge')}>Merge</button>
  <button disabled={busy} onClick={() => void onResolve(candidate.id, 'reject')}>Keep separate</button>
 </section>;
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
 {queue?.candidates.map(candidate =>
  <ReviewCard key={candidate.id} candidate={candidate} busy={busy !== null} onResolve={resolve}/>)}</>;
}
