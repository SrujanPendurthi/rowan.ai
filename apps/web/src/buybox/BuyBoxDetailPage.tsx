import { useEffect,useState } from 'react';
import { Link,useParams } from 'react-router';
import { BuyBoxSchema,DiscoveryResultSchema,type BuyBox,type DiscoveryResult } from '../../../bff/src/core/schemas.ts';
import { api } from '../api/client.ts';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';
import { CriterionBadge,FitBadge,IndividualLicenseeBadge,QualityBadge,fitLabels } from '../ui/Badges.tsx';
import { criteriaSummary,criterionLabel } from './criteria.ts';
export function BuyBoxDetailPage() {
  const {id}=useParams();const [box,setBox]=useState<BuyBox>();const [leads,setLeads]=useState<DiscoveryResult>();
  const [fit,setFit]=useState(['match','partial_unverified']);const [boxError,setBoxError]=useState<unknown>();const [discoveryError,setDiscoveryError]=useState<unknown>();
  useEffect(()=>{let active=true;setBox(undefined);setBoxError(undefined);void api('/v1/buy-boxes/'+id,BuyBoxSchema).then(b=>{if(active)setBox(b);}).catch(e=>{if(active)setBoxError(e);});return()=>{active=false;};},[id]);
  useEffect(()=>{let active=true;setDiscoveryError(undefined);setLeads(undefined);if(!fit.length)return;void api('/v1/discovery/search',DiscoveryResultSchema,{method:'POST',body:{buy_box_id:id,fit}})
    .then(r=>{if(active)setLeads(r);}).catch(e=>{if(active)setDiscoveryError(e);});return()=>{active=false;};},[id,fit]);
  const empty = fit.length > 0 && leads?.results.length === 0;
  const findCompanies = <Link to={'/buy-boxes/'+id+'/discover'}>Find companies</Link>;
  return <><ErrorPanel error={boxError}/><h1>{box?.name??'Buy-Box'}</h1><p>{box&&criteriaSummary(box.criteria)}</p><p>{box?.thesis_notes}</p>
    {empty ? <p>No companies match the selected fit filters. {findCompanies}</p> : findCompanies}{' '}
    <Link to={'/buy-boxes/'+id+'/enrich'}>Add candidates</Link>{' '}<Link to={'/exports?buy_box='+id}>Export</Link>
    <fieldset><legend>Fit</legend>{Object.entries(fitLabels).map(([f,label])=><label key={f}><input type="checkbox" checked={fit.includes(f)}
      onChange={()=>setFit(fit.includes(f)?fit.filter(v=>v!==f):[...fit,f])}/>{label}</label>)}</fieldset>
    {!fit.length&&<p>Select at least one fit.</p>}<ErrorPanel error={discoveryError}/>{!empty && <table><thead><tr><th>Company</th><th>Fit</th><th>Criteria</th></tr></thead>
      <tbody>{fit.length>0&&leads?.results.map(c=><tr key={c.id}><td><Link to={'/companies/'+c.id}>{c.display_name}</Link>{c.individual_licensee && <> <IndividualLicenseeBadge/></>}{c.pending_review&&<p>Needs review</p>}</td>
      <td><FitBadge fit={c.fit}/></td>
      <td><CriteriaBreakdown criteria={c.criteria_breakdown}/></td></tr>)}</tbody></table>}</>;
}

type Criterion = DiscoveryResult['results'][number]['criteria_breakdown'][number];

function CriteriaBreakdown({criteria}: {criteria: Criterion[]}) {
  const decisions: Criterion[] = [];
  const unverified = new Map<Criterion['data_quality_status'], Criterion[]>();
  for (const criterion of criteria) {
    if (criterion.status === 'UNVERIFIED_LOW_CONFIDENCE') {
      const quality = criterion.data_quality_status;
      const group = unverified.get(quality) ?? [];
      group.push(criterion);
      unverified.set(quality, group);
    } else {
      decisions.push(criterion);
    }
  }

  return <>
    {decisions.map((criterion, index) => <div key={index}>
      {criterionLabel(criterion.criterion)}
      <CriterionBadge status={criterion.status}/>
      <QualityBadge status={criterion.data_quality_status}/>
    </div>)}
    {unverified.size > 0 && <div>
      <CriterionBadge status="UNVERIFIED_LOW_CONFIDENCE"/>
      {Array.from(unverified, ([quality, group], index) => <span key={quality}>
        {index > 0 && ' · '}
        <QualityBadge status={quality}/>{' '}
        {group.map(({criterion}) => criterionLabel(criterion)).join(', ')}
      </span>)}
    </div>}
  </>;
}
