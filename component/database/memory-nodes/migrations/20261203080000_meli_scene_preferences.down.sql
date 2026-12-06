DROP TABLE IF EXISTS memql_meli_scene_generations;
DROP INDEX IF EXISTS memql_contour_one_star;
ALTER TABLE memql_contour_scenes
    DROP CONSTRAINT IF EXISTS memql_contour_star_liked,
    DROP COLUMN IF EXISTS reasons,
    DROP COLUMN IF EXISTS starred;
