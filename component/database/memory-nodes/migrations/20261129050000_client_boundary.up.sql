-- The client approval boundary's one-time pass (client approval design, step
-- 1, component/memql/client_boundary_pass.go). Mutable maintenance state;
-- never a versioned graph row.
--
-- Before primary staff reach a client account only when it admitted them,
-- three things must already hold for what exists: the primary account names
-- its owner, no client account is owned by primary staff below the owner, and
-- the primary people already working in a client account are in it (a
-- membership they hold there counts as it stands, and somebody who built
-- something there and has no membership row is placed as a Developer). The
-- pass makes them true once per installation and records here that it has.
-- It changes the owner of nothing anybody built.
--
-- client_boundary_state  one row. pass_completed_at is set in the transaction
--                        that writes everything the pass writes, so a pass
--                        stopped half way left nothing written and is run
--                        again; once set, the pass answers done and writes
--                        nothing.
-- client_boundary_notice one row per client account in which the pass placed
--                        primary people or made a membership of theirs count,
--                        while its owner is a client person: the owner is told
--                        who (the design's step 2 sends it). people is a JSON
--                        array of {"id","name","email"}; sent_at stays NULL
--                        until it is sent.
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
