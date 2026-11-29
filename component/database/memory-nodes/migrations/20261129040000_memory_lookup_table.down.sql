-- Removes what the up migration created. It does not rebuild the indexes the
-- lookup job dropped: an engine older than the lookup table, run after the job
-- dropped them, answers those lookups by reading whole concepts. Rebuild them
-- first with the migrations that built them (the ensure functions in
-- component/database, 2026...lookup_index*.go) or by hand from their
-- definitions in payload_lookup_index.go.
SET LOCAL lock_timeout = '5s';
DROP TRIGGER IF EXISTS memory_lookup_truncate ON "MemoryNodes";
DROP TRIGGER IF EXISTS memory_lookup_delete ON "MemoryNodes";
DROP TRIGGER IF EXISTS memory_lookup_update ON "MemoryNodes";
DROP TRIGGER IF EXISTS memory_lookup_insert ON "MemoryNodes";
DROP FUNCTION IF EXISTS memory_lookup_on_truncate();
DROP FUNCTION IF EXISTS memory_lookup_on_delete();
DROP FUNCTION IF EXISTS memory_lookup_on_update();
DROP FUNCTION IF EXISTS memory_lookup_on_insert();
DROP FUNCTION IF EXISTS memory_lookup_value(text, jsonb, jsonb);
DROP TABLE IF EXISTS memory_lookup_readers;
DROP TABLE IF EXISTS memory_lookup_storage;
DROP TABLE IF EXISTS memory_lookup;
DROP TABLE IF EXISTS memory_lookup_keys;
