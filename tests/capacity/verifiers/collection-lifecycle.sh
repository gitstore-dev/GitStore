#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

# Independent membership/count verifier for the Collection storage evidence
# workload. k6 computes the expected counts from the seeded labels; this
# verifier decides whether every measured candidate agreed with them and
# records which candidates were not measured. Unmeasured candidates are not
# failures in diagnostic or alpha runs, but a production run must measure all
# four before the evidence review can select a storage mechanism.
set -euo pipefail

evidence_dir="${1:?evidence directory is required}"
mode="${MODE:-diagnostic}"
summary="${evidence_dir}/summary.json"
output="${evidence_dir}/domain-verifier.json"
[[ -r "${summary}" ]] || { echo "Collection lifecycle verifier requires summary.json" >&2; exit 2; }

metric() {
  jq -r --arg name "$1" '(.metrics[$name].count // .metrics[$name].values.count // 0)' "${summary}"
}
fail() {
  jq -n --arg reason "$1" '{schemaVersion:1,passed:false,reason:$reason}' >"${output}"
  echo "Collection lifecycle domain verification failed: $1" >&2
  exit 1
}

seeded_products="$(metric collection_lifecycle_seeded_products)"
seeded_collections="$(metric collection_lifecycle_seeded_collections)"
scan_checks="$(metric collection_lifecycle_live_scan_checks)"
scan_mismatches="$(metric collection_lifecycle_live_scan_mismatches)"
converged="$(metric collection_lifecycle_projection_converged)"
timeouts="$(metric collection_lifecycle_projection_timeouts)"
inverted_checks="$(metric collection_lifecycle_inverted_index_checks)"
inverted_mismatches="$(metric collection_lifecycle_inverted_index_mismatches)"
search_checks="$(metric collection_lifecycle_external_search_checks)"
search_mismatches="$(metric collection_lifecycle_external_search_mismatches)"

jq -e '(.metrics.checks.fails // .metrics.checks.values.fails // 1) == 0 and
  (.metrics.http_req_failed.value // .metrics.http_req_failed.values.rate // 1) < 0.001' "${summary}" >/dev/null ||
  fail "k6 checks or request failures were reported"
(( seeded_products >= 1 && seeded_collections >= 1 )) || fail "no acknowledged dataset was seeded"
(( scan_checks == seeded_collections )) || fail "live scan did not evaluate every seeded Collection"
(( scan_mismatches == 0 )) || fail "live scan membership count differed from the independent expectation"
(( timeouts == 0 && converged == seeded_collections )) || fail "controller projection did not converge for every Collection"
# A prototype that was configured must have answered every Collection correctly;
# one that was not configured is recorded as unmeasured.
for candidate in inverted_index:inverted external_search:search; do
  name="${candidate%%:*}"; prefix="${candidate##*:}"
  checks_var="${prefix}_checks"; mismatches_var="${prefix}_mismatches"
  (( ${mismatches_var} == 0 )) || fail "${name//_/-} membership count differed from the independent expectation"
  (( ${checks_var} == 0 || ${checks_var} == seeded_collections )) || fail "${name//_/-} did not evaluate every seeded Collection"
done

complete=true
(( inverted_checks > 0 && search_checks > 0 )) || complete=false
if [[ "${mode}" == production && "${complete}" != true ]]; then
  fail "production evidence requires measurements for every candidate"
fi

jq -n --argjson products "${seeded_products}" --argjson collections "${seeded_collections}" \
  --argjson complete "${complete}" --argjson inverted "$(( inverted_checks > 0 ))" --argjson search "$(( search_checks > 0 ))" '
  {schemaVersion:1,passed:true,complete:$complete,
   dataset:{products:$products,collections:$collections},
   candidates:[
     {name:"live-scan",measured:true,correct:true},
     {name:"controller-projection",measured:true,correct:true},
     {name:"inverted-index",measured:($inverted==1),correct:(if $inverted==1 then true else null end),reason:(if $inverted==0 then "endpoint not configured" else null end)},
     {name:"external-search",measured:($search==1),correct:(if $search==1 then true else null end),reason:(if $search==0 then "endpoint not configured" else null end)}]}' >"${output}"
