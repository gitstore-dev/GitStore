#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
. "${root}/tests/capacity/lib/graphql-response.sh"
evidence="${1:?evidence directory is required}"

summary="${evidence}/summary.json"
before="${evidence}/product-listing-dataset-before.json"
after="${evidence}/product-listing-dataset-after.json"
page_index_before="${evidence}/product-listing-page-index-before.json"
page_index_after="${evidence}/product-listing-page-index-after.json"
bindings="${evidence}/api-endpoint-bindings.json"
processes="${evidence}/api-processes.json"
identity_before="${evidence}/api-process-identities.json"
[[ -r "${summary}" && -r "${before}" && -r "${page_index_before}" &&
   -r "${bindings}" && -r "${processes}" && -r "${identity_before}" ]] || {
  echo "Product listing evidence is incomplete" >&2
  exit 2
}
[[ "${CAPACITY_DIAGNOSTIC_TOKEN_FILE:-}" == /* &&
   -f "${CAPACITY_DIAGNOSTIC_TOKEN_FILE}" &&
   -r "${CAPACITY_DIAGNOSTIC_TOKEN_FILE}" &&
   ! -L "${CAPACITY_DIAGNOSTIC_TOKEN_FILE}" ]] || {
  echo "Product listing requires the private profiling diagnostic token file" >&2
  exit 2
}
diagnostic_token="$(<"${CAPACITY_DIAGNOSTIC_TOKEN_FILE}")"
[[ -n "${diagnostic_token}" ]] || {
  echo "Product listing diagnostic token file is empty" >&2
  exit 2
}

jq -en --slurpfile processes "${processes}" --slurpfile bindings "${bindings}" '
  def compatible_host_ip($peer; $host_ip):
    if $peer == "127.0.0.1" then
      $host_ip == "127.0.0.1" or $host_ip == "0.0.0.0"
    elif $peer == "::1" then
      $host_ip == "::1" or $host_ip == "::"
    else false end;
  def allowed_loopback_host($host; $peer):
    $host == "localhost" or
    ($host == "127.0.0.1" and $peer == "127.0.0.1") or
    ($host == "[::1]" and $peer == "::1");
  $bindings[0].schemaVersion == 1 and
  ($bindings[0].endpointBackends | length) == 2 and
  ([$bindings[0].endpointBackends[].endpointIndex] | sort) == [1,2] and
  ([$bindings[0].endpointBackends[].containerId] | unique | length) == 2 and
  all($bindings[0].endpointBackends[];
    . as $binding |
    [$processes[0][] | select(.Id == $binding.containerId and
      .Name == ("/" + $binding.containerName))] as $matches |
    ($matches | length) == 1 and
    ($binding.peerIP | strings | length) > 0 and
    if $binding.bindingMethod == "container-network-ip" then
      $binding.publishedMapping == null and
      any($matches[0].NetworkSettings.Networks[]?;
        .IPAddress == $binding.peerIP or .GlobalIPv6Address == $binding.peerIP)
    elif $binding.bindingMethod == "published-loopback-port" then
      ($binding.peerIP == "127.0.0.1" or $binding.peerIP == "::1") and
      allowed_loopback_host($binding.host; $binding.peerIP) and
      ($binding.publishedMapping | type) == "object" and
      $binding.publishedMapping.protocol == "tcp" and
      ($binding.publishedMapping.containerPortKey | strings | test("^[0-9]+/tcp$")) and
      $binding.publishedMapping.containerPortKey ==
        (($binding.publishedMapping.containerPortKey | split("/") | .[0]) + "/tcp") and
      $binding.publishedMapping.hostPort == $binding.endpointPort and
      compatible_host_ip($binding.peerIP; $binding.publishedMapping.hostIP) and
      any(($matches[0].NetworkSettings.Ports // {}) | to_entries[];
        . as $mapping |
        $mapping.key == $binding.publishedMapping.containerPortKey and
        any($mapping.value[]?;
          .HostIp == $binding.publishedMapping.hostIP and
          .HostPort == $binding.endpointPort))
    else false end
  )
' >/dev/null || {
  echo "Product listing endpoint-to-backend evidence is invalid" >&2
  exit 1
}

identity_json='[]'
while read -r identity; do
  endpoint="$(jq -er '.endpoint' <<<"${identity}")"
  container="$(jq -er '.container' <<<"${identity}")"
  before_id="$(jq -er '.processInstanceID' <<<"${identity}")"
  before_start="$(jq -er '.processStartTimeSeconds' <<<"${identity}")"

  metrics="$(curl --fail --silent --show-error --max-time 5 "${endpoint%/}/metrics")" || {
    echo "Product listing post-load metrics probe failed" >&2
    exit 1
  }
  start="$(awk '$1 == "process_start_time_seconds" {print $2; exit}' <<<"${metrics}")"
  id="$(sed -n 's/^gitstore_api_process_instance_info{instance_id="\([^"]*\)"} [01]$/\1/p' <<<"${metrics}" | head -1)"
  container_metrics="$(docker exec "${container}" /app/api gitctl metrics)" || {
    echo "Product listing post-load container metrics probe failed" >&2
    exit 1
  }
  container_start="$(awk '$1 == "process_start_time_seconds" {print $2; exit}' <<<"${container_metrics}")"
  container_id="$(sed -n 's/^gitstore_api_process_instance_info{instance_id="\([^"]*\)"} [01]$/\1/p' <<<"${container_metrics}" | head -1)"
  [[ -n "${id}" && "${id}" == "${before_id}" && "${id}" == "${container_id}" &&
     "${start}" == "${before_start}" && "${start}" == "${container_start}" ]] || {
    echo "Product listing API process restarted, changed identity, or became mismatched with its owned container" >&2
    exit 1
  }

  header_file="${evidence}/graphql-post-$(jq -r '.endpoint' <<<"${identity}" | shasum -a 256 | awk '{print substr($1,1,8)}').headers"
  body_file="${evidence}/graphql-post-$(jq -r '.endpoint' <<<"${identity}" | shasum -a 256 | awk '{print substr($1,1,8)}').body.json"
  curl --fail --silent --show-error --max-time 10 -D "${header_file}" -o "${body_file}" \
    -H "Authorization: Bearer ${CAPACITY_TOKEN}" \
    -H "X-Gitstore-Diagnostic-Token: ${diagnostic_token}" \
    -H "Content-Type: application/json" \
    --data '{"query":"query($namespace:String!,$first:Int!){products(namespace:$namespace,first:$first){edges{cursor node{metadata{uid namespace name}}} pageInfo{endCursor hasNextPage}}}","variables":{"namespace":"'"${PRODUCT_CAPACITY_NAMESPACE}"'","first":1}}' \
    "${endpoint}" || {
    echo "Product listing post-load actual GraphQL probe failed" >&2
    exit 1
  }
  capacity_successful_product_graphql_response "${body_file}" || {
    echo "Product listing post-load GraphQL probe did not return a successful product query" >&2
    exit 1
  }
  response_id="$(capacity_response_header "${header_file}" "X-Gitstore-Process-Instance-Id")"
  [[ -n "${response_id}" && "${response_id}" == "${id}" ]] || {
    echo "Product listing post-load GraphQL response identity is missing or mismatched" >&2
    exit 1
  }
  identity_json="$(jq -c --arg endpoint "${endpoint}" --arg instance "${id}" \
    --arg start "${start}" --arg container "${container}" \
    '. + [{endpoint:$endpoint,processInstanceID:$instance,processStartTimeSeconds:($start|tonumber),container:$container}]' \
    <<<"${identity_json}")"
done < <(jq -c '.identities[]' "${identity_before}")
[[ "$(jq '[.[].processInstanceID] | unique | length' <<<"${identity_json}")" == 2 ]] || {
  echo "Product listing post-load process identities are missing or collapsed" >&2
  exit 1
}
jq -n --argjson identities "${identity_json}" '{schemaVersion:1,identities:$identities}' \
  >"${evidence}/api-process-identities-after.json"

PRODUCT_CAPACITY_DATASET_PHASE=after MODE=production GOWORK=off \
  go -C "${root}/tests/integration" test -count=1 -timeout=35m \
    -run '^TestProductListingCapacityDataset$' .
[[ -r "${after}" ]] || {
  echo "Product listing post-load dataset verification is missing" >&2
  exit 2
}
[[ -r "${page_index_after}" && ! -L "${page_index_before}" && ! -L "${page_index_after}" ]] || {
  echo "Product listing post-load expected page index is missing" >&2
  exit 2
}
page_indexes_semantically_equal() {
  local before="$1" after="$2"
  jq -e 'type == "array"' "${before}" >/dev/null &&
    jq -e 'type == "array"' "${after}" >/dev/null &&
    cmp -s <(jq -cS . "${before}") <(jq -cS . "${after}")
}

page_index_proofs_match_files() {
  local before="$1" after="$2" before_proof="$3" after_proof="$4"
  local before_digest after_digest
  before_digest="$(shasum -a 256 "${before}" | awk '{print $1}')" &&
    after_digest="$(shasum -a 256 "${after}" | awk '{print $1}')" || return 1
  jq -e --arg digest "${before_digest}" --slurpfile index "${before}" '
    .pageIdentityIndexSHA256 == $digest and
    (.pageIdentityIndexSHA256 | test("^[a-f0-9]{64}$")) and
    ($index[0] | length) == .proof.pages
  ' "${before_proof}" >/dev/null &&
    jq -e --arg digest "${after_digest}" --slurpfile index "${after}" '
      .pageIdentityIndexSHA256 == $digest and
      (.pageIdentityIndexSHA256 | test("^[a-f0-9]{64}$")) and
      ($index[0] | length) == .proof.pages
    ' "${after_proof}" >/dev/null
}

page_indexes_semantically_equal "${page_index_before}" "${page_index_after}" || {
  echo "Product listing expected page identities or cursor chain changed during load" >&2
  exit 1
}
page_index_proofs_match_files "${page_index_before}" "${page_index_after}" "${before}" "${after}" || {
  echo "Product listing page identity index is not bound to both acknowledged dataset proofs" >&2
  exit 1
}

jq -e '
  (.metrics.http_reqs.count // .metrics.http_reqs.values.count // 0) == 36000 and
  (.metrics.product_listing_requests.count // .metrics.product_listing_requests.values.count // 0) == 36000 and
  (.metrics.product_listing_valid_pages.count // .metrics.product_listing_valid_pages.values.count // 0) >= 35965 and
  (.metrics.product_listing_valid_pages.count // .metrics.product_listing_valid_pages.values.count // 0) <= 36000 and
  (.metrics.product_listing_requests_api_a.count // .metrics.product_listing_requests_api_a.values.count // 0) == 18000 and
  (.metrics.product_listing_requests_api_b.count // .metrics.product_listing_requests_api_b.values.count // 0) == 18000 and
  (.metrics.product_listing_request_error_rate.value // .metrics.product_listing_request_error_rate.values.rate // 1) < 0.001 and
  (.metrics.product_listing_request_error_rate_api_a.value // .metrics.product_listing_request_error_rate_api_a.values.rate // 1) < 0.001 and
  (.metrics.product_listing_request_error_rate_api_b.value // .metrics.product_listing_request_error_rate_api_b.values.rate // 1) < 0.001 and
  (.metrics.product_listing_page_correctness.value // .metrics.product_listing_page_correctness.values.rate // 0) == 1 and
  (.metrics.product_listing_unknown_page_cursor.count //
    .metrics.product_listing_unknown_page_cursor.values.count // 1) == 0 and
  (.metrics.product_listing_page_size_saturation.count //
    .metrics.product_listing_page_size_saturation.values.count // 1) == 0 and
  (.metrics.product_listing_process_identity_missing.count //
    .metrics.product_listing_process_identity_missing.values.count // 1) == 0 and
  (.metrics.product_listing_process_identity_mismatch.count //
    .metrics.product_listing_process_identity_mismatch.values.count // 1) == 0 and
  (.metrics.dropped_iterations.count // .metrics.dropped_iterations.value // .metrics.dropped_iterations.values.count // 1) == 0 and
  (.metrics.http_req_failed.value // .metrics.http_req_failed.values.rate // 1) < 0.001 and
  (.metrics.http_req_duration["p(95)"] // .metrics.http_req_duration.values["p(95)"] // 1e99) <= 1000 and
  (.metrics.http_req_duration["p(99)"] // .metrics.http_req_duration.values["p(99)"] // 1e99) <= 3000 and
  (.metrics["http_req_duration{replica:0}"]["p(95)"] // .metrics["http_req_duration{replica:0}"].values["p(95)"] // 1e99) <= 1000 and
  (.metrics["http_req_duration{replica:0}"]["p(99)"] // .metrics["http_req_duration{replica:0}"].values["p(99)"] // 1e99) <= 3000 and
  (.metrics["http_req_duration{replica:1}"]["p(95)"] // .metrics["http_req_duration{replica:1}"].values["p(95)"] // 1e99) <= 1000 and
  (.metrics["http_req_duration{replica:1}"]["p(99)"] // .metrics["http_req_duration{replica:1}"].values["p(99)"] // 1e99) <= 3000 and
  (.metrics["http_req_failed{replica:0}"].value // .metrics["http_req_failed{replica:0}"].values.rate // 1) < 0.001 and
  (.metrics["http_req_failed{replica:1}"].value // .metrics["http_req_failed{replica:1}"].values.rate // 1) < 0.001
' "${summary}" >/dev/null || {
  echo "Product listing missed the 20 requests/s, 30-minute latency, error, page-size, cursor, or correctness gates" >&2
  exit 1
}

jq -en --slurpfile before "${before}" --slurpfile after "${after}" '
  $before[0].proof.completedBeforeLoad == true and
  $after[0].proof.completedBeforeLoad == false and
  $before[0].mode == "production" and $after[0].mode == "production" and
  $before[0].manifestSHA256 == $after[0].manifestSHA256 and
  $before[0].setDigest == $after[0].setDigest and
  $before[0].proof.rows >= 5000000 and
  $before[0].proof.pageLimit == 250 and
  ($before[0].replicas | length) == 2 and
  ($after[0].replicas | length) == 2 and
  all($before[0].replicas[]; .pages == $before[0].proof.pages) and
  $after[0].proof.rows == $before[0].proof.rows and
  $after[0].proof.pageLimit == 250 and
  all($after[0].replicas[]; .pages == $after[0].proof.pages) and
  $after[0].proof.pages == $before[0].proof.pages and
  all($before[0].replicas[]; .rows == $before[0].proof.rows and
    .setDigest == $before[0].setDigest and .maxPageRows <= 250) and
  all($after[0].replicas[]; .rows == $after[0].proof.rows and
    .setDigest == $after[0].setDigest and .maxPageRows <= 250)
' >/dev/null || {
  echo "Product listing omitted, duplicated, changed page identity/cursor order, or changed retained dataset contents" >&2
  exit 1
}

jq -n --slurpfile before "${before}" --slurpfile after "${after}" \
  --slurpfile summary "${summary}" --slurpfile bindings "${bindings}" \
  --slurpfile identities "${evidence}/api-process-identities-after.json" \
  --slurpfile page_index "${page_index_before}" \
  '{schemaVersion:1,passed:true,requests:36000,ratePerSecond:20,durationSeconds:1800,pageSize:250,
    endpointBackends:$bindings[0].endpointBackends,
    apiProcesses:[$identities[0].identities[] |
      {endpoint,container,processInstanceID,processStartTimeSeconds}],
    rows:$before[0].proof.rows,manifestSHA256:$before[0].manifestSHA256,setDigest:$before[0].setDigest,
    expectedPageCount:($page_index[0]|length),
    expectedPageIndexSHA256:$before[0].pageIdentityIndexSHA256,
    beforeReplicaPages:[$before[0].replicas[].pages],afterReplicaPages:[$after[0].replicas[].pages],
    rowsReturnedByLoad:($summary[0].metrics.product_listing_rows.count // $summary[0].metrics.product_listing_rows.values.count),
    unknownPageCursors:
      ($summary[0].metrics.product_listing_unknown_page_cursor.count //
       $summary[0].metrics.product_listing_unknown_page_cursor.values.count // 1),
    pageSizeSaturation:
      ($summary[0].metrics.product_listing_page_size_saturation.count //
       $summary[0].metrics.product_listing_page_size_saturation.values.count // 1),
    requestErrorRate:($summary[0].metrics.product_listing_request_error_rate.value // $summary[0].metrics.product_listing_request_error_rate.values.rate),
    p95Milliseconds:($summary[0].metrics.http_req_duration["p(95)"] // $summary[0].metrics.http_req_duration.values["p(95)"]),
    p99Milliseconds:($summary[0].metrics.http_req_duration["p(99)"] // $summary[0].metrics.http_req_duration.values["p(99)"]),
    p95MillisecondsByReplica:[
      ($summary[0].metrics["http_req_duration{replica:0}"]["p(95)"] // $summary[0].metrics["http_req_duration{replica:0}"].values["p(95)"]),
      ($summary[0].metrics["http_req_duration{replica:1}"]["p(95)"] // $summary[0].metrics["http_req_duration{replica:1}"].values["p(95)"])],
    p99MillisecondsByReplica:[
      ($summary[0].metrics["http_req_duration{replica:0}"]["p(99)"] // $summary[0].metrics["http_req_duration{replica:0}"].values["p(99)"]),
      ($summary[0].metrics["http_req_duration{replica:1}"]["p(99)"] // $summary[0].metrics["http_req_duration{replica:1}"].values["p(99)"])],
    requestErrorRateByReplica:[
      ($summary[0].metrics.product_listing_request_error_rate_api_a.value // $summary[0].metrics.product_listing_request_error_rate_api_a.values.rate),
      ($summary[0].metrics.product_listing_request_error_rate_api_b.value // $summary[0].metrics.product_listing_request_error_rate_api_b.values.rate)],
    errorRate:($summary[0].metrics.product_listing_request_error_rate.value // $summary[0].metrics.product_listing_request_error_rate.values.rate)}' \
  >"${evidence}/product-listing-verifier.json"

# T027 recovery evidence is an optional companion to this existing selector.
# The collector is offline: it validates receipts and never injects a fault.
if [[ -n "${PRODUCT_RECOVERY_PENDING_RECEIPT_FILE:-}" ||
      -n "${PRODUCT_RECOVERY_OBSERVATIONS_FILE:-}" ]]; then
  [[ -n "${PRODUCT_RECOVERY_PENDING_RECEIPT_FILE:-}" &&
     -n "${PRODUCT_RECOVERY_OBSERVATIONS_FILE:-}" &&
     "${PRODUCT_RECOVERY_EXPECTED_CONFIG_SHA256:-}" =~ ^[a-f0-9]{64}$ &&
     -n "${PRODUCT_RECOVERY_EXPECTED_SCYLLA_BUILD:-}" ]] || {
    echo "Product recovery verification requires both receipts, the expected config digest, and exact Scylla build" >&2
    exit 2
  }
  export PRODUCT_RECOVERY_EXPECTED_SOURCE_REVISION="$(git -C "${root}" rev-parse HEAD)"
  export PRODUCT_RECOVERY_EVIDENCE_OUTPUT_FILE="${evidence}/product-recovery-evidence.json"
  GOWORK=off CAPACITY_EVIDENCE_DIR="${evidence}" \
    PRODUCT_RECOVERY_PENDING_RECEIPT_FILE="${PRODUCT_RECOVERY_PENDING_RECEIPT_FILE}" \
    PRODUCT_RECOVERY_OBSERVATIONS_FILE="${PRODUCT_RECOVERY_OBSERVATIONS_FILE}" \
    PRODUCT_RECOVERY_EXPECTED_SOURCE_REVISION="${PRODUCT_RECOVERY_EXPECTED_SOURCE_REVISION}" \
    PRODUCT_RECOVERY_EXPECTED_CONFIG_SHA256="${PRODUCT_RECOVERY_EXPECTED_CONFIG_SHA256}" \
    PRODUCT_RECOVERY_EXPECTED_SCYLLA_BUILD="${PRODUCT_RECOVERY_EXPECTED_SCYLLA_BUILD}" \
    PRODUCT_RECOVERY_EVIDENCE_OUTPUT_FILE="${PRODUCT_RECOVERY_EVIDENCE_OUTPUT_FILE}" \
    go -C "${root}/tests/integration" test -count=1 \
      -run '^TestProductRecoveryEvidenceCollectorFromFiles$' . || {
    echo "Product recovery evidence rejected; no T027 qualification receipt was written" >&2
    exit 1
  }
fi
