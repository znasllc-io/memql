-- The artifact admission trigger (guard_pipeline_artifact_scope, on every
-- INSERT and generation UPDATE of pipeline_artifact_uploads) asks whether the
-- producer's scope is fenced:
--
--   EXISTS (SELECT 1 FROM pipeline_artifact_scope_fences
--            WHERE owner_user_id = NEW.owner_user_id
--              AND scope->>'WorkRunID' = ... AND scope->>'StepKey' = ...
--              AND scope->>'Attempt' = ...)
--
-- The only index was (owner_user_id). On an installation whose owner runs every
-- pipeline that is every fence there is, and fences never expire, so each
-- artifact write read all of them: production on 2026-11-29 held 29,550 fences
-- and had read 1.33 billion fence rows in 93,356 scans, about 14,000 per
-- artifact write, growing with every run. This index answers the trigger's
-- question with one probe whatever the table holds. The table is small (a
-- CREATE INDEX on it takes well under a second), so it is built in place.
CREATE INDEX IF NOT EXISTS pipeline_artifact_scope_fences_scope
    ON pipeline_artifact_scope_fences (owner_user_id, (scope->>'WorkRunID'), (scope->>'StepKey'), (scope->>'Attempt'));
