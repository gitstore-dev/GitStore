// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Spec 068 membership-storage evidence workload (contracts/storage-evidence.md).
// One acknowledged dataset is seeded through the API, expected membership is
// computed here independently of every server implementation, and each
// candidate is measured against it:
//
//   live-scan             collection.products paging (the live selector scan)
//   controller-projection status.resolved.memberCount published by the reconciler
//   inverted-index        diagnostic in-memory prototype
//                         (tests/integration/cmd/collection-index-candidate),
//                         used when COLLECTION_CAPACITY_INDEX_URL is set
//   external-search       a Meilisearch instance, used when
//                         COLLECTION_CAPACITY_SEARCH_URL (and optionally
//                         COLLECTION_CAPACITY_SEARCH_KEY) is set
//
// A candidate whose endpoint is not configured is recorded as unavailable so
// the evidence review cannot silently omit it. The prototypes are in-memory or
// single-node diagnostics: they measure query shape and cost on the shared
// dataset, not durability, repair or distributed behavior. A diagnostic run on
// a small dataset is not qualification.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { env, integer } from '../lib/config.js';
import { graphql } from '../lib/graphql.js';

const api = __ENV.PRODUCT_CAPACITY_API_A || env('CAPACITY_API_A');
const token = env('CAPACITY_TOKEN');
const namespace = __ENV.COLLECTION_CAPACITY_NAMESPACE || 'default';
const products = integer('COLLECTION_CAPACITY_PRODUCTS', 24);
const convergenceSeconds = integer('COLLECTION_CAPACITY_CONVERGENCE_SECONDS', 60);
const indexUrl = __ENV.COLLECTION_CAPACITY_INDEX_URL || '';
const searchUrl = __ENV.COLLECTION_CAPACITY_SEARCH_URL || '';
const searchKey = __ENV.COLLECTION_CAPACITY_SEARCH_KEY || '';
const run = `${Date.now()}`.slice(-8);

const seeded = new Counter('collection_lifecycle_seeded_products');
const collectionsSeeded = new Counter('collection_lifecycle_seeded_collections');
const liveScanChecks = new Counter('collection_lifecycle_live_scan_checks');
const liveScanMismatches = new Counter('collection_lifecycle_live_scan_mismatches');
const liveScanMs = new Trend('collection_lifecycle_live_scan_ms', true);
const projectionConverged = new Counter('collection_lifecycle_projection_converged');
const projectionTimeouts = new Counter('collection_lifecycle_projection_timeouts');
const projectionMs = new Trend('collection_lifecycle_projection_freshness_ms', true);
const indexChecks = new Counter('collection_lifecycle_inverted_index_checks');
const indexMismatches = new Counter('collection_lifecycle_inverted_index_mismatches');
const indexMs = new Trend('collection_lifecycle_inverted_index_ms', true);
const indexLoadMs = new Trend('collection_lifecycle_inverted_index_load_ms', true);
const indexHeapBytes = new Trend('collection_lifecycle_inverted_index_heap_bytes');
const searchChecks = new Counter('collection_lifecycle_external_search_checks');
const searchMismatches = new Counter('collection_lifecycle_external_search_mismatches');
const searchMs = new Trend('collection_lifecycle_external_search_ms', true);
const searchLoadMs = new Trend('collection_lifecycle_external_search_load_ms', true);
const invertedIndexUnavailable = new Counter('collection_lifecycle_inverted_index_unavailable');
const externalSearchUnavailable = new Counter('collection_lifecycle_external_search_unavailable');

export const options = {
  scenarios: {
    evidence: {
      executor: 'per-vu-iterations',
      vus: 1,
      iterations: 1,
      maxDuration: `${60 * 60}s`,
    },
  },
  thresholds: {
    checks: ['rate==1'],
    http_req_failed: ['rate<0.001'],
  },
};

// Label model: tier cycles through three values, region is a hot label on most
// products, and only every seventh product has a lane. Selectors cover
// positive, negative and mixed forms, plus a selector that matches nothing.
const tiers = ['gold', 'silver', 'bronze'];
function labelsFor(i) {
  // Every run labels its Products with a run id and scopes every selector to
  // it, so earlier runs' Products in the same namespace cannot change counts.
  const labels = { run, tier: tiers[i % tiers.length] };
  if (i % 10 !== 0) labels.region = 'eu';
  if (i % 7 === 0) labels.lane = `l${i % 3}`;
  return labels;
}

const cases = [
  { name: 'positive', selector: { matchLabels: { tier: 'gold' } },
    matches: (l) => l.tier === 'gold' },
  { name: 'hot', selector: { matchLabels: { region: 'eu' } },
    matches: (l) => l.region === 'eu' },
  { name: 'negative', selector: { matchExpressions: [{ key: 'lane', operator: 'DOES_NOT_EXIST' }] },
    matches: (l) => !('lane' in l) },
  { name: 'not-in', selector: { matchExpressions: [{ key: 'tier', operator: 'NOT_IN', values: ['gold', 'silver'] }] },
    matches: (l) => !['gold', 'silver'].includes(l.tier) },
  { name: 'mixed', selector: { matchLabels: { region: 'eu' }, matchExpressions: [
      { key: 'tier', operator: 'IN', values: ['gold', 'bronze'] }, { key: 'lane', operator: 'EXISTS' }] },
    matches: (l) => l.region === 'eu' && ['gold', 'bronze'].includes(l.tier) && 'lane' in l },
  { name: 'empty-result', selector: { matchLabels: { tier: 'platinum' } },
    matches: () => false },
];
for (const c of cases) {
  c.selector = { ...c.selector, matchLabels: { ...(c.selector.matchLabels || {}), run } };
}

function ok({ response, body }) {
  return response.status >= 200 && response.status < 300 && !body.errors;
}

function liveScanCount(name) {
  let count = 0;
  let after = null;
  for (;;) {
    const result = graphql(api, token, `query($namespace: String!, $name: String!, $after: String) {
      collection(by: { namespacePath: { namespace: $namespace, name: $name } }) {
        products(first: 100, after: $after) { edges { node { id } } pageInfo { hasNextPage endCursor } }
      }
    }`, { namespace, name, after }, { operation: 'collectionLifecycleLiveScan' });
    if (!ok(result) || !result.body.data || !result.body.data.collection) return -1;
    const page = result.body.data.collection.products;
    count += page.edges.length;
    if (!page.pageInfo.hasNextPage) return count;
    after = page.pageInfo.endCursor;
  }
}

function projectionCount(name) {
  const result = graphql(api, token, `query($namespace: String!, $name: String!) {
    collection(by: { namespacePath: { namespace: $namespace, name: $name } }) {
      status { resolved { memberCount } }
    }
  }`, { namespace, name }, { operation: 'collectionLifecycleProjection' });
  if (!ok(result) || !result.body.data || !result.body.data.collection) return -1;
  const resolved = result.body.data.collection.status.resolved;
  return resolved ? resolved.memberCount : -1;
}

function post(url, body, headers = {}, tags = {}) {
  const response = http.post(url, JSON.stringify(body), { headers: { 'Content-Type': 'application/json', ...headers }, tags });
  let parsed = null;
  try { parsed = response.json(); } catch (_) { /* non-JSON */ }
  return { response, body: parsed };
}

// Meilisearch filter for a selector. Keys are the simple label keys of this
// workload; a key containing a dot or other filter syntax is out of scope.
function searchFilter(selector) {
  const quote = (v) => JSON.stringify(v);
  const parts = Object.entries(selector.matchLabels || {}).map(([k, v]) => `labels.${k} = ${quote(v)}`);
  for (const r of selector.matchExpressions || []) {
    const list = (r.values || []).map(quote).join(', ');
    if (r.operator === 'IN') parts.push(`labels.${r.key} IN [${list}]`);
    else if (r.operator === 'NOT_IN') parts.push(`labels.${r.key} NOT IN [${list}]`);
    else if (r.operator === 'EXISTS') parts.push(`labels.${r.key} EXISTS`);
    else if (r.operator === 'DOES_NOT_EXIST') parts.push(`NOT labels.${r.key} EXISTS`);
  }
  return parts.join(' AND ');
}

function searchRequest(method, path, body) {
  const headers = { 'Content-Type': 'application/json' };
  if (searchKey) headers.Authorization = `Bearer ${searchKey}`;
  return http.request(method, `${searchUrl}${path}`, body === undefined ? null : JSON.stringify(body), { headers, tags: { operation: 'collectionLifecycleSearch' } });
}

function waitForSearchTask(response) {
  const taskUid = response.json().taskUid;
  // Poll every 50 ms for up to five minutes; indexing time grows with dataset size.
  for (let i = 0; i < 6000; i++) {
    const task = searchRequest('GET', `/tasks/${taskUid}`).json();
    if (task.status === 'succeeded') return true;
    if (task.status === 'failed' || task.status === 'canceled') return false;
    sleep(0.05);
  }
  return false;
}

export default function () {
  const productLabels = [];
  const productNames = [];
  for (let i = 0; i < products; i++) {
    const labels = labelsFor(i);
    productLabels.push(labels);
    const name = `cap-col-${run}-p${i}`;
    productNames.push(`cap-col-${run}-p${i}`);
    const created = graphql(api, token, `mutation($input: CreateProductInput!) {
      createProduct(input: $input) { product { id } }
    }`, { input: {
      apiVersion: 'catalog.gitstore.dev/v1beta1', kind: 'Product',
      metadata: { namespace, name, labels }, spec: { title: name },
    } }, { operation: 'collectionLifecycleSeedProduct' });
    if (check(created, { 'Collection lifecycle Product seed is admitted': ok })) seeded.add(1);
  }

  // Load the same acknowledged dataset into each configured prototype.
  const searchIndex = `collection-capacity-${run}`;
  if (indexUrl) {
    const loadStart = Date.now();
    productNames.forEach((name, i) => {
      const r = http.put(`${indexUrl}/products/${name}`, JSON.stringify({ labels: productLabels[i] }),
        { headers: { 'Content-Type': 'application/json' }, tags: { operation: 'collectionLifecycleIndexLoad' } });
      check(r, { 'Collection lifecycle inverted index accepts a Product': (res) => res.status === 204 });
    });
    indexLoadMs.add(Date.now() - loadStart);
    const stats = http.get(`${indexUrl}/stats`).json();
    indexHeapBytes.add(stats.heapBytes);
  }
  if (searchUrl) {
    const loadStart = Date.now();
    const made = searchRequest('POST', '/indexes', { uid: searchIndex, primaryKey: 'id' });
    const ready = check(made, { 'Collection lifecycle search index is created': (res) => res.status === 202 && waitForSearchTask(res) });
    if (ready) {
      const settings = searchRequest('PATCH', `/indexes/${searchIndex}/settings`, {
        filterableAttributes: ['labels'],
        // totalHits is capped by maxTotalHits (default 1000); raise it above the dataset.
        pagination: { maxTotalHits: Math.max(products, 1000) * 10 },
      });
      check(settings, { 'Collection lifecycle search filters are configured': (res) => res.status === 202 && waitForSearchTask(res) });
      for (let at = 0; at < products; at += 500) {
        const docs = productNames.slice(at, at + 500).map((name, j) => ({ id: name, labels: productLabels[at + j] }));
        const added = searchRequest('POST', `/indexes/${searchIndex}/documents`, docs);
        check(added, { 'Collection lifecycle search documents are indexed': (res) => res.status === 202 && waitForSearchTask(res) });
      }
    }
    searchLoadMs.add(Date.now() - loadStart);
  }

  const started = Date.now();
  const names = [];
  for (const c of cases) {
    const name = `cap-col-${run}-${c.name}`;
    names.push(name);
    const created = graphql(api, token, `mutation($input: CreateCollectionInput!) {
      createCollection(input: $input) { collection { id } }
    }`, { input: {
      metadata: { namespace, name },
      spec: { title: name, selector: c.selector },
    } }, { operation: 'collectionLifecycleSeedCollection' });
    if (check(created, { 'Collection lifecycle Collection seed is admitted': ok })) collectionsSeeded.add(1);
  }

  cases.forEach((c, index) => {
    const expected = productLabels.filter(c.matches).length;
    const name = names[index];

    // Controller projection: freshness is the time from the acknowledged seed
    // to the published count equalling the independently expected count.
    let converged = false;
    while ((Date.now() - started) / 1000 < convergenceSeconds) {
      if (projectionCount(name) === expected) { converged = true; break; }
      sleep(0.1);
    }
    if (converged) {
      projectionConverged.add(1);
      projectionMs.add(Date.now() - started);
    } else {
      projectionTimeouts.add(1);
    }
    check(converged, { 'Collection lifecycle projection converges to the expected count': (v) => v });

    // Live scan: correctness and latency of one full paged evaluation.
    const scanStart = Date.now();
    const count = liveScanCount(name);
    liveScanMs.add(Date.now() - scanStart);
    liveScanChecks.add(1);
    if (count !== expected) liveScanMismatches.add(1);
    check(count, { 'Collection lifecycle live scan equals the expected count': (v) => v === expected });
  });

  // Prototype candidates: one query per Collection against the same dataset.
  cases.forEach((c) => {
    const expected = productLabels.filter(c.matches).length;
    if (indexUrl) {
      const begin = Date.now();
      const result = post(`${indexUrl}/members`, c.selector, {}, { operation: 'collectionLifecycleIndexQuery' });
      indexMs.add(Date.now() - begin);
      indexChecks.add(1);
      const count = result.body ? result.body.count : -1;
      if (count !== expected) indexMismatches.add(1);
      check(count, { 'Collection lifecycle inverted index equals the expected count': (v) => v === expected });
    }
    if (searchUrl) {
      const begin = Date.now();
      const filter = searchFilter(c.selector);
      const response = searchRequest('POST', `/indexes/${searchIndex}/search`, { q: '', filter, hitsPerPage: 1 });
      searchMs.add(Date.now() - begin);
      searchChecks.add(1);
      let count = -1;
      try { count = response.json().totalHits; } catch (_) { /* leave -1 */ }
      if (count !== expected) { searchMismatches.add(1); console.log(`external search mismatch: filter=${filter} got=${count} want=${expected}`); }
      check(count, { 'Collection lifecycle external search equals the expected count': (v) => v === expected });
    }
  });
  if (searchUrl) searchRequest('DELETE', `/indexes/${searchIndex}`);
  if (indexUrl) productNames.forEach((name) => http.del(`${indexUrl}/products/${name}`, null, { tags: { operation: 'collectionLifecycleIndexCleanup' } }));

  if (!indexUrl) invertedIndexUnavailable.add(1);
  if (!searchUrl) externalSearchUnavailable.add(1);
}
