CREATE TABLE IF NOT EXISTS memql_contour_scenes (
    owner_id text NOT NULL,
    account_scope text NOT NULL,
    schema_hash text NOT NULL,
    scene_hash text NOT NULL,
    descriptor jsonb NOT NULL,
    preference smallint NOT NULL DEFAULT 0 CHECK (preference IN (-1,0,1)),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (owner_id, account_scope, schema_hash, scene_hash)
);
