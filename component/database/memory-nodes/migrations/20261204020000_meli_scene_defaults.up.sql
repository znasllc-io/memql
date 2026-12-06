-- Keep the existing unique default index and existing votes, including their notes.
ALTER TABLE memql_contour_scenes DROP CONSTRAINT memql_contour_star_liked;
ALTER TABLE memql_contour_scenes ADD COLUMN initial_work_goal text;
ALTER TABLE memql_meli_scene_generations ADD COLUMN initial_layout boolean NOT NULL DEFAULT false;

-- Prefer the same descriptor the previous reader would have opened. If every
-- layout was disliked, preserve the vote and still give the view a default.
WITH ranked AS (
    SELECT owner_id,account_scope,schema_hash,scene_hash,starred,
           row_number() OVER (PARTITION BY owner_id,account_scope,schema_hash
                               ORDER BY starred DESC,preference DESC,selected DESC,updated_at DESC,scene_hash) AS rank
    FROM memql_contour_scenes
)
UPDATE memql_contour_scenes AS s SET starred=true
FROM ranked r WHERE r.rank=1 AND NOT r.starred
    AND (s.owner_id,s.account_scope,s.schema_hash,s.scene_hash)=(r.owner_id,r.account_scope,r.schema_hash,r.scene_hash);
