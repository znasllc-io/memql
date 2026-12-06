ALTER TABLE memql_meli_scene_generations DROP COLUMN initial_layout;
ALTER TABLE memql_contour_scenes DROP COLUMN initial_work_goal;
UPDATE memql_contour_scenes SET starred=false WHERE starred AND preference<>1;
ALTER TABLE memql_contour_scenes ADD CONSTRAINT memql_contour_star_liked CHECK (NOT starred OR preference=1);
