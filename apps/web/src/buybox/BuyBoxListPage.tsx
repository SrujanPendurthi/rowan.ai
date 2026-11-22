import { useEffect,useState } from 'react';
import { Link } from 'react-router';
import { BuyBoxListSchema,type BuyBoxList } from '../../../bff/src/core/schemas.ts';
import { api } from '../api/client.ts';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';
import { criteriaSummary } from './criteria.ts';
export function BuyBoxListPage() {
  const [list,setList]=useState<BuyBoxList>();const [error,setError]=useState<unknown>();
  useEffect(()=>{void api('/v1/buy-boxes',BuyBoxListSchema).then(setList).catch(setError);},[]);
  return <><h1>Buy-Boxes</h1><Link to="/buy-boxes/new">New Buy-Box</Link><ErrorPanel error={error}/>
    {list?.buy_boxes.length===0&&<p>No Buy-Boxes yet.</p>}
    {list?.buy_boxes.map(b=><section key={b.id}><h2><Link to={'/buy-boxes/'+b.id}>{b.name}</Link></h2>
      <p>{new Date(b.created_at).toLocaleDateString('en-US')}</p><p>{criteriaSummary(b.criteria)}</p></section>)}</>;
}
