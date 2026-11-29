-- The client approval boundary's one-time pass (client approval design, step
-- 1, component/memql/client_boundary_pass.go). Mutable maintenance state;
-- never a versioned graph row.
--
-- Before primary staff reach a client account only when it admitted them,
-- three things must already hold for what exists: the primary account names
-- its owner, no client account is owned by primary staff below the owner, and
-- every primary person who owns something the account's people built in a
-- client account is in that account. The pass makes them true once per
-- installation, in one transaction, and records here that it has.
--
-- client_boundary_state  one row. pass_completed_at is set in the pass's own
--                        transaction, so a pass killed half way left nothing
--                        written and is run again; once set, no node runs it
--                        again.
-- client_boundary_notice one row per client account the pass placed primary
--                        people in while its owner is a client person: the
--                        owner is told who (the design's step 2 sends it).
--                        people is a JSON array of {"id","name","email"};
--                        sent_at stays NULL until it is sent.
CREATE TABLE IF NOT EXISTS client_boundary_state (
 id boolean PRIMARY KEY DEFAULT true CHECK (id),
 pass_completed_at timestamptz
);
INSERT INTO client_boundary_state DEFAULT VALUES ON CONFLICT (id) DO NOTHING;
CREATE TABLE IF NOT EXISTS client_boundary_notice (
 account_id text PRIMARY KEY,
 owner_user_id text NOT NULL,
 people jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 sent_at timestamptz
);
