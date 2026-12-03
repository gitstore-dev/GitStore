#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (c) 2026 GitStore contributors

# Verifies that bootstrap token resolution reuses a valid cached token and
# replaces a missing or expired one by logging in, against a fake local API.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
helper="${root}/scripts/bootstrap-token.sh"
work="$(mktemp -d)"
server_pid=""
cleanup() {
  [[ -z "${server_pid}" ]] || kill "${server_pid}" 2>/dev/null || true
  rm -rf "${work}"
}
trap cleanup EXIT

python3 - "${work}" <<'PY' &
import json, sys, os
from http.server import BaseHTTPRequestHandler, HTTPServer
work = sys.argv[1]
logins = os.path.join(work, "logins")
class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args): pass
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if "login(" in body["query"]:
            n = 1 + (int(open(logins).read()) if os.path.exists(logins) else 0)
            open(logins, "w").write(str(n))
            reply = {"data": {"login": {"token": {"accessToken": f"fresh-{n}"}}}}
        elif self.headers.get("Authorization") in ("Bearer good-token", "Bearer fresh-1", "Bearer fresh-2"):
            reply = {"data": {"__typename": "Query"}}
        else:
            reply = {"errors": [{"message": "invalid or expired credentials"}]}
        data = json.dumps(reply).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
server = HTTPServer(("127.0.0.1", 0), Handler)
open(os.path.join(work, "port"), "w").write(str(server.server_port))
server.serve_forever()
PY
server_pid=$!
for _ in $(seq 1 50); do [[ -s "${work}/port" ]] && break; sleep 0.1; done
[[ -s "${work}/port" ]] || { echo "fake API did not start" >&2; exit 1; }

export API_URL="http://127.0.0.1:$(cat "${work}/port")/admin/graphql"
export ADMIN_USERNAME=admin
cache="${work}/cache/bootstrap-token"
export BOOTSTRAP_TOKEN_CACHE="${cache}"
login_count() { cat "${work}/logins" 2>/dev/null || echo 0; }
fail() { echo "FAIL: $*" >&2; exit 1; }

# A missing cache logs in once and stores the token.
unset BOOTSTRAP_TOKEN
token="$(ADMIN_PASSWORD=secret bash "${helper}" 2>/dev/null)"
[[ "${token}" == fresh-1 ]] || fail "missing cache: got '${token}'"
[[ "$(cat "${cache}")" == fresh-1 ]] || fail "missing cache: token not cached"
[[ "$(login_count)" == 1 ]] || fail "missing cache: expected one login"

# A valid cached token is reused without logging in or needing a password.
token="$(env -u ADMIN_PASSWORD bash "${helper}" 2>/dev/null)"
[[ "${token}" == fresh-1 ]] || fail "valid cache: got '${token}'"
[[ "$(login_count)" == 1 ]] || fail "valid cache: must not log in again"

# An expired cached token is replaced.
printf 'expired-token\n' > "${cache}"
token="$(ADMIN_PASSWORD=secret bash "${helper}" 2>/dev/null)"
[[ "${token}" == fresh-2 ]] || fail "expired cache: got '${token}'"
[[ "$(cat "${cache}")" == fresh-2 ]] || fail "expired cache: cache not refreshed"
[[ "$(login_count)" == 2 ]] || fail "expired cache: expected one more login"

# An expired token without a password fails with an actionable message.
printf 'expired-token\n' > "${cache}"
if message="$(env -u ADMIN_PASSWORD bash "${helper}" 2>&1)"; then fail "expired cache without password must fail"; fi
grep -q 'ADMIN_PASSWORD' <<<"${message}" || fail "expired cache without password: unhelpful message '${message}'"
[[ "$(login_count)" == 2 ]] || fail "no password: must not attempt a login"

# An explicit token is used as given, without any request.
token="$(BOOTSTRAP_TOKEN=explicit env -u ADMIN_PASSWORD bash "${helper}" 2>/dev/null)"
[[ "${token}" == explicit ]] || fail "explicit token: got '${token}'"
[[ "$(login_count)" == 2 ]] || fail "explicit token: must not log in"

echo "bootstrap token resolution checks passed"
