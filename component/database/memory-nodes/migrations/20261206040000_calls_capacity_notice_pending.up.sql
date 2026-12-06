-- A notice's place in the day's mail is reserved before the mail goes (E11 fix rounds 2 and 3),
-- and `pending` says the outcome is not recorded yet. A pending row older than the send bound
-- plus slack counts as a failed send: it no longer counts toward the cap and the kind is sent
-- again, hearing twice rather than never.
ALTER TABLE calls_capacity_notice_log ADD COLUMN IF NOT EXISTS pending boolean NOT NULL DEFAULT false;
