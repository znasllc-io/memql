SET LOCAL lock_timeout = '5s';
LOCK TABLE "MemoryNodes" IN SHARE ROW EXCLUSIVE MODE;
INSERT INTO memory_lookup_keys (key, name, concept, field, partial)
VALUES (33, 'calls.privateRoom.codeDigest', 'v1:calls:privateRoom', 'codeDigest', '{}');
