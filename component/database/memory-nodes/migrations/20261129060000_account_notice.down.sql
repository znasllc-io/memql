-- Drops the account notices outbox and the two columns it added to the client
-- boundary pass's notices.
--
-- A notice not yet sent is lost, and so is the record of which boundary
-- notices were sent: an engine of the previous release does not send them.
-- Roll the engines back with it.
DROP INDEX IF EXISTS account_notice_owed;
DROP TABLE IF EXISTS account_notice;
ALTER TABLE client_boundary_notice DROP COLUMN IF EXISTS settled;
ALTER TABLE client_boundary_notice DROP COLUMN IF EXISTS tried_at;
