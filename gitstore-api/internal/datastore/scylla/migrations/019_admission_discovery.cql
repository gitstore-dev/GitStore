-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (c) 2026 GitStore contributors
-- Immutable thin discovery hints, checked against point authority on every read.
-- Namespace and exact revision routes share one bounded day/shard layout.
-- No report payload or findings are copied into this index;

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

ALTER TABLE admission_reports_by_uid WITH cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'};
