import { useState } from 'react';
import { Link, useNavigate } from 'react-router';
import { signup } from '../api/bff.ts';
import { useAuth } from './AuthContext.tsx';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';
export function SignupPage() {
  const [email,setEmail]=useState('');const [password,setPassword]=useState('');const [name,setName]=useState('');
  const [error,setError]=useState<unknown>();const [busy,setBusy]=useState(false);
  const [refreshSuperseded, setRefreshSuperseded] = useState(false);
  const {refresh}=useAuth();const navigate=useNavigate();
  return <main><h1>Sign up</h1><form onSubmit={async e=>{e.preventDefault();if(busy)return;setBusy(true);
    setError(undefined);
    setRefreshSuperseded(false);
    try{
      await signup(email,password,name);
      if (!(await refresh())) {
        setRefreshSuperseded(true);
        return;
      }
      navigate('/buy-boxes');
    }catch(err){setError(err);}finally{setBusy(false);}}}>
    <label>Email<input type="email" required value={email} onChange={e=>setEmail(e.target.value)}/></label>
    <label>Password<input type="password" required minLength={12} value={password} onChange={e=>setPassword(e.target.value)}/></label>
    <label>Workspace name<input required maxLength={100} value={name} onChange={e=>setName(e.target.value)}/></label>
    <ErrorPanel error={error}/><button disabled={busy}>Sign up</button>
  </form>{refreshSuperseded
    ? <p role="alert">Your account was created. <Link to="/login">Log in</Link> to continue.</p>
    : <Link to="/login">Log in</Link>}</main>;
}
