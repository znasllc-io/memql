-- A submitted design request can remain on its owner's daily rail before
-- generation. Earlier completed stops have no recoverable instruction.
ALTER TABLE memql_meli_session_layouts
    ALTER COLUMN result_hash DROP NOT NULL,
    ALTER COLUMN request_hash DROP NOT NULL,
    ADD COLUMN instruction text CHECK (char_length(instruction) BETWEEN 1 AND 1000),
    ADD COLUMN attempt_id uuid,
    ADD COLUMN eligible boolean,
    ADD COLUMN reply text CHECK (char_length(reply) BETWEEN 1 AND 400),
    ADD CHECK ((result_hash IS NULL) = (request_hash IS NULL)),
    ADD CHECK (result_hash IS NOT NULL OR instruction IS NOT NULL);
