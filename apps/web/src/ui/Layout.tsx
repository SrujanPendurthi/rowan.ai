import { useEffect, useState } from 'react';
import { Link, Outlet } from 'react-router';
import { CreditsSchema, ReviewQueueSchema } from '../../../bff/src/core/schemas.ts';
import { api } from '../api/client.ts';
import { useAuth } from '../auth/AuthContext.tsx';
import { ErrorPanel } from './ErrorPanel.tsx';
export function Layout() {
  const {me,signOut}=useAuth();const [total,setTotal]=useState<number>();const [creditsError,setCreditsError]=useState<unknown>();const [reviewError,setReviewError]=useState<unknown>();const [signOutError,setSignOutError]=useState<unknown>();
  useEffect(()=>{
    let request:AbortController|undefined;
    const refresh=()=>{
      request?.abort();
      request=new AbortController();
      const {signal}=request;
      void api('/v1/credits',CreditsSchema,{signal}).then(c=>{
        if(!signal.aborted){setTotal(c.total);setCreditsError(undefined);}
      }).catch(error=>{if(!signal.aborted)setCreditsError(error);});
    };
    refresh();window.addEventListener('rowan:credits',refresh);
    return ()=>{request?.abort();window.removeEventListener('rowan:credits',refresh);};
  },[]);
  const [pending,setPending]=useState<number>();
  useEffect(()=>{
    let request:AbortController|undefined;
    const refresh=()=>{
      request?.abort();
      request=new AbortController();
      const {signal}=request;
      void api('/v1/review-queue',ReviewQueueSchema,{signal}).then(q=>{
        if(!signal.aborted){setPending(q.candidates.length);setReviewError(undefined);}
      }).catch(error=>{if(!signal.aborted)setReviewError(error);});
    };
    refresh();window.addEventListener('rowan:review',refresh);
    return ()=>{request?.abort();window.removeEventListener('rowan:review',refresh);};
  },[]);
  return <><header><strong>Rowan</strong><span>{me?.workspace.name}</span><Link to="/settings/billing">Credits: {total ?? '…'}</Link><ErrorPanel error={creditsError}/>
    <button onClick={()=>void signOut().catch(setSignOutError)}>Sign out</button>
    <nav><Link to="/buy-boxes">Buy-Boxes</Link><Link to="/review">Review{pending!==undefined ? " ("+pending+")" : ""}</Link><Link to="/exports">Exports</Link><Link to="/settings/keys">API keys</Link></nav><ErrorPanel error={reviewError}/>
  </header><main><ErrorPanel error={signOutError}/><Outlet/></main></>;
}
