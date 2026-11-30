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
const quoteRoute = 'POST /api/v1/enrichment/quote';
const runRoute = 'POST /api/v1/enrichment/run';
const busy = () => apiError(409, 'enrichment_busy', 'another enrichment run is active in this workspace');
const quote = {
  candidate_count: 2, already_enriched: 0, billable: 2, credits_required: 2,
  credits_available: 100, shortfall: 0, overage_estimate_cents: 0,
};
const result = {
  run_id: uuid(701), reservation_id: uuid(702), status: 'completed', hits: 2, zero_hits: 0,
  failed: 0, cached: 0, unprocessed: 0, credits_committed: 2, credits_refunded: 0, companies: [],
};

function company(n: number, overrides: Partial<RegistryCandidate> = {}): RegistryCandidate {
  return {
    registry_id: uuid(n), name: 'Company ' + n, city: 'TAMPA', state: 'FL',
    source_system: 'fl_dbpr', license_type: '0601', data_quality_status: 'verified_filing',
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
    ...sessionRoutes,
    ['GET /api/v1' + detailPath]: () => json({
      id, name: 'Florida Buy-Box', criteria: {states_in: ['FL']}, thesis_notes: '',
      created_at: timestamp, updated_at: timestamp,
    }),
    'POST /api/v1/discovery/search': () => json({buy_box_id: id, results: []}),
    [discovery]: () => page([company(1, {
      name: 'Acme HVAC', proxy_flag: 'name_match', proxy_label: 'post_sale_proxy', already_enriched: true,
    }), company(2, {
      proxy_flag: 'own_record', proxy_label: 'post_sale_proxy', source_system: 'sam',
    })]),
  });
  renderApp(detailPath);
  const find = await screen.findByRole('link', {name: 'Find companies'});
  const add = screen.getByRole('link', {name: 'Add candidates'});
  expect(find.compareDocumentPosition(add) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  fireEvent.click(find);

  const row = within((await screen.findByRole('rowheader', {name: /Acme HVAC/})).closest('tr')!);
  for (const text of ['TAMPA', 'FL', 'Florida DBPR', '0601', 'Verified filing', 'Minimum revenue',
    'Post-sale proxy (possible name match)', 'Already enriched']) {
    expect(row.getByText(text)).toBeVisible();
  }
  expect(screen.getByText('Post-sale proxy (registry record)')).toBeVisible();
  expect(screen.getByText('Unverified criteria: Minimum revenue.')).toBeVisible();
  expect(screen.queryByRole('button', {name: 'Load more'})).not.toBeInTheDocument();
});

test('load more preserves selection and sends registry identities and verbatim fields to quote and run', async () => {
  const first = company(1, {name: 'Acme HVAC', state: 'fl'});
  const second = company(2, {name: 'Bayside HVAC', state: ''});
  const searches = [page([first], 'next'), page([second])];
  const calls = fakeApi({
    ...sessionRoutes, [discovery]: () => searches.shift()!,
    [quoteRoute]: () => json(quote), [runRoute]: () => json(result),
  });
  renderApp(detailPath + '/discover');
  const acme = await screen.findByRole('checkbox', {name: 'Select Acme HVAC from Florida DBPR'});
  expect(screen.getByRole('button', {name: 'Get quote'})).toBeDisabled();
  fireEvent.click(acme);
  fireEvent.click(screen.getByRole('button', {name: 'Load more'}));
  const bayside = await screen.findByRole('checkbox', {name: 'Select Bayside HVAC from Florida DBPR'});
  expect(acme).toBeChecked();
  expect(within(bayside.closest('tr')!).getByText('Unknown')).toBeVisible();
  fireEvent.click(bayside);
  expect(screen.getByText(/2 selected/)).toBeVisible();
  fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
  fireEvent.click(await screen.findByRole('button', {name: 'Run enrichment'}));
  await screen.findByRole('heading', {name: 'Run result'});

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
});

test('selection stops at 500 and a deselection makes room for another company', async () => {
  const calls = fakeApi({
    ...sessionRoutes,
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
      fireEvent.click(screen.getByRole('button', {name: 'Select loaded companies'}));
      fireEvent.click(screen.getByRole('button', {name: 'Load more'}));
    }
  }
  expect(screen.getByText(/500 selected.*Selection limit reached/)).toBeVisible();
  const last = screen.getByLabelText('Select Company 501 from Florida DBPR');
  expect(last).toBeDisabled();
  fireEvent.click(screen.getByLabelText('Select Company 1 from Florida DBPR'));
  expect(last).toBeEnabled();
  fireEvent.click(last);
  fireEvent.click(screen.getByRole('button', {name: 'Get quote'}));
  await screen.findByRole('heading', {name: 'Quote'});
  const sent = calls.find(req => req.url.endsWith('/enrichment/quote'))!;
  const {candidates} = await sent.json() as {candidates: {ref: string}[]};
  expect(candidates.map(row => row.ref)).toEqual(Array.from({length: 500}, (_, offset) => uuid(offset + 2)));
}, 15000);

test('applying filters announces the reset, ignores old pages and explains empty results', async () => {
  const old = deferredResponse();
  const responses = [page([company(1)], 'more'), old.response, page([])];
  const calls = fakeApi({...sessionRoutes, [discovery]: () => responses.shift()!}, {ignoreAbort: true});
  renderApp(detailPath + '/discover');
  const row = await screen.findByRole('checkbox', {name: 'Select Company 1 from Florida DBPR'});
  fireEvent.click(row);
  fireEvent.click(screen.getByRole('button', {name: 'Load more'}));

  fireEvent.click(screen.getByLabelText('Florida Sunbiz'));
  fireEvent.change(screen.getByLabelText('City'), {target: {value: ' Miami '}});
  fireEvent.change(screen.getByLabelText('License codes (comma-separated)'), {target: {value: '0601, 0602'}});
  fireEvent.click(screen.getByLabelText('Post-sale proxies only'));
  expect(row).toBeChecked();
  const search = screen.getByRole('button', {name: 'Search registry'});
  expect(search).toHaveAccessibleDescription('Starting a new search clears your selection.');
  fireEvent.click(search);

  await screen.findByText(/No companies match the selected registry filters/);
  expect(screen.getByText('Buy-Box filters applied: Allowed states.')).toBeVisible();
  expect(screen.getByRole('button', {name: 'Get quote'})).toBeDisabled();
  const searches = calls.filter(req => req.url.endsWith('/discovery/candidates'));
  expect(searches[1]!.signal.aborted).toBe(true);
  expect(await searches[2]!.json()).toEqual({
    buy_box_id: id, sources: ['sam', 'fl_dbpr', 'fl_sunbiz'], city: 'Miami',
    license_types: ['0601', '0602'], proxy_only: true,
  });
  await act(async () => { old.resolve(page([company(2)])); });
  expect(screen.queryByRole('table', {name: 'Registry companies'})).not.toBeInTheDocument();
  expect(screen.getByText(/No companies match/)).toBeVisible();
});

test.each([false, true])('busy keeps the selection and key with prior uncertainty %s', async unknown => {
  let shortfall = 0;
  const responses = [busy(), json(result)];
  if (unknown) responses.unshift(apiError(502, 'core_unavailable', 'Core unavailable'));
  const calls = fakeApi({
    ...sessionRoutes, [discovery]: () => page([company(1)]),
    [quoteRoute]: () => json({...quote, shortfall, credits_available: shortfall ? 0 : 100}),
    [runRoute]: () => responses.shift()!,
  });
  renderApp(detailPath + '/discover');
  const row = await screen.findByRole('checkbox', {name: 'Select Company 1 from Florida DBPR'});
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
