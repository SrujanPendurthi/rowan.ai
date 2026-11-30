import { useLayoutEffect, useState } from 'react';
import { Link } from 'react-router';
import { requestEmailVerification, requestPasswordReset, resetPassword, verifyEmail } from '../api/bff.ts';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';

function EmailLinkForm({ verify = false }: { verify?: boolean }) {
  const [email, setEmail] = useState('');
  const [busy, setBusy] = useState(false);
  const [sent, setSent] = useState(false);
  const [error, setError] = useState<unknown>();

  if (sent) return <p role="status">If an account matches that email, we’ll send you a link.</p>;
  return <form onSubmit={async (event) => {
    event.preventDefault();
    if (busy) return;
    setBusy(true);
    setError(undefined);
    try {
      await (verify ? requestEmailVerification(email) : requestPasswordReset(email));
      setSent(true);
    } catch (err) {
      setError(err);
    } finally {
      setBusy(false);
    }
  }}>
    <label>Email<input type="email" autoComplete="email" required maxLength={254}
      value={email} onChange={event => setEmail(event.target.value)}/></label>
    <ErrorPanel error={error}/>
    <button disabled={busy}>{verify ? 'Send verification link' : 'Send reset link'}</button>
  </form>;
}

function TokenPage({ verify = false }: { verify?: boolean }) {
  const [token, setToken] = useState<string>();
  const [nextPassword, setNextPassword] = useState('');
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState(false);
  const [error, setError] = useState<unknown>();
  useLayoutEffect(() => {
    const { hash, pathname, search } = window.location;
    if (!hash) return;
    window.history.replaceState(window.history.state, '', pathname + search);
    setToken(new URLSearchParams(hash.slice(1)).get('token') ?? undefined);
  }, []);

  const title = verify ? 'Verify email' : 'Reset password';
  return <main><h1>{title}</h1>
    {done ? <p role="status">{verify ? 'Your email is verified.' : 'Your password was reset. Log in with your new password.'}</p>
      : token ? <form onSubmit={async (event) => {
        event.preventDefault();
        if (busy) return;
        setBusy(true);
        setError(undefined);
        try {
          await (verify ? verifyEmail(token) : resetPassword(token, nextPassword));
          setDone(true);
          setToken(undefined);
          setNextPassword('');
        } catch (err) {
          setError(err);
        } finally {
          setBusy(false);
        }
      }}>
        {!verify && <label>New password<input type="password" autoComplete="new-password" required
          minLength={12} maxLength={256} value={nextPassword} onChange={event => setNextPassword(event.target.value)}/></label>}
        <ErrorPanel error={error}/>
        <button disabled={busy}>{title}</button>
      </form> : verify ? <EmailLinkForm verify/> : <p>This page needs a link from your password reset email.</p>}
    <Link to="/login">Log in</Link>
    {verify && token && !done && <p>
      <button type="button" disabled={busy} onClick={() => setToken(undefined)}>Request a new verification link</button>
    </p>}
    {!verify && !done && <p><Link to="/forgot">Request a new reset link</Link></p>}
  </main>;
}

export function ForgotPage() {
  return <main><h1>Forgot password</h1><EmailLinkForm/><Link to="/login">Log in</Link></main>;
}

export function ResetPage() {
  return <TokenPage/>;
}

export function VerifyPage() {
  return <TokenPage verify/>;
}
