-- The account each sign-in session acts in, and each person's last account
-- (account switching, Task 1.1; design record 2026-12-01, section 1).
--
-- These are plain tables, not fields of a concept, on purpose. Every token
-- refresh rewrites the v1:identity:authSession row, and an identity node of the
-- previous release refuses to rewrite a row that carries a field its schema does
-- not declare. A field on that row would make every refresh on an old identity
-- node fail during a rolling deploy and sign people out. A table the old release
-- never reads leaves its refreshes untouched.
--
-- Neither table is exported or backed up as data. Sign-in material never
-- travels, and a restored cluster starts each session again from the engine's
-- default rules.
--
-- session_account   one row per sign-in session. session_id is the bare id of
--                   the authSession row, the access token's sid claim. account_id
--                   is a bare account id, and empty means no account. set_by says
--                   how the account was chosen: default, chosen or door.
-- account_last_used one row per person: the account they last switched to.
CREATE TABLE IF NOT EXISTS session_account (
    session_id text PRIMARY KEY,
    user_id    text NOT NULL,
    account_id text NOT NULL DEFAULT '',
    set_by     text NOT NULL CHECK (set_by IN ('default', 'chosen', 'door')),
    set_at     timestamptz NOT NULL,
    node_id    text NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS session_account_user_idx ON session_account (user_id);

CREATE TABLE IF NOT EXISTS account_last_used (
    user_id    text PRIMARY KEY,
    account_id text NOT NULL,
    set_at     timestamptz NOT NULL
);
