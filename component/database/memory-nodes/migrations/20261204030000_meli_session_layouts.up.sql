-- Daily rail stops refer to saved layout descriptors. They survive expiry of
-- the short-lived inference receipt and never store the records being displayed.
CREATE TABLE memql_meli_session_layouts (
    goal_id text NOT NULL REFERENCES memql_meli_surface_work(goal_id),
    group_key text NOT NULL,
    schema_hash text NOT NULL,
    stop_id text NOT NULL,
    owner_id text NOT NULL,
    account_scope text NOT NULL,
    previous_hash text NOT NULL,
    result_hash text NOT NULL,
    request_hash text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (goal_id, stop_id),
    FOREIGN KEY (owner_id,account_scope,schema_hash,previous_hash)
        REFERENCES memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash),
    FOREIGN KEY (owner_id,account_scope,schema_hash,result_hash)
        REFERENCES memql_contour_scenes(owner_id,account_scope,schema_hash,scene_hash)
);
