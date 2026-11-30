import { createContext, useCallback, useContext, useEffect, useRef, useState, type ReactNode } from 'react';
import { Navigate, useLocation, useNavigate } from 'react-router';
import * as bff from '../api/bff.ts';
import { setUnauthorizedHandler } from '../api/client.ts';
type Auth={expired:boolean;me:bff.Me|null;loading:boolean;refresh():Promise<boolean>;signOut():Promise<void>};
const AuthContext=createContext<Auth|null>(null);
export function useAuth() { const value=useContext(AuthContext); if(!value) throw new Error('Auth provider required');return value; }
export function AuthProvider({children}:{children:ReactNode}) {
  const [expired,setExpired]=useState(false);
  const [me,setMe]=useState<bff.Me|null>(null);
  const [loading,setLoading]=useState(true);
  const latestRefresh = useRef(0);
  const invalidateRefresh = useCallback(() => {
    latestRefresh.current++;
    setLoading(false);
  }, []);
  const location=useLocation(); const navigate=useNavigate();
  useEffect(()=>{
    setUnauthorizedHandler(()=>{
      invalidateRefresh();
      setExpired(true);setMe(null);
      if (!/^\/(login|signup|forgot|reset|verify)\/*$/i.test(location.pathname)) {
        navigate('/login?next='+encodeURIComponent(location.pathname+location.search)+'&expired=1',{replace:true});
      }
    });
    return ()=>setUnauthorizedHandler(()=>{});
  },[invalidateRefresh,location.pathname,location.search,navigate]);
  async function refresh() {
    const version = ++latestRefresh.current;
    try {
      const value = await bff.me();
      if (version !== latestRefresh.current) return false;
      setMe(value);
      setExpired(false);
      return true;
    } catch (error) {
      if (version !== latestRefresh.current) return false;
      throw error;
    } finally {
      if (version === latestRefresh.current) setLoading(false);
    }
  }
  useEffect(() => {
    void refresh().catch(() => { /* The initial session stays signed out. */ });
  }, []);
  async function signOut() {
    invalidateRefresh();
    await bff.logout();
    invalidateRefresh();
    setMe(null);
    setExpired(false);
    navigate('/login');
  }
  return <AuthContext.Provider value={{expired,me,loading,refresh,signOut}}>{children}</AuthContext.Provider>;
}
export function RequireAuth({children}:{children:ReactNode}) {
  const {me,loading,expired}=useAuth();const location=useLocation();
  if(loading) return <p>Loading…</p>;
  if(!me) return <Navigate replace to={'/login?next='+encodeURIComponent(location.pathname+location.search)+(expired?'&expired=1':'')}/>;
  return children;
}
