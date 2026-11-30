-- Drops required accounts' day-one list and its record.
--
-- The places the pass gave people whose role names their account are graph
-- rows and stay. With the record gone an engine of this release takes the
-- list for not recorded (a missing table reads the same way), and the pass,
-- which starts itself, records the people in no account as they are at that
-- moment: a person who arrived in no account after the first recording is
-- then listed too. Roll the engines back with it.
DROP TABLE IF EXISTS account_required_list;
DROP TABLE IF EXISTS account_required_state;
