import type { Company, DiscoveryResult } from '../../../bff/src/core/schemas.ts';
type DataQualityStatus=Company['citations'][number]['data_quality_status'];
type CriterionStatus=DiscoveryResult['results'][number]['criteria_breakdown'][number]['status'];
export function QualityBadge({status}:{status:DataQualityStatus}) {
  return <span className={'badge '+status}>{{verified_filing:'Verified filing',commercial_estimate:'Commercial estimate',scraped_web:'Scraped web',missing:'Missing'}[status]}</span>;
}
export function CriterionBadge({status}:{status:CriterionStatus}) {
  return <span className={'badge '+status}>{{MET:'Met',NOT_MET:'Not met',UNVERIFIED_LOW_CONFIDENCE:'Unverified'}[status]}</span>;
}
export function FitBadge({fit}:{fit:DiscoveryResult['results'][number]['fit']}) {
  return <span className="badge">{fit.replaceAll('_',' ')}</span>;
}
