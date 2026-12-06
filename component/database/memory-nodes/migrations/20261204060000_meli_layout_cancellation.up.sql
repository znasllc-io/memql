ALTER TABLE memql_meli_session_layouts
    ADD COLUMN canceled boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT memql_meli_cancel_unconfirmed
        CHECK (NOT canceled OR (instruction IS NOT NULL AND attempt_id IS NULL AND result_hash IS NULL));
