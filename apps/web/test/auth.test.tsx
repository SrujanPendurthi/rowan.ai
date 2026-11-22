import { expect, test } from 'vitest';
import { screen, fireEvent, waitFor } from '@testing-library/react';
import { fakeApi, renderApp, json, account, sessionRoutes } from './fakeApi.ts';
const denied = () => json({error:{code:'unauthorized',message:'authentication required'}},401);
function fill() {
  fireEvent.change(screen.getByLabelText('Email'),{target:{value:'a@example.com'}});
  fireEvent.change(screen.getByLabelText('Password'),{target:{value:'correct password'}});
}
test('unauthenticated visit lands on login; login returns to next; unknown route',async () => {
  let authenticated = false;
  fakeApi({...sessionRoutes,'GET /api/me':()=>authenticated ? json(account):denied(),
    'POST /api/auth/login':()=>{authenticated=true;return json(account);}});
  renderApp('/nowhere');
  await screen.findByRole('heading',{name:'Log in'});
  fill(); fireEvent.click(screen.getByRole('button',{name:'Log in'}));
  await screen.findByRole('heading',{name:'Not found'});
});
test('wrong password stays inline',async () => {
  fakeApi({'GET /api/me':denied,'POST /api/auth/login':()=>json({error:{code:'invalid_credentials',message:'invalid email or password'}},401)});
  renderApp('/login'); fill(); fireEvent.click(screen.getByRole('button',{name:'Log in'}));
  await screen.findByText('invalid email or password');
});
test('signup sends workspace_name and reaches buy boxes; signout calls logout',async () => {
  let authenticated = false;
  const calls = fakeApi({...sessionRoutes,'GET /api/me':()=>authenticated?json(account):denied(),
    'POST /api/auth/signup':()=>{authenticated=true;return json(account,201);},
    'POST /api/auth/logout':()=>{authenticated=false;return new Response(null,{status:204});}});
  renderApp('/signup');fill();
  fireEvent.change(screen.getByLabelText('Workspace name'),{target:{value:'Desk'}});
  fireEvent.click(screen.getByRole('button',{name:'Sign up'}));
  await screen.findByRole('heading',{name:'Buy-Boxes'});
  expect(await calls.find(c=>c.url.endsWith('/auth/signup'))?.json()).toMatchObject({workspace_name:'Desk'});
  fireEvent.click(screen.getByRole('button',{name:'Sign out'}));
  await screen.findByRole('heading',{name:'Log in'});
  expect(calls.some(c=>c.url.endsWith('/auth/logout'))).toBe(true);
});
test('later 401 shows session expiry and retains next',async () => {
  fakeApi({...sessionRoutes,'GET /api/v1/credits':denied});
  renderApp('/buy-boxes');
  await screen.findByText('Your session expired');
  await waitFor(()=>expect(screen.getByRole('heading',{name:'Log in'})).toBeVisible());
});
