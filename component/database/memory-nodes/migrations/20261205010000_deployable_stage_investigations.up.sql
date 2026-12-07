CREATE TABLE IF NOT EXISTS memql_deployable_stage_rules (
    work_scope text NOT NULL CHECK (work_scope <> ''),
    account_id text NOT NULL, owner_id text NOT NULL, pipeline_id text NOT NULL, stage text NOT NULL,
    action text NOT NULL CHECK (action = 'investigate'), enabled boolean NOT NULL DEFAULT false,
    suppressed boolean NOT NULL DEFAULT false, changed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, owner_id, pipeline_id, stage, action, work_scope)
);
CREATE TABLE IF NOT EXISTS memql_deployable_stage_investigations (
    work_scope text NOT NULL CHECK (work_scope <> ''),
    account_id text NOT NULL, owner_id text NOT NULL, pipeline_id text NOT NULL, stage text NOT NULL,
    action text NOT NULL CHECK (action = 'investigate'), source_run text NOT NULL, manual boolean NOT NULL,
    goal_id text NOT NULL, work_run_id text NOT NULL, finding text NOT NULL, created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (account_id, owner_id, pipeline_id, stage, action, source_run, work_scope)
);
