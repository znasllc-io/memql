-- An inbox is created only when its owner opens Meli. Its due time is read
-- on demand. No cluster-wide polling or durable job is needed.
CREATE TABLE memql_meli_suggestion_state (
  owner_id text NOT NULL,
  scope text NOT NULL,
  enabled boolean NOT NULL DEFAULT true,
  next_check timestamptz NOT NULL DEFAULT '1970-01-01',
  calendar_access boolean NOT NULL DEFAULT false,
  generation bigint NOT NULL DEFAULT 0,
  pending jsonb NOT NULL DEFAULT '[]',
  PRIMARY KEY (owner_id, scope)
);
CREATE TABLE memql_meli_suggestion_decisions (
  owner_id text NOT NULL,
  scope text NOT NULL,
  suggestion_id text NOT NULL,
  disposition text NOT NULL CHECK (disposition IN ('dismissed','used')),
  decided_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (owner_id, scope, suggestion_id)
);
