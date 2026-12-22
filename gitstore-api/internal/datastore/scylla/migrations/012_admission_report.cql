-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (c) 2026 GitStore contributors
-- Admission reports keep point authority, bounded diagnostics, and discovery
;

CREATE TABLE IF NOT EXISTS admission_reports_by_uid (
    uid text,
    row_kind text,
    resource_version text,
    payload blob,
    PRIMARY KEY ((uid), row_kind)
) WITH cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'};

CREATE TABLE IF NOT EXISTS admission_report_diagnostics_by_uid (
    report_uid text,
    page int,
    payload blob,
    PRIMARY KEY ((report_uid), page)
);

CREATE TABLE IF NOT EXISTS admission_reports_by_discovery (
    partition text,
    position text,
    uid text,
    PRIMARY KEY ((partition), position)
) WITH CLUSTERING ORDER BY (position DESC);

CREATE TABLE IF NOT EXISTS admission_discovery_states_by_id (
    id text PRIMARY KEY,
    version text,
    cursor_key blob,
    paging_state blob,
    phase text,
    ready boolean
);
