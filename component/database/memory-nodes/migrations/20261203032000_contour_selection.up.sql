ALTER TABLE memql_contour_scenes ADD COLUMN selected boolean NOT NULL DEFAULT false;
CREATE UNIQUE INDEX memql_contour_one_selected_view
    ON memql_contour_scenes(owner_id, account_scope, schema_hash) WHERE selected;
