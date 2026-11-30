import { useEffect, useState } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router';
import { login, mailAvailable } from '../api/bff.ts';
import { useAuth } from './AuthContext.tsx';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';
export function LoginPage() {
  const [email,setEmail]=useState('');const [password,setPassword]=useState('');
  const [error,setError]=useState<unknown>();const [busy,setBusy]=useState(false);
  const [refreshSuperseded, setRefreshSuperseded] = useState(false);
  const [mailEnabled, setMailEnabled] = useState(false);
  const {refresh}=useAuth();const navigate=useNavigate();const [params]=useSearchParams();
  useEffect(() => {
    const controller = new AbortController();
    void mailAvailable(controller.signal).then(setMailEnabled).catch(() => {});
    return () => controller.abort();
  }, []);
  return <main><h1>Log in</h1>{params.has('expired') && <p role="status">Your session expired</p>}
    <form onSubmit={async e=>{
      e.preventDefault();
      if (busy) return;
      setBusy(true);
      setError(undefined);
      setRefreshSuperseded(false);
      try {
        await login(email,password);
        if (!(await refresh())) {
          setRefreshSuperseded(true);
          return;
        }
        const next=params.get('next');let target='/buy-boxes';
        try {
          const u=new URL(next??'/buy-boxes',window.location.origin);
          // Encoded controls can become a different path when the router decodes them.
          if(u.origin===window.location.origin&&!/%(?:0[0-9a-f]|1[0-9a-f]|7f)/i.test(u.pathname)) target=u.pathname+u.search+u.hash;
        } catch { /* Invalid URLs use the default destination. */ }
        navigate(target);
      } catch (err) {
        setError(err);
      } finally {
        setBusy(false);
      }
    }}>
      <label>Email<input type="email" required value={email} onChange={e=>setEmail(e.target.value)}/></label>
      <label>Password<input type="password" required minLength={12} value={password} onChange={e=>setPassword(e.target.value)}/></label>
      <ErrorPanel error={error}/>
      {refreshSuperseded && <p role="alert">Your session expired. Try logging in again.</p>}
      <button disabled={busy}>Log in</button>
    </form><Link to="/signup">Sign up</Link>
    {mailEnabled && <p><Link to="/forgot">Forgot password?</Link>{' · '}<Link to="/verify">Verify email</Link></p>}
  </main>;
}
