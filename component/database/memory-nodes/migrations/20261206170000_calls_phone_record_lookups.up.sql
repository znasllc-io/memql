SET LOCAL lock_timeout = '5s';
LOCK TABLE "MemoryNodes" IN SHARE ROW EXCLUSIVE MODE;
INSERT INTO memory_lookup_keys (key, name, concept, field, partial)
VALUES
  (34, 'calls.phoneRecord.keyId', 'v1:calls:phoneRecord', 'keyId', '{}'),
  (35, 'calls.phoneRecord.externalId', 'v1:calls:phoneRecord', 'externalId', '{}'),
  (36, 'calls.phoneRecord.address', 'v1:calls:phoneRecord', 'address', '{}'),
  (37, 'calls.phoneRecord.roomId', 'v1:calls:phoneRecord', 'roomId', '{}'),
  (38, 'calls.phoneRecord.operationId', 'v1:calls:phoneRecord', 'operationId', '{}'),
  (39, 'calls.phoneRecord.workPending', 'v1:calls:phoneRecord', 'workPending', '{}');
