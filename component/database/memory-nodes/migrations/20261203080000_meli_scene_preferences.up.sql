-- selected records the last selected version from older Meli clients. Only an
-- explicit user action establishes a starred default.
ALTER TABLE memql_contour_scenes
    ADD COLUMN starred boolean NOT NULL DEFAULT false,
    ADD COLUMN reasons jsonb NOT NULL DEFAULT '[]'::jsonb
        CHECK (jsonb_typeof(reasons) = 'array' AND jsonb_array_length(reasons) <= 4),
    ADD CONSTRAINT memql_contour_star_liked CHECK (NOT starred OR preference = 1);
CREATE UNIQUE INDEX memql_contour_one_star
    ON memql_contour_scenes(owner_id, account_scope, schema_hash) WHERE starred;

CREATE TABLE memql_meli_scene_generations (
    owner_id text NOT NULL,
    request_id uuid NOT NULL,
    account_scope text NOT NULL,
    schema_hash text NOT NULL,
    input_hash text NOT NULL,
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','complete','failed')),
    result jsonb,
    PRIMARY KEY (owner_id, request_id),
    CHECK ((state = 'complete') = (result IS NOT NULL))
);
CREATE INDEX memql_meli_scene_generation_budget
    ON memql_meli_scene_generations(owner_id, started_at);
