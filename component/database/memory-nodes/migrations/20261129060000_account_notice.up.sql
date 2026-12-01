-- The account notices outbox (client approval design, step 2,
-- component/memql/account_notices.go). Mutable delivery state; never a
-- versioned graph row.
--
-- A change to a client account that its people must hear about (its owner
-- replaced or handed on, somebody placed in it) writes its notice here in the
-- same transaction as the change, so a notice exists exactly when the change
-- it announces committed. Nothing is sent by the writer. The engine's
-- accountNotices automation, every minute on one bff replica
-- (dsl/accounts/automations.memql), claims what is owed, mails it and records
-- that it went (integrations/accounts/notices.go).
--
-- account_notice     one row per notice.
--   id                 a short id (core/id).
--   account_id         the account the notice is about, bare.
--   kind               which notice: the closed set is Go's
--                      (account_notices.go), so there is no CHECK and a later
--                      kind needs no migration. An engine claims only the
--                      kinds it has words for.
--   recipient_user_id  the person told, bare. Their name and address are read
--                      from their user row when the notice is claimed, never
--                      stored here.
--   facts              what happened, as JSON (AccountNoticeFacts): the
--                      account's name, who did it, who it was done to, the
--                      primary staff in the account, and when.
--   created_at         when the change committed; notices go oldest first.
--   tried_at           when a pass last claimed it. A claim stamps it in the
--                      same statement that takes the row, so two replicas
--                      never take one row, and a notice whose send failed is
--                      left alone for half an hour from it.
--   sent_at            when it was settled; NULL while it is owed.
--   settled            how: 'sent', or 'nobody' when nobody could be told (the
--                      person is inactive, unknown or has no address).
--
-- The partial index serves the claim: the owed rows, oldest first.
--
-- client_boundary_notice (20261129050000) gains the same two columns, with
-- the same meaning: the client boundary pass's notice to a client account's
-- owner is sent by the same pass.
CREATE TABLE IF NOT EXISTS account_notice (
 id text PRIMARY KEY,
 account_id text NOT NULL,
 kind text NOT NULL,
 recipient_user_id text NOT NULL,
 facts jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 tried_at timestamptz,
 sent_at timestamptz,
 settled text
);
CREATE INDEX IF NOT EXISTS account_notice_owed ON account_notice (created_at) WHERE sent_at IS NULL;
ALTER TABLE client_boundary_notice ADD COLUMN IF NOT EXISTS tried_at timestamptz;
ALTER TABLE client_boundary_notice ADD COLUMN IF NOT EXISTS settled text;
