import { useEffect, useRef, useState } from 'react';
import { useSearchParams } from 'react-router';
import type { z } from 'zod';
import { BillingOverviewSchema, BillingSessionSchema, CreditsSchema } from '../../../bff/src/core/schemas.ts';
import { api, ApiError, shouldKeepIdempotencyKey } from '../api/client.ts';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';

const tierNames = { solo: 'Solo', deal_team: 'Deal Team', fund: 'Fund' };
const pollInterval = 3000;
const pollAttempts = 8;

export function safeBillingRedirect(raw: string, portal: boolean): string {
  const url = new URL(raw);
  const expected = portal ? 'https://billing.stripe.com' : 'https://checkout.stripe.com';
  const fake: string | undefined = import.meta.env.DEV ? import.meta.env.VITE_ROWAN_STRIPE_API_BASE_URL : undefined;
  const local = Boolean(fake && ['127.0.0.1', 'localhost', '[::1]'].includes(url.hostname) &&
    (url.protocol === 'http:' || url.protocol === 'https:') && url.origin === new URL(fake).origin);
  if (url.username || url.password || raw.includes('\\') ||
    ((url.protocol !== 'https:' || url.origin !== expected) && !local)) {
    throw new ApiError(502, 'billing_redirect_invalid', 'Stripe returned an invalid redirect URL.');
  }
  return url.href;
}

function dateLabel(value: string | null) {
  return value ? new Date(value).toLocaleDateString(undefined, { timeZone: 'UTC' }) : '—';
}

export function BillingPage() {
  const [params] = useSearchParams();
  const result = params.get('checkout');
  const session = result === 'success' ? (params.get('session_id') ?? '') : '';
  const [overview, setOverview] = useState<z.infer<typeof BillingOverviewSchema>>();
  const [balances, setBalances] = useState<z.infer<typeof CreditsSchema>>();
  const [error, setError] = useState<unknown>();
  const [balanceError, setBalanceError] = useState<unknown>();
  const [actionError, setActionError] = useState<unknown>();
  const [busy, setBusy] = useState(false);
  const [pollDone, setPollDone] = useState(false);
  const keys = useRef(new Map<string, string>());
  const redirect = useRef<AbortController | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    setPollDone(false);
    const load = async (attempt: number) => {
      try {
        const query = session ? '?' + new URLSearchParams({ session_id: session }) : '';
        const billing = await api('/v1/billing' + query, BillingOverviewSchema,
          { signal: controller.signal, referrerPolicy: 'no-referrer' });
        setOverview(billing);
        setError(undefined);
        if (billing.checkout_confirmed) window.dispatchEvent(new Event('rowan:credits'));
        if (!session || !billing.enabled || billing.checkout_confirmed) return;
      } catch (err) {
        if (controller.signal.aborted) return;
        setError(err);
      }
      if (session && attempt < pollAttempts) timer = setTimeout(() => void load(attempt + 1), pollInterval);
      else setPollDone(true);
    };
    void load(1);
    return () => { controller.abort(); clearTimeout(timer); };
  }, [session]);

  useEffect(() => {
    let request: AbortController;
    const load = () => {
      request?.abort();
      request = new AbortController();
      const { signal } = request;
      void api('/v1/credits', CreditsSchema, { signal }).then(credits => {
        setBalances(credits);
        setBalanceError(undefined);
      }).catch(err => { if (!signal.aborted) setBalanceError(err); });
    };
    load();
    window.addEventListener('rowan:credits', load);
    return () => { request.abort(); window.removeEventListener('rowan:credits', load); };
  }, []);

  useEffect(() => () => redirect.current?.abort(), []);

  async function start(priceID?: string) {
    if (redirect.current) return;
    const controller = new AbortController();
    redirect.current = controller;
    setBusy(true);
    setActionError(undefined);
    const action = priceID ?? 'portal';
    try {
      const key = keys.current.get(action) ?? crypto.randomUUID();
      keys.current.set(action, key);
      const response = await api(priceID ? '/v1/billing/checkout' : '/v1/billing/portal', BillingSessionSchema, {
        method: 'POST',
        body: priceID ? { price_id: priceID } : {},
        idempotencyKey: key,
        signal: controller.signal,
        referrerPolicy: 'no-referrer',
      });
      window.location.assign(safeBillingRedirect(response.url, !priceID));
      keys.current.delete(action);
    } catch (err) {
      if (controller.signal.aborted) return;
      if (!shouldKeepIdempotencyKey(err)) keys.current.delete(action);
      setActionError(err);
      setBusy(false);
      redirect.current = null;
    }
  }

  return <>
    <h1>Billing</h1>
    <ErrorPanel error={error}/>
    <ErrorPanel error={balanceError}/>
    <ErrorPanel error={actionError}/>
    {balances && <section>
      <h2>Credits</h2>
      <dl>
        <dt>Total available</dt><dd>{balances.total}</dd>
        <dt>Included</dt><dd>{balances.available.included}</dd>
        <dt>Rollover</dt><dd>{balances.available.rollover}</dd>
        <dt>Top-up</dt><dd>{balances.available.topup}</dd>
      </dl>
    </section>}
    {overview && <section>
      <h2>Plan</h2>
      <dl>
        <dt>Tier</dt><dd>{tierNames[overview.tier]}</dd>
        <dt>Base tier</dt><dd>{tierNames[overview.base_tier]}</dd>
        <dt>Subscription status</dt><dd>{overview.status?.replaceAll('_', ' ') ?? 'No subscription'}</dd>
        <dt>Renewal</dt><dd>{dateLabel(overview.renewal_at)}</dd>
        <dt>Paid through</dt><dd>{dateLabel(overview.paid_through)}</dd>
      </dl>
      {!overview.enabled && <p>Billing is unavailable.</p>}
      {result === 'canceled' && <p role="status">Checkout canceled.</p>}
      {result === 'success' && session && <p role="status">{overview.checkout_confirmed
        ? 'Payment confirmed.'
        : (!overview.enabled || pollDone ? 'Payment is still processing. Refresh this page to check again.' : 'Payment is processing.')}</p>}
      {overview.enabled && <>
        {overview.has_customer && <button disabled={busy} onClick={() => void start()}>Manage billing</button>}
        <h2>Offers</h2>
        <p>Prices are shown at checkout.</p>
        {overview.subscription_live && <p>Manage your current subscription in the billing portal.</p>}
        <ul>{overview.offers.map(offer => <li key={offer.price_id}>
          {offer.tier ? `${tierNames[offer.tier]} · ${offer.credits} credits per period` : `${offer.credits} top-up credits`}
          {' '}<button disabled={busy || (Boolean(offer.tier) && overview.subscription_live)}
            onClick={() => void start(offer.price_id)}>
            {offer.tier ? `Subscribe to ${tierNames[offer.tier]}` : `Buy ${offer.credits} credits`}
          </button>
        </li>)}</ul>
      </>}
    </section>}
  </>;
}
