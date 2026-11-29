-- Drops the account owner hand-on's intents.
--
-- An open intent is lost with the table: a person the account removed keeps
-- the rows a hand-on had not yet passed, until somebody transfers them. An
-- engine of this release still running records no new intent (the removal's
-- insert sits in a savepoint and goes on without one) and finds nothing to
-- work, so roll the engines back with it.
DROP TABLE IF EXISTS account_owner_hand_on;
