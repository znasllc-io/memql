-- The account owner hand-on's intents (client approval design, step 1,
-- component/memql/account_row_pass.go). Mutable maintenance state; never a
-- versioned graph row.
--
-- When a client account removes a person from its own group, or the person
-- leaves it, the shared things they built there (sites, packages, pipelines,
-- campaigns and their parts) pass to the account's owner. A hand-on that
-- silently did not happen would leave a client's package owned by somebody the
-- account no longer counts, and the server's own work on it, which borrows the
-- owner's authority, would stop later. So the removal writes one row here in
-- the same transaction, and RunPendingAccountHandOns works the open rows until
-- each is done: right after the removal commits, and again on any replica
-- later. A worker takes a row FOR UPDATE SKIP LOCKED, so two replicas never
-- work the same intent, and an intent whose pass failed stays open and backs
-- off, so one that keeps failing neither blocks the intents behind it nor runs
-- again inside every later removal.
--
--  account_id, from_user_id  the account and the removed person, bare ids.
--  requested_at              when the removal committed it; part of the key,
--                            so a person removed twice has two intents.
--  done_at                   when it finished; NULL while open.
--  rows_moved                how many rows passed to the owner.
--  attempts                  how many runs failed it.
--  next_attempt_at           when a run may take it again: now on insert, then
--                            30 seconds doubled per failure, at most an hour.
--  last_error                the last failure, cut to 500 characters.
CREATE TABLE IF NOT EXISTS account_owner_hand_on (
 account_id text NOT NULL,
 from_user_id text NOT NULL,
 requested_at timestamptz NOT NULL DEFAULT now(),
 done_at timestamptz,
 rows_moved integer NOT NULL DEFAULT 0,
 attempts integer NOT NULL DEFAULT 0,
 next_attempt_at timestamptz NOT NULL DEFAULT now(),
 last_error text,
 PRIMARY KEY (account_id, from_user_id, requested_at)
);
