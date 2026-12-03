-- SPDX-License-Identifier: AGPL-3.0-or-later
-- Copyright (c) 2026 GitStore contributors
-- One immutable terminal snapshot per report, header page -1 and at most 64 pages.
-- No CDC here, report summaries retain only the bounded manifest;

CREATE TABLE IF NOT EXISTS admission_report_diagnostics_by_uid (
    report_uid text,
    page int,
    payload blob,
    PRIMARY KEY ((report_uid), page)
);
