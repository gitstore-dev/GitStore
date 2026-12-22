#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

capacity_response_header() {
  local file="$1" wanted="$2"
  awk -v wanted="${wanted}" '
    {
      line = $0
      sub(/\r$/, "", line)
      colon = index(line, ":")
      if (colon == 0) next
      name = tolower(substr(line, 1, colon - 1))
      if (name != tolower(wanted)) next
      value = substr(line, colon + 1)
      sub(/^[[:space:]]+/, "", value)
      sub(/[[:space:]]+$/, "", value)
      count++
      result = value
    }
    END {
      if (count == 1 && result != "") print result
    }
  ' "${file}"
}

capacity_successful_product_graphql_response() {
  jq -e 'type == "object" and (has("errors") | not) and
    (.data.products | type == "object")' "$1" >/dev/null
}
