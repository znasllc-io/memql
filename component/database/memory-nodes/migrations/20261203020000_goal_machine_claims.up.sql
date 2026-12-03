-- A stream holder reserves an exact destructive effect before send. Keep these
-- private receipts across plan revisions so a timeout cannot replay a deletion.
CREATE TABLE memql_goal_machine_claims (
    run_id text NOT NULL REFERENCES memql_goal_plan_reviews(run_id) ON DELETE CASCADE,
    owner_user_id text NOT NULL,
    effect_digest text NOT NULL,
    attempt_token text NOT NULL,
    reserved_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (run_id, effect_digest)
);
