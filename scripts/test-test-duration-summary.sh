#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
log="$(mktemp)"
trap 'rm -f "${log}"' EXIT
printf '%s\n' \
  '--- PASS: TestSlow (12.50s)' \
  '    --- PASS: TestSlow/sub (11.00s)' \
  '--- PASS: TestFast (0.20s)' \
  '--- FAIL: TestMid (3.10s)' \
  'ok  	example.com/x	180.5s' \
  'ok  	example.com/x/helper	0.2s' >"${log}"

output="$("${repo_root}/scripts/test-duration-summary.sh" "${log}" 240 2)"
[[ "${output}" == *"3 top-level tests"* ]] || { echo "subtests must not be counted" >&2; exit 1; }
[[ "${output}" == *"example.com/x: 180 s"* && "${output}" == *"75% of the budget"* ]] || { echo "the slowest package, not the last, must be shown against the budget" >&2; exit 1; }
slowest="$(grep -n 'TestSlow' <<<"${output}" | head -1 | cut -d: -f1)"
mid="$(grep -n 'TestMid' <<<"${output}" | head -1 | cut -d: -f1)"
(( slowest < mid )) || { echo "tests must be ordered slowest first" >&2; exit 1; }
[[ "${output}" != *"TestFast"* ]] || { echo "only the requested number of tests may be listed" >&2; exit 1; }
[[ "${output}" == *"Slowest subtests"* && "${output}" == *'`TestSlow/sub`'* ]] || { echo "subtests must be ranked separately" >&2; exit 1; }
echo "test duration summary tests passed"
