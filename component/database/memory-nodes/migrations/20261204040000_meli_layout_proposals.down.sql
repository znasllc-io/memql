-- The previous schema represents completed revisions only.
DELETE FROM memql_meli_session_layouts WHERE result_hash IS NULL;
ALTER TABLE memql_meli_session_layouts
    DROP COLUMN attempt_id,
    DROP COLUMN eligible,
    DROP COLUMN reply,
    DROP COLUMN instruction,
    ALTER COLUMN result_hash SET NOT NULL,
    ALTER COLUMN request_hash SET NOT NULL;
