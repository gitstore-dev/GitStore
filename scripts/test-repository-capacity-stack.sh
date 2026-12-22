#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
source "${repo_root}/scripts/test-fixtures/shell.sh"
shell_test_setup repository-capacity-stack

write_mock "${test_dir}/bin/docker" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${REPOSITORY_CAPACITY_DOCKER_LOG}"
if [[ -n "${REPOSITORY_CAPACITY_TTL_LOG:-}" ]]; then
  printf '%s %s\n' "${CAPACITY_SERVICEACCOUNT_DEFAULT_TTL:-}" "${CAPACITY_SERVICEACCOUNT_MAX_TTL:-}" >"${REPOSITORY_CAPACITY_TTL_LOG}"
fi
EOF

write_mock "${test_dir}/bin/curl" <<'EOF'
#!/usr/bin/env bash
case "${*: -1}" in
  */health)
    if [[ -n "${TEST_CAPACITY_HEALTH_DIR:-}" ]]; then
      port="${*: -1}"
      port="${port##*:}"
      port="${port%%/*}"
      phase=before
      [[ ! -f "${TEST_CAPACITY_HEALTH_DIR}/after" ]] || phase=after
      if [[ "${phase}" == before && -f "${TEST_CAPACITY_HEALTH_DIR}/recover-${port}" &&
            ! -f "${TEST_CAPACITY_HEALTH_DIR}/seen-${port}" ]]; then
        touch "${TEST_CAPACITY_HEALTH_DIR}/seen-${port}"
        printf '%s\n' '{"ready":false,"credentialReady":true,"kinds":{"Repository":{"registered":true}}}'
        exit 0
      fi
      cat "${TEST_CAPACITY_HEALTH_DIR}/${phase}-${port}.json"
      [[ ! -f "${TEST_CAPACITY_HEALTH_DIR}/http-error-${phase}-${port}" ]] || exit 22
      exit 0
    fi
    printf '%s\n' '{"ready":true,"credentialReady":true,"kinds":{"Repository":{"registered":true}}}'
    ;;
  */metrics)
    port="${*: -1}"
    port="${port##*:}"
    port="${port%%/*}"
    if [[ -n "${TEST_CAPACITY_HEALTH_DIR:-}" ]]; then
      [[ ! -f "${TEST_CAPACITY_HEALTH_DIR}/identity-missing-after-${port}" ]] || exit 0
      if [[ -f "${TEST_CAPACITY_HEALTH_DIR}/identity-same-after-${port}" ]]; then
        printf 'gitstore_controller_process_instance_info{instance_id="shared-controller"} 1\n'
        exit 0
      fi
    fi
    printf 'gitstore_controller_process_instance_info{instance_id="controller-%s"} 1\n' "${port}"
    [[ -z "${TEST_CAPACITY_HEALTH_DIR:-}" ||
       ! -f "${TEST_CAPACITY_HEALTH_DIR}/metrics-error-after-${port}" ]] || exit 22
    ;;
  *) printf '\n' ;;
esac
EOF

export REPOSITORY_CAPACITY_DOCKER_LOG="${test_dir}/docker.log"
: >"${REPOSITORY_CAPACITY_DOCKER_LOG}"
for flag in 1 true 2 -1; do
  assert_rejected "managed stack accepted unavailable or invalid secret scenario" "${test_dir}/secret-preflight.log" \
    env PATH="${test_dir}/bin:${PATH}" CHAOS_CONFIRM=0 REPOSITORY_CAPACITY_SECRET_SCENARIO="${flag}" \
    "${repo_root}/scripts/repository-capacity-stack.sh" local-alpha
done
[[ ! -s "${REPOSITORY_CAPACITY_DOCKER_LOG}" ]] || {
  echo "secret scenario guard ran Docker before rejecting the request" >&2
  exit 1
}
PATH="${test_dir}/bin:${PATH}" \
  CAPACITY_GIT_REVISION=0123456789abcdef0123456789abcdef01234567 \
  REPOSITORY_CAPACITY_STATE_DIR="${test_dir}/state" \
  REPOSITORY_CAPACITY_PROJECT=capacity-test \
  "${repo_root}/scripts/repository-capacity-stack.sh" config

grep -q -- '-p capacity-test --profile capacity-stack' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
grep -q -- 'compose.capacity.yml config' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
if grep -q -- 'capacity-cluster' "${REPOSITORY_CAPACITY_DOCKER_LOG}"; then
  echo "the default topology must be a single Scylla node" >&2
  exit 1
fi

: >"${REPOSITORY_CAPACITY_DOCKER_LOG}"
PATH="${test_dir}/bin:${PATH}" \
  CAPACITY_GIT_REVISION=0123456789abcdef0123456789abcdef01234567 \
  REPOSITORY_CAPACITY_STATE_DIR="${test_dir}/state" \
  REPOSITORY_CAPACITY_PROJECT=capacity-test \
  REPOSITORY_CAPACITY_SCYLLA_NODES=3 \
  "${repo_root}/scripts/repository-capacity-stack.sh" config
grep -q -- '--profile capacity-cluster' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
if PATH="${test_dir}/bin:${PATH}" REPOSITORY_CAPACITY_SCYLLA_NODES=2 \
  REPOSITORY_CAPACITY_STATE_DIR="${test_dir}/state" \
  "${repo_root}/scripts/repository-capacity-stack.sh" config >/dev/null 2>&1; then
  echo "an unsupported Scylla node count was accepted" >&2
  exit 1
fi

PATH="${test_dir}/bin:${PATH}" CHAOS_CONFIRM=1 REPOSITORY_CAPACITY_SECRET_SCENARIO=1 \
  REPOSITORY_CAPACITY_STATE_DIR="${test_dir}/state" \
  REPOSITORY_CAPACITY_TTL_LOG="${test_dir}/ttl.log" \
  "${repo_root}/scripts/repository-capacity-stack.sh" config
[[ "$(cat "${test_dir}/ttl.log")" == "60s 60s" ]]

: >"${REPOSITORY_CAPACITY_DOCKER_LOG}"
touch "${test_dir}/replace"
PATH="${test_dir}/bin:${PATH}" \
  "${repo_root}/scripts/watch-repository-capacity-replacement.sh" \
  "${test_dir}/replace" capacity-test 0123456789abcdef0123456789abcdef01234567

[[ "$(wc -l <"${REPOSITORY_CAPACITY_DOCKER_LOG}" | tr -d ' ')" == 3 ]]
grep -q -- 'stop api-b$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
grep -q -- 'rm -f api-b$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
grep -q -- 'up -d --no-deps api-b$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
if grep -Eq '(api-a|controller-manager)' "${REPOSITORY_CAPACITY_DOCKER_LOG}"; then
  echo "replacement watcher touched a non-target service" >&2
  exit 1
fi

if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  for overlay in compose.scylla.yml compose.scylla.cluster.yml; do
    env -u GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE docker compose --env-file /dev/null --profile local \
      -f "${repo_root}/compose.yml" -f "${repo_root}/compose.local.yml" -f "${repo_root}/${overlay}" \
      config --format json |
      jq -e '.services.api.environment.GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE == "gitstore" and
        (.services["scylla-init"].command | join(" ") |
          contains("CREATE KEYSPACE IF NOT EXISTS gitstore") and
          (test("(?i)\\b(drop|alter|truncate|delete|update|insert)\\b") | not))' >/dev/null
    GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE=custom_keyspace docker compose --env-file /dev/null --profile local \
      -f "${repo_root}/compose.yml" -f "${repo_root}/compose.local.yml" -f "${repo_root}/${overlay}" \
      config --format json |
      jq -e '.services.api.environment.GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE == "custom_keyspace" and
        (.services["scylla-init"].command | join(" ") | contains("CREATE KEYSPACE IF NOT EXISTS custom_keyspace"))' >/dev/null
  done
  default_observability_render="${test_dir}/compose-observability.json"
  env -u CAPACITY_PROMETHEUS_TARGETS_FILE docker compose --profile capacity \
    -f "${repo_root}/compose.yml" \
    -f "${repo_root}/compose.local.yml" \
    -f "${repo_root}/compose.capacity.yml" config --format json >"${default_observability_render}"
  jq -e '
    .services["capacity-prometheus"].volumes[] |
    select(.target == "/etc/prometheus/targets.json") |
    .source | endswith("/tests/capacity/prometheus/empty-targets.json")
  ' "${default_observability_render}" >/dev/null

  rendered="${test_dir}/compose.json"
  env -u GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE \
    CAPACITY_GIT_REVISION=0123456789abcdef0123456789abcdef01234567 \
    CONFIG_FILE="${repo_root}/config/config.toml" \
    CAPACITY_PROMETHEUS_TARGETS_FILE="${test_dir}/prometheus-targets.json" \
    SCYLLA_CLUSTER_SMP=1 SCYLLA_CLUSTER_MEMORY_LIMIT=1536m \
    docker compose --env-file /dev/null -p capacity-render-test --profile capacity-stack --profile capacity-cluster \
      -f "${repo_root}/compose.yml" \
      -f "${repo_root}/compose.scylla.cluster.yml" \
      -f "${repo_root}/compose.capacity.yml" config --format json >"${rendered}"
  jq -e '
    .services["scylla-1"].container_name == "gitstore-capacity-scylla-1" and
    any(.services["api-a"].ports[]; .target==4000 and .published=="4000") and
    any(.services["api-a"].ports[]; .target==4001 and .published=="4100") and
    any(.services["api-b"].ports[]; .target==4000 and .published=="4001") and
    any(.services["api-b"].ports[]; .target==4001 and .published=="4101") and
    .services["scylla-2"].container_name == "gitstore-capacity-scylla-2" and
    .services["scylla-3"].container_name == "gitstore-capacity-scylla-3" and
    ((.services["scylla-1"].ports // []) | length) == 0 and
    .services["api-b"].depends_on["api-a"].condition == "service_healthy" and
    .services["api-b"].depends_on["capacity-credential-bootstrap"].condition == "service_completed_successfully" and
    .services["api-b"].depends_on["scylla-init"].condition == "service_completed_successfully" and
    .services["api-a"].environment.GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE == "gitstore" and
    .services["api-b"].environment.GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE == "gitstore" and
    (.services["scylla-init"].command | join(" ") |
      contains("CREATE KEYSPACE IF NOT EXISTS gitstore") and
      (test("(?i)\\b(drop|alter|truncate|delete|update|insert)\\b") | not)) and
    .services["api-b"].depends_on["capacity-git-service"].condition == "service_started" and
    .services["api-a"].command[0] == "/app/api" and
    .services["api-a"].healthcheck.test == ["CMD", "/app/api", "gitctl", "healthcheck"] and
    .services["capacity-credential-bootstrap"].build.target == "debug" and
    .services["capacity-serviceaccount-enrollment"].command[:2] == ["/app/api", "gitctl"] and
    .services["capacity-git-service"].environment.GITSTORE_GIT_SERVICE__CATALOG__URI == "dns:///api-a:6000" and
    ((.services["capacity-credential-bootstrap"].ports // []) | length) == 0 and
    ((.services["capacity-serviceaccount-enrollment"].ports // []) | length) == 0 and
    (.services["api-a"].depends_on["api-b"] == null)
  ' "${rendered}" >/dev/null

  GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE=custom_keyspace \
    docker compose --env-file /dev/null -p capacity-render-test --profile capacity-stack --profile capacity-cluster \
      -f "${repo_root}/compose.yml" -f "${repo_root}/compose.scylla.cluster.yml" \
      -f "${repo_root}/compose.capacity.yml" config --format json |
    jq -e '.services["api-a"].environment.GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE == "custom_keyspace" and
      .services["api-b"].environment.GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE == "custom_keyspace" and
      (.services["scylla-init"].command | join(" ") | contains("CREATE KEYSPACE IF NOT EXISTS custom_keyspace"))' >/dev/null

  secret_rendered="${test_dir}/compose-secret.json"
  REPOSITORY_CAPACITY_SECRET_SCENARIO=1 \
    CAPACITY_SERVICEACCOUNT_DEFAULT_TTL=60s \
    CAPACITY_SERVICEACCOUNT_MAX_TTL=60s \
    CAPACITY_API_IMAGE="localhost/api@sha256:$(printf '%064d' 1)" \
    CAPACITY_CONTROLLER_IMAGE="localhost/controller@sha256:$(printf '%064d' 2)" \
    CAPACITY_GIT_SERVICE_IMAGE="localhost/git@sha256:$(printf '%064d' 3)" \
    CAPACITY_CONTROLLER_A_CONFIG_FILE="${test_dir}/owned-fixture/controller-a/config.toml" \
    CAPACITY_CONTROLLER_B_CONFIG_FILE="${test_dir}/owned-fixture/controller-b/config.toml" \
    CAPACITY_CONTROLLER_A_SECRET_SOURCE="${test_dir}/owned-fixture/controller-a/provider" \
    CAPACITY_CONTROLLER_B_SECRET_SOURCE="${test_dir}/owned-fixture/controller-b/provider" \
    docker compose -p capacity-render-test --profile capacity-stack --profile capacity-cluster \
      -f "${repo_root}/compose.yml" \
      -f "${repo_root}/compose.scylla.cluster.yml" \
      -f "${repo_root}/compose.capacity.yml" config --format json >"${secret_rendered}"
  jq -e --arg root "${test_dir}/owned-fixture" '
    (.services["api-a"].image | startswith("localhost/api@sha256:")) and
    (.services["api-b"].image == .services["api-a"].image) and
    (.services["controller-manager-a"].image | startswith("localhost/controller@sha256:")) and
    (.services["controller-manager-b"].image == .services["controller-manager-a"].image) and
    (.services["capacity-git-service"].image | startswith("localhost/git@sha256:")) and
    (.services["api-a"].environment.REPOSITORY_CAPACITY_SECRET_SCENARIO == "1") and
    (.services["api-b"].environment.REPOSITORY_CAPACITY_SECRET_SCENARIO == "1") and
    (.services["api-a"].environment.GITSTORE_API__AUTH__SERVICEACCOUNT__DEFAULT_TTL == "60s") and
    (.services["api-a"].environment.GITSTORE_API__AUTH__SERVICEACCOUNT__MAX_TTL == "60s") and
    (.services["api-b"].environment.GITSTORE_API__AUTH__SERVICEACCOUNT__MAX_TTL == "60s") and
    (.services["capacity-git-service"].environment.GITSTORE_GIT_SERVICE__CATALOG__URI == "dns:///api-a:6000") and
    ([.services["controller-manager-a"], .services["controller-manager-b"]] |
      all((.volumes | length) == 4 and
          ([.volumes[] | select(.target == "/run/secrets" and .read_only == true)] | length) == 1 and
          ([.volumes[] | select(.target == "/etc/gitstore/gitstore.toml" and .read_only == true)] | length) == 1 and
          ([.volumes[] | select(.source == "controller-serviceaccount-secrets")] | length) == 0)) and
    ([.services["controller-manager-a"].volumes[] | select(.target == "/run/secrets")][0].source == ($root + "/controller-a/provider")) and
    ([.services["controller-manager-b"].volumes[] | select(.target == "/run/secrets")][0].source == ($root + "/controller-b/provider")) and
    ([.services["controller-manager-a"].volumes[] | select(.target == "/etc/gitstore/gitstore.toml")][0].source == ($root + "/controller-a/config.toml")) and
    ([.services["controller-manager-b"].volumes[] | select(.target == "/etc/gitstore/gitstore.toml")][0].source == ($root + "/controller-b/config.toml")) and
    ([.services["controller-manager-a"].volumes[] | select(.target == "/var/lib/gitstore/checkpoints")][0].source !=
     [.services["controller-manager-b"].volumes[] | select(.target == "/var/lib/gitstore/checkpoints")][0].source)
  ' "${secret_rendered}" >/dev/null
fi

# A verifier failure before the replacement trigger must reap the watcher and
# must not reference a function-local PID after run_alpha returns.
write_mock "${test_dir}/bin/capacity-runner" <<'EOF'
#!/usr/bin/env bash
until [[ -r "${REPOSITORY_CAPACITY_WATCHER_READY_FILE}" ]]; do sleep 0.01; done
exit 17
EOF
write_mock "${test_dir}/bin/replacement-watcher" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$$" >"${REPOSITORY_CAPACITY_WATCHER_PID_FILE}"
trap 'printf "%s\n" stopped >"${REPOSITORY_CAPACITY_WATCHER_STOP_FILE}"; exit 0' TERM INT
printf '%s\n' ready >"${REPOSITORY_CAPACITY_WATCHER_READY_FILE}"
while :; do sleep 1; done
EOF
mkdir -p "${test_dir}/failed-state"
printf 'token\n' >"${test_dir}/failed-state/token"
: >"${REPOSITORY_CAPACITY_DOCKER_LOG}"
set +e
failure_output="$(PATH="${test_dir}/bin:${PATH}" \
  CAPACITY_GIT_REVISION=0123456789abcdef0123456789abcdef01234567 \
  REPOSITORY_CAPACITY_HOST_MEMORY_BYTES=17179869184 \
  REPOSITORY_CAPACITY_RUNNER="${test_dir}/bin/capacity-runner" \
  REPOSITORY_CAPACITY_REPLACEMENT_WATCHER="${test_dir}/bin/replacement-watcher" \
  REPOSITORY_CAPACITY_WATCHER_PID_FILE="${test_dir}/watcher.pid" \
  REPOSITORY_CAPACITY_WATCHER_READY_FILE="${test_dir}/watcher.ready" \
  REPOSITORY_CAPACITY_WATCHER_STOP_FILE="${test_dir}/watcher.stopped" \
  REPOSITORY_CAPACITY_STATE_DIR="${test_dir}/failed-state" \
  REPOSITORY_CAPACITY_PROJECT=capacity-test \
  "${repo_root}/scripts/repository-capacity-stack.sh" local-alpha 2>&1)"
failure_status=$?
set -e
[[ "${failure_status}" == 17 ]]
if grep -q 'unbound variable' <<<"${failure_output}"; then
  echo "replacement watcher cleanup referenced an unbound variable" >&2
  exit 1
fi
[[ -r "${test_dir}/watcher.pid" ]]
[[ -r "${test_dir}/watcher.stopped" ]]
grep -q -- 'up -d --build api-a api-b controller-manager-a controller-manager-b$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
grep -q -- 'ps --all$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
grep -q -- 'logs --no-color$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
grep -q -- 'down -v --remove-orphans$' "${REPOSITORY_CAPACITY_DOCKER_LOG}"
[[ -f "${test_dir}/failed-state/compose-failure-ps.log" ]]
[[ -f "${test_dir}/failed-state/compose-failure.log" ]]

write_mock "${test_dir}/bin/healthy-capacity-runner" <<'EOF'
#!/usr/bin/env bash
until [[ -r "${REPOSITORY_CAPACITY_WATCHER_READY_FILE}" ]]; do sleep 0.01; done
metadata_dir="${CAPACITY_EVIDENCE_DIR}/repository/lifecycle/alpha/${CAPACITY_RUN_ID}"
mkdir -p "${metadata_dir}"
printf '%s\n' '{"passed":true,"fixture":"preserved"}' >"${metadata_dir}/metadata.json"
touch "${TEST_CAPACITY_HEALTH_DIR}/after"
EOF
mkdir -p "${test_dir}/watcher-state"
printf 'token\n' >"${test_dir}/watcher-state/token"
healthy='{"ready":true,"credentialReady":true,"kinds":{"Repository":{"registered":true}}}'
prepare_controller_health() {
  local controller_port
  mkdir -p "${health_dir}"
  for controller_port in 5001 5002; do
    printf '%s\n' "${healthy}" >"${health_dir}/before-${controller_port}.json"
    printf '%s\n' "${healthy}" >"${health_dir}/after-${controller_port}.json"
  done
}

run_managed_stack() (
  local action="$1"
  shift
  env PATH="${test_dir}/bin:${PATH}" CAPACITY_RUN_ID=owned-run \
    CAPACITY_GIT_REVISION=0123456789abcdef0123456789abcdef01234567 \
    REPOSITORY_CAPACITY_HOST_MEMORY_BYTES=17179869184 REPOSITORY_CAPACITY_WAIT_SECONDS=0 \
    REPOSITORY_CAPACITY_STATE_DIR="${test_dir}/watcher-state" REPOSITORY_CAPACITY_PROJECT=capacity-test \
    REPOSITORY_CAPACITY_RUNNER="${test_dir}/bin/healthy-capacity-runner" \
    REPOSITORY_CAPACITY_REPLACEMENT_WATCHER="${test_dir}/bin/replacement-watcher" \
    REPOSITORY_CAPACITY_WATCHER_PID_FILE="${health_dir}/watcher.pid" \
    REPOSITORY_CAPACITY_WATCHER_READY_FILE="${health_dir}/watcher.ready" \
    REPOSITORY_CAPACITY_WATCHER_STOP_FILE="${health_dir}/watcher.stopped" \
    CAPACITY_EVIDENCE_DIR="${health_dir}/evidence" TEST_CAPACITY_HEALTH_DIR="${health_dir}" \
    "$@" "${repo_root}/scripts/repository-capacity-stack.sh" "${action}"
)

for port in 5001 5002; do
  for readiness in false missing string credential registration malformed empty http-error metrics-error identity-missing identity-same; do
    case "${readiness}" in
      false) unhealthy='{"ready":false,"credentialReady":true,"kinds":{"Repository":{"registered":true}}}' ;;
      missing) unhealthy='{"credentialReady":true,"kinds":{"Repository":{"registered":true}}}' ;;
      string) unhealthy='{"ready":"true","credentialReady":true,"kinds":{"Repository":{"registered":true}}}' ;;
      credential) unhealthy='{"ready":true,"credentialReady":false,"kinds":{"Repository":{"registered":true}}}' ;;
      registration) unhealthy='{"ready":true,"credentialReady":true,"kinds":{"Repository":{"registered":false}}}' ;;
      malformed) unhealthy='{' ;;
      empty) unhealthy='' ;;
      http-error|metrics-error|identity-missing|identity-same) unhealthy="${healthy}" ;;
    esac
    for phase in before after; do
      case "${readiness}/${phase}" in
        metrics-error/before|identity-missing/before|identity-same/before) continue ;;
      esac
      health_dir="${test_dir}/health-${port}-${readiness}-${phase}"
      prepare_controller_health
      printf '%s\n' "${unhealthy}" >"${health_dir}/${phase}-${port}.json"
      [[ "${readiness}" != http-error ]] || touch "${health_dir}/http-error-${phase}-${port}"
      case "${readiness}" in
        metrics-error|identity-missing) touch "${health_dir}/${readiness}-${phase}-${port}" ;;
        identity-same)
          touch "${health_dir}/identity-same-after-5001" "${health_dir}/identity-same-after-5002"
          ;;
      esac
      action=wait
      [[ "${phase}" != after ]] || action=alpha
      if run_managed_stack "${action}" >"${health_dir}/result.log" 2>&1; then
        echo "managed stack accepted ${readiness} readiness on controller port ${port} ${phase} load" >&2
        exit 1
      fi
      if [[ "${phase}" == after ]]; then
        jq -e '.passed == false and .fixture == "preserved"' \
          "${health_dir}/evidence/repository/lifecycle/alpha/owned-run/metadata.json" >/dev/null || {
          echo "post-run readiness failure left successful or damaged metadata on controller port ${port}" >&2
          exit 1
        }
        [[ -f "${health_dir}/watcher.stopped" ]]
      else
        [[ ! -e "${health_dir}/after" && ! -e "${health_dir}/watcher.pid" ]]
      fi
    done
  done
done

health_dir="${test_dir}/health-recovered"
prepare_controller_health
for controller_port in 5001 5002; do
  touch "${health_dir}/recover-${controller_port}"
done
run_managed_stack alpha REPOSITORY_CAPACITY_WAIT_SECONDS=5 >"${health_dir}/result.log" 2>&1
[[ -f "${health_dir}/seen-5001" && -f "${health_dir}/seen-5002" &&
   -f "${health_dir}/after" && -f "${health_dir}/watcher.stopped" ]]
jq -e '.passed == true and .fixture == "preserved"' \
  "${health_dir}/evidence/repository/lifecycle/alpha/owned-run/metadata.json" >/dev/null

alpha_recipe="$(make --no-print-directory -C "${repo_root}" -n capacity TARGET=repository PROFILE=lifecycle MODE=alpha)"
grep -q 'repository-capacity-stack.sh local-alpha' <<<"${alpha_recipe}"
if grep -q 'run-capacity-target.sh' <<<"${alpha_recipe}"; then
  echo "Repository alpha capacity command bypassed the local stack owner" >&2
  exit 1
fi
production_recipe="$(make --no-print-directory -C "${repo_root}" -n capacity TARGET=repository PROFILE=lifecycle MODE=production)"
grep -q 'run-capacity-target.sh "repository" "lifecycle" "production"' <<<"${production_recipe}"
if grep -q 'repository-capacity-stack.sh' <<<"${production_recipe}"; then
  echo "Repository production capacity command must use an external deployment" >&2
  exit 1
fi
for removed_target in repository-capacity-up repository-capacity-wait repository-capacity-token repository-capacity-alpha repository-capacity-down; do
  if make --no-print-directory -C "${repo_root}" -n "${removed_target}" >/dev/null 2>&1; then
    echo "removed public target still exists: ${removed_target}" >&2
    exit 1
  fi
done

echo "repository capacity stack dispatch tests passed"
