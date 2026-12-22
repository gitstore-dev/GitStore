#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

set -euo pipefail

case "${0##*/}" in
  docker)
    printf "%s\n" "$*" >>"${STUB_DIR}/docker.log"
    if [[ "${STUB_DOCKER_MODE:-fail}" == pass ]]; then
      printf "%s\n" "[{\"Id\":\"dummy-id\",\"Name\":\"/gitstore-unit-scylla\",\"Config\":{\"Labels\":{\"com.docker.compose.project\":\"dummy-owner\"}},\"State\":{\"StartedAt\":\"dummy-epoch\",\"Running\":true,\"Paused\":false}}]"
      exit 0
    fi
    exit 23
    ;;
  go)
    printf "%s\n" "$@" >>"${STUB_DIR}/go.log"
    exit 34
    ;;
esac

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
test_dir="${repo_root}/.gitstore/chaos-generator-dispatch-test.$$"
umask 077
mkdir -p "${repo_root}/.gitstore"
mkdir "${test_dir}"
trap "rm -rf \"${test_dir}\"" EXIT
mkdir "${test_dir}/bin"
ln -s "${repo_root}/scripts/test-chaos-product-generator-dispatch.sh" "${test_dir}/bin/docker"
ln -s "${repo_root}/scripts/test-chaos-product-generator-dispatch.sh" "${test_dir}/bin/go"
receipt="${test_dir}/receipt.json"
printf "%s\n" "{\"schema\":\"t027.owned-keyspace/v1\",\"keyspace\":\"dummy_keyspace\",\"owner\":\"dummy-owner\",\"ownershipLabel\":\"com.docker.compose.project\",\"containerReceipt\":{\"containerID\":\"dummy-id\",\"owner\":\"dummy-owner\",\"ownershipLabel\":\"com.docker.compose.project\",\"role\":\"scylla\"}}" >"${receipt}"

output="$(env -i PATH="${PATH}" make --no-print-directory -C "${repo_root}" -n chaos \
  CHAOS_PROFILE=journal-interruption CHAOS_TARGET=gitstore-unit-scylla CHAOS_CONFIRM=1 \
  CHAOS_OWNER=dummy-owner CHAOS_PRODUCT=1 CHAOS_PRODUCT_PENDING_INTENT_GENERATOR=1 \
  CHAOS_PRODUCT_KEYSPACE=dummy_keyspace CHAOS_PRODUCT_KEYSPACE_RECEIPT="${receipt}" \
  CHAOS_PRODUCT_NAMESPACE_UID=12345678-1234-1234-1234-123456789abc \
  CHAOS_PRODUCT_SCYLLA_ADDR=dummy-scylla:1234)"
for expected in \
  "CHAOS_PROFILE=\"journal-interruption\"" "CHAOS_TARGET=\"gitstore-unit-scylla\"" \
  "CHAOS_CONFIRM=\"1\"" "CHAOS_PRODUCT=\"1\"" \
  "CHAOS_PRODUCT_PENDING_INTENT_GENERATOR=\"1\"" "CHAOS_PRODUCT_KEYSPACE=\"dummy_keyspace\"" \
  "CHAOS_PRODUCT_KEYSPACE_RECEIPT=\"${receipt}\"" \
  "CHAOS_PRODUCT_NAMESPACE_UID=\"12345678-1234-1234-1234-123456789abc\"" \
  "CHAOS_PRODUCT_SCYLLA_ADDR=\"dummy-scylla:1234\"" \
  "./scripts/run-chaos.sh \"journal-interruption\""; do
  if [[ "${output}" != *"${expected}"* ]]; then
    echo "make chaos did not forward ${expected}" >&2
    exit 1
  fi
done

run_case() {
  local name="$1" expected="$2"
  shift 2
  : >"${test_dir}/docker.log"
  : >"${test_dir}/go.log"
  if env -i PATH="${test_dir}/bin:${PATH}" STUB_DIR="${test_dir}" \
    CHAOS_PROFILE=journal-interruption CHAOS_TARGET=gitstore-unit-scylla CHAOS_CONFIRM=1 \
    CHAOS_OWNER=dummy-owner CHAOS_PRODUCT=1 CHAOS_PRODUCT_PENDING_INTENT_GENERATOR=1 \
    CHAOS_PRODUCT_KEYSPACE=dummy_keyspace CHAOS_PRODUCT_KEYSPACE_RECEIPT="${receipt}" \
    CHAOS_PRODUCT_NAMESPACE_UID=12345678-1234-1234-1234-123456789abc \
    CHAOS_PRODUCT_SCYLLA_ADDR=dummy-scylla:1234 CHAOS_EVIDENCE_DIR="${test_dir}/evidence" \
    "$@" bash "${repo_root}/scripts/run-chaos.sh" >"${test_dir}/output.log" 2>&1; then
    echo "${name}: expected rejection" >&2
    exit 1
  fi
  if ! grep -Fq -- "${expected}" "${test_dir}/output.log"; then
    echo "${name}: incorrect rejection" >&2
    cat "${test_dir}/output.log" >&2
    exit 1
  fi
}

reject_before_docker() {
  local name="$1" expected="$2"
  shift 2
  run_case "${name}" "${expected}" "$@"
  if [[ -s "${test_dir}/docker.log" || -s "${test_dir}/go.log" ]]; then
    echo "${name}: invoked docker or go before rejection" >&2
    exit 1
  fi
}
reject_before_docker missing-keyspace "one explicit owned keyspace" CHAOS_PRODUCT_KEYSPACE=
reject_before_docker missing-receipt "bounded regular owned keyspace receipt" CHAOS_PRODUCT_KEYSPACE_RECEIPT=
reject_before_docker absent-receipt "bounded regular owned keyspace receipt" CHAOS_PRODUCT_KEYSPACE_RECEIPT="${test_dir}/absent.json"
reject_before_docker bad-namespace "canonical Namespace UID" CHAOS_PRODUCT_NAMESPACE_UID=invalid
reject_before_docker missing-address "explicit Scylla address" CHAOS_PRODUCT_SCYLLA_ADDR=
reject_before_docker owner-mismatch "does not match the selected keyspace and owner" CHAOS_OWNER=other-owner
reject_before_docker wrong-profile "pending-intent generation requires" CHAOS_PROFILE=api-restart CHAOS_TARGET=gitstore-unit-api-a
reject_before_docker mixed-domain "cannot be combined" CHAOS_TRANSLATION=1

run_case valid-scope "returned non-zero exit status 23"
printf "%s\n" "inspect gitstore-unit-scylla" >"${test_dir}/expected-docker.log"
if ! cmp -s "${test_dir}/expected-docker.log" "${test_dir}/docker.log" || [[ -s "${test_dir}/go.log" ]]; then
  echo "valid scope did not stop at the owned target inspect" >&2
  exit 1
fi

run_case generator-command "returned non-zero exit status 34" STUB_DOCKER_MODE=pass
printf "%s\n" "-C" "${repo_root}/gitstore-api" "test" "-tags" "scylla" "-count=1" \
  "-timeout" "6m" "-run" "^TestProductPendingIntentGenerator\$" "./internal/datastore/scylla" >"${test_dir}/expected-go.log"
if ! cmp -s "${test_dir}/expected-docker.log" "${test_dir}/docker.log" ||
   ! cmp -s "${test_dir}/expected-go.log" "${test_dir}/go.log"; then
  echo "generator dispatched an unexpected Docker or Go command" >&2
  exit 1
fi

echo "Product generator dispatch regression passed"
