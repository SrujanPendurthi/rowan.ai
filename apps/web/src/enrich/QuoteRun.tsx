import { useEffect, useRef, useState, type ReactNode } from 'react';
import { Link } from 'react-router';
import { CompanyNamesSchema, QuoteSchema, EnrichmentRunSchema, type Quote, type EnrichmentRun } from '../../../bff/src/core/schemas.ts';
import { api, ApiError, isIdempotencyOutcomeUnknown, shouldKeepIdempotencyKey } from '../api/client.ts';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';
import type { Candidate } from './candidates.ts';

type RunBody = {buy_box_id: string | undefined; candidates: Candidate[]};
type PendingRun = {key: string; outcomeUnknown: boolean};
function isWorkspaceBusy(error: unknown): boolean {
  return error instanceof ApiError && error.status === 409 && error.code === 'enrichment_busy';
}

function RunCompanyLinks({ids}: {ids: string[]}) {
  const [names, setNames] = useState<Record<string, string>>({});
  const [error, setError] = useState<unknown>();
  useEffect(() => {
    const controller = new AbortController();
    const batches = [];
    for (let start = 0; start < ids.length; start += 500) {
      batches.push(api('/v1/companies/names', CompanyNamesSchema, {
        method: 'POST', body: {ids: ids.slice(start, start + 500)}, signal: controller.signal,
      }));
    }
    void Promise.all(batches).then(results => {
      if (!controller.signal.aborted) {
        setNames(Object.fromEntries(results.flatMap(({names}) => Object.entries(names))));
      }
    }).catch(err => {
      if (!controller.signal.aborted) setError(err);
    });
    return () => controller.abort();
  }, [ids]);
  return <>
    <ErrorPanel error={error}/>
    <ul>{ids.map(id => <li key={id}><Link to={'/companies/' + id}>{names[id] || 'View company'}</Link></li>)}</ul>
  </>;
}

type Props = {
  buyBoxId: string | undefined;
  getCandidates: () => {candidates: Candidate[]; errors?: string[]};
  quoteDisabled?: boolean;
  children: (controls: {busy: boolean; resetQuote: () => void}) => ReactNode;
};

export function QuoteRun({buyBoxId, getCandidates, quoteDisabled, children}: Props) {
  const [quoted, setQuoted] = useState<{quote: Quote; body: RunBody; request: string}>();
  const [result, setResult] = useState<EnrichmentRun>();
  const [errors, setErrors] = useState<string[]>([]);
  const [error, setError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const inFlight = useRef(false);
  const [pendingRuns, setPendingRuns] = useState(() => new Map<string, PendingRun>());
  const quote = quoted?.quote;
  const pending = quoted && pendingRuns.get(quoted.request);
  const blockedByShortfall = quote !== undefined && quote.shortfall > 0 && !pending?.outcomeUnknown;

  function resetQuote() {
    setQuoted(undefined);
    setResult(undefined);
    setError(undefined);
  }

  async function getQuote() {
    if (inFlight.current || quoteDisabled || pending?.outcomeUnknown) return;
    const {candidates, errors = []} = getCandidates();
    setErrors(errors);
    if (errors.length || !candidates.length) return;

    inFlight.current = true;
    setBusy(true);
    setResult(undefined);
    setError(undefined);
    try {
      const quote = await api('/v1/enrichment/quote', QuoteSchema, {method: 'POST', body: {candidates}});
      const body = {buy_box_id: buyBoxId, candidates};
      setQuoted({quote, body, request: JSON.stringify(body)});
    } catch (err) {
      setError(err);
    } finally {
      inFlight.current = false;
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
      // The core rolls back a busy claim. The key can be retried, and any
      // uncertainty about an earlier attempt with that key still applies.
      if (isWorkspaceBusy(err) || shouldKeepIdempotencyKey(err)) {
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

  return <>
    {children({busy, resetQuote})}
    <button disabled={busy || quoteDisabled || pending?.outcomeUnknown} onClick={() => void getQuote()}>Get quote</button>
    {errors.map((message, i) => <p role="alert" key={i}>{message}</p>)}
    {isWorkspaceBusy(error)
      ? <p role="alert">Another run is in progress. Try again in a few seconds.</p>
      : <ErrorPanel error={error}/>}
    {pending?.outcomeUnknown && <p role="status">The run may still be in progress. Retrying will not charge you twice.</p>}
    {quote && <section>
      <h2>Quote</h2>
      <p>Candidates: {quote.candidate_count}</p>
      <p>Already enriched: {quote.already_enriched}</p>
      <p>Billable: {quote.billable}</p>
      <p>Up to {quote.credits_required} credits</p>
      <p>Available: {quote.credits_available}</p>
      <p>Shortfall: {quote.shortfall}</p>
      {quote.shortfall > 0 && <p>Not enough credits — {quote.shortfall} short</p>}
      <button disabled={busy || blockedByShortfall} onClick={() => void run()}>{pending ? 'Retry' : 'Run enrichment'}</button>
    </section>}
    {result && <section>
      <h2>Run result</h2>
      <p>Status: {result.status}</p>
      {result.status === 'partial' && <p>Some lookups did not finish; unused credits were refunded.</p>}
      {(['hits','zero_hits','failed','cached','unprocessed'] as const)
        .map(k => <p key={k}>{k.replaceAll('_', ' ')}: {result[k]}</p>)}
      <p>Credits charged: {result.credits_committed}</p>
      <p>Credits returned: {result.credits_refunded}</p>
      <p>A company found in more than one source is charged once.</p>
      {result.companies.length > 0 && <RunCompanyLinks key={result.run_id} ids={result.companies}/>}
    </section>}
  </>;
}
