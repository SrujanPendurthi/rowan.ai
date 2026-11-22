import { useEffect, useState } from 'react';
import { Link, Outlet } from 'react-router';
import { CreditsSchema } from '../../../bff/src/core/schemas.ts';
import { api } from '../api/client.ts';
import { useAuth } from '../auth/AuthContext.tsx';
import { ErrorPanel } from './ErrorPanel.tsx';
export function Layout() {
  const {me,signOut}=useAuth();const [total,setTotal]=useState<number>();const [error,setError]=useState<unknown>();
  useEffect(()=>{
    const refresh=()=>{void api('/v1/credits',CreditsSchema).then(c=>setTotal(c.total)).catch(setError);};
    refresh();window.addEventListener('rowan:credits',refresh);
    return ()=>window.removeEventListener('rowan:credits',refresh);
  },[]);
  return <><header><strong>Rowan</strong><span>{me?.workspace.name}</span><span>Credits: {total ?? '…'}</span>
    <button onClick={()=>void signOut().catch(setError)}>Sign out</button>
    <nav><Link to="/buy-boxes">Buy-Boxes</Link><Link to="/review">Review</Link><Link to="/exports">Exports</Link><Link to="/settings/keys">API keys</Link></nav>
  </header><main><ErrorPanel error={error}/><Outlet/></main></>;
}
