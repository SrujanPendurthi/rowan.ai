import {render} from '@testing-library/react';
import {MemoryRouter,Route,Routes,useLocation} from 'react-router';
import {App} from '../src/App.tsx';
import {apiRaw} from '../src/api/client.ts';
import {AuthProvider,RequireAuth,useAuth} from '../src/auth/AuthContext.tsx';
import {LoginPage} from '../src/auth/LoginPage.tsx';
import {SignupPage} from '../src/auth/SignupPage.tsx';
import {Layout} from '../src/ui/Layout.tsx';
import { expect, test } from 'vitest';
import { act, screen, fireEvent, waitFor, within } from '@testing-library/react';
import { apiError, deferredResponse, fakeApi, renderApp, json, account, sessionRoutes } from './fakeApi.ts';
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

function AuthControls() {
  const {expired, loading, me, refresh, signOut} = useAuth();
  return <>
    <output data-testid="auth-status">{loading ? 'Loading' : me?.user.email ?? (expired ? 'Expired' : 'Signed out')}</output>
    {loading && <button onClick={() => void signOut()}>Sign out</button>}
    <button onClick={() => void refresh().catch(() => {})}>Refresh session</button>
    <button onClick={() => void apiRaw('/session-probe').catch(() => {})}>Check session</button>
  </>;
}

function renderAuth(path: string) {
  return render(<MemoryRouter initialEntries={[path]}><AuthProvider>
    <AuthControls/><CurrentLocation/>
    <Routes>
      <Route path="/login" element={<LoginPage/>}/>
      <Route path="/signup" element={<SignupPage/>}/>
      <Route path="/buy-boxes" element={<RequireAuth><Layout/></RequireAuth>}/>
    </Routes>
  </AuthProvider></MemoryRouter>);
}

const staleAccount = {...account, user: {...account.user, email: 'stale@example.com'}};

test('successful logout invalidates an in-flight refresh', async () => {
  const late = deferredResponse();
  const probe = deferredResponse();
  let meCalls = 0;
  const calls = fakeApi({...sessionRoutes, 'GET /api/me': () => ++meCalls === 1 ? json(account) : late.response,
    'GET /api/session-probe': () => probe.response,
    'POST /api/auth/logout': () => new Response(null, {status: 204}),
  });
  renderAuth('/buy-boxes');
  await screen.findByRole('button', {name: 'Sign out'});
  fireEvent.click(screen.getByRole('button', {name: 'Refresh session'}));
  fireEvent.click(screen.getByRole('button', {name: 'Check session'}));
  await waitFor(() => expect(meCalls).toBe(2));
  fireEvent.click(screen.getByRole('button', {name: 'Sign out'}));
  await screen.findByRole('heading', {name: 'Log in'});
  expect(calls.filter(c => c.url.endsWith('/auth/logout'))).toHaveLength(1);
  await act(async () => {
    late.resolve(json(staleAccount));
    probe.resolve(denied());
  });
  expect(screen.getByTestId('auth-status')).toHaveTextContent('Signed out');
});

test('signing out during initial loading discards the initial session', async () => {
  const initial = deferredResponse();
  const calls = fakeApi({
    'GET /api/me': () => initial.response,
    'POST /api/auth/logout': () => new Response(null, {status: 204}),
  });
  renderAuth('/buy-boxes');
  expect(screen.getByText('Loading…')).toBeVisible();
  expect(calls.some(c => c.url.endsWith('/me'))).toBe(true);
  fireEvent.click(screen.getByRole('button', {name: 'Sign out'}));
  await screen.findByRole('heading', {name: 'Log in'});
  await act(async () => { initial.resolve(json(staleAccount)); });
  expect(screen.getByTestId('auth-status')).toHaveTextContent('Signed out');
  expect(screen.getByTestId('location').textContent).toBe('/login');
});

test.each([
  ['server error', () => apiError(502, 'core_unavailable', 'Logout unavailable'), 'Logout unavailable'],
  ['network error', () => { throw new TypeError('offline'); }, 'Network error. Please retry.'],
] as const)('logout failing with a %s keeps the session usable', async (_failure, failLogout, message) => {
  const late = deferredResponse();
  const logout = Promise.withResolvers<void>();
  let meCalls = 0;
  fakeApi({...sessionRoutes, 'GET /api/me': () => ++meCalls === 2 ? late.response : json(account),
    'POST /api/auth/logout': () => logout.promise.then(failLogout),
  });
  renderAuth('/buy-boxes');
  await screen.findByRole('button', {name: 'Sign out'});
  fireEvent.click(screen.getByRole('button', {name: 'Refresh session'}));
  await waitFor(() => expect(meCalls).toBe(2));
  fireEvent.click(screen.getByRole('button', {name: 'Sign out'}));
  await act(async () => { late.resolve(json(staleAccount)); });
  expect(screen.getByTestId('auth-status')).toHaveTextContent(account.user.email);
  await act(async () => { logout.resolve(); });
  expect(await screen.findByRole('alert')).toHaveTextContent(message);
  expect(screen.getByTestId('location')).toHaveTextContent('/buy-boxes');
  expect(screen.getByRole('button', {name: 'Sign out'})).toBeEnabled();
});

test('logout failing with a 401 expires the session and discards the in-flight refresh', async () => {
  const late = deferredResponse();
  let meCalls = 0;
  fakeApi({...sessionRoutes, 'GET /api/me': () => ++meCalls === 1 ? json(account) : late.response,
    'POST /api/auth/logout': denied,
  });
  renderAuth('/buy-boxes');
  await screen.findByRole('button', {name: 'Sign out'});
  fireEvent.click(screen.getByRole('button', {name: 'Refresh session'}));
  expect(meCalls).toBe(2);
  fireEvent.click(screen.getByRole('button', {name: 'Sign out'}));
  expect(await screen.findByText('Your session expired')).toBeVisible();
  await act(async () => { late.resolve(json(staleAccount)); });
  expect(screen.getByTestId('auth-status')).toHaveTextContent('Expired');
  expect(screen.getByTestId('location').textContent).toBe('/login?next=%2Fbuy-boxes&expired=1');
});

test('a 401 clears initial loading and invalidates the in-flight refresh', async () => {
  const initial = deferredResponse();
  const calls = fakeApi({'GET /api/me': () => initial.response, 'GET /api/session-probe': denied});
  renderAuth('/buy-boxes');
  await screen.findByText('Loading…');
  await waitFor(() => expect(calls.filter(c => c.url.endsWith('/me'))).toHaveLength(1));
  fireEvent.click(screen.getByRole('button', {name: 'Check session'}));
  await screen.findByText('Your session expired');
  expect(screen.getByTestId('auth-status')).toHaveTextContent('Expired');
  await act(async () => { initial.resolve(json(staleAccount)); });
  expect(screen.getByTestId('auth-status')).toHaveTextContent('Expired');
});

const authForms = [['/login', 'Log in', 200], ['/signup', 'Sign up', 201]] as const;

function submitAuthForm(path: string, label: string) {
  fill();
  if (path === '/signup') fireEvent.change(screen.getByLabelText('Workspace name'), {target: {value: 'Desk'}});
  fireEvent.click(screen.getByRole('button', {name: label}));
}

test.each(authForms)(
  '%s ignores a pre-session 401 that arrives during its refresh',
  async (path, label, status) => {
    const authentication = deferredResponse();
    const refresh = deferredResponse();
    const probe = deferredResponse();
    let meCalls = 0;
    fakeApi({...sessionRoutes, 'GET /api/me': () => ++meCalls === 1 ? denied() : refresh.response,
      ['POST /api/auth' + path]: () => authentication.response,
      'GET /api/session-probe': () => probe.response,
    });
    renderApp(path);
    submitAuthForm(path, label);
    const earlierRequest = apiRaw('/session-probe').catch(error => error);
    await act(async () => { authentication.resolve(json(account, status)); });
    expect(meCalls).toBe(2);
    await act(async () => {
      probe.resolve(denied());
      expect(await earlierRequest).toMatchObject({status: 401});
    });
    await act(async () => { refresh.resolve(json(account)); });
    expect(await screen.findByRole('heading', {name: 'Buy-Boxes'})).toBeVisible();
    fireEvent.click(screen.getByRole('link', {name: 'Exports'}));
    expect(await screen.findByRole('heading', {name: 'Export center'})).toBeVisible();
    expect(screen.getByRole('button', {name: 'Sign out'})).toBeVisible();
  },
);

test.each(authForms)(
  '%s shows recovery instructions when a current-session 401 supersedes its refresh',
  async (path, label, status) => {
    const late = deferredResponse();
    let meCalls = 0;
    fakeApi({...sessionRoutes, 'GET /api/me': () => ++meCalls === 1 ? denied() : late.response,
      ['POST /api/auth' + path]: () => json(account, status),
      'GET /api/session-probe': denied,
    });
    renderApp(path);
    submitAuthForm(path, label);
    await waitFor(() => expect(meCalls).toBe(2));
    await act(async () => {
      await expect(apiRaw('/session-probe')).rejects.toMatchObject({status: 401});
      late.resolve(json(staleAccount));
    });
    expect(screen.getByRole('heading', {name: label})).toBeVisible();
    expect(screen.getByRole('button', {name: label})).toBeEnabled();
    const alert = screen.getByRole('alert');
    expect(alert).toBeVisible();
    if (path === '/login') expect(alert).toHaveTextContent(/try logging in again/i);
    else {
      expect(alert).toHaveTextContent(/account was created/i);
      expect(within(alert).getByRole('link', {name: 'Log in'})).toHaveAttribute('href', '/login');
    }
  },
);
