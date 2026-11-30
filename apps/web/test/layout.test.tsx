import { act, screen, waitFor } from '@testing-library/react';
import { expect, test } from 'vitest';
import { apiError, deferredResponse, fakeApi, json, renderApp, sessionRoutes } from './fakeApi.ts';

const initialError = () => apiError(502, 'core_unavailable', 'Old header error');
const refreshError = () => apiError(502, 'core_unavailable', 'New header error');
const credits = () => json({available: {rollover: 0, included: 10, topup: 0}, total: 10, month_to_date: {spent: 0, cap: 100}});
const queue = () => json({candidates: []});

const resources = [
  ['credits', 'credits', 'credits', credits, 'Credits: 10'],
  ['review queue', 'review', 'review-queue', queue, 'Review (0)'],
] as const;

test('fake fetch rejects when a pending request is aborted', async () => {
  const late = deferredResponse();
  const calls = fakeApi({'GET /api/v1/credits': () => late.response});
  const controller = new AbortController();
  const request = fetch('/api/v1/credits', {signal: controller.signal});
  const rejection = expect(request).rejects.toMatchObject({name: 'AbortError'});
  controller.abort();
  late.resolve(credits());
  await rejection;
  expect(calls[0]!.signal.aborted).toBe(true);
});

test.each(resources)('%s ignores an aborted request before a newer error', async (_name, event, endpoint, success, value) => {
  const olderSuccess = deferredResponse();
  const responses = [olderSuccess.response, refreshError()];
  const calls = fakeApi({...sessionRoutes, ['GET /api/v1/' + endpoint]: () => responses.shift()!});
  renderApp('/buy-boxes');
  const requests = () => calls.filter(c => c.url.endsWith('/' + endpoint));
  await waitFor(() => expect(requests()).toHaveLength(1));

  act(() => { window.dispatchEvent(new Event('rowan:' + event)); });
  await screen.findByText('New header error');
  expect(requests()[0]!.signal.aborted).toBe(true);
  await act(async () => { olderSuccess.resolve(success()); });
  expect(screen.queryByText(value)).not.toBeInTheDocument();
  expect(screen.getByText('New header error')).toBeVisible();
});

test.each(resources)('%s ignores an aborted request before a newer success', async (_name, event, endpoint, success, value) => {
  const olderError = deferredResponse();
  const responses = [olderError.response, success()];
  const calls = fakeApi({...sessionRoutes, ['GET /api/v1/' + endpoint]: () => responses.shift()!});
  renderApp('/buy-boxes');
  const requests = () => calls.filter(c => c.url.endsWith('/' + endpoint));
  await waitFor(() => expect(requests()).toHaveLength(1));

  act(() => { window.dispatchEvent(new Event('rowan:' + event)); });
  await screen.findByText(value);
  expect(requests()[0]!.signal.aborted).toBe(true);
  await act(async () => { olderError.resolve(initialError()); });
  expect(screen.getByText(value)).toBeVisible();
  expect(screen.queryByText(/header error/)).not.toBeInTheDocument();
});

test('an obsolete header 401 cannot expire the current session', async () => {
  const old = deferredResponse();
  const responses = [old.response, credits()];
  const calls = fakeApi({...sessionRoutes, 'GET /api/v1/credits': () => responses.shift()!}, {ignoreAbort: true});
  renderApp('/buy-boxes');
  const requests = () => calls.filter(c => c.url.endsWith('/credits'));
  await waitFor(() => expect(requests()).toHaveLength(1));
  act(() => { window.dispatchEvent(new Event('rowan:credits')); });
  await screen.findByText('Credits: 10');
  expect(requests()[0]!.signal.aborted).toBe(true);
  await act(async () => { old.resolve(apiError(401, 'unauthorized', 'Authentication required')); });
  expect(screen.getByText('Credits: 10')).toBeVisible();
});
