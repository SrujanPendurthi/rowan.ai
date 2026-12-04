import type { BuyBox } from '../../../bff/src/core/schemas.ts';
export type CriteriaForm = Record<'naics_in'|'exclude_naics'|'states_in'|'exclude_states'|'revenue_min_cents'|'revenue_max_cents'|'contract_value_min_cents'|'headcount_min'|'headcount_max',string>;
export const emptyCriteria: CriteriaForm={naics_in:'',exclude_naics:'',states_in:'',exclude_states:'',revenue_min_cents:'',revenue_max_cents:'',contract_value_min_cents:'',headcount_min:'',headcount_max:''};
export const criteriaLabels: Record<keyof CriteriaForm,string>={naics_in:'NAICS',exclude_naics:'Excluded NAICS',states_in:'States',exclude_states:'Excluded states',revenue_min_cents:'Minimum revenue ($)',revenue_max_cents:'Maximum revenue ($)',contract_value_min_cents:'Minimum contract value ($)',headcount_min:'Minimum headcount',headcount_max:'Maximum headcount'};
export function criterionLabel(key: string): string {
  return Object.hasOwn(criteriaLabels, key)
    ? criteriaLabels[key as keyof CriteriaForm]
    : key.replaceAll('_', ' ');
}
export function toCriteria(form: CriteriaForm): {criteria:BuyBox['criteria']}|{errors:Partial<Record<keyof CriteriaForm,string>>} {
  const criteria: BuyBox['criteria']={};const errors:Partial<Record<keyof CriteriaForm,string>>={};
  for(const key of ['naics_in','exclude_naics','states_in','exclude_states'] as const) {
    if(!form[key].trim())continue;
    const codes=form[key].trim().split(/[\s,]+/);
    const states=key.includes('states');
    if(codes.some(code=>!(states?/^[a-z]{2}$/i:/^\d{2,6}$/).test(code))) errors[key]=states?'Use two-letter state codes.':'Use 2–6 digit NAICS codes.';
    else criteria[key]=states?codes.map(c=>c.toUpperCase()):codes;
  }
  for(const key of ['revenue_min_cents','revenue_max_cents','contract_value_min_cents','headcount_min','headcount_max'] as const) {
    const value=form[key].trim();if(!value)continue;
    const money=key.endsWith('_cents');const cleaned=money?value.replace(/^\$/,'').replaceAll(',',''):value;
    const number=Number(cleaned);const parsed=money?Math.round(number*100):number;
    if(!/^(?:\d+)(?:\.\d{1,2})?$/.test(cleaned)||!Number.isSafeInteger(parsed)||parsed<0||(!money&&!/^\d+$/.test(cleaned)))
      errors[key]='Enter a non-negative '+(money?'dollar amount.':'integer.');
    else criteria[key]=parsed;
  }
  for(const [min,max] of [['revenue_min_cents','revenue_max_cents'],['headcount_min','headcount_max']] as const) {
    if(criteria[min]!=null&&criteria[max]!=null&&criteria[min]>criteria[max])errors[min]='Minimum must not exceed maximum.';
  }
  return Object.keys(errors).length?{errors}:{criteria};
}
export const money=(cents:number)=>new Intl.NumberFormat('en-US',{style:'currency',currency:'USD'}).format(cents/100);
export function criteriaSummary(criteria:BuyBox['criteria']):string {
  return Object.entries(criteria).filter(([,v])=>v!=null).map(([k,v])=>criterionLabel(k)+': '+(Array.isArray(v)?v.join(', '):typeof v==='number'&&k.endsWith('_cents')?money(v):String(v))).join('; ') || 'No criteria';
}
