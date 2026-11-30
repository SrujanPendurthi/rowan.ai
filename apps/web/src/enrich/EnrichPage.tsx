import {useRef,useState} from 'react';
import {Link,useParams} from 'react-router';
import {QuoteSchema,EnrichmentRunSchema,type Quote,type EnrichmentRun} from '../../../bff/src/core/schemas.ts';
import {api,shouldKeepIdempotencyKey} from '../api/client.ts';
import {ErrorPanel} from '../ui/ErrorPanel.tsx';
import {parseCandidates} from './candidates.ts';
export function EnrichPage(){
 const {id} = useParams();
 return <EnrichForm key={id} id={id}/>;
}
function EnrichForm({id}: {id: string | undefined}) {
 const [text, setText] = useState('');
 const [quoted, setQuoted] = useState<{quote: Quote; candidates: ReturnType<typeof parseCandidates>['candidates']}>();
 const quote = quoted?.quote;
 const [result,setResult]=useState<EnrichmentRun>();const [errors,setErrors]=useState<string[]>([]);
 const [error,setError]=useState<unknown>();const [busy,setBusy]=useState(false);const inFlight=useRef(false);
 const key=useRef<string|null>(null);const [retry,setRetry]=useState(false);
 async function getQuote(){
  const parsed=parseCandidates(text);setErrors(parsed.errors);if(parsed.errors.length||!parsed.candidates.length)return;
  setBusy(true);
  setError(undefined);
  try {
   const {candidates} = parsed;
   const quote = await api('/v1/enrichment/quote', QuoteSchema, {method: 'POST', body: {candidates}});
   setQuoted({quote, candidates});
  } catch (err) {
   setError(err);
  } finally {
   setBusy(false);
  }
 }
 async function run() {
  if (inFlight.current || !quoted || (!retry && quoted.quote.shortfall > 0)) return;
  inFlight.current = true;
  setBusy(true);
  setError(undefined);
  key.current ??= crypto.randomUUID();
  try {
   const value = await api('/v1/enrichment/run', EnrichmentRunSchema, {
    method: 'POST', body: {buy_box_id: id, candidates: quoted.candidates}, idempotencyKey: key.current,
   });
   setResult(value);
   setQuoted(undefined);
   key.current = null;
   setRetry(false);
   window.dispatchEvent(new Event('rowan:credits'));
   window.dispatchEvent(new Event('rowan:review'));
  } catch (err) {
   setError(err);
   const keepKey = shouldKeepIdempotencyKey(err);
   setRetry(keepKey);
   if (keepKey) window.dispatchEvent(new Event('rowan:credits'));
   else key.current = null;
  } finally {
   inFlight.current = false;
   setBusy(false);
  }
 }
 return <><h1>Add candidates</h1><label>Candidates CSV<textarea disabled={busy} value={text} onChange={e=>{
  setText(e.target.value);setQuoted(undefined);setResult(undefined);setError(undefined);setRetry(false);key.current=null;
 }}/></label><p>Required columns: legal_name, state. Optional: ref, uei, cage, filing:fl, fein, license:fl.</p>
 <button disabled={busy||retry} onClick={()=>void getQuote()}>Get quote</button>{errors.map((e,i)=><p role="alert" key={i}>{e}</p>)}
 <ErrorPanel error={error}/>
 {retry&&<p role="status">The run may still be in progress. Retrying will not charge you twice.</p>}
 {quote&&<section><h2>Quote</h2><p>Candidates: {quote.candidate_count}</p><p>Already enriched: {quote.already_enriched}</p>
 <p>Billable: {quote.billable}</p><p>Credits required: {quote.credits_required}</p><p>Available: {quote.credits_available}</p><p>Shortfall: {quote.shortfall}</p>
 {quote.shortfall>0&&<p>Not enough credits — {quote.shortfall} short</p>}
 <button disabled={busy||(!retry&&quote.shortfall>0)} onClick={()=>void run()}>{retry?'Retry':'Run enrichment'}</button></section>}
 {result&&<section><h2>Run result</h2><p>Status: {result.status}</p>
 {result.status==='partial'&&<p>Some lookups did not finish; unused credits were refunded.</p>}
 {(['hits','zero_hits','failed','cached','unprocessed','credits_committed','credits_refunded'] as const).map(k=><p key={k}>{k.replaceAll('_',' ')}: {result[k]}</p>)}
 {result.companies.map(c=><p key={c}><Link to={'/companies/'+c}>{c}</Link></p>)}</section>}
 <Link to={'/buy-boxes/'+id}>Back to lead list</Link></>;
}
