-- Each authoring turn keeps its immutable proposal ID. Existing exchanges
-- are single-turn segments until the user explicitly continues them.
ALTER TABLE memql_meli_session_layouts
    ADD COLUMN segment_id text,
    ADD COLUMN thread_id text,
    ADD COLUMN parent_stop_id text,
    ADD COLUMN next_stop_id text,
    ADD CHECK ((segment_id IS NULL) = (thread_id IS NULL)),
    ADD CHECK (parent_stop_id IS NULL OR (segment_id IS NOT NULL AND parent_stop_id <> stop_id)),
    ADD CHECK (next_stop_id IS NULL OR
        (next_stop_id <> stop_id AND NOT canceled AND (attempt_id IS NULL OR result_hash IS NOT NULL)));
