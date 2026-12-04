-- Bounded preference counters contain action and presentation categories only.
CREATE TABLE memql_meli_action_usage (
    owner_id text NOT NULL,
    account_scope text NOT NULL,
    schema_hash text NOT NULL,
    signal text NOT NULL,
    presentation text NOT NULL,
    uses integer NOT NULL CHECK (uses BETWEEN 1 AND 1000),
    recent_events text[] NOT NULL,
    last_used_at timestamptz NOT NULL,
    PRIMARY KEY (owner_id, account_scope, schema_hash, signal, presentation)
);
