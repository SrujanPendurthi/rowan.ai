import type { Company, DiscoveryResult } from '../../../bff/src/core/schemas.ts';
type DataQualityStatus=Company['citations'][number]['data_quality_status'];
type CriterionStatus=DiscoveryResult['results'][number]['criteria_breakdown'][number]['status'];
type Fit=DiscoveryResult['results'][number]['fit'];
export const fitLabels: Record<Fit, string> = {
  match: 'Match',
  partial_unverified: 'Partial (unverified)',
  fail: 'Fail',
};
export function QualityBadge({status}:{status:DataQualityStatus}) {
  return <span className={'badge '+status}>{{verified_filing:'Verified filing',commercial_estimate:'Commercial estimate',scraped_web:'Scraped web',missing:'Missing'}[status]}</span>;
}
export function CriterionBadge({status}:{status:CriterionStatus}) {
  return <span className={'badge '+status}>{{MET:'Met',NOT_MET:'Not met',UNVERIFIED_LOW_CONFIDENCE:'Unverified'}[status]}</span>;
}
export function FitBadge({fit}:{fit:Fit}) {
  return <span className="badge">{fitLabels[fit]}</span>;
}
export function IndividualLicenseeBadge() {
  return <span className="badge">Individual licensee</span>;
}
