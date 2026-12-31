#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

# Prints an Admin API bearer token for bootstrap workflows on stdout.
#
# Resolution order:
#   1. BOOTSTRAP_TOKEN, used as given.
#   2. The cached token in BOOTSTRAP_TOKEN_CACHE, when the API still accepts it.
#   3. A fresh login with ADMIN_USERNAME/ADMIN_PASSWORD, which refreshes the cache.
# A missing or expired cached token therefore never blocks bootstrapping while a
# password is available.
set -euo pipefail

: "${API_URL:?API_URL is required}"
username="${ADMIN_USERNAME:-admin}"
cache="${BOOTSTRAP_TOKEN_CACHE:-}"

command -v curl >/dev/null 2>&1 || { echo "curl is required for bootstrap targets" >&2; exit 127; }
command -v jq >/dev/null 2>&1 || { echo "jq is required for bootstrap targets" >&2; exit 127; }

if [[ -n "${BOOTSTRAP_TOKEN:-}" ]]; then
  printf '%s\n' "${BOOTSTRAP_TOKEN}"
  exit 0
fi

graphql() { # token query-json
  curl --silent --show-error --connect-timeout 5 -H 'Content-Type: application/json' \
    ${1:+-H "Authorization: Bearer $1"} --data "$2" "${API_URL}"
}

if [[ -n "${cache}" && -s "${cache}" ]]; then
  cached="$(head -n 1 "${cache}")"
  probe="$(jq -n '{query: "query { __typename }"}')"
  if response="$(graphql "${cached}" "${probe}")" &&
    echo "${response}" | jq -e '(.errors // []) | length == 0' >/dev/null 2>&1; then
    printf '%s\n' "${cached}"
    exit 0
  fi
  echo "Cached bootstrap token in ${cache} is missing or expired; logging in again." >&2
fi

if [[ -z "${ADMIN_PASSWORD:-}" ]]; then
  echo "ADMIN_PASSWORD is required unless BOOTSTRAP_TOKEN is provided or ${cache:-the token cache} holds a valid token" >&2
  exit 2
fi

query='mutation Login($username: String!, $password: String!) { login(input: { username: $username, password: $password }) { token { accessToken } } }'
payload="$(jq -n --arg query "${query}" --arg username "${username}" --arg password "${ADMIN_PASSWORD}" \
  '{query: $query, variables: {username: $username, password: $password}}')"
response="$(graphql "" "${payload}")" || {
  echo "Failed to reach GitStore API at ${API_URL}. Start it with make compose or make dev." >&2
  exit 1
}
if echo "${response}" | jq -e '(.errors // []) | length > 0' >/dev/null; then
  echo "${response}" | jq -r '.errors[]?.message' | sed 's/^/GraphQL error: /' >&2
  echo "Hint: verify ADMIN_USERNAME and ADMIN_PASSWORD match users.yaml (run 'make hash-user-password PASSWORD=<password>' to generate a hash)." >&2
  exit 1
fi
token="$(echo "${response}" | jq -er '.data.login.token.accessToken // empty')" || {
  echo "Login response did not contain a token. Check ADMIN_USERNAME, ADMIN_PASSWORD, and API_URL." >&2
  exit 1
}
if [[ -n "${cache}" ]]; then
  mkdir -p "$(dirname "${cache}")"
  (umask 077 && printf '%s\n' "${token}" > "${cache}")
  echo "Token cached at ${cache}" >&2
fi
printf '%s\n' "${token}"
