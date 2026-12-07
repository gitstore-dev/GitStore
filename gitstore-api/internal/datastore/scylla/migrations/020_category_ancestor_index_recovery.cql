-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (c) 2026 GitStore contributors
-- Durable bounded progress and namespace coverage for automatic ancestor-index recovery;

CREATE TABLE IF NOT EXISTS category_ancestor_index_recovery_by_id (
    id            text PRIMARY KEY,
    namespace     text,
    namespace_uid uuid,
    epoch         text,
    revision      text,
    phase         text,
    paging_state  blob,
    ready         boolean
) WITH gc_grace_seconds = 864000;
