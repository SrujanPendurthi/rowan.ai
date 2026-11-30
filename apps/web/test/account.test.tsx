import { afterEach, expect, test } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { BrowserRouter } from 'react-router';
import { App } from '../src/App.tsx';
import { apiError, fakeApi, json, renderApp } from './fakeApi.ts';

const signedOut = () => apiError(401, 'unauthorized', 'authentication required');
const token = 'a'.repeat(42) + 'Y';
const password = 'a different strong password';

afterEach(() => window.history.replaceState(null, '', '/'));

test('login hides account links when mail is off', async () => {
  const calls = fakeApi({ 'GET /api/me': signedOut, 'GET /api/auth/mail': () => json({ available: false }) });
  renderApp('/login');
  await waitFor(() => expect(calls.some(call => call.url.endsWith('/auth/mail'))).toBe(true));
  expect(screen.queryByRole('link', { name: 'Forgot password?' })).not.toBeInTheDocument();
  expect(screen.queryByRole('link', { name: 'Verify email' })).not.toBeInTheDocument();
});

test.each([
  ['Forgot password?', 'Send reset link', 'forgot'],
  ['Verify email', 'Send verification link', 'request-verification'],
] as const)('login link %s requests mail and shows a generic confirmation', async (link, button, endpoint) => {
  const calls = fakeApi({
    'GET /api/me': signedOut,
    'GET /api/auth/mail': () => json({ available: true }),
    ['POST /api/auth/' + endpoint]: () => json({ ok: true }, 202),
  });
  renderApp('/login');
  fireEvent.click(await screen.findByRole('link', { name: link }));
  fireEvent.change(screen.getByLabelText('Email'), { target: { value: 'founder@example.com' } });
  fireEvent.click(screen.getByRole('button', { name: button }));
  expect(await screen.findByRole('status')).toHaveTextContent('If an account matches that email');
  const request = calls.find(call => call.method === 'POST')!;
  expect(new URL(request.url).pathname).toBe('/api/auth/' + endpoint);
  expect(request.referrerPolicy).toBe('no-referrer');
  expect(await request.json()).toEqual({ email: 'founder@example.com' });
});

test.each([
  ['reset', 'Reset password', 'Your password was reset.', { token, password }],
  ['verify', 'Verify email', 'Your email is verified.', { token }],
] as const)('%s removes the fragment before submitting the token in the body', async (endpoint, button, message, body) => {
  const calls = fakeApi({
    'GET /api/me': signedOut,
    ['POST /api/auth/' + endpoint]: () => json({ ok: true }),
  });
  const entries = window.history.length;
  window.history.replaceState(null, '', `/${endpoint}#token=${token}`);
  render(<BrowserRouter><App/></BrowserRouter>);
  expect(window.location.pathname).toBe('/' + endpoint);
  expect(window.location.hash).toBe('');
  expect(window.history.length).toBe(entries);
  expect(calls.every(call => call.method === 'GET')).toBe(true);
  if (endpoint === 'reset') {
    fireEvent.change(screen.getByLabelText('New password'), { target: { value: password } });
  }
  fireEvent.click(screen.getByRole('button', { name: button }));
  expect(await screen.findByRole('status')).toHaveTextContent(message);
  expect(calls.every(call => !call.url.includes(token))).toBe(true);
  const request = calls.find(call => call.method === 'POST')!;
  expect(new URL(request.url).pathname).toBe('/api/auth/' + endpoint);
  expect(request.referrerPolicy).toBe('no-referrer');
  expect(await request.json()).toEqual(body);
});

test('reset without a fragment does not submit a token from the query string', () => {
  const calls = fakeApi({ 'GET /api/me': signedOut });
  window.history.replaceState(null, '', '/reset?token=query-value');
  render(<BrowserRouter><App/></BrowserRouter>);
  expect(screen.getByText('This page needs a link from your password reset email.')).toBeVisible();
  expect(screen.queryByRole('button', { name: 'Reset password' })).not.toBeInTheDocument();
  expect(calls.every(call => call.method === 'GET')).toBe(true);
});
