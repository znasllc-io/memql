-- The talk load each speech manager's live room leases carry (design
-- 2026-11-30-calls-capacity.md, Task E9). One row per leased room: the lease grant
-- decides against the SUM of its manager's other live rows, so "leased load" is a
-- single indexed read and never a scan of the processing journals (MemoryNodes takes
-- no new index). A row is written under the room's gate with its manager's gate, is
-- deleted when its lease is revoked, and otherwise simply stops counting at expires_at,
-- so a crash leaves a row that expires, never load that is held forever.
CREATE TABLE IF NOT EXISTS calls_processing_room_leases (
    room_id    text PRIMARY KEY,
    manager_id text NOT NULL,
    load       int NOT NULL DEFAULT 0,
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS calls_processing_room_leases_manager_idx ON calls_processing_room_leases (manager_id, expires_at);
