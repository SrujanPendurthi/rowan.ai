import { act, fireEvent, screen, within } from '@testing-library/react';
import { expect, test } from 'vitest';
import type { RegistryCandidate } from '../../bff/src/core/schemas.ts';
import { apiError, deferredResponse, fakeApi, json, renderApp, sessionRoutes } from './fakeApi.ts';

function uuid(n: number) {
  return '00000000-0000-4000-8000-' + String(n).padStart(12, '0');
}

const id = uuid(700);
const detailPath = '/buy-boxes/' + id;
const discovery = 'POST /api/v1/discovery/candidates';
const licenseTypesRoute = 'GET /api/v1/discovery/license-types';
const discoverySessionRoutes = {
  ...sessionRoutes,
  [licenseTypesRoute]: () => json({license_types: [
    {license_type: '0601', count: 2},
    {license_type: '0801', count: 1},
  ]}),
};
const quoteRoute = 'POST /api/v1/enrichment/quote';
const runRoute = 'POST /api/v1/enrichment/run';
const busy = () => apiError(409, 'enrichment_busy', 'another enrichment run is active in this workspace');
const quote = {
  candidate_count: 2, already_enriched: 0, billable: 2, credits_required: 2,
  credits_available: 100, shortfall: 0, overage_estimate_cents: 0,
};
const result = {
  run_id: uuid(701), reservation_id: uuid(702), status: 'completed', hits: 2, zero_hits: 0,
  failed: 0, cached: 0, unprocessed: 0, credits_committed: 2, credits_refunded: 0, companies: [], charged_companies: [],
};

function company(n: number, overrides: Partial<RegistryCandidate> = {}): RegistryCandidate {
  return {
    registry_id: uuid(n), name: 'Company ' + n, city: 'TAMPA', state: 'FL',
    source_system: 'fl_dbpr', individual_licensee: false, license_type: '0601', data_quality_status: 'verified_filing',
    proxy_flag: 'none', proxy_label: 'none', already_enriched: false,
    fit: 'partial_unverified', criteria: [{
      criterion: 'revenue_min_cents', status: 'UNVERIFIED_LOW_CONFIDENCE', data_quality_status: 'missing',
    }],
    ...overrides,
  };
}

function page(candidates: RegistryCandidate[], next_cursor: string | null = null) {
  return json({
    buy_box_id: id, filtered_by: ['states_in'], unverified: ['revenue_min_cents'],
    candidates: candidates.map(candidate => ({...candidate, extra_field: 'ignored'})), next_cursor,
    additional_page_field: true,
  });
}

test('Buy-Box links to registry discovery before CSV and renders the registry evidence', async () => {
  const timestamp = '2026-11-30T00:00:00Z';
  fakeApi({
    ...discoverySessionRoutes,
    ['GET /api/v1' + detailPath]: () => json({
      id, name: 'Florida Buy-Box', criteria: {states_in: ['FL']}, thesis_notes: '',
      created_at: timestamp, updated_at: timestamp,
    }),
    'POST /api/v1/discovery/search': () => json({buy_box_id: id, results: []}),
    [discovery]: () => page([company(1, {
      name: 'Acme HVAC', proxy_flag: 'name_match', proxy_label: 'post_sale_proxy', already_enriched: true,
    }), company(2, {
      city: '', license_type: '', proxy_flag: 'own_record', proxy_label: 'post_sale_proxy', source_system: 'sam',
    })]),
  });
  renderApp(detailPath);
  const empty = await screen.findByText('No companies match the selected fit filters.');
  const find = within(empty).getByRole('link', {name: 'Find companies'});
  expect(find).toHaveAttribute('href', detailPath + '/discover');
  const add = screen.getByRole('link', {name: 'Add candidates'});
  expect(find.compareDocumentPosition(add) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  fireEvent.click(find);

  const row = within((await screen.findByRole('rowheader', {name: /Acme HVAC/})).closest('tr')!);
  for (const text of ['TAMPA', 'FL', 'Florida DBPR', '0601', 'Verified filing', 'Minimum revenue ($)',
    'Post-sale proxy (possible name match)', 'Already enriched']) {
    expect(row.getByText(text)).toBeVisible();
  }
  expect(screen.getByRole('checkbox', {name: 'Select Company 2 from SAM.gov'})).toBeVisible();
  expect(screen.getByText('Post-sale proxy (registry record)')).toBeVisible();
  expect(screen.getByText('Unverified criteria: Minimum revenue ($).')).toBeVisible();
  expect(screen.queryByRole('button', {name: 'Load more'})).not.toBeInTheDocument();
});

test('Discover tags only individual licensees next to their names', async () => {
  fakeApi({
    ...discoverySessionRoutes,
    [discovery]: () => page([company(1, {name: 'SMITH JANE M', individual_licensee: true}), company(2)]),
  });
  renderApp(detailPath + '/discover');
  const individual = await screen.findByRole('rowheader', {name: /SMITH JANE M/});
  expect(within(individual).getByText('Individual licensee')).toBeVisible();
  expect(within(screen.getByRole('rowheader', {name: 'Company 2'})).queryByText('Individual licensee')).not.toBeInTheDocument();
});

test('load more preserves selection and sends registry identities and verbatim fields to quote and run', async () => {
  const first = company(1, {name: 'Acme HVAC', state: 'fl'});
  const second = company(2, {name: 'Acme HVAC', city: 'MIAMI', license_type: '0602', state: ''});
  const searches = [page([first], 'next'), page([second])];
  const nextQuote = deferredResponse();
  const quotes = [json(quote), nextQuote.response];
  const run = deferredResponse();
  const canonicalIds = [uuid(703), uuid(704)];
  const calls = fakeApi({
    ...discoverySessionRoutes, [discovery]: () => searches.shift()!,
    [quoteRoute]: () => quotes.shift()!,
    [runRoute]: () => run.response,
    'POST /api/v1/companies/names': () => json({names: {[canonicalIds[0]!]: 'Acme HVAC LLC', [canonicalIds[1]!]: 'Miami HVAC LLC'}}),
  });
  renderApp(detailPath + '/discover');
  const acme = await screen.findByRole('checkbox', {name: 'Select Acme HVAC from Florida DBPR (TAMPA, license 0601)'});
  expect(screen.getByRole('button', {name: 'Get quote'})).toBeDisabled();
  fireEvent.click(acme);
  fireEvent.click(screen.getByRole('button', {name: 'Load more'}));
  const miami = await screen.findByRole('checkbox', {name: 'Select Acme HVAC from Florida DBPR (MIAMI, license 0602)'});
  expect(acme).toBeChecked();
  expect(within(miami.closest('tr')!).getByText('Unknown')).toBeVisible();
  fireEvent.click(miami);
  expect(screen.getByText(/2 selected/)).toBeVisible();
  fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
  fireEvent.click(await screen.findByRole('button', {name: 'Run enrichment'}));
  const filters = within(screen.getByRole('group', {name: 'Registry filters'}));
  for (const control of ['SAM.gov', 'City', 'License types', 'Post-sale proxies only']) {
    expect(filters.getByLabelText(control)).toBeDisabled();
  }
  expect(filters.getByRole('button', {name: 'Search registry'})).toBeDisabled();
  run.resolve(json({...result, companies: canonicalIds}));
  await screen.findByRole('heading', {name: 'Run result'});
  for (const [i, name] of ['Acme HVAC LLC', 'Miami HVAC LLC'].entries()) {
    expect(await screen.findByRole('link', {name})).toHaveAttribute('href', '/companies/' + canonicalIds[i]);
    expect(screen.queryByText(canonicalIds[i]!)).not.toBeInTheDocument();
  }
  const namesRequest = calls.find(req => req.url.endsWith('/companies/names'))!;
  expect(await namesRequest.json()).toEqual({ids: canonicalIds});
  expect(filters.getByRole('button', {name: 'Search registry'})).toBeEnabled();

  const expected = [first, second].map(row => ({
    ref: row.registry_id, legal_name: row.name, state: row.state, ids: {registry_id: row.registry_id},
  }));
  const searchesSent = calls.filter(req => req.url.endsWith('/discovery/candidates'));
  expect(await searchesSent[0]!.json()).toEqual({
    buy_box_id: id, sources: ['sam', 'fl_dbpr'], city: '', license_types: [], proxy_only: false,
  });
  expect(await searchesSent[1]!.json()).toEqual({
    buy_box_id: id, sources: ['sam', 'fl_dbpr'], city: '', license_types: [], proxy_only: false, cursor: 'next',
  });
  const sentQuote = calls.find(req => req.url.endsWith('/enrichment/quote'))!;
  const sentRun = calls.find(req => req.url.endsWith('/enrichment/run'))!;
  expect(await sentQuote.json()).toEqual({candidates: expected});
  expect(await sentRun.json()).toEqual({buy_box_id: id, candidates: expected});
  expect(sentRun.headers.get('Idempotency-Key')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
  expect(screen.queryByRole('heading', {name: 'Run result'})).not.toBeInTheDocument();
  nextQuote.resolve(json(quote));
  await screen.findByRole('heading', {name: 'Quote'});
});

test('selection stops at 500 and a deselection makes room for another company', async () => {
  const calls = fakeApi({
    ...discoverySessionRoutes,
    [discovery]: async req => {
      const {cursor} = await req.json() as {cursor?: string};
      const start = Number(cursor ?? '1');
      const companies = Array.from({length: Math.min(50, 502 - start)}, (_, offset) => company(start + offset));
      return page(companies, start >= 501 ? null : String(start + 50));
    },
    [quoteRoute]: () => json({...quote, candidate_count: 500}),
  });
  renderApp(detailPath + '/discover');
  for (let start = 1; start <= 501; start += 50) {
    await screen.findByText('Company ' + start);
    if (start < 501) {
      if (start < 451) fireEvent.click(screen.getByRole('button', {name: 'Select loaded companies'}));
      fireEvent.click(screen.getByRole('button', {name: 'Load more'}));
    }
  }
  expect(screen.getByText(/450 selected/)).toBeVisible();
  fireEvent.click(screen.getByRole('button', {name: 'Select loaded companies'}));
  expect(screen.getByText(/500 selected.*Selection limit reached/)).toBeVisible();
  const last = screen.getByLabelText('Select Company 501 from Florida DBPR (TAMPA, license 0601)');
  expect(last).toBeDisabled();
  expect(last).not.toBeChecked();
  fireEvent.click(screen.getByLabelText('Select Company 1 from Florida DBPR (TAMPA, license 0601)'));
  expect(last).toBeEnabled();
  fireEvent.click(last);
  fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
  await screen.findByRole('heading', {name: 'Quote'});
  const sent = calls.find(req => req.url.endsWith('/enrichment/quote'))!;
  const {candidates} = await sent.json() as {candidates: {ref: string}[]};
  expect(candidates.map(row => row.ref)).toEqual(Array.from({length: 500}, (_, offset) => uuid(offset + 2)));
}, 15000);

test('the license picker loads codes and counts and submits the selected codes', async () => {
  const licenses = deferredResponse();
  const calls = fakeApi({
    ...discoverySessionRoutes,
    [licenseTypesRoute]: () => licenses.response,
    [discovery]: () => page([company(1)]),
  });
  renderApp(detailPath + '/discover');
  const picker = await screen.findByRole<HTMLSelectElement>('listbox', {name: 'License types'});
  expect(picker).toBeDisabled();
  licenses.resolve(discoverySessionRoutes[licenseTypesRoute]());
  const first = await within(picker).findByRole<HTMLOptionElement>('option', {name: '0601 (2)'});
  const second = within(picker).getByRole<HTMLOptionElement>('option', {name: '0801 (1)'});
  expect(picker).toBeEnabled();
  expect(picker.selectedOptions).toHaveLength(0);
  first.selected = true;
  second.selected = true;
  fireEvent.change(picker);
  await act(async () => { fireEvent.click(screen.getByRole('button', {name: 'Search registry'})); });
  const searches = calls.filter(req => req.url.endsWith('/discovery/candidates'));
  expect(await searches[1]!.json()).toMatchObject({license_types: ['0601', '0801']});
});

test.each([false, true])('new search ignores obsolete load-more with ignoreAbort=%s', async ignoreAbort => {
  const old = deferredResponse();
  const current = deferredResponse();
  const responses = [page([company(1)], 'more'), old.response, current.response];
  const calls = fakeApi({...discoverySessionRoutes, [discovery]: () => responses.shift()!}, {ignoreAbort});
  renderApp(detailPath + '/discover');
  const row = await screen.findByRole('checkbox', {name: 'Select Company 1 from Florida DBPR (TAMPA, license 0601)'});
  fireEvent.click(row);
  fireEvent.click(screen.getByRole('button', {name: 'Load more'}));

  fireEvent.click(screen.getByLabelText('Florida Sunbiz'));
  fireEvent.change(screen.getByLabelText('City'), {target: {value: ' Miami '}});
  fireEvent.click(screen.getByLabelText('Post-sale proxies only'));
  expect(row).toBeChecked();
  const search = screen.getByRole('button', {name: 'Search registry'});
  expect(search).toHaveAccessibleDescription('Starting a new search clears your selection.');
  await act(async () => { fireEvent.click(search); });
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(screen.getByText('Loading registry companies…')).toBeVisible();

  current.resolve(page([]));
  await screen.findByText(/No companies match the selected registry filters/);
  expect(screen.getByText('Buy-Box filters applied: States.')).toBeVisible();
  expect(screen.getByRole('button', {name: 'Get quote'})).toBeDisabled();
  const searches = calls.filter(req => req.url.endsWith('/discovery/candidates'));
  expect(searches[1]!.signal.aborted).toBe(true);
  expect(await searches[2]!.json()).toEqual({
    buy_box_id: id, sources: ['sam', 'fl_dbpr', 'fl_sunbiz'], city: 'Miami',
    license_types: [], proxy_only: true,
  });
  await act(async () => { old.resolve(page([company(2)])); });
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(screen.queryByRole('table', {name: 'Registry companies'})).not.toBeInTheDocument();
  expect(screen.getByText(/No companies match/)).toBeVisible();
});

test('failed initial search clears loading and failed load more keeps rows and selection', async () => {
  const initial = deferredResponse();
  const more = deferredResponse();
  const responses = [initial.response, page([company(1)], 'next'), more.response];
  fakeApi({...discoverySessionRoutes, [discovery]: () => responses.shift()!});
  renderApp(detailPath + '/discover');

  await screen.findByText('Loading registry companies…');
  initial.resolve(apiError(502, 'core_unavailable', 'Registry search failed'));
  await screen.findByText('Registry search failed');
  expect(screen.queryByText('Loading registry companies…')).not.toBeInTheDocument();
  expect(screen.queryByRole('table', {name: 'Registry companies'})).not.toBeInTheDocument();
  expect(screen.getByRole('button', {name: 'Get quote'})).toBeDisabled();

  fireEvent.click(screen.getByRole('button', {name: 'Search registry'}));
  const row = await screen.findByRole('checkbox', {name: 'Select Company 1 from Florida DBPR (TAMPA, license 0601)'});
  fireEvent.click(row);
  const loadMore = screen.getByRole('button', {name: 'Load more'});
  fireEvent.click(loadMore);
  expect(loadMore).toBeDisabled();
  expect(screen.getByText('Loading registry companies…')).toBeVisible();
  more.resolve(apiError(502, 'core_unavailable', 'Load more failed'));
  await screen.findByText('Load more failed');
  expect(screen.queryByText('Loading registry companies…')).not.toBeInTheDocument();
  expect(loadMore).toBeEnabled();
  expect(row).toBeVisible();
  expect(row).toBeChecked();
});

test('reselecting companies in reverse order reuses the unknown run key and body', async () => {
  const runs = [apiError(502, 'core_unavailable', 'Core unavailable'), json(result)];
  const calls = fakeApi({
    ...discoverySessionRoutes, [discovery]: () => page([company(1), company(2)]),
    [quoteRoute]: () => json(quote), [runRoute]: () => runs.shift()!,
  });
  renderApp(detailPath + '/discover');
  const first = await screen.findByRole('checkbox', {name: 'Select Company 1 from Florida DBPR (TAMPA, license 0601)'});
  const second = screen.getByRole('checkbox', {name: 'Select Company 2 from Florida DBPR (TAMPA, license 0601)'});
  const getQuote = screen.getByRole('button', {name: 'Get quote'});
  fireEvent.click(first);
  fireEvent.click(second);
  fireEvent.click(getQuote);
  fireEvent.click(await screen.findByRole('button', {name: 'Run enrichment'}));
  await screen.findByText(/run may still be in progress/i);

  for (const row of [first, second, second, first]) fireEvent.click(row);
  fireEvent.click(getQuote);
  fireEvent.click(await screen.findByRole('button', {name: 'Retry'}));
  await screen.findByRole('heading', {name: 'Run result'});
  const [original, replay] = calls.filter(req => req.url.endsWith('/enrichment/run'));
  const key = original!.headers.get('Idempotency-Key');
  expect(key).toBeTruthy();
  expect(replay!.headers.get('Idempotency-Key')).toBe(key);
  expect(await replay!.text()).toBe(await original!.text());
});

test.each([false, true])('busy keeps the selection and key with prior uncertainty %s', async unknown => {
  let shortfall = 0;
  const responses = [busy(), json(result)];
  if (unknown) responses.unshift(apiError(502, 'core_unavailable', 'Core unavailable'));
  const calls = fakeApi({
    ...discoverySessionRoutes, [discovery]: () => page([company(1)]),
    [quoteRoute]: () => json({...quote, shortfall, credits_available: shortfall ? 0 : 100}),
    [runRoute]: () => responses.shift()!,
  });
  renderApp(detailPath + '/discover');
  const row = await screen.findByRole('checkbox', {name: 'Select Company 1 from Florida DBPR (TAMPA, license 0601)'});
  fireEvent.click(row);
  const getQuote = screen.getByRole('button', {name: 'Get quote'});
  fireEvent.click(getQuote);
  fireEvent.click(await screen.findByRole('button', {name: 'Run enrichment'}));
  if (unknown) fireEvent.click(await screen.findByRole('button', {name: 'Retry'}));
  await screen.findByText(/Another run is in progress/);
  expect(row).toBeChecked();

  if (unknown) {
    expect(screen.getByText(/run may still be in progress/i)).toBeVisible();
    expect(getQuote).toBeDisabled();
  } else {
    expect(screen.queryByText(/run may still be in progress/i)).not.toBeInTheDocument();
    expect(calls.filter(req => req.url.endsWith('/credits'))).toHaveLength(1);
    shortfall = 2;
    fireEvent.click(getQuote);
    await screen.findByText('Not enough credits — 2 short');
    expect(screen.getByRole('button', {name: 'Retry'})).toBeDisabled();
    shortfall = 0;
    fireEvent.click(getQuote);
    await screen.findByText('Shortfall: 0');
  }

  fireEvent.click(screen.getByRole('button', {name: 'Retry'}));
  await screen.findByRole('heading', {name: 'Run result'});
  const runs = calls.filter(req => req.url.endsWith('/enrichment/run'));
  const key = runs[0]!.headers.get('Idempotency-Key');
  expect(key).toBeTruthy();
  expect(runs.map(req => req.headers.get('Idempotency-Key'))).toEqual(Array(unknown ? 3 : 2).fill(key));
  expect(new Set(await Promise.all(runs.map(req => req.text()))).size).toBe(1);
});
