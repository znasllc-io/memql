-- Drops the client approval boundary pass's record and its notices.
--
-- The memberships and owners the pass wrote are graph rows and stay. With the
-- record gone an engine of this release would run the pass again, which finds
-- nothing left to do but would write the completion again; a notice not yet
-- sent is lost. Roll the engines back with it.
DROP TABLE IF EXISTS client_boundary_notice;
DROP TABLE IF EXISTS client_boundary_state;
