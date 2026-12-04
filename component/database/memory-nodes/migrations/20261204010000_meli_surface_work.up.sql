-- Each interactive directory opens one harness goal per owner, account and local day.
-- The harness holds the goal/run/step records. This index holds their UI addresses.
CREATE TABLE memql_meli_surface_work (
    owner_id text NOT NULL,
    account_scope text NOT NULL,
    surface text NOT NULL CHECK (surface IN ('settings','apps')),
    work_day date NOT NULL,
    goal_id text NOT NULL UNIQUE,
    run_id text NOT NULL,
    conversation_id text NOT NULL,
    opened_at timestamptz NOT NULL DEFAULT now(),
    source text NOT NULL DEFAULT '' CHECK (source IN ('','fleet','saved')),
    scene_shape text NOT NULL DEFAULT '',
    rail jsonb,
    rail_version bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (owner_id, account_scope, surface, work_day)
);
