CREATE TABLE IF NOT EXISTS memql_goal_passkey_proofs (
    proof_hash text PRIMARY KEY,
    owner_user_id text NOT NULL,
    approval_id text NOT NULL,
    artifact_hash text NOT NULL,
    acknowledged boolean NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS memql_goal_passkey_proofs_expiry_idx
    ON memql_goal_passkey_proofs (expires_at, proof_hash);
