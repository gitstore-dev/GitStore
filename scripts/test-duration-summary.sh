#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

# Summarize the slowest tests and subtests of a `go test -v` log as Markdown,
# with the slowest package time against its timeout budget.
# Usage: test-duration-summary.sh <log> [timeout-seconds] [top-n]
set -euo pipefail

log="${1:?usage: test-duration-summary.sh <log> [timeout-seconds] [top-n]}"
budget="${2:-0}"
top="${3:-15}"

awk -v budget="${budget}" -v top="${top}" '
  /^[[:space:]]*--- (PASS|FAIL): / {
    name = $3
    time = $4
    gsub(/[()s]/, "", time)
    if (index(name, "/") == 0) { count++; total += time; seconds[count] = time; names[count] = name }
    else { subcount++; subseconds[subcount] = time; subnames[subcount] = name }
  }
  # With several packages the one closest to the timeout is what matters, so
  # keep the slowest package rather than the last one printed.
  /^(ok|FAIL)[[:space:]]+[^[:space:]]+[[:space:]]+[0-9.]+s/ {
    seconds_text = $3
    gsub(/s/, "", seconds_text)
    if (seconds_text + 0 >= package_time + 0) { package_time = seconds_text; package_name = $2 }
  }
  END {
    printf "### Slowest tests (%d top-level tests, %.0f s of test time)\n\n", count, total
    if (package_time != "" && budget > 0) {
      printf "Slowest package %s: %.0f s of a %.0f s timeout (%.0f%% of the budget).\n\n", package_name, package_time, budget, 100 * package_time / budget
    }
    print "| Seconds | Test |\n| ---: | --- |"
    for (n = 0; n < top && n < count; n++) {
      best = 0
      for (i = 1; i <= count; i++) if (!(i in used) && (best == 0 || seconds[i] + 0 > seconds[best] + 0)) best = i
      if (best == 0) break
      used[best] = 1
      printf "| %.2f | `%s` |\n", seconds[best], names[best]
    }
    # A suite run as one top-level test hides where its time goes.
    if (subcount > 0) {
      print "\n#### Slowest subtests\n\n| Seconds | Subtest |\n| ---: | --- |"
      for (n = 0; n < top && n < subcount; n++) {
        best = 0
        for (i = 1; i <= subcount; i++) if (!(i in subused) && (best == 0 || subseconds[i] + 0 > subseconds[best] + 0)) best = i
        if (best == 0) break
        subused[best] = 1
        printf "| %.2f | `%s` |\n", subseconds[best], subnames[best]
      }
    }
  }
' "${log}"
