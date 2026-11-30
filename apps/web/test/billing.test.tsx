import { act, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { expect, test, vi } from 'vitest';
import { safeBillingRedirect } from '../src/settings/BillingPage.tsx';
import { apiError, deferredResponse, fakeApi, json, renderApp, sessionRoutes } from './fakeApi.ts';

const overview = {
  enabled: true, tier: 'deal_team', base_tier: 'solo', status: 'active', renewal_at: '2026-12-30T12:00:00Z',
  paid_through: '2026-12-30T12:00:00Z', has_customer: true, subscription_live: true, checkout_confirmed: false,
  offers: [{ price_id: 'price_team', credits: 2500, tier: 'deal_team', display_name: 'Added field' }, { price_id: 'price_pack', credits: 125 }],
};

test('header credits opens read-only billing when billing is off', async () => {
  fakeApi({ ...sessionRoutes, 'GET /api/v1/billing': () => json({ ...overview, enabled: false }) });
  renderApp('/buy-boxes');
  await userEvent.click(await screen.findByRole('link', { name: 'Credits: 100' }));
  expect(await screen.findByRole('heading', { name: 'Billing' })).toBeVisible();
  expect(await screen.findByText('Billing is unavailable.')).toBeVisible();
  expect(screen.getByText('Total available')).toBeVisible();
  expect(screen.getByText('Deal Team')).toBeVisible();
  expect(screen.queryByRole('button', { name: /manage billing|subscribe|buy .* credits/i })).toBeNull();
});

test('billing actions use configured offers and retain a key through a provider error', async () => {
  const calls = fakeApi({
    ...sessionRoutes,
    'GET /api/v1/billing': () => json(overview),
    'POST /api/v1/billing/checkout': () => apiError(502, 'billing_provider_unavailable', 'Stripe request failed. Please retry.'),
    'POST /api/v1/billing/portal': () => json({ url: 'bad URL text' }),
  });
  renderApp('/settings/billing?checkout=canceled');
  expect(await screen.findByText('Checkout canceled.')).toBeVisible();
  expect(screen.getByText('Prices are shown at checkout.')).toBeVisible();
  expect(screen.getByRole('button', { name: 'Subscribe to Deal Team' })).toBeDisabled();
  const buy = screen.getByRole('button', { name: 'Buy 125 credits' });
  const user = userEvent.setup();
  await user.click(buy);
  expect(await screen.findByRole('alert')).toHaveTextContent('Stripe request failed.');
  await user.click(buy);
  await waitFor(() => expect(buy).toBeEnabled());
  const purchases = calls.filter(req => req.url.endsWith('/billing/checkout'));
  expect(purchases).toHaveLength(2);
  expect(purchases[0]!.headers.get('Idempotency-Key')).toBeTruthy();
  expect(purchases[1]!.headers.get('Idempotency-Key')).toBe(purchases[0]!.headers.get('Idempotency-Key'));
  expect(await purchases[0]!.json()).toEqual({ price_id: 'price_pack' });

  await user.click(screen.getByRole('button', { name: 'Manage billing' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Stripe returned an invalid redirect URL.');
  const portal = calls.find(req => req.url.endsWith('/billing/portal'))!;
  expect(portal.headers.get('Idempotency-Key')).toBeTruthy();
  expect(await portal.json()).toEqual({});
  await user.click(screen.getByRole('button', { name: 'Manage billing' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Stripe returned an invalid redirect URL.');
  const nextPortal = calls.filter(req => req.url.endsWith('/billing/portal'))[1]!;
  expect(nextPortal.headers.get('Idempotency-Key')).not.toBe(portal.headers.get('Idempotency-Key'));
});

test('successful return polls for its session and refreshes credits when confirmed', async () => {
  let confirmed = false;
  const calls = fakeApi({
    ...sessionRoutes,
    'GET /api/v1/billing': () => json({ ...overview, checkout_confirmed: confirmed }),
    'GET /api/v1/credits': () => json({
      available: { rollover: 0, included: 0, topup: confirmed ? 125 : 0 },
      total: confirmed ? 125 : 0, month_to_date: { spent: 0, cap: 100 },
    }),
  });
  vi.useFakeTimers();
  try {
    await act(async () => { renderApp('/settings/billing?checkout=success&session_id=cs_test_fake'); });
    expect(screen.getByText('Payment is processing.')).toBeVisible();
    confirmed = true;
    await act(async () => { await vi.advanceTimersByTimeAsync(3000); });
    expect(screen.getByText('Payment confirmed.')).toBeVisible();
    expect(screen.getByRole('link', { name: 'Credits: 125' })).toBeVisible();
    await act(async () => { await vi.advanceTimersByTimeAsync(6000); });
    const billing = calls.filter(req => new URL(req.url).pathname === '/api/v1/billing');
    expect(billing).toHaveLength(2);
    expect(billing.every(req => new URL(req.url).search === '?session_id=cs_test_fake')).toBe(true);
  } finally {
    vi.useRealTimers();
  }
});

test('checkout return stops after eight attempts', async () => {
  const calls = fakeApi({ ...sessionRoutes, 'GET /api/v1/billing': () => json(overview) });
  vi.useFakeTimers();
  try {
    await act(async () => { renderApp('/settings/billing?checkout=success&session_id=cs_test_fake'); });
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(screen.getByText('Payment is still processing. Refresh this page to check again.')).toBeVisible();
    expect(calls.filter(req => new URL(req.url).pathname === '/api/v1/billing')).toHaveLength(8);
  } finally {
    vi.useRealTimers();
  }
});

test('billing redirects allow only the applicable HTTPS Stripe host and configured fake origin', () => {
  expect(safeBillingRedirect('https://checkout.stripe.com/c/pay/fake', false)).toBe('https://checkout.stripe.com/c/pay/fake');
  expect(safeBillingRedirect('https://billing.stripe.com/p/session', true)).toBe('https://billing.stripe.com/p/session');
  for (const unsafe of [
    'https://billing.stripe.com/p/session',
    'http://checkout.stripe.com/c/pay/fake',
    'https://checkout.stripe.com.evil.example',
    'https://checkout-stripe.com',
    'https://checkout.stripe.com\\@evil.example',
    'bad URL text',
    'https://checkout.stripe.com:8443',
    'https://user@checkout.stripe.com',
    'https://checkout.stripe.com@evil.example',
    'blob:https://checkout.stripe.com/fake',
    'javascript:alert(1)',
    '//checkout.stripe.com',
  ]) expect(() => safeBillingRedirect(unsafe, false)).toThrow('Stripe returned an invalid redirect URL.');
  vi.stubEnv('VITE_ROWAN_STRIPE_API_BASE_URL', 'http://127.0.0.1:8089');
  try {
    expect(safeBillingRedirect('http://127.0.0.1:8089/fake', false)).toBe('http://127.0.0.1:8089/fake');
    expect(() => safeBillingRedirect('http://127.0.0.1:8088/fake', false)).toThrow();
  } finally {
    vi.unstubAllEnvs();
  }
});

test('checkout hands off to Stripe and unlocks after restore or cancellation', async () => {
  const url = 'https://checkout.stripe.com/c/pay/fake';
  const navigate = vi.fn()
    .mockReturnValueOnce({ committed: new Promise<never>(() => {}), finished: new Promise<never>(() => {}) })
    .mockImplementationOnce(() => ({ committed: Promise.reject(new DOMException('Canceled', 'AbortError')), finished: Promise.resolve() }));
  vi.stubGlobal('navigation', { navigate });
  const calls = fakeApi({
    ...sessionRoutes,
    'GET /api/v1/billing': () => json(overview),
    'POST /api/v1/billing/checkout': () => json({ url }),
  });
  renderApp('/settings/billing');
  const buy = await screen.findByRole('button', { name: 'Buy 125 credits' });
  const user = userEvent.setup();
  await user.click(buy);
  await waitFor(() => expect(navigate).toHaveBeenCalledWith(url));
  expect(buy).toBeDisabled();
  act(() => { window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true })); });
  expect(buy).toBeEnabled();
  await user.click(buy);
  await waitFor(() => expect(navigate).toHaveBeenCalledTimes(2));
  expect(buy).toBeEnabled();
  const purchases = calls.filter(req => req.url.endsWith('/billing/checkout'));
  expect(purchases[1]!.headers.get('Idempotency-Key')).not.toBe(purchases[0]!.headers.get('Idempotency-Key'));
});

test('unmount aborts a checkout request and ignores its late response', async () => {
  const pending = deferredResponse();
  const navigate = vi.fn();
  vi.stubGlobal('navigation', { navigate });
  const calls = fakeApi({
    ...sessionRoutes,
    'GET /api/v1/billing': () => json(overview),
    'POST /api/v1/billing/checkout': () => pending.response,
  }, { ignoreAbort: true });
  const app = renderApp('/settings/billing');
  await userEvent.click(await screen.findByRole('button', { name: 'Buy 125 credits' }));
  const request = calls.find(req => req.url.endsWith('/billing/checkout'))!;
  expect(request.signal.aborted).toBe(false);
  app.unmount();
  expect(request.signal.aborted).toBe(true);
  await act(async () => { pending.resolve(json({ url: 'https://checkout.stripe.com/c/pay/fake' })); });
  expect(navigate).not.toHaveBeenCalled();
});

test('invalid checkout session ID stops polling after the 400', async () => {
  const calls = fakeApi({
    ...sessionRoutes,
    'GET /api/v1/billing': () => apiError(400, 'invalid_request', 'invalid checkout session ID'),
  });
  vi.useFakeTimers();
  try {
    await act(async () => { renderApp('/settings/billing?checkout=success&session_id=bad'); });
    expect(screen.getByRole('alert')).toHaveTextContent('invalid checkout session ID');
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(calls.filter(req => new URL(req.url).pathname === '/api/v1/billing')).toHaveLength(1);
  } finally {
    vi.useRealTimers();
  }
});
