-- memql_latest_node's key read sorts by the id first, so that no plan of it can
-- be TimescaleDB's ordered walk of the chunks.
--
-- The function (20261127020000) finds the newest instant of one id with a plan
-- made once for every id, and that read was ORDER BY "createdAt" DESC LIMIT 1.
-- TimescaleDB plans that shape as an ordered walk of the chunks, newest first,
-- costed by its first chunk alone, so nothing in the cost stops the planner
-- from giving an older chunk a scan of its "createdAt" index that filters on
-- the id: the cheapest scan to start, and a read of the whole chunk when the id
-- has no version there. On 2026-11-12 that read of a row about to be created
-- walked a 5.5 GB chunk past the statement timeout on an installation, and the
-- engine's own newest-version reads were changed to the shape below
-- (component/memql versionsOfOneID). The function was written afterwards with
-- the old shape, and it now answers every read of one row: ids nothing was
-- written under, and rows last written long ago, included.
--
-- The id is matched with = ANY and sorted first. Ordered append needs the time
-- column first, so it is ruled out, and PostgreSQL's own merge reads each chunk
-- through an index the id leads: one probe per chunk, the id's newest entry
-- from each, and no other row's. = ANY keeps PostgreSQL from treating the id
-- as a constant and dropping it from the sort. For one id the order is
-- unchanged, so the answer is the same instant.
--
-- The cost is that every chunk is probed on every call, where a walk stops at
-- the first chunk holding the id. Measured on five one-day chunks with an
-- installation's long ids: 15 buffers for an id with no version, 17 for a row
-- written once and 21 for one with 401 versions, against 18, 17 and 49 before
-- (the plan PostgreSQL chose there sorted every version of the busy row).
-- Through the engine at 54 chunks the whole call took 0.5 ms against 0.46 ms.
--
-- The payload read below is unchanged: it carries the instant found, so
-- TimescaleDB plans the one chunk that holds it. Everything else about the
-- function is restated because CREATE OR REPLACE assigns it anew: STABLE, so
-- both reads share the calling statement's snapshot; the generic plan; an
-- invoker function, with row admission the engine caller's.
--
-- component/memql TestTheLatestNodeFunctionProbesEveryChunkByItsId holds the
-- key read to that plan with ordered append on and off.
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
    WHERE observed.id = ANY (ARRAY[wanted_id])
      AND observed."createdAt" <= coalesce(as_of, 'infinity'::timestamptz)
    ORDER BY observed.id DESC, observed."createdAt" DESC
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
