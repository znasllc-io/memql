-- Native-only plan authority. A graph approval is the review surface; an
-- application-authored graph row can never manufacture this grant.
CREATE TABLE memql_goal_plan_acks (
    owner_user_id text PRIMARY KEY,
    acknowledged_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE memql_goal_plan_reviews (
    run_id text PRIMARY KEY,
    owner_user_id text NOT NULL,
    goal_id text NOT NULL,
    approval_id text NOT NULL UNIQUE,
    revision text NOT NULL,
    artifact_hash text NOT NULL,
    subject jsonb NOT NULL,
    decision text NOT NULL DEFAULT '' CHECK (decision IN ('','approved','rejected')),
    decided_at timestamptz
);
CREATE TABLE memql_goal_plan_intake (
    goal_id text PRIMARY KEY,
    owner_user_id text NOT NULL
);
