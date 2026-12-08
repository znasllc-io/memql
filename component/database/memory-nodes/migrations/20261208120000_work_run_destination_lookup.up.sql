-- Key 34: a run's Work destination (payload.workScope), so a session for a
-- deployable reads its run feed from that destination's own versions instead
-- of walking the owner's versions in every destination (component/memql
-- scanDrivers). Production, 2026-12-08: an installed deployable's page read a
-- cluster owner's run history every twenty seconds and hit the eight-second
-- statement timeout. MemQL OS rows carry no destination and so get no entry:
-- the key holds only what deployables write.
--
-- It only inserts the key, as 20261202000000_calls_private_room_code_lookup
-- did, and reads no row of "MemoryNodes". The lock waits for every write in
-- flight, as creating the triggers did, so no write commits afterwards without
-- the key in its trigger's view; the job fills and checks the rows already
-- stored, and reads use the key only once it is ready.
SET LOCAL lock_timeout = '5s';
LOCK TABLE "MemoryNodes" IN SHARE ROW EXCLUSIVE MODE;
INSERT INTO memory_lookup_keys (key, name, concept, field, partial)
VALUES (34, 'work.run.workScope', 'v1:work:run', 'workScope', '{}');
