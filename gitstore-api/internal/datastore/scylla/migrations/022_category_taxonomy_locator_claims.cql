-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (c) 2026 GitStore contributors
-- Keep write reservations separate from rebuildable CategoryTaxonomy locators;

CREATE TABLE IF NOT EXISTS category_taxonomy_name_claims_by_key (
    namespace          text,
    name               text,
    uid                uuid,
    creation_timestamp timestamp,
    seen_epoch         text,
    PRIMARY KEY ((namespace), name)
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomy_uid_claims_by_uid (
    uid                uuid PRIMARY KEY,
    namespace          text,
    creation_timestamp timestamp,
    seen_epoch         text
) WITH gc_grace_seconds = 864000;

CREATE TABLE IF NOT EXISTS category_taxonomy_locator_recovery_by_id (
    id            text PRIMARY KEY,
    epoch         text,
    revision      text,
    phase         text,
    paging_state  blob,
    ready         boolean
) WITH gc_grace_seconds = 864000;
