import { useEffect, useState } from 'react';
import { Link, Outlet } from 'react-router';
import { CreditsSchema, ReviewQueueSchema } from '../../../bff/src/core/schemas.ts';
import { api } from '../api/client.ts';
import { useAuth } from '../auth/AuthContext.tsx';
import { ErrorPanel } from './ErrorPanel.tsx';
export function Layout() {
  const {me,signOut}=useAuth();const [total,setTotal]=useState<number>();const [creditsError,setCreditsError]=useState<unknown>();const [reviewError,setReviewError]=useState<unknown>();const [signOutError,setSignOutError]=useState<unknown>();
  useEffect(()=>{
    const refresh=()=>{void api('/v1/credits',CreditsSchema).then(c=>{setTotal(c.total);setCreditsError(undefined);}).catch(setCreditsError);};
    refresh();window.addEventListener('rowan:credits',refresh);
    return ()=>window.removeEventListener('rowan:credits',refresh);
  },[]);
  const [pending,setPending]=useState<number>();
  useEffect(()=>{
    const refresh=()=>{void api('/v1/review-queue',ReviewQueueSchema).then(q=>{setPending(q.candidates.length);setReviewError(undefined);}).catch(setReviewError);};
    refresh();window.addEventListener('rowan:review',refresh);
    return ()=>window.removeEventListener('rowan:review',refresh);
  },[]);
  return <><header><strong>Rowan</strong><span>{me?.workspace.name}</span><span>Credits: {total ?? '…'}</span><ErrorPanel error={creditsError}/>
    <button onClick={()=>void signOut().catch(setSignOutError)}>Sign out</button>
    <nav><Link to="/buy-boxes">Buy-Boxes</Link><Link to="/review">Review{pending!==undefined ? " ("+pending+")" : ""}</Link><Link to="/exports">Exports</Link><Link to="/settings/keys">API keys</Link></nav><ErrorPanel error={reviewError}/>
  </header><main><ErrorPanel error={signOutError}/><Outlet/></main></>;
}
