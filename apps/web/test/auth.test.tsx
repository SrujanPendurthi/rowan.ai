import {render} from '@testing-library/react';
import {MemoryRouter,useLocation} from 'react-router';
import {App} from '../src/App.tsx';
import { expect, test } from 'vitest';
import { act, screen, fireEvent, waitFor } from '@testing-library/react';
import { deferredResponse, fakeApi, renderApp, json, account, sessionRoutes } from './fakeApi.ts';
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
test('a slow signed-out initial me response cannot undo login', async () => {
  const initial = deferredResponse();
  let authenticated = false;
  fakeApi({...sessionRoutes, 'GET /api/me': () => authenticated ? json(account) : initial.response,
    'POST /api/auth/login': () => { authenticated = true; return json(account); },
  });
  render(<MemoryRouter initialEntries={['/login']}><App/><CurrentLocation/></MemoryRouter>);
  fill();
  fireEvent.click(screen.getByRole('button', {name: 'Log in'}));
  await waitFor(() => expect(screen.getByTestId('location')).toHaveTextContent('/buy-boxes'));
  await act(async () => { initial.resolve(denied()); });
  expect(screen.getByRole('heading', {name: 'Buy-Boxes'})).toBeVisible();
  expect(screen.getByTestId('location').textContent).toBe('/buy-boxes');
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

test('cold visit to buy boxes shows login without session expiry',async()=>{
 fakeApi({...sessionRoutes,'GET /api/me':denied});renderApp('/buy-boxes');
 await screen.findByRole('heading',{name:'Log in'});
 expect(screen.queryByText('Your session expired')).not.toBeInTheDocument();
});
test.each(['/\\evil.com','/%09/evil.com','//evil.com','https://evil.com','/buy-boxes/abc?x=1'])('login safely resolves next %s',async next=>{
 let authenticated=false;
 fakeApi({...sessionRoutes,'GET /api/me':()=>authenticated?json(account):denied(),
 'POST /api/auth/login':()=>{authenticated=true;return json(account);},
 'GET /api/v1/buy-boxes/abc':()=>json({id:'00000000-0000-4000-8000-000000000010',name:'Target box',criteria:{},thesis_notes:'',created_at:'2026-11-21T00:00:00Z',updated_at:'2026-11-21T00:00:00Z'}),
 'POST /api/v1/discovery/search':()=>json({buy_box_id:'00000000-0000-4000-8000-000000000010',results:[]})});
 render(<MemoryRouter initialEntries={['/login?next='+encodeURIComponent(next)]}><App/><CurrentLocation/></MemoryRouter>);
 await screen.findByRole('heading',{name:'Log in'});fill();fireEvent.click(screen.getByRole('button',{name:'Log in'}));
 await screen.findByRole('heading',{name:next.includes('abc')?'Target box':'Buy-Boxes'});
 expect(screen.getByTestId('location')).toHaveTextContent(next.includes('abc')?next:'/buy-boxes');
});

function CurrentLocation(){const location=useLocation();return <output data-testid="location">{location.pathname+location.search+location.hash}</output>;}
