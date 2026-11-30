import {useRef,useState} from 'react';
import {Link,useParams} from 'react-router';
import {QuoteSchema,EnrichmentRunSchema,type Quote,type EnrichmentRun} from '../../../bff/src/core/schemas.ts';
import {api,isIdempotencyOutcomeUnknown,shouldKeepIdempotencyKey} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
import {parseCandidates,type Candidate} from './candidates.ts';
type RunBody = {buy_box_id: string | undefined; candidates: Candidate[]};
type PendingRun = {key: string; outcomeUnknown: boolean};
export function EnrichPage(){
 const {id} = useParams();
 return <EnrichForm key={id} id={id}/>;
}
function EnrichForm({id}: {id: string | undefined}) {
 const [text, setText] = useState('');
 const [quoted, setQuoted] = useState<{quote: Quote; body: RunBody; request: string}>();
 const quote = quoted?.quote;
 const [result,setResult]=useState<EnrichmentRun>();const [errors,setErrors]=useState<string[]>([]);
 const [error,setError]=useState<unknown>();const [busy,setBusy]=useState(false);const inFlight=useRef(false);
 const [pendingRuns, setPendingRuns] = useState(() => new Map<string, PendingRun>());
 const pending = quoted && pendingRuns.get(quoted.request);
 const blockedByShortfall = quote !== undefined && quote.shortfall > 0 && !pending?.outcomeUnknown;
 async function getQuote(){
  const parsed=parseCandidates(text);setErrors(parsed.errors);if(parsed.errors.length||!parsed.candidates.length)return;
  setBusy(true);
  setError(undefined);
  try {
   const {candidates} = parsed;
   const quote = await api('/v1/enrichment/quote', QuoteSchema, {method: 'POST', body: {candidates}});
   const body = {buy_box_id: id, candidates};
   setQuoted({quote, body, request: JSON.stringify(body)});
  } catch (err) {
   setError(err);
  } finally {
   setBusy(false);
  }
 }
 async function run() {
  if (inFlight.current || !quoted || blockedByShortfall) return;
  inFlight.current = true;
  setBusy(true);
  setError(undefined);
  const {body, request} = quoted;
  const key = pending?.key ?? crypto.randomUUID();
  let retry: PendingRun | undefined;
  try {
   const value = await api('/v1/enrichment/run', EnrichmentRunSchema, {
    method: 'POST', body, idempotencyKey: key,
   });
   setResult(value);
   setQuoted(undefined);
   window.dispatchEvent(new Event('rowan:credits'));
   window.dispatchEvent(new Event('rowan:review'));
  } catch (err) {
   setError(err);
   const outcomeUnknown = isIdempotencyOutcomeUnknown(err);
   if (shouldKeepIdempotencyKey(err)) {
    retry = {key, outcomeUnknown: outcomeUnknown || (pending?.outcomeUnknown ?? false)};
   }
   if (outcomeUnknown) window.dispatchEvent(new Event('rowan:credits'));
  } finally {
   if (retry || pending) {
    const nextRun = retry;
    setPendingRuns(previous => {
     const next = new Map(previous);
     if (nextRun) next.set(request, nextRun);
     else next.delete(request);
     return next;
    });
   }
   inFlight.current = false;
   setBusy(false);
  }
 }
 return <><h1>Add candidates</h1><label>Candidates CSV<textarea disabled={busy} value={text} onChange={e=>{
  setText(e.target.value);setQuoted(undefined);setResult(undefined);setError(undefined);
 }}/></label><p>Required columns: legal_name, state. Optional: ref, uei, cage, filing:fl, fein, license:fl.</p>
 <button disabled={busy||pending?.outcomeUnknown} onClick={()=>void getQuote()}>Get quote</button>{errors.map((e,i)=><p role="alert" key={i}>{e}</p>)}
 <ErrorPanel error={error}/>
 {pending?.outcomeUnknown&&<p role="status">The run may still be in progress. Retrying will not charge you twice.</p>}
 {quote&&<section><h2>Quote</h2><p>Candidates: {quote.candidate_count}</p><p>Already enriched: {quote.already_enriched}</p>
 <p>Billable: {quote.billable}</p><p>Credits required: {quote.credits_required}</p><p>Available: {quote.credits_available}</p><p>Shortfall: {quote.shortfall}</p>
 {quote.shortfall>0&&<p>Not enough credits — {quote.shortfall} short</p>}
 <button disabled={busy||blockedByShortfall} onClick={()=>void run()}>{pending?'Retry':'Run enrichment'}</button></section>}
 {result&&<section><h2>Run result</h2><p>Status: {result.status}</p>
 {result.status==='partial'&&<p>Some lookups did not finish; unused credits were refunded.</p>}
 {(['hits','zero_hits','failed','cached','unprocessed','credits_committed','credits_refunded'] as const).map(k=><p key={k}>{k.replaceAll('_',' ')}: {result[k]}</p>)}
 {result.companies.map(c=><p key={c}><Link to={'/companies/'+c}>{c}</Link></p>)}</section>}
 <Link to={'/buy-boxes/'+id}>Back to lead list</Link></>;
}
