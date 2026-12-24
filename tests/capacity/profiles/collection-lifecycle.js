// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Spec 068 membership-storage evidence workload (contracts/storage-evidence.md).
// One acknowledged dataset is seeded through the API, expected membership is
// computed here independently of every server implementation, and each
// candidate is measured against it:
//
//   live-scan             collection.products paging (the live selector scan)
//   controller-projection status.resolved.memberCount published by the reconciler
//   inverted-index        no prototype exists; recorded as unavailable
//   external-search       no prototype exists; recorded as unavailable
//
// Unavailable candidates are recorded explicitly so the evidence review cannot
// silently omit them. A diagnostic run on a small dataset is not qualification.
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { env, integer } from '../lib/config.js';
import { graphql } from '../lib/graphql.js';

const api = __ENV.PRODUCT_CAPACITY_API_A || env('CAPACITY_API_A');
const token = env('CAPACITY_TOKEN');
const namespace = __ENV.COLLECTION_CAPACITY_NAMESPACE || 'default';
const products = integer('COLLECTION_CAPACITY_PRODUCTS', 24);
const convergenceSeconds = integer('COLLECTION_CAPACITY_CONVERGENCE_SECONDS', 60);
const run = `${Date.now()}`.slice(-8);

const seeded = new Counter('collection_lifecycle_seeded_products');
const collectionsSeeded = new Counter('collection_lifecycle_seeded_collections');
const liveScanChecks = new Counter('collection_lifecycle_live_scan_checks');
const liveScanMismatches = new Counter('collection_lifecycle_live_scan_mismatches');
const liveScanMs = new Trend('collection_lifecycle_live_scan_ms', true);
const projectionConverged = new Counter('collection_lifecycle_projection_converged');
const projectionTimeouts = new Counter('collection_lifecycle_projection_timeouts');
const projectionMs = new Trend('collection_lifecycle_projection_freshness_ms', true);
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
  const labels = { tier: tiers[i % tiers.length] };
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

export default function () {
  const productLabels = [];
  for (let i = 0; i < products; i++) {
    const labels = labelsFor(i);
    productLabels.push(labels);
    const name = `cap-col-${run}-p${i}`;
    const created = graphql(api, token, `mutation($input: CreateProductInput!) {
      createProduct(input: $input) { product { id } }
    }`, { input: {
      apiVersion: 'catalog.gitstore.dev/v1beta1', kind: 'Product',
      metadata: { namespace, name, labels }, spec: { title: name },
    } }, { operation: 'collectionLifecycleSeedProduct' });
    if (check(created, { 'Collection lifecycle Product seed is admitted': ok })) seeded.add(1);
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

  invertedIndexUnavailable.add(1);
  externalSearchUnavailable.add(1);
}
