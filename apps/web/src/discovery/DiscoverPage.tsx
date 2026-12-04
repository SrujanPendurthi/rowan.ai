import { useCallback, useEffect, useRef, useState } from 'react';
import { Link, useParams } from 'react-router';
import {
  RegistryLicenseTypesSchema, RegistrySearchPageSchema, type RegistryLicenseTypes, type RegistrySearchPage,
} from '../../../bff/src/core/schemas.ts';
import { api } from '../api/client.ts';
import { QuoteRun } from '../enrich/QuoteRun.tsx';
import { QualityBadge } from '../ui/Badges.tsx';
import { ErrorPanel } from '../ui/ErrorPanel.tsx';

const sources = [
  {id: 'sam', label: 'SAM.gov'},
  {id: 'fl_dbpr', label: 'Florida DBPR'},
  {id: 'fl_sunbiz', label: 'Florida Sunbiz'},
] as const;
type Source = typeof sources[number]['id'];
type Filters = {sources: Source[]; city: string; license_types: string[]; proxy_only: boolean};
const defaultFilters: Filters = {sources: ['sam', 'fl_dbpr'], city: '', license_types: [], proxy_only: false};
const maxSelected = 500;
const maxLicenseTypes = 50;

const criterionLabels: Record<string, string> = {
  states_in: 'Allowed states',
  exclude_states: 'Excluded states',
  naics_in: 'Allowed industry codes',
  exclude_naics: 'Excluded industry codes',
  revenue_min_cents: 'Minimum revenue',
  revenue_max_cents: 'Maximum revenue',
  headcount_min: 'Minimum employee count',
  headcount_max: 'Maximum employee count',
  contract_value_min_cents: 'Minimum contract value',
};
function criterionNames(criteria: string[]) {
  return criteria.map(key => criterionLabels[key] ?? key.replaceAll('_', ' ')).join(', ');
}

export function DiscoverPage() {
  const {id} = useParams();
  return id ? <RegistryDiscovery key={id} id={id}/> : null;
}

function RegistryDiscovery({id}: {id: string}) {
  const [filters, setFilters] = useState(defaultFilters);
  const [draftSources, setDraftSources] = useState(defaultFilters.sources);
  const [city, setCity] = useState('');
  const [licenseTypes, setLicenseTypes] = useState<RegistryLicenseTypes['license_types']>();
  const [selectedLicenses, setSelectedLicenses] = useState<string[]>([]);
  const [licenseError, setLicenseError] = useState(false);
  const [proxyOnly, setProxyOnly] = useState(false);
  const [page, setPage] = useState<RegistrySearchPage>();
  const [selected, setSelected] = useState(() => new Set<string>());
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>();
  const currentRequest = useRef<AbortController>(null);

  const search = useCallback(async (filters: Filters, cursor?: string) => {
    currentRequest.current?.abort();
    const controller = new AbortController();
    currentRequest.current = controller;
    setLoading(true);
    setError(undefined);
    if (!cursor) setPage(undefined);
    try {
      const next = await api('/v1/discovery/candidates', RegistrySearchPageSchema, {
        method: 'POST', signal: controller.signal, body: {buy_box_id: id, ...filters, cursor},
      });
      if (controller.signal.aborted) return;
      setPage(previous => {
        if (!cursor || !previous) return next;
        const loaded = new Set(previous.candidates.map(candidate => candidate.registry_id));
        return {
          ...next,
          candidates: [...previous.candidates, ...next.candidates.filter(candidate => !loaded.has(candidate.registry_id))],
          unverified: [...new Set([...previous.unverified, ...next.unverified])],
        };
      });
    } catch (err) {
      if (!controller.signal.aborted) setError(err);
    } finally {
      if (!controller.signal.aborted) setLoading(false);
    }
  }, [id]);

  useEffect(() => {
    void search(defaultFilters);
    return () => currentRequest.current?.abort();
  }, [search]);

  useEffect(() => {
    const controller = new AbortController();
    void api('/v1/discovery/license-types', RegistryLicenseTypesSchema, {signal: controller.signal})
      .then(({license_types}) => {
        if (!controller.signal.aborted) setLicenseTypes(license_types);
      })
      .catch(() => {
        if (!controller.signal.aborted) setLicenseError(true);
      });
    return () => controller.abort();
  }, []);

  const candidates = page?.candidates ?? [];
  const atLimit = selected.size >= maxSelected;
  const unselected = candidates.filter(row => !selected.has(row.registry_id));
  const tooManyLicenses = selectedLicenses.length > maxLicenseTypes;

  function changeSelection(ids: string[], checked: boolean, resetQuote: () => void) {
    setSelected(previous => {
      const next = new Set(previous);
      for (const id of ids) {
        if (checked && next.size < maxSelected) next.add(id);
        if (!checked) next.delete(id);
      }
      return next;
    });
    resetQuote();
  }

  function getCandidates() {
    return {candidates: candidates.filter(row => selected.has(row.registry_id)).map(row => ({
      ref: row.registry_id,
      legal_name: row.name,
      state: row.state,
      ids: {registry_id: row.registry_id},
    }))};
  }

  return <>
    <h1>Find companies</h1>
    <QuoteRun buyBoxId={id} getCandidates={getCandidates} quoteDisabled={!selected.size}>
      {({busy, resetQuote}) => <>
        <form onSubmit={event => {
          event.preventDefault();
          if (busy || !draftSources.length || tooManyLicenses) return;
          const next = {
            sources: draftSources,
            city: city.trim(),
            license_types: selectedLicenses,
            proxy_only: proxyOnly,
          };
          setFilters(next);
          setSelected(new Set<string>());
          resetQuote();
          void search(next);
        }}>
          <fieldset disabled={busy}>
            <legend>Registry filters</legend>
            <fieldset>
              <legend>Sources</legend>
              {sources.map(source => <label key={source.id}>
                <input type="checkbox" checked={draftSources.includes(source.id)} onChange={event => {
                  setDraftSources(event.target.checked
                    ? [...draftSources, source.id]
                    : draftSources.filter(value => value !== source.id));
                }}/>{' '}{source.label}
              </label>)}
            </fieldset>
            <label>City<input value={city} maxLength={100} onChange={event => setCity(event.target.value)}/></label>
            <label>License types<select multiple value={selectedLicenses} disabled={!licenseTypes?.length}
              onChange={event => setSelectedLicenses(Array.from(event.currentTarget.selectedOptions, option => option.value))}>
              {licenseTypes?.map(({license_type, count}) => <option key={license_type} value={license_type}>
                {license_type} ({count})
              </option>)}
            </select></label>
            {selectedLicenses.length > 0 && <p>Only Florida DBPR records have license types, so other sources are hidden.</p>}
            {licenseError && <p role="alert">Could not load registry license types.</p>}
            {!licenseError && !licenseTypes && <p role="status">Loading license types…</p>}
            {licenseTypes?.length === 0 && <p>No registry license types available.</p>}
            {tooManyLicenses && <p role="alert">Select up to {maxLicenseTypes} license types.</p>}
            <label><input type="checkbox" checked={proxyOnly} onChange={event => setProxyOnly(event.target.checked)}/>{' '}Post-sale proxies only</label>
            <p id="discovery-filter-help">Starting a new search clears your selection.</p>
            {!draftSources.length && <p>Select at least one source.</p>}
            <button type="submit" disabled={!draftSources.length || tooManyLicenses} aria-describedby="discovery-filter-help">Search registry</button>
          </fieldset>
        </form>
        <ErrorPanel error={error}/>
        {loading && <p role="status">Loading registry companies…</p>}
        {page && <>
          {page.filtered_by.length > 0 && <p>Buy-Box filters applied: {criterionNames(page.filtered_by)}.</p>}
          {page.unverified.length > 0 && <p>Unverified criteria: {criterionNames(page.unverified)}.</p>}
          {candidates.length === 0 ? <p>No companies match the selected registry filters. Buy-Box criteria exclude companies with verified mismatches.</p> : <>
            <p role="status">{selected.size} selected. You can select up to {maxSelected} companies per run.
              {atLimit && ' Selection limit reached. Deselect a company to add another.'}</p>
            <button type="button" disabled={busy || atLimit || !unselected.length}
              onClick={() => changeSelection(unselected.map(row => row.registry_id), true, resetQuote)}>Select loaded companies</button>
            <table aria-label="Registry companies">
              <thead><tr>
                <th scope="col">Select</th><th scope="col">Company</th><th scope="col">City</th><th scope="col">State</th>
                <th scope="col">Source</th><th scope="col">License code</th><th scope="col">Data quality</th>
                <th scope="col">Proxy</th><th scope="col">Unverified criteria</th>
              </tr></thead>
              <tbody>{candidates.map(row => {
                const checked = selected.has(row.registry_id);
                const source = sources.find(source => source.id === row.source_system)?.label ?? row.source_system;
                const details = [row.city, row.license_type && `license ${row.license_type}`].filter(Boolean).join(', ');
                const unverified = row.criteria.filter(criterion => criterion.status === 'UNVERIFIED_LOW_CONFIDENCE');
                return <tr key={row.registry_id}>
                  <td><input type="checkbox" aria-label={`Select ${row.name} from ${source}${details ? ` (${details})` : ''}`} checked={checked}
                    disabled={busy || (atLimit && !checked)}
                    onChange={event => changeSelection([row.registry_id], event.target.checked, resetQuote)}/></td>
                  <th scope="row">{row.name}{row.already_enriched && <p>Already enriched</p>}</th>
                  <td>{row.city || '—'}</td>
                  <td>{row.state || 'Unknown'}</td>
                  <td>{source}</td>
                  <td>{row.license_type || '—'}</td>
                  <td><QualityBadge status={row.data_quality_status}/></td>
                  <td>{row.proxy_flag === 'name_match' ? 'Post-sale proxy (possible name match)'
                    : row.proxy_flag === 'own_record' ? 'Post-sale proxy (registry record)' : '—'}</td>
                  <td>{criterionNames(unverified.map(criterion => criterion.criterion)) || '—'}</td>
                </tr>;
              })}</tbody>
            </table>
          </>}
          {page.next_cursor && <button type="button" disabled={loading || busy}
            onClick={() => void search(filters, page.next_cursor ?? undefined)}>Load more</button>}
        </>}
      </>}
    </QuoteRun>
    <Link to={'/buy-boxes/' + id}>Back to lead list</Link>
  </>;
}
