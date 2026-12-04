ALTER TABLE memql_meli_session_layouts
    DROP COLUMN superseded_by,
    DROP COLUMN parent_stop_id,
    DROP COLUMN thread_id,
    DROP COLUMN segment_id;
