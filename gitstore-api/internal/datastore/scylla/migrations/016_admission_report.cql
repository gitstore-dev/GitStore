-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (c) 2026 GitStore contributors
-- Point lookup and CAS authority only. No list projections or CDC source yet;

CREATE TABLE IF NOT EXISTS admission_reports_by_uid (
    uid text,
    row_kind text,
    resource_version text,
    payload blob,
    PRIMARY KEY ((uid), row_kind)
);
