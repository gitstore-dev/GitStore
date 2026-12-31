#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

# Validate that a Collection lifecycle evidence run has the independent API and
# controller replicas of the topology it will be compared on, and that alpha and
# production runs declare their dataset scale instead of inheriting the small
# diagnostic default.
set -euo pipefail
. "$(dirname "${BASH_SOURCE[0]}")/../lib/preflight.sh"

evidence_dir="${1:?evidence directory is required}"
mode="$(capacity_preflight_mode)"

if [[ "${mode}" != "diagnostic" ]]; then
  capacity_preflight_controller_topology "${mode}" "Collection lifecycle"
  [[ "${COLLECTION_CAPACITY_PRODUCTS:-}" =~ ^[1-9][0-9]*$ ]] || {
    echo "Collection lifecycle ${mode} runs require an explicit COLLECTION_CAPACITY_PRODUCTS dataset scale" >&2
    exit 2
  }
fi

capacity_preflight_controller_environment "${mode}" >"${evidence_dir}/preflight-environment.json"
