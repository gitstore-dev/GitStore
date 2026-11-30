-- ProductVariant write fence. The authoritative table carries the private
-- per-row mutation fence and saved intent used by guarded authoring writes;
-- ordinary reads never expose either column;

ALTER TABLE product_variants_by_namespace ADD (write_fence text, mutation_intent text);
