-- A layout reply belongs to the confirmed request, never to the reusable
-- scene. Older completed requests have no model-authored message.
ALTER TABLE memql_meli_scene_generations ADD COLUMN generated_reply text
    CHECK (generated_reply IS NULL OR (char_length(generated_reply) BETWEEN 1 AND 240 AND state = 'complete'));
ALTER TABLE memql_meli_session_layouts ADD COLUMN generated_reply text
    CHECK (generated_reply IS NULL OR (char_length(generated_reply) BETWEEN 1 AND 240 AND result_hash IS NOT NULL));
