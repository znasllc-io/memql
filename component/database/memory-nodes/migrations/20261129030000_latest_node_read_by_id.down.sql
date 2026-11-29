-- Back to the key read 20261127020000 installed, ordered by "createdAt" alone.
CREATE OR REPLACE FUNCTION memql_latest_node(wanted_id text, as_of timestamptz DEFAULT NULL)
RETURNS SETOF "MemoryNodes"
LANGUAGE plpgsql STABLE
SET plan_cache_mode = force_generic_plan
AS $$
DECLARE
    newest_at timestamptz;
BEGIN
    SELECT observed."createdAt" INTO newest_at
    FROM (
        SELECT id, "createdAt" FROM "MemoryNodes"
        UNION ALL SELECT id, "createdAt" FROM memory_liveness
    ) observed
    WHERE observed.id = wanted_id
      AND observed."createdAt" <= coalesce(as_of, 'infinity'::timestamptz)
    ORDER BY observed."createdAt" DESC
    LIMIT 1;
    IF NOT FOUND THEN RETURN; END IF;

    RETURN QUERY EXECUTE
        'SELECT * FROM (
            SELECT * FROM "MemoryNodes"
            UNION ALL SELECT * FROM memory_liveness
        ) observed WHERE id = $1 AND "createdAt" = $2 LIMIT 1'
        USING wanted_id, newest_at;
END
$$;
