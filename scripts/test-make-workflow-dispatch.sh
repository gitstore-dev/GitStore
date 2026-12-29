#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
dispatcher="${repo_root}/scripts/run-make-workflow.sh"
test_dir="${repo_root}/.gitstore/make-workflow-test.$$"
mkdir -p "${repo_root}/.gitstore"
mkdir -m 700 "${test_dir}"
trap 'rm -rf "${test_dir}"' EXIT

assert_dispatch() {
  local family="$1" target="$2" expected="$3"
  local output
  output="$(WORKFLOW_DRY_RUN=1 "${dispatcher}" "${family}" "${target}")"
  [[ "${output}" == *"family=${family} target=${target}"* ]]
  [[ "${output}" == *"${expected}"* ]]
}

assert_dispatch check all _check-all
assert_dispatch check config _check-local-config
assert_dispatch check compose _check-compose-config
assert_dispatch check licenses _check-licenses
assert_dispatch check credentials _check-credentials
assert_dispatch check infrastructure _check-infrastructure
assert_dispatch clean git-data _clean-git-data
assert_dispatch clean controller-checkpoints _clean-controller-checkpoints
assert_dispatch bootstrap all _bootstrap-all
assert_dispatch bootstrap token _bootstrap-token
assert_dispatch bootstrap namespace _bootstrap-namespace
assert_dispatch bootstrap repository _bootstrap-repository
assert_dispatch bootstrap infrastructure _bootstrap-infrastructure
assert_dispatch secret jwt _secret-jwt
assert_dispatch secret grpc-hmac _secret-grpc-hmac
assert_dispatch secret signing-key _secret-signing-key
assert_dispatch generate authz _generate-authz
assert_dispatch generate all _generate-all

api_default="$(make --no-print-directory -C "${repo_root}" -np bootstrap TARGET=token | sed -n '/^API_URL /p')"
[[ "${api_default}" == 'API_URL = http://localhost:4000/admin/graphql' ]]

assert_dev_health_url() {
  local expected="$1" output
  shift
  output="$(env -u API_URL -u API_HEALTH_URL make --no-print-directory -C "${repo_root}" -n dev "$@")"
  if [[ "${output}" != *"curl --silent --fail --output /dev/null \"${expected}\""* ]]; then
    echo "native startup did not poll the expected Admin health URL: ${expected}" >&2
    exit 1
  fi
}
assert_dev_health_url http://localhost:4000/health
assert_dev_health_url http://localhost:4400/health API_URL=http://localhost:4400/admin/graphql
assert_dev_health_url https://api.example.test/prefix/health API_URL=https://api.example.test/prefix/admin/graphql
assert_dev_health_url https://ops.example.test/health \
  API_URL=https://api.example.test/catalog/graphql API_HEALTH_URL=https://ops.example.test/health
dev_output="$(make --no-print-directory -C "${repo_root}" -n dev)"
[[ "${dev_output}" == *"gitctl bootstrap controller"* && "${dev_output}" == *"--public-key-path"* ]]
[[ "${dev_output}" == *"gitctl bootstrap api"* && "${dev_output}" == *"cmp -s"* ]]
[[ "${dev_output}" == *"GITSTORE_API__AUTHORIZATION__SIMPLE__POLICY_FILE="* ]]
[[ "${dev_output}" == *"Z2lkOi8vR2l0U3RvcmUvU2VydmljZUFjY291bnQvZjU2YWQyODgtZTVjOC00ZTUxLTliYTktNjYxZGQ2MDAzYmJh"* ]]
[[ "${dev_output}" != *"enroll-serviceaccount"* && "${dev_output}" != *"--admin-password"* &&
   "${dev_output}" != *"--identity-output-path"* ]]

for target in compose ps logs stop down; do
  output="$(make --no-print-directory -C "${repo_root}" -n "${target}" OBSERVABILITY=otel)"
  [[ "${output}" == *"--profile observability"* ]]
  [[ "${output}" == *"GITSTORE_OBSERVABILITY__OTLP__URI=http://otel-collector:4318"* ]]
done
output="$(make --no-print-directory -C "${repo_root}" -n compose)"
[[ "${output}" != *"--profile observability"* ]]

bootstrap_output="$(env -u NAMESPACE_TIER make --no-print-directory -C "${repo_root}" -np bootstrap TARGET=namespace | sed -n '/^NAMESPACE_TIER /p')"
[[ "${bootstrap_output}" == "NAMESPACE_TIER = ORGANIZATION" ]]

format_root="${test_dir}/format-toolchains"
mkdir -p "${format_root}/bin" "${format_root}/module-a" "${format_root}/module-b" \
  "${format_root}/selected-a/bin" "${format_root}/selected b/bin"
printf '%s\n' "${format_root}/selected-a" >"${format_root}/module-a/.goroot"
printf '%s\n' "${format_root}/selected b" >"${format_root}/module-b/.goroot"
cat >"${format_root}/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  "env GOROOT") cat .goroot ;;
  "env GOPATH") printf '%s\n' "${FORMAT_TEST_ROOT}" ;;
  "vet ./..."|"install honnef.co/go/tools/cmd/staticcheck@latest") ;;
  *) echo "unexpected Go invocation in formatter regression" >&2; exit 1 ;;
esac
MOCK
cat >"${format_root}/bin/gofmt" <<'MOCK'
#!/usr/bin/env bash
echo "unexpected PATH formatter invocation" >&2
exit 1
MOCK
cat >"${format_root}/selected-a/bin/gofmt" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "${PWD}" >>"${FORMAT_TEST_ROOT}/formatter.log"
case "${FORMAT_TEST_MODE}" in
  clean) ;;
  unformatted) printf './needs-formatting.go\n' ;;
  failed) echo "selected formatter failed" >&2; exit 23 ;;
esac
MOCK
cp "${format_root}/selected-a/bin/gofmt" "${format_root}/selected b/bin/gofmt"
printf '#!/usr/bin/env bash\nexit 0\n' >"${format_root}/bin/cargo"
cp "${format_root}/bin/cargo" "${format_root}/bin/staticcheck"
chmod +x "${format_root}/bin/go" "${format_root}/bin/gofmt" \
  "${format_root}/bin/cargo" "${format_root}/bin/staticcheck" \
  "${format_root}/selected-a/bin/gofmt" "${format_root}/selected b/bin/gofmt"
run_format_lint() {
  PATH="${format_root}/bin:${PATH}" FORMAT_TEST_ROOT="${format_root}" FORMAT_TEST_MODE="$1" \
    make --no-print-directory -C "${repo_root}" lint \
    GO_MODULE_DIRS="${format_root}/module-a ${format_root}/module-b" \
    API_DIR="${format_root}/module-a" GIT_SERVICE_DIR="${format_root}/module-a" \
    >"${format_root}/lint.log" 2>&1
}
run_format_lint clean
if grep -q 'unexpected PATH formatter invocation' "${format_root}/lint.log"; then
  echo "lint used PATH gofmt instead of the selected Go toolchain" >&2; exit 1
fi
printf '%s\n' "${format_root}/module-a" "${format_root}/module-b" >"${format_root}/expected.log"
cmp "${format_root}/expected.log" "${format_root}/formatter.log"
if run_format_lint unformatted; then
  echo "lint accepted an unformatted Go source file" >&2; exit 1
fi
grep -q 'needs-formatting.go' "${format_root}/lint.log"
if run_format_lint failed; then
  echo "lint masked a selected formatter failure" >&2; exit 1
fi
grep -q 'selected formatter failed' "${format_root}/lint.log"

# CI's shared gitci namespace is not the admin user's personal namespace.
ci_bootstrap_count=0
ci_git_auth_count=0
while IFS= read -r line; do
  if [[ "${line}" == *"run: make bootstrap "* ]]; then
    [[ "${line}" == *"NAMESPACE_TIER=ORGANIZATION"* ]]
    ci_bootstrap_count=$((ci_bootstrap_count + 1))
  fi
  if [[ "${line}" == *"git config --global http.http://localhost:9000/.extraHeader"* ]]; then
    ci_git_auth_count=$((ci_git_auth_count + 1))
  fi
done < "${repo_root}/.github/workflows/ci-integration.yml"
[[ "${ci_bootstrap_count}" -eq 2 ]]
[[ "${ci_git_auth_count}" -eq 2 ]]

for workflow in ci ci-proto pr-title-lint; do
  workflow_file="${repo_root}/.github/workflows/${workflow}.yml"
  concurrency="$(awk '/^concurrency:/ { capture=1; next } capture && /^[^[:space:]]/ { exit } capture { print }' "${workflow_file}")"
  [[ "${concurrency}" == *'${{ github.workflow }}-${{ github.event_name }}-${{ github.event.pull_request.number || github.run_id }}'* ]]
  printf '%s\n' "${concurrency}" | grep -Eq '^  cancel-in-progress: \$\{\{ github.event_name == .pull_request. \}\}$'
done
core_ci="${repo_root}/.github/workflows/ci.yml"
rg -q '^  merge_group:' "${core_ci}"
rg -q '^  workflow_dispatch:' "${core_ci}"
! rg -q "feature/|\\[0-9\\]" "${core_ci}"
! rg -q '^  build-status:' "${core_ci}"
for check_name in 'API Tests' 'Controller Manager Tests' 'Git Service Tests'; do
  rg -q "^    name: ${check_name}$" "${core_ci}"
done
for module in observability secretmaterial scylla-cdc-go translation lifecycle; do
  rg -Fq "go-version-file: shared/${module}/go.mod" "${core_ci}"
  rg -Fq "working-directory: ./shared/${module}" "${core_ci}"
done
for module in observability secretmaterial scylla-cdc-go translation; do
  rg -Fq "cache-dependency-path: shared/${module}/go.sum" "${core_ci}"
done
rg -Fq 'cache-dependency-path: shared/lifecycle/go.mod' "${core_ci}"
rg -q "^      GOWORK: 'off'$" "${core_ci}"
for setup in go_observability go_secretmaterial go_scylla_cdc go_translation go_lifecycle; do
  rg -Fq "if: \${{ !cancelled() && steps.${setup}.outcome == 'success' }}" "${core_ci}"
done
[[ "$(rg -Fc "if: \${{ !cancelled() && steps.checkout.outcome == 'success' }}" "${core_ci}")" -eq 4 ]]
[[ "$(rg -Fc "if: github.event_name == 'push' && github.ref == 'refs/heads/main'" "${core_ci}")" -eq 2 ]]

for target in build test lint; do
  output="$(make --no-print-directory -C "${repo_root}" -n "${target}")"
  [[ "${output}" == *"/shared/lifecycle"* ]]
done

for target in controller dev enroll-controller-serviceaccount; do
  output="$(make --no-print-directory -C "${repo_root}" -n "${target}")"
  [[ "${output}" != *"--namespace"* && "${output}" != *"SERVICEACCOUNT__NAMESPACE"* ]]
done

# Generation owns both private files; enrollment only registers public material.
signing_root="${test_dir}/controller secrets"
signing_key="${signing_root}/test-controller/privateKey"
signing_record="${signing_root}/test-controller.json"
for attempt in 1 2; do
  output="$(make --no-print-directory -C "${repo_root}" secret TARGET=signing-key \
    CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
    CONTROLLER_SERVICEACCOUNT_KEY_ID=test-key)"
  [[ "${output}" != *"PRIVATE KEY"* ]]
  jq -e --rawfile pem "${signing_key}" \
    '.format == "serviceaccount-signing-key/v1" and .values.privateKey == ($pem | @base64) and .values.keyID == ("test-key" | @base64)' \
    "${signing_record}" >/dev/null
  [[ "$(stat -c %a "${signing_key}" 2>/dev/null || stat -f %Lp "${signing_key}")" == 600 ]]
  [[ "$(stat -c %a "${signing_record}" 2>/dev/null || stat -f %Lp "${signing_record}")" == 600 ]]
  if [[ "${attempt}" == 1 ]]; then
    cp "${signing_key}" "${test_dir}/original-key"
    cp "${signing_record}" "${test_dir}/original-record"
  else
    cmp "${signing_key}" "${test_dir}/original-key"
    cmp "${signing_record}" "${test_dir}/original-record"
  fi
done
if make --no-print-directory -C "${repo_root}" secret TARGET=signing-key \
  CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
  CONTROLLER_SERVICEACCOUNT_KEY_ID=different-key >/dev/null 2>&1; then
  echo "signing record silently accepted a changed key ID" >&2; exit 1
fi
cmp "${signing_key}" "${test_dir}/original-key"
cmp "${signing_record}" "${test_dir}/original-record"
for target in controller enroll-controller-serviceaccount; do
  output="$(make --no-print-directory -C "${repo_root}" -n "${target}" \
    CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
    CONTROLLER_SERVICEACCOUNT_KEY_ID=test-key)"
  [[ "${output}" != *"generate-signing-key"* && "${output}" != *"--record-output-path"* ]]
done
make --no-print-directory -C "${repo_root}" secret TARGET=signing-key \
  DESTINATION_PATH="${test_dir}/custom/private.pem" >/dev/null
[[ -f "${test_dir}/custom/private.pem.json" ]]
make --no-print-directory -C "${repo_root}" secret TARGET=signing-key \
  DESTINATION_PATH="${test_dir}/custom/private.pem" RECORD_OUTPUT_PATH="${test_dir}/records/controller.json" >/dev/null
cmp "${test_dir}/custom/private.pem.json" "${test_dir}/records/controller.json"
make --no-print-directory -C "${repo_root}" secret TARGET=signing-key \
  DESTINATION_PATH="${test_dir}/issuer/private.pem" RECORD_OUTPUT_PATH= >/dev/null
[[ -f "${test_dir}/issuer/private.pem" && ! -e "${test_dir}/issuer/private.pem.json" ]]
make --no-print-directory -C "${repo_root}" secret TARGET=signing-key \
  ROOT="${test_dir}/relative-root" API_DIR="${repo_root}/gitstore-api" \
  DESTINATION_PATH=keys/private.pem RECORD_OUTPUT_PATH=records/controller.json >/dev/null
[[ -f "${test_dir}/relative-root/keys/private.pem" && -f "${test_dir}/relative-root/records/controller.json" ]]
if make --no-print-directory -C "${repo_root}" controller \
  CONTROLLER_SECRET_DIR="${test_dir}/missing-secrets" CONTROLLER_CHECKPOINT_DIR="${test_dir}/empty-checkpoints" \
  >"${test_dir}/missing-record.log" 2>&1; then
  echo "controller started without a signing record" >&2; exit 1
fi
rg -q 'Missing controller signing record' "${test_dir}/missing-record.log"
[[ ! -e "${test_dir}/missing-secrets/controller-manager.json" ]]

# Exercise enrollment and launch dispatch without a live API or controller.
mkdir "${test_dir}/bin"
cat >"${test_dir}/bin/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$*" in
  "run ./cmd/server gitctl bootstrap "*)
    ;;
  "run ./cmd/server gitctl enroll-serviceaccount "*)
    printf '%s\n' "$@" >"${MOCK_GO_LOG}"
    ;;
  "run ./cmd/controller")
    [[ "${GITSTORE_CONTROLLER__SERVICEACCOUNT__UID}" == "${MOCK_EXPECTED_UID}" ]]
    [[ "${GITSTORE_CONTROLLER__SERVICEACCOUNT__KEY_REF__NAME}" == test-controller ]]
    [[ "${GITSTORE_CONTROLLER__SECRET_PROVIDERS__BOOTSTRAP__BASE_PATH}" == "${MOCK_SECRET_DIR}" ]]
    printf 'controller\n' >"${MOCK_GO_LOG}"
    ;;
  *) echo "unexpected Go invocation in mocked enrollment/startup" >&2; exit 1 ;;
esac
MOCK
chmod +x "${test_dir}/bin/go"
for attempt in 1 2; do
  PATH="${test_dir}/bin:${PATH}" MOCK_GO_LOG="${test_dir}/enrollment.args" \
    make --no-print-directory -C "${repo_root}" enroll-controller-serviceaccount \
    CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
    CONTROLLER_SERVICEACCOUNT_KEY_ID=test-key API_URL=http://fixture.invalid/graphql \
    DEV_ADMIN_USERNAME=fixture-user DEV_ADMIN_PASSWORD=fixture-password
  rg -q '^--replace-existing-key$' "${test_dir}/enrollment.args"
  rg -q -F -x "${signing_key}" "${test_dir}/enrollment.args"
done
printf 'GITSTORE_CONTROLLER__SERVICEACCOUNT__UID=fixture-uid\n' >"${signing_root}/test-controller/serviceaccount.env"
PATH="${test_dir}/bin:${PATH}" MOCK_GO_LOG="${test_dir}/controller.args" MOCK_SECRET_DIR="${signing_root}" MOCK_EXPECTED_UID=fixture-uid \
  make --no-print-directory -C "${repo_root}" controller CONTROLLER_SERVICEACCOUNT_UID= \
  CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
  CONTROLLER_CHECKPOINT_DIR="${test_dir}/mock-checkpoints"
[[ "$(cat "${test_dir}/controller.args")" == controller ]]
PATH="${test_dir}/bin:${PATH}" MOCK_GO_LOG="${test_dir}/controller.args" MOCK_SECRET_DIR="${signing_root}" MOCK_EXPECTED_UID=fixture-uid \
  make --no-print-directory -C "${repo_root}" controller CONTROLLER_SERVICEACCOUNT_UID=fixture-uid \
  CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
  CONTROLLER_CHECKPOINT_DIR="${test_dir}/mock-checkpoints"
PATH="${test_dir}/bin:${PATH}" MOCK_GO_LOG="${test_dir}/controller.args" MOCK_SECRET_DIR="${signing_root}" \
  MOCK_EXPECTED_UID=Z2lkOi8vR2l0U3RvcmUvU2VydmljZUFjY291bnQvZjU2YWQyODgtZTVjOC00ZTUxLTliYTktNjYxZGQ2MDAzYmJh \
  make --no-print-directory -C "${repo_root}" controller \
  CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
  CONTROLLER_CHECKPOINT_DIR="${test_dir}/mock-checkpoints"
cmp "${signing_key}" "${test_dir}/original-key"
cmp "${signing_record}" "${test_dir}/original-record"

# An early Git service failure must stop native startup before the health timeout.
printf '#!/bin/sh\nexit 7\n' >"${test_dir}/bin/cargo"
printf '#!/bin/sh\nexit 1\n' >"${test_dir}/bin/curl"
chmod +x "${test_dir}/bin/cargo" "${test_dir}/bin/curl"
if PATH="${test_dir}/bin:${PATH}" make --no-print-directory -C "${repo_root}" dev \
  ROOT="${test_dir}/dev-root" API_DIR="${repo_root}/gitstore-api" \
  GIT_SERVICE_DIR="${repo_root}/gitstore-git-service" \
  CONTROLLER_MANAGER_DIR="${repo_root}/gitstore-controller-manager" \
  GIT_DATA_DIR="${test_dir}/dev-git" CONTROLLER_CHECKPOINT_DIR="${test_dir}/dev-checkpoints" \
  CONTROLLER_SECRET_DIR="${signing_root}" CONTROLLER_SECRET_NAME=test-controller \
  API_SERVICEACCOUNT_SIGNING_KEY_PATH="${test_dir}/issuer/private.pem" \
  CONTROLLER_PUBLIC_KEY_PATH="${test_dir}/public/controller.pem" \
  >"${test_dir}/dev-failure.log" 2>&1; then
  echo "native startup ignored a failed Git service" >&2; exit 1
fi
rg -q 'git-service 7 exited before API readiness' "${test_dir}/dev-failure.log" || {
  cat "${test_dir}/dev-failure.log" >&2; exit 1;
}

# The parent test target exports its bootstrap namespace; this case tests an
# invocation without an operator-supplied namespace.
role_output="$(env -u NAMESPACE make --no-print-directory -C "${repo_root}" add-role ROLE=reader ALLOW=product.read SCOPE=namespace WORKFLOW_DRY_RUN=1)"
[[ "${role_output}" == *"--scope namespace"* && "${role_output}" != *"--namespace"* ]]
[[ "${role_output}" == *"run ./cmd/server gitctl rbac role add"* ]]
binding_output="$(make --no-print-directory -C "${repo_root}" assign-role ROLE=reader SUBJECT=bot SUBJECT_KIND=ServiceAccount ROLE_KIND=Role SCOPE=namespace NAMESPACE=acme WORKFLOW_DRY_RUN=1)"
[[ "${binding_output}" == *"--namespace acme"* && "${binding_output}" == *"--subject-kind ServiceAccount"* && "${binding_output}" == *"--role-kind Role"* ]]
[[ "${binding_output}" == *"run ./cmd/server gitctl rbac binding add"* ]]
cluster_output="$(env -u NAMESPACE make --no-print-directory -C "${repo_root}" assign-role ROLE=reader SUBJECT=alice WORKFLOW_DRY_RUN=1)"
[[ "${cluster_output}" == *"--scope cluster"* && "${cluster_output}" != *"--namespace"* ]]
if env -u NAMESPACE make --no-print-directory -C "${repo_root}" assign-role ROLE=reader SUBJECT=alice SCOPE=namespace WORKFLOW_DRY_RUN=1 >/dev/null 2>&1; then
  echo "namespace binding silently used bootstrap NAMESPACE" >&2; exit 1
fi
if make --no-print-directory -C "${repo_root}" add-role ROLE=reader ALLOW=product.read DENY= WORKFLOW_DRY_RUN=1 >/dev/null 2>&1; then
  echo "DENY variable was accepted" >&2; exit 1
fi
if make --no-print-directory -C "${repo_root}" add-role ROLE=reader ALLOW=product.read NAMESPACE=acme WORKFLOW_DRY_RUN=1 >/dev/null 2>&1; then
  echo "role definition accepted a namespace" >&2; exit 1
fi

for invalid in check/unknown clean/all bootstrap/unknown secret/hmac generate/unknown; do
  if WORKFLOW_DRY_RUN=1 "${dispatcher}" "${invalid%/*}" "${invalid#*/}" >/dev/null 2>&1; then
    echo "invalid workflow ${invalid} unexpectedly succeeded" >&2
    exit 1
  fi
done

for public_target in check clean bootstrap secret generate; do
  case "${public_target}" in
    check|bootstrap) selector=all ;;
    clean) selector=git-data ;;
    secret) selector=jwt ;;
    generate) selector=authz ;;
  esac
  output="$(make --no-print-directory -C "${repo_root}" "${public_target}" TARGET="${selector}" WORKFLOW_DRY_RUN=1)"
  [[ "${output}" == *"family=${public_target}"* ]]
done

for removed_target in validate-local-config compose-config-check license-check credential-output-check credential-leakage-check git-clean-data bootstrap-token bootstrap-namespace bootstrap-repository gen-jwt-secret gen-hmac-secret capacity-dispatch-test test-datastore-contracts test-scylla-integration test-secret-integration; do
  if rg -q "^${removed_target}:" "${repo_root}/Makefile"; then
    echo "removed public target ${removed_target} is still defined" >&2
    exit 1
  fi
done

all_tests="$(env -u TARGET -u MAKEFLAGS -u MFLAGS -u MAKEOVERRIDES make --no-print-directory -C "${repo_root}" -n test)"
[[ "${all_tests}" == *"cargo test"* && "${all_tests}" == *"test-secret-config.sh"* &&
   "${all_tests}" == *"test-repository-capacity-stack.sh"* ]]
assert_integration_selection() {
  local output="$1" selector test_name
  selector="$(printf '%s\n' "${output}" | sed -n "s/.*go test -count=1 -race -run '\\([^']*\\)' \\.$/\\1/p")"
  [[ -n "${selector}" && "${selector}" != *$'\n'* ]] || {
    echo "expected one default integration test selector" >&2; exit 1
  }
  for test_name in TestSecretCapacityProductionEvidence TestCapacityPushScheduleAbsorbsJitterAndChargesWaiting \
    TestEndpointSplitConnectedEvidenceGate TestRepositoryControllerAdvanceAcrossReplacement \
    TestTranslationCapacityCorpusPreservesSourcesAndConcentratedFanout \
    TestTranslationAuthoringExamplesMatchIngestedCorpus TestTranslationIntegrationGitTransportPreservesCanonicalCorpus; do
    if ! printf '%s\n' "${test_name}" | grep -Eq -- "${selector}"; then
      echo "default integration selector omits ${test_name}" >&2; exit 1
    fi
  done
  if printf '%s\n' TestSecretBootstrapRotationDeployed | grep -Eq -- "${selector}"; then
    echo "default integration selector includes deployed secret integration" >&2; exit 1
  fi
}
assert_integration_selection "${all_tests}"
[[ "${all_tests}" != *"SECRET_TEST_RUN=1"* && "${all_tests}" != *"TRANSLATION_TEST_RUN=1"* &&
   "${all_tests}" != *"-tags scylla"* ]]
explicit_all="$(env -u MAKEFLAGS -u MFLAGS -u MAKEOVERRIDES make --no-print-directory -C "${repo_root}" -n test TARGET=all)"
[[ "${all_tests}" == "${explicit_all}" ]]
datastore_tests="$(make --no-print-directory -C "${repo_root}" -n test TARGET=datastore DATASTORE=memdb)"
[[ "${datastore_tests}" == *"-tags memdb"* && "${datastore_tests}" != *"-tags scylla"* ]]
scylla_tests="$(make --no-print-directory -C "${repo_root}" -n test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_ADDR=127.0.0.1:9142)"
[[ "${scylla_tests}" == *"-tags scylla"* && "${scylla_tests}" == *"127.0.0.1:9142"* ]]
[[ "${scylla_tests}" == *"go test -p 1 "* && "${scylla_tests}" == *"-count=1 -failfast -timeout 15m -skip '^TestProductVariantNative'"* ]]
scylla_full_tests="$(make --no-print-directory -C "${repo_root}" -n test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_TIER=full)"
[[ "${scylla_full_tests}" == *"go test -p 1 "* && "${scylla_full_tests}" == *"-count=1 -timeout 60m"* &&
   "${scylla_full_tests}" != *"-skip"* && "${scylla_full_tests}" != *"-failfast"* ]]
! make --no-print-directory -C "${repo_root}" -n test TARGET=datastore DATASTORE=scylla SCYLLA_TEST_TIER=other >/dev/null 2>&1
[[ "${scylla_tests}" == *"./internal/datastore/scylla/... ./tests/contract/datastore/..."* ]]
[[ "${scylla_tests}" == *"-run '^TestConfiguredServiceAccountDeletionAndReplacementScylla\$' ./internal/app"* ]]
[[ "${scylla_full_tests}" == *"-run '^TestConfiguredServiceAccountDeletionAndReplacementScylla\$' ./internal/app"* ]]
[[ "${datastore_tests}" != *"-p 1"* ]]
mkdir -p "${test_dir}/scylla-bin"
cat >"${test_dir}/scylla-bin/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf 'address=%s %s\n' "${GITSTORE_TEST_SCYLLA_ADDR}" "$*" >>"${SCYLLA_DISPATCH_LOG}"
MOCK
chmod +x "${test_dir}/scylla-bin/go"
for tier in fast full; do
  log="${test_dir}/scylla-dispatch-${tier}.log"
  PATH="${test_dir}/scylla-bin:${PATH}" SCYLLA_DISPATCH_LOG="${log}" \
    make --no-print-directory -C "${repo_root}" test TARGET=datastore DATASTORE=scylla \
    SCYLLA_TEST_ADDR=127.0.0.1:9142 SCYLLA_TEST_TIER="${tier}" >/dev/null
  [[ "$(wc -l <"${log}" | tr -d ' ')" == 2 ]]
  first="$(sed -n '1p' "${log}")"
  second="$(sed -n '2p' "${log}")"
  [[ "${first}" == *"address=127.0.0.1:9142 test -p 1 -tags scylla"* &&
     "${first}" == *"./internal/datastore/scylla/... ./tests/contract/datastore/..."* ]]
  [[ "${second}" == *"address=127.0.0.1:9142 test -p 1 -tags scylla"* &&
     "${second}" == *"-run ^TestConfiguredServiceAccountDeletionAndReplacementScylla\$ ./internal/app"* ]]
done
secret_tests="$(make --no-print-directory -C "${repo_root}" -n test TARGET=secret-integration)"
[[ "${secret_tests}" == *"SECRET_TEST_OWNED_DEPLOYMENT=1 is required"* &&
   "${secret_tests}" == *"TestSecretBootstrapRotationDeployed"* ]]
pr_ready="$(make --no-print-directory -C "${repo_root}" -n pr-ready TARGET=datastore)"
[[ "${pr_ready}" == *"cargo test"* && "${pr_ready}" == *"test-secret-config.sh"* ]]
assert_integration_selection "${pr_ready}"
for invalid in unknown api capacity ""; do
  if make --no-print-directory -C "${repo_root}" test TARGET="${invalid}" >"${test_dir}/invalid-test.log" 2>&1; then
    echo "test accepted an invalid TARGET=${invalid}" >&2
    exit 1
  fi
done
if make --no-print-directory -C "${repo_root}" test TARGET=datastore DATASTORE=unknown >/dev/null 2>&1; then
  echo "datastore tests accepted an unknown backend" >&2
  exit 1
fi
if make --no-print-directory -C "${repo_root}" test TARGET=secret-integration SECRET_TEST_OWNED_DEPLOYMENT=0 >/dev/null 2>&1; then
  echo "secret integration tests ran without explicit deployment ownership" >&2
  exit 1
fi

printf '[api\nport = 4000\n' >"${test_dir}/invalid-config.toml"
if make --no-print-directory -C "${repo_root}" check TARGET=config \
  CONFIG_FILE="${test_dir}/invalid-config.toml" POLICY_FILE="${repo_root}/config/policy.yaml" >/dev/null 2>&1; then
  echo "config check unexpectedly accepted malformed TOML" >&2
  exit 1
fi
printf 'version: v1\nroles: [\n' >"${test_dir}/invalid-policy.yaml"
if make --no-print-directory -C "${repo_root}" check TARGET=config \
  CONFIG_FILE="${repo_root}/config/config.toml" POLICY_FILE="${test_dir}/invalid-policy.yaml" >/dev/null 2>&1; then
  echo "config check unexpectedly accepted malformed YAML" >&2
  exit 1
fi

mkdir -p "${test_dir}/git-data" "${test_dir}/controller-checkpoints" "${test_dir}/preserved"
touch "${test_dir}/git-data/repository" "${test_dir}/controller-checkpoints/cursor" "${test_dir}/preserved/sentinel"

if make --no-print-directory -C "${repo_root}" clean TARGET=git-data GIT_DATA_DIR="${test_dir}/git-data" >/dev/null 2>&1; then
  echo "git-data cleanup unexpectedly ran without CONFIRM=1" >&2
  exit 1
fi
[[ -f "${test_dir}/git-data/repository" ]]

clean_output="$(make --no-print-directory -C "${repo_root}" clean TARGET=git-data CONFIRM=1 GIT_DATA_DIR="${test_dir}/git-data")"
[[ "${clean_output}" == *"Removing Git data only: ${test_dir}/git-data"* ]]
[[ ! -e "${test_dir}/git-data" ]]
[[ -f "${test_dir}/preserved/sentinel" ]]

clean_output="$(make --no-print-directory -C "${repo_root}" clean TARGET=controller-checkpoints CONFIRM=1 CONTROLLER_CHECKPOINT_DIR="${test_dir}/controller-checkpoints")"
[[ "${clean_output}" == *"Removing controller checkpoints only: ${test_dir}/controller-checkpoints"* ]]
[[ ! -e "${test_dir}/controller-checkpoints" ]]
[[ -f "${test_dir}/preserved/sentinel" ]]

if make --no-print-directory -C "${repo_root}" clean TARGET=git-data CONFIRM=1 GIT_DATA_DIR="${repo_root}" >/dev/null 2>&1; then
  echo "unsafe repository-root cleanup unexpectedly succeeded" >&2
  exit 1
fi

echo "Make workflow dispatcher tests passed"
