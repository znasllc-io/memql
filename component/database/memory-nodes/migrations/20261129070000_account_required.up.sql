-- Required accounts' day-one list (client approval design, step 4, D13;
-- component/memql/account_required.go). Mutable maintenance state; never a
-- versioned graph row.
--
-- The design's step 4 makes every person belong to an account: an invitation
-- names one, and the cluster's owner places, one by one, the people who have
-- none. The people who have none on the day this release first runs are
-- recorded once, here, by the required accounts pass, because nobody chose to
-- leave them in no account and, until they are placed, nothing about them may
-- change. A person in no account who arrives later is not on the list.
--
-- account_required_state  one row. listed_at is set in the transaction that
--                         writes the list (and the places the pass gives the
--                         people whose role names their account), so a pass
--                         stopped half way left nothing and runs again; once
--                         set, the pass answers done and writes nothing.
-- account_required_list   one row per person who was in no account when the
--                         list was recorded, by bare user id. Rows are never
--                         removed: a person placed later leaves the list of
--                         people in no account as it is now, and stays on the
--                         record of that day.
CREATE TABLE IF NOT EXISTS account_required_state (
 id boolean PRIMARY KEY DEFAULT true CHECK (id),
 listed_at timestamptz
);
INSERT INTO account_required_state DEFAULT VALUES ON CONFLICT (id) DO NOTHING;
CREATE TABLE IF NOT EXISTS account_required_list (
 user_id text PRIMARY KEY,
 listed_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
