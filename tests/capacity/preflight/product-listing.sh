#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
. "${root}/tests/capacity/lib/preflight.sh"
. "${root}/tests/capacity/lib/graphql-response.sh"
mode="$(capacity_preflight_mode)"

[[ "${mode}" == production ]] || {
  echo "Product listing qualification requires MODE=production" >&2
  exit 2
}

api_a="${PRODUCT_CAPACITY_API_A:-}"
api_b="${PRODUCT_CAPACITY_API_B:-}"
api_base_a="${CAPACITY_API_A:-}"
api_base_b="${CAPACITY_API_B:-}"
api_base_a="${api_base_a%/}"
api_base_b="${api_base_b%/}"
[[ "${api_a}" == */admin/graphql && "${api_b}" == */admin/graphql && "${api_a}" != "${api_b}" ]] || {
  echo "Product listing requires distinct complete Admin GraphQL replica URLs" >&2
  exit 2
}
[[ "${api_a}" == "${api_base_a}/admin/graphql" &&
   "${api_b}" == "${api_base_b}/admin/graphql" ]] || {
  echo "Product listing URLs must match the declared API replicas" >&2
  exit 2
}

evidence="${1:?evidence directory is required}"
[[ -d "${evidence}" && "${CAPACITY_EVIDENCE_DIR:-}" == "${evidence}" ]] || {
  echo "Product listing requires the runner's evidence directory" >&2
  exit 2
}

for artifact in dataset-receipt.json api-processes.json api-endpoint-bindings.json \
  api-process-identities.json preflight-environment.json summary.json product-listing-dataset-before.json \
  product-listing-dataset-after.json product-listing-page-index-before.json \
  product-listing-page-index-after.json; do
  [[ ! -e "${evidence}/${artifact}" && ! -L "${evidence}/${artifact}" ]] || {
    echo "Product listing requires fresh evidence: ${artifact} already exists" >&2
    exit 2
  }
done

capacity_preflight_controller_topology "${mode}" "Product listing"
[[ -f "${CAPACITY_CONFIG_MANIFEST}" && -r "${CAPACITY_CONFIG_MANIFEST}" && ! -L "${CAPACITY_CONFIG_MANIFEST}" &&
   -f "${CAPACITY_ENVIRONMENT_MANIFEST}" && -r "${CAPACITY_ENVIRONMENT_MANIFEST}" && ! -L "${CAPACITY_ENVIRONMENT_MANIFEST}" ]] || {
  echo "Product listing requires readable, regular configuration and environment manifests" >&2
  exit 2
}
[[ "${CAPACITY_API_REPLICAS}" == 2 && "${CAPACITY_SCYLLA_NODES}" =~ ^[0-9]+$ ]] &&
  (( CAPACITY_SCYLLA_NODES >= 3 )) || {
  echo "Product listing requires exactly two API replicas and at least three Scylla nodes" >&2
  exit 2
}
jq -e --argjson nodes "${CAPACITY_SCYLLA_NODES}" '
  .schemaVersion == 1 and
  .services.api.replicas == 2 and .services.api.build == "release" and
  .services.scylla.nodes == $nodes
' "${CAPACITY_CONFIG_MANIFEST}" >/dev/null || {
  echo "Product listing configuration must match the declared two release APIs and Scylla node count" >&2
  exit 2
}
jq -e --argjson nodes "${CAPACITY_SCYLLA_NODES}" '
  .schemaVersion == 1 and
  .topology.apiReplicas == 2 and .topology.scyllaNodes == $nodes
' "${CAPACITY_ENVIRONMENT_MANIFEST}" >/dev/null || {
  echo "Product listing environment must match the declared API and Scylla node counts" >&2
  exit 2
}

[[ -n "${CAPACITY_OWNED_PROJECT:-}" &&
   "${CAPACITY_OWNED_PROJECT}" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] || {
  echo "Product listing requires an explicitly owned Compose project" >&2
  exit 2
}
[[ -n "${CAPACITY_API_CONTAINERS:-}" ]] || {
  echo "Product listing requires the two owned API container names" >&2
  exit 2
}
IFS=',' read -r -a api_containers <<<"${CAPACITY_API_CONTAINERS}"
(( ${#api_containers[@]} == 2 )) &&
  [[ "${api_containers[0]}" != "${api_containers[1]}" ]] || {
  echo "Product listing requires two distinct API containers" >&2
  exit 2
}
for container in "${api_containers[@]}"; do
  [[ "${container}" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]*$ ]] || {
    echo "Invalid API container name: ${container}" >&2
    exit 2
  }
done

[[ -f "${CAPACITY_DATASET_RECEIPT:-}" && -r "${CAPACITY_DATASET_RECEIPT}" && ! -L "${CAPACITY_DATASET_RECEIPT}" ]] || {
  echo "Product listing requires the retained dataset receipt" >&2
  exit 2
}
jq -e '
  .verified == true and .products >= 5000000 and
  (.targets | type == "array" and length == 2 and (unique | length) == 2) and
  (.digest | type == "string" and test("^[a-f0-9]{64}$"))
' "${CAPACITY_DATASET_RECEIPT}" >/dev/null || {
  echo "Product listing retained dataset receipt is invalid" >&2
  exit 2
}
[[ "${PRODUCT_CAPACITY_DATASET_MANIFEST:-}" == /* &&
   -f "${PRODUCT_CAPACITY_DATASET_MANIFEST}" &&
   -r "${PRODUCT_CAPACITY_DATASET_MANIFEST}" &&
   ! -L "${PRODUCT_CAPACITY_DATASET_MANIFEST}" ]] || {
  echo "Product listing requires the retained acknowledged Product manifest" >&2
  exit 2
}
[[ -n "${PRODUCT_CAPACITY_NAMESPACE:-}" &&
   -n "${CAPACITY_TOKEN:-}" &&
   -f "${CAPACITY_TOKEN_FILE:-}" && -r "${CAPACITY_TOKEN_FILE}" &&
   ! -L "${CAPACITY_TOKEN_FILE}" ]] || {
  echo "Product listing requires its namespace and private API token" >&2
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

source_revision="$(git -C "${root}" rev-parse HEAD)"
docker inspect "${api_containers[@]}" |
  jq --arg project "${CAPACITY_OWNED_PROJECT}" --arg revision "${source_revision}" '
    if length == 2 and all(.[];
      .State.Running == true and (.State.Paused // false) == false and
      (.State.OOMKilled // false) == false and
      .Config.Labels["com.docker.compose.project"] == $project and
      .Config.Labels["org.opencontainers.image.revision"] == $revision)
    then map({Id,Image,Name,State:{Running:.State.Running},
      Config:{Image:.Config.Image,Labels:.Config.Labels},
      NetworkSettings:{Networks:.NetworkSettings.Networks,Ports:.NetworkSettings.Ports}})
    else error("API containers are not running, owned, source-matched peers") end
  ' >"${evidence}/api-processes.json" || {
  echo "Cannot inspect the owned Product listing API containers" >&2
  exit 1
}
jq -e --arg project "${CAPACITY_OWNED_PROJECT}" \
  --arg revision "${source_revision}" \
  --arg name_a "${api_containers[0]}" --arg name_b "${api_containers[1]}" '
  length == 2 and
  ([.[].Id] | unique | length) == 2 and
  ([.[].Name | ltrimstr("/")] | sort) == ([$name_a, $name_b] | sort) and
  all(.[];
    .State.Running == true and
    (.State.Paused // false) == false and
    (.State.OOMKilled // false) == false and
    .Config.Labels["com.docker.compose.project"] == $project and
    .Config.Labels["org.opencontainers.image.revision"] == $revision and
    ((.Config.Image | test("@sha256:[0-9a-f]{64}$")) or
      (.Config.Image == .Image and (.Image | test("^sha256:[0-9a-f]{64}$"))))
  )
' "${evidence}/api-processes.json" >/dev/null || {
  echo "Product listing requires distinct, running, owned API containers pinned to this source revision" >&2
  exit 1
}

command -v curl >/dev/null || {
  echo "curl is required to bind Product listing URLs to inspected peers" >&2
  exit 2
}
api_base_a="${CAPACITY_API_A%/}"
api_base_b="${CAPACITY_API_B%/}"
health_peer_a="$(curl --silent --show-error --output /dev/null --max-time 5 \
  --write-out '%{remote_ip}' "${api_base_a}/health")" || {
  echo "Product listing API A health peer probe failed" >&2
  exit 1
}
health_peer_b="$(curl --silent --show-error --output /dev/null --max-time 5 \
  --write-out '%{remote_ip}' "${api_base_b}/health")" || {
  echo "Product listing API B health peer probe failed" >&2
  exit 1
}

# These health-peer bindings are topology evidence, not GraphQL process proof.
jq -en --slurpfile processes "${evidence}/api-processes.json" \
  --arg base_a "${api_base_a}" --arg base_b "${api_base_b}" \
  --arg peer_a "${health_peer_a}" --arg peer_b "${health_peer_b}" \
  --arg name_a "${api_containers[0]}" --arg name_b "${api_containers[1]}" '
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
  def binding($index; $base; $peer; $name):
    ($base | capture("^(?<scheme>https?)://(?<host>\\[[0-9A-Fa-f:]+\\]|[^/:@?#[:space:]]+)(:(?<port>[0-9]+))?$")) as $url |
    ($url.port // (if $url.scheme == "https" then "443" else "80" end)) as $port |
    if ($port | tonumber) < 1 or ($port | tonumber) > 65535 or $peer == ""
    then error("Invalid endpoint port or health peer") else . end |
    [$processes[0][] | select(.Name == ("/" + $name))] as $matches |
    if ($matches | length) != 1 then error("No unique inspected API container") else . end |
    $matches[0] as $process |
    {endpointIndex:$index,containerId:$process.Id,containerName:$name,
      host:$url.host,endpointPort:$port,peerIP:$peer,healthPeerIP:$peer} +
    if any($process.NetworkSettings.Networks[]?;
      .IPAddress == $peer or .GlobalIPv6Address == $peer) then
      {bindingMethod:"container-network-ip",publishedMapping:null}
    elif allowed_loopback_host($url.host; $peer) then
      [($process.NetworkSettings.Ports // {} | to_entries[]) as $mapping |
        select($mapping.key | test("^[0-9]+/tcp$")) |
        $mapping.value[]? |
        select(.HostPort == $port and compatible_host_ip($peer; .HostIp)) |
        {protocol:"tcp",containerPortKey:$mapping.key,hostIP:.HostIp,hostPort:.HostPort}
      ] as $published |
      if ($published | length) == 1 then
        {bindingMethod:"published-loopback-port",publishedMapping:$published[0]}
      else error("Loopback URL requires exactly one compatible TCP host-port binding") end
    else error("Health peer does not match the inspected API container") end;
  [binding(1; $base_a; $peer_a; $name_a), binding(2; $base_b; $peer_b; $name_b)] as $bindings |
  if ($bindings | length) == 2 and ([$bindings[].containerId] | unique | length) == 2
  then {schemaVersion:1,endpointBackends:$bindings}
  else error("URLs must bind to two distinct API containers") end
' >"${evidence}/api-endpoint-bindings.json" || {
  echo "Product listing endpoint-to-peer bindings are invalid" >&2
  exit 1
}

identity_json='[]'
for index in 0 1; do
  container="${api_containers[$index]}"
  base="${api_base_a}"
  graphql_url="${api_a}"
  [[ "${index}" == 1 ]] && base="${api_base_b}" && graphql_url="${api_b}"

  external_metrics="$(curl --fail --silent --show-error --max-time 5 "${base%/}/metrics")" || {
    echo "Product listing cannot scrape live API metrics" >&2
    exit 1
  }
  external_start="$(awk '$1 == "process_start_time_seconds" {print $2; exit}' <<<"${external_metrics}")"
  external_instance="$(sed -n 's/^gitstore_api_process_instance_info{instance_id="\([^"]*\)"} [01]$/\1/p' <<<"${external_metrics}" | head -1)"
  [[ "${external_start}" =~ ^[0-9]+([.][0-9]+)?([eE][+-]?[0-9]+)?$ &&
     -n "${external_instance}" ]] || {
    echo "Product listing live API metrics lack process identity or start time" >&2
    exit 1
  }
  container_metrics="$(docker exec "${container}" /app/api gitctl metrics)" || {
    echo "Product listing cannot inspect API container metrics" >&2
    exit 1
  }
  container_start="$(awk '$1 == "process_start_time_seconds" {print $2; exit}' <<<"${container_metrics}")"
  container_instance="$(sed -n 's/^gitstore_api_process_instance_info{instance_id="\([^"]*\)"} [01]$/\1/p' <<<"${container_metrics}" | head -1)"
  [[ "${external_start}" == "${container_start}" &&
     "${external_instance}" == "${container_instance}" ]] || {
    echo "Product listing GraphQL endpoint and owned API container expose mismatched process identity" >&2
    exit 1
  }

  header_file="${evidence}/graphql-${index}-headers.txt"
  body_file="${evidence}/graphql-${index}-body.json"
  curl --fail --silent --show-error --max-time 10 \
    -D "${header_file}" -o "${body_file}" \
    -H "Authorization: Bearer ${CAPACITY_TOKEN}" \
    -H "X-Gitstore-Diagnostic-Token: ${diagnostic_token}" \
    -H "Content-Type: application/json" \
    --data '{"query":"query($namespace:String!,$first:Int!){products(namespace:$namespace,first:$first){edges{cursor node{metadata{uid namespace name}}} pageInfo{endCursor hasNextPage}}}","variables":{"namespace":"'"${PRODUCT_CAPACITY_NAMESPACE}"'","first":1}}' \
    "${graphql_url}" || {
    echo "Product listing actual GraphQL identity probe failed" >&2
    exit 1
  }
  capacity_successful_product_graphql_response "${body_file}" || {
    echo "Product listing GraphQL identity probe did not return a successful product query" >&2
    exit 1
  }
  response_instance="$(capacity_response_header "${header_file}" "X-Gitstore-Process-Instance-Id")"
  [[ -n "${response_instance}" && "${response_instance}" == "${external_instance}" &&
     "${response_instance}" == "${container_instance}" ]] || {
    echo "Product listing actual GraphQL response identity is missing or mismatched" >&2
    exit 1
  }
  identity_json="$(jq -c --arg endpoint "${graphql_url}" --arg instance "${external_instance}" \
    --arg start "${external_start}" --arg container "${container}" \
    '. + [{endpoint:$endpoint,processInstanceID:$instance,processStartTimeSeconds:($start|tonumber),container:$container}]' \
    <<<"${identity_json}")"
done
[[ "$(jq '[.[].processInstanceID] | unique | length' <<<"${identity_json}")" == 2 ]] || {
  echo "Product listing requires two distinct live API process identities" >&2
  exit 1
}
jq -n --argjson identities "${identity_json}" \
  '{schemaVersion:1,identities:$identities}' >"${evidence}/api-process-identities.json"

PRODUCT_CAPACITY_DATASET_PHASE=before MODE=production GOWORK=off \
  CAPACITY_EVIDENCE_DIR="${evidence}" \
  go -C "${root}/tests/integration" test -count=1 -timeout=35m \
    -run '^TestProductListingCapacityDataset$' . || {
  echo "Product listing retained dataset preflight scan failed" >&2
  exit 1
}

page_index="${evidence}/product-listing-page-index-before.json"
dataset_proof="${evidence}/product-listing-dataset-before.json"
[[ -r "${page_index}" && ! -L "${page_index}" &&
   -r "${dataset_proof}" && ! -L "${dataset_proof}" ]] || {
  echo "Product listing preflight scan did not produce its dataset proof and page index" >&2
  exit 1
}
page_index_bytes="$(wc -c <"${page_index}" | tr -d '[:space:]')"
[[ "${page_index_bytes}" =~ ^[0-9]+$ ]] &&
  (( page_index_bytes > 0 && page_index_bytes <= 16777216 )) || {
  echo "Product listing compact page index must fit within 16 MiB" >&2
  exit 1
}
page_index_digest="$(shasum -a 256 "${page_index}" | awk '{print $1}')"
root_lookup_key="$(printf '%s\0' "${PRODUCT_CAPACITY_NAMESPACE}" | shasum -a 256 | awk '{print $1}')"
jq -e --arg namespace "${PRODUCT_CAPACITY_NAMESPACE}" \
  --arg root_lookup_key "${root_lookup_key}" '
  type == "array" and length > 0 and length <= 100000 and
  all(.[];
    .namespace == $namespace and
    (.lookupKey | type == "string" and test("^[a-f0-9]{64}$")) and
    (.identityCursorDigest | type == "string" and test("^[a-f0-9]{64}$")) and
    (.count | type == "number" and . >= 1 and . <= 250) and
    (.hasNextPage | type == "boolean") and
    (.endCursorSHA256 | type == "string" and test("^[a-f0-9]{64}$"))
  ) and
  ([.[].lookupKey] | . == sort and (unique | length) == length) and
  any(.[].lookupKey; . == $root_lookup_key)
' "${page_index}" >/dev/null || {
  echo "Product listing compact page identity index is malformed or incomplete" >&2
  exit 1
}
jq -e --arg digest "${page_index_digest}" --slurpfile index "${page_index}" '
  . as $proof |
  $proof.mode == "production" and
  $proof.proof.completedBeforeLoad == true and
  $proof.proof.rows >= 5000000 and $proof.proof.pageLimit == 250 and
  $proof.proof.pages == ($index[0] | length) and
  $proof.pageIdentityIndexSHA256 == $digest and
  ($proof.manifestSHA256 | type == "string" and test("^[a-f0-9]{64}$")) and
  ($proof.setDigest | type == "string" and test("^[a-f0-9]{64}$")) and
  ($proof.replicas | length) == 2 and
  all($proof.replicas[];
    .rows == $proof.proof.rows and .pages == $proof.proof.pages and
    .setDigest == $proof.setDigest and .maxPageRows <= 250
  )
' "${dataset_proof}" >/dev/null || {
  echo "Product listing compact page index does not match the acknowledged full-dataset proof" >&2
  exit 1
}

cp "${CAPACITY_DATASET_RECEIPT}" "${evidence}/dataset-receipt.json"
capacity_preflight_controller_environment "${mode}" |
  jq --arg project "${CAPACITY_OWNED_PROJECT}" \
    --arg receipt_digest "$(jq -r '.digest' "${CAPACITY_DATASET_RECEIPT}")" \
    --arg page_index_digest "${page_index_digest}" \
    --argjson page_index_bytes "${page_index_bytes}" \
    '. + {productListing:{ownedProject:$project,retainedDatasetReceiptSHA256:$receipt_digest,
      pageIdentityIndexSHA256:$page_index_digest,pageIdentityIndexBytes:$page_index_bytes}}' \
  >"${evidence}/preflight-environment.json"
