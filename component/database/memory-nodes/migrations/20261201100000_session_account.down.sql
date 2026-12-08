-- Drops the session account tables. Every session then acts as it did before
-- account switching: the engine's default rules choose its account again.
DROP TABLE IF EXISTS account_last_used;
DROP TABLE IF EXISTS session_account;
