import { useRef,useState } from 'react';
import { useNavigate } from 'react-router';
import { BuyBoxSchema } from '../../../bff/src/core/schemas.ts';
import { api,ApiError } from '../api/client.ts';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';
import { emptyCriteria,criteriaLabels,toCriteria,type CriteriaForm } from './criteria.ts';
export function BuyBoxFormPage() {
  const [name,setName]=useState('');const [notes,setNotes]=useState('');const [form,setForm]=useState(emptyCriteria);
  const [errors,setErrors]=useState<Partial<Record<keyof CriteriaForm,string>>>({});
  const [error,setError]=useState<unknown>();const [busy,setBusy]=useState(false);const key=useRef<string|null>(null);
  const navigate=useNavigate();
  function changed(){key.current=null;}
  return <><h1>New Buy-Box</h1><form onSubmit={async e=>{
    e.preventDefault();if(busy||!name.trim())return;const result=toCriteria(form);
    if('errors' in result){setErrors(result.errors);return;}setErrors({});setBusy(true);key.current??=crypto.randomUUID();
    try{const box=await api('/v1/buy-boxes',BuyBoxSchema,{method:'POST',body:{name:name.trim(),criteria:result.criteria,thesis_notes:notes},idempotencyKey:key.current});key.current=null;navigate('/buy-boxes/'+box.id);}
    catch(err){if(!(err instanceof ApiError&&err.code==='network_error'))key.current=null;setError(err);}finally{setBusy(false);}
  }}>
    <label>Name<input required value={name} disabled={busy} onChange={e=>{setName(e.target.value);changed();}}/></label>
    <label>Thesis notes<textarea value={notes} disabled={busy} onChange={e=>{setNotes(e.target.value);changed();}}/></label>
    {(Object.keys(emptyCriteria) as (keyof CriteriaForm)[]).map(k=><div key={k}><label>{criteriaLabels[k]}
      <input disabled={busy} value={form[k]} onChange={e=>{setForm({...form,[k]:e.target.value});changed();}}/></label>
      {errors[k]&&<p role="alert">{errors[k]}</p>}</div>)}
    <ErrorPanel error={error}/><button disabled={busy}>Create Buy-Box</button>
  </form></>;
}
