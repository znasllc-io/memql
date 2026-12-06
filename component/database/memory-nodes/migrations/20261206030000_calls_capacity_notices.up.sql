-- The owner's capacity notices (design 2026-11-30-calls-capacity.md, Task E11). Plain side
-- tables like the ledger's, never "MemoryNodes".

-- One row per notice that went out: what the DSL's cadences read (the age and level of the
-- last one of a kind) and what the email cap counts (emailed within a day).
CREATE TABLE IF NOT EXISTS calls_capacity_notice_log (
    id      bigserial PRIMARY KEY,
    at      timestamptz NOT NULL,
    kind    text NOT NULL,
    level   int NOT NULL DEFAULT 0,
    emailed boolean NOT NULL DEFAULT false,
    discord boolean NOT NULL DEFAULT false
);
CREATE INDEX IF NOT EXISTS calls_capacity_notice_log_kind_at_idx ON calls_capacity_notice_log (kind, at);
CREATE INDEX IF NOT EXISTS calls_capacity_notice_log_at_idx ON calls_capacity_notice_log (at);

-- The attempt in flight or last made per kind. A send that failed leaves its claim, and the
-- kind is not tried again for thirty minutes.
CREATE TABLE IF NOT EXISTS calls_capacity_notice_claims (
    kind       text PRIMARY KEY,
    claimed_at timestamptz NOT NULL
);
