-- Calls capacity (design 2026-11-30-calls-capacity.md, "The reservation ledger").
-- Plain side tables, never "MemoryNodes" (which takes no new index): a hold's one
-- question is a time range, and these tables carry only ids, times and units.

-- One reservation of seats, call slots and talk load over a half-open window.
-- hold_id is deterministic (booking:<id>:<generation> or room:<id>), so a retried
-- write is the same row. No hold is longer than 1,450 minutes, so every hold that
-- overlaps [s, e) starts within [s - 1,450 min, e): one (pool, starts_at) range.
CREATE TABLE IF NOT EXISTS calls_capacity_holds (
    hold_id    text PRIMARY KEY,
    pool       text NOT NULL,
    site_id    text NOT NULL,
    kind       text NOT NULL,
    source_id  text NOT NULL,
    generation int NOT NULL DEFAULT 0,
    starts_at  timestamptz NOT NULL,
    ends_at    timestamptz NOT NULL,
    seats      int NOT NULL DEFAULT 0,
    calls      int NOT NULL DEFAULT 0,
    talk_load  int NOT NULL DEFAULT 0,
    overrun    boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS calls_capacity_holds_pool_starts_idx ON calls_capacity_holds (pool, starts_at);

-- A refusal or a warning the capacity rules produced, counted for reports.
CREATE TABLE IF NOT EXISTS calls_capacity_events (
    id        bigserial PRIMARY KEY,
    at        timestamptz NOT NULL,
    kind      text NOT NULL,
    dimension text NOT NULL DEFAULT '',
    site_id   text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS calls_capacity_events_at_idx ON calls_capacity_events (at);

-- The speech worker's last report per manager (filled by the worker credential's
-- report call; created here so one migration owns the capacity tables).
CREATE TABLE IF NOT EXISTS calls_processing_workers (
    manager_id      text PRIMARY KEY,
    credential_id   text NOT NULL DEFAULT '',
    capacity        int NOT NULL DEFAULT 0,
    leased          int NOT NULL DEFAULT 0,
    backlog_seconds int NOT NULL DEFAULT 0,
    oldest_lag_ms   bigint NOT NULL DEFAULT 0,
    dropped         int NOT NULL DEFAULT 0,
    at              timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS calls_processing_workers_at_idx ON calls_processing_workers (at);
