-- Drops the client approval boundary pass's record and its notices.
--
-- The memberships and owners the pass wrote are graph rows and stay. With the
-- record gone an engine of this release takes the pass for not done: asked to
-- run it, it judges the rows as they then are and records the completion
-- again. A notice not yet sent is lost. Roll the engines back with it.
DROP TABLE IF EXISTS client_boundary_notice;
DROP TABLE IF EXISTS client_boundary_state;
