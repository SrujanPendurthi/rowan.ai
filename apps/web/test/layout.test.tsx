import { act, screen } from '@testing-library/react';
import { expect, test } from 'vitest';
import { apiError, deferredResponse, fakeApi, json, renderApp, sessionRoutes } from './fakeApi.ts';

const initialError = () => apiError(502, 'core_unavailable', 'Old header error');
const refreshError = () => apiError(502, 'core_unavailable', 'New header error');
const credits = () => json({available: {rollover: 0, included: 10, topup: 0}, total: 10, month_to_date: {spent: 0, cap: 100}});
const queue = () => json({candidates: []});

const resources = [
  ['credits', 'credits', credits, 'Credits: 10', 'Credits: …'],
  ['review queue', 'review', queue, 'Review (0)', 'Review'],
] as const;

test.each(resources)('%s ignores an older success after a newer error', async (_name, event, success, value, placeholder) => {
  const olderSuccess = deferredResponse();
  const responses = [olderSuccess.response, refreshError()];
  const endpoint = event === 'credits' ? 'credits' : 'review-queue';
  fakeApi({...sessionRoutes, ['GET /api/v1/' + endpoint]: () => responses.shift()!});
  renderApp('/buy-boxes');
  await screen.findByText(placeholder);

  act(() => { window.dispatchEvent(new Event('rowan:' + event)); });
  await screen.findByText('New header error');
  await act(async () => { olderSuccess.resolve(success()); });
  expect(screen.queryByText(value)).not.toBeInTheDocument();
  expect(screen.getByText('New header error')).toBeVisible();
});

test.each(resources)('%s ignores an older error after a newer success', async (_name, event, success, value, placeholder) => {
  const olderError = deferredResponse();
  const responses = [olderError.response, success()];
  const endpoint = event === 'credits' ? 'credits' : 'review-queue';
  fakeApi({...sessionRoutes, ['GET /api/v1/' + endpoint]: () => responses.shift()!});
  renderApp('/buy-boxes');
  await screen.findByText(placeholder);

  act(() => { window.dispatchEvent(new Event('rowan:' + event)); });
  await screen.findByText(value);
  await act(async () => { olderError.resolve(initialError()); });
  expect(screen.getByText(value)).toBeVisible();
  expect(screen.queryByText(/header error/)).not.toBeInTheDocument();
});

test('an obsolete header 401 cannot expire the current session', async () => {
  const old = deferredResponse();
  const responses = [old.response, credits()];
  fakeApi({...sessionRoutes, 'GET /api/v1/credits': () => responses.shift()!});
  renderApp('/buy-boxes');
  await screen.findByText('Credits: …');
  act(() => { window.dispatchEvent(new Event('rowan:credits')); });
  await screen.findByText('Credits: 10');
  await act(async () => { old.resolve(apiError(401, 'unauthorized', 'Authentication required')); });
  expect(screen.getByText('Credits: 10')).toBeVisible();
});
