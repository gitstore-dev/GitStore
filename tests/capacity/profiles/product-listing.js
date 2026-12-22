// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

import execution from 'k6/execution';
import { SharedArray } from 'k6/data';
import { sha256 } from 'k6/crypto';
import { Counter, Rate } from 'k6/metrics';
import { env } from '../lib/config.js';
import { graphql } from '../lib/graphql.js';

const maxExpectedPages = 100000;
const maxExpectedPageIndexBytes = 16 * 1024 * 1024;
const maxProductCursorBytes = Math.ceil(16 * 1024 * 8 / 6) + 1 + Math.ceil(32 * 8 / 6);
const utf8Encoder = new TextEncoder();
const endpoints = [
  env('PRODUCT_CAPACITY_API_A'),
  env('PRODUCT_CAPACITY_API_B'),
];
const expectedProcessIDs = [
  env('PRODUCT_CAPACITY_PROCESS_INSTANCE_ID_A', ''),
  env('PRODUCT_CAPACITY_PROCESS_INSTANCE_ID_B', ''),
];
const processInstanceHeader = 'X-Gitstore-Process-Instance-Id';
const namespace = env('PRODUCT_CAPACITY_NAMESPACE');
const token = env('CAPACITY_TOKEN');
const diagnosticTokenFile = env('CAPACITY_DIAGNOSTIC_TOKEN_FILE');
if (!diagnosticTokenFile) {
  throw new Error('Product listing requires the private profiling diagnostic token file');
}
const diagnosticToken = open(diagnosticTokenFile).replace(/\r?\n$/, '');
if (!diagnosticToken || /\s/.test(diagnosticToken)) {
  throw new Error('Product listing profiling diagnostic token file is empty or malformed');
}
const expectedPages = new SharedArray('product listing expected page identities', () => {
  const indexData = open(env('PRODUCT_CAPACITY_PAGE_INDEX'));
  if (sha256(indexData, 'hex') !== env('PRODUCT_CAPACITY_PAGE_INDEX_SHA256')) {
    throw new Error('Product listing expected page index does not match the acknowledged full-dataset proof');
  }
  const index = JSON.parse(indexData);
  if (!Array.isArray(index) || index.length === 0 || index.length > maxExpectedPages) {
    throw new Error('Product listing expected page index is empty or saturated');
  }
  let previousKey = null;
  let hasRoot = false;
  const rootKey = sha256(`${namespace}\u0000`, 'hex');
  for (const page of index) {
    if (!page || page.namespace !== namespace ||
        typeof page.lookupKey !== 'string' || !/^[0-9a-f]{64}$/.test(page.lookupKey) ||
        typeof page.identityCursorDigest !== 'string' ||
        !/^[0-9a-f]{64}$/.test(page.identityCursorDigest) ||
        !Number.isInteger(page.count) || page.count < 1 || page.count > 250 ||
        typeof page.hasNextPage !== 'boolean' ||
        typeof page.endCursorSHA256 !== 'string' || !/^[0-9a-f]{64}$/.test(page.endCursorSHA256)) {
      throw new Error('Product listing expected page index is malformed');
    }
    if (previousKey !== null && page.lookupKey <= previousKey) {
      throw new Error('Product listing expected page index is not strictly sorted');
    }
    previousKey = page.lookupKey;
    if (page.lookupKey === rootKey) hasRoot = true;
  }
  if (!hasRoot) throw new Error('Product listing expected page index has no namespace root');
  if (utf8Encoder.encode(indexData).length > maxExpectedPageIndexBytes) {
    throw new Error('Product listing expected page index exceeds its byte bound');
  }
  return index;
});
const requests = new Counter('product_listing_requests');
const requestsAPIa = new Counter('product_listing_requests_api_a');
const requestsAPIb = new Counter('product_listing_requests_api_b');
const validPages = new Counter('product_listing_valid_pages');
const requestErrorRate = new Rate('product_listing_request_error_rate');
const requestErrorRateAPIa = new Rate('product_listing_request_error_rate_api_a');
const requestErrorRateAPIb = new Rate('product_listing_request_error_rate_api_b');
const pageCorrectness = new Rate('product_listing_page_correctness');
const unknownPageCursor = new Counter('product_listing_unknown_page_cursor');
const pageSizeSaturation = new Counter('product_listing_page_size_saturation');
const processIdentityMissing = new Counter('product_listing_process_identity_missing');
const processIdentityMismatch = new Counter('product_listing_process_identity_mismatch');
const rows = new Counter('product_listing_rows');
const pageSize = 250;

if (endpoints[0] === endpoints[1]) {
  throw new Error('Product listing requires two distinct API replicas');
}
if (!endpoints.every((endpoint) => endpoint.endsWith('/admin/graphql'))) {
  throw new Error('Product listing API values must be complete /admin/graphql URLs');
}

export const options = {
  scenarios: {
    product_listing: {
      executor: 'constant-arrival-rate',
      rate: 20,
      timeUnit: '1s',
      duration: '30m',
      preAllocatedVUs: 100,
      maxVUs: 200,
      gracefulStop: '30s',
    },
  },
  summaryTrendStats: ['min', 'avg', 'max', 'p(95)', 'p(99)'],
  thresholds: {
    dropped_iterations: ['count==0'],
    http_req_failed: ['rate<0.001'],
    'http_req_failed{replica:0}': ['rate<0.001'],
    'http_req_failed{replica:1}': ['rate<0.001'],
    http_req_duration: ['p(95)<=1000', 'p(99)<=3000'],
    'http_req_duration{replica:0}': ['p(95)<=1000', 'p(99)<=3000'],
    'http_req_duration{replica:1}': ['p(95)<=1000', 'p(99)<=3000'],
    http_reqs: ['count==36000'],
    product_listing_requests: ['count==36000'],
    product_listing_requests_api_a: ['count==18000'],
    product_listing_requests_api_b: ['count==18000'],
    product_listing_request_error_rate: ['rate<0.001'],
    product_listing_request_error_rate_api_a: ['rate<0.001'],
    product_listing_request_error_rate_api_b: ['rate<0.001'],
    product_listing_page_correctness: ['rate==1'],
    product_listing_unknown_page_cursor: ['count==0'],
    product_listing_page_size_saturation: ['count==0'],
    product_listing_process_identity_missing: ['count==0'],
    product_listing_process_identity_mismatch: ['count==0'],
  },
};

let after = null;

function findExpectedPage(pageNamespace, incomingCursor) {
  const lookupKey = sha256(`${pageNamespace}\u0000${incomingCursor}`, 'hex');
  let low = 0;
  let high = expectedPages.length - 1;
  while (low <= high) {
    const middle = Math.floor((low + high) / 2);
    const candidate = expectedPages[middle];
    const comparison = candidate.lookupKey < lookupKey ? -1 :
      candidate.lookupKey > lookupKey ? 1 : 0;
    if (comparison === 0) return candidate;
    if (comparison < 0) low = middle + 1;
    else high = middle - 1;
  }
  return null;
}

function identityCursorDigest(identities) {
  let payload = '';
  for (const tuple of identities) {
    for (const value of tuple) {
      const bytes = utf8Encoder.encode(value);
      let encoded = '';
      for (const byte of bytes) encoded += byte.toString(16).padStart(2, '0');
      payload += `${bytes.length}:${encoded};`;
    }
  }
  return sha256(payload, 'hex');
}

export default function () {
  unknownPageCursor.add(0);
  pageSizeSaturation.add(0);
  const iteration = execution.scenario.iterationInTest;
  const replica = iteration % endpoints.length;
  const variables = { namespace, first: pageSize };
  if (after !== null) {
    variables.after = after;
  }
  requests.add(1);
  if (replica === 0) requestsAPIa.add(1);
  else requestsAPIb.add(1);

  const result = graphql(endpoints[replica], token, `query(
    $namespace: String!, $first: Int!, $after: String
  ) {
    products(namespace: $namespace, first: $first, after: $after) {
      edges {
        cursor
        node { metadata { uid namespace name } }
      }
      pageInfo { endCursor hasNextPage }
    }
  }`, variables, { operation: 'productListing', replica: `${replica}` }, {
    'X-Gitstore-Diagnostic-Token': diagnosticToken,
  });

  const responseHeaders = result.response?.headers || {};
  processIdentityMissing.add(0);
  processIdentityMismatch.add(0);
  const responseHeaderKey = Object.keys(responseHeaders).find(
    (key) => key.toLowerCase() === processInstanceHeader.toLowerCase()
  );
  const responseProcessID = responseHeaderKey ? responseHeaders[responseHeaderKey] : '';
  if (!responseProcessID) {
    processIdentityMissing.add(1);
  } else if (responseProcessID !== expectedProcessIDs[replica]) {
    processIdentityMismatch.add(1);
  }
  const identityValid = expectedProcessIDs[replica] &&
    responseProcessID === expectedProcessIDs[replica];

  if (!identityValid) {
    pageCorrectness.add(false);
  }

  const responseOK = identityValid &&
    result.response.status >= 200 && result.response.status < 300 &&
    !result.body.errors && result.body?.data?.products;
  requestErrorRate.add(!responseOK);
  if (replica === 0) requestErrorRateAPIa.add(!responseOK);
  else requestErrorRateAPIb.add(!responseOK);
  if (!responseOK) {
    pageCorrectness.add(false);
    return;
  }

  const page = result.body.data.products;
  const edges = page?.edges;
  const pageInfo = page?.pageInfo;
  const expected = findExpectedPage(namespace, after ?? '');
  if (!expected) unknownPageCursor.add(1);
  let valid = expected && Array.isArray(edges) && edges.length === expected.count &&
    edges.length > 0 && edges.length <= pageSize &&
    pageInfo && typeof pageInfo.hasNextPage === 'boolean' &&
    pageInfo.hasNextPage === expected.hasNextPage &&
    typeof pageInfo.endCursor === 'string' &&
    utf8Encoder.encode(pageInfo.endCursor).length <= maxProductCursorBytes &&
    sha256(pageInfo.endCursor, 'hex') === expected.endCursorSHA256 &&
    edges[edges.length - 1]?.cursor === pageInfo.endCursor;
  if (Array.isArray(edges) && edges.length > pageSize) {
    pageSizeSaturation.add(1);
  }
  const identities = [];
  if (valid) {
    for (const edge of edges) {
      const metadata = edge?.node?.metadata;
      if (!metadata || metadata.namespace !== namespace ||
          typeof metadata.uid !== 'string' || metadata.uid.length === 0 ||
          typeof metadata.name !== 'string' || metadata.name.length === 0 ||
          typeof edge.cursor !== 'string' || edge.cursor.length === 0 ||
          utf8Encoder.encode(edge.cursor).length > maxProductCursorBytes) {
        valid = false;
        break;
      }
      identities.push([metadata.uid, metadata.name, edge.cursor]);
    }
  }
  if (valid) {
    valid = identityCursorDigest(identities) === expected.identityCursorDigest;
  }

  if (!valid) {
    pageCorrectness.add(false);
    after = null;
    return;
  }

  pageCorrectness.add(true);
  validPages.add(1);
  rows.add(edges.length);
  after = expected.hasNextPage ? pageInfo.endCursor : null;
}
