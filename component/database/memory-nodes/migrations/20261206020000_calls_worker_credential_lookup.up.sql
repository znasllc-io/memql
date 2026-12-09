SET LOCAL lock_timeout = '5s';
LOCK TABLE "MemoryNodes" IN SHARE ROW EXCLUSIVE MODE;
INSERT INTO memory_lookup_keys (key, name, concept, field, partial)
VALUES (35, 'calls.workerCredential.digest', 'v1:calls:workerCredential', 'digest', '{}');
