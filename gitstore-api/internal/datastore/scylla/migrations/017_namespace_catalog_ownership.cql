-- Add recoverable ownership without rewriting the retained Namespace baseline
;

ALTER TABLE namespace_catalog_fences_by_uid ADD owner_operation text;
