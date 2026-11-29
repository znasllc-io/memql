-- The lookup table: one shared table that finds rows by a payload field, in
-- place of a partial index per feature on "MemoryNodes". Design record
-- docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md; the
-- Go half, the key list and the job are
-- component/database/memory-nodes/lookup_table.go.
--
-- WHY. Every chunk of the hypertable carries every index, and PostgreSQL plans
-- every read of it against every index of every chunk. On production
-- (2026-11-29) that was 14 chunks times 45 indexes, 29 of them single-field
-- lookups for one feature each, and the database was saturated by planning.
-- An entry here is (key, value, id, created_at): one row per stored version
-- that carries a value for a key, exactly what a partial lookup index held.
--
-- WHAT THIS MIGRATION DOES, AND ALL IT DOES: it creates. It reads no row of
-- "MemoryNodes", so it cannot run past the engine's start-up deadline, the
-- failure that stranded the migration lock three times. The lookup job fills
-- the table for the rows already stored, checks it, moves reads to it and
-- drops the old indexes, by itself, after the engine starts.
--
-- WHY THE TRIGGERS COME BEFORE THE FILL, IN THIS ONE TRANSACTION. CREATE
-- TRIGGER takes SHARE ROW EXCLUSIVE on "MemoryNodes" and every chunk, which
-- waits for every write in flight to commit. So every version is either
-- committed before this transaction, and the job's fill (which starts after
-- it) reads it, or written after, and fires the trigger with the keys below
-- already in place. The wait is bounded: past five seconds the migration
-- fails, nothing here is applied, and the next start tries again.
--
-- WHY NO COLLATION ON THE TEXT COLUMNS. A lookup joins memory_lookup.id to
-- "MemoryNodes".id, and with a collation of its own on either side PostgreSQL
-- stopped using the latest-row index for that join (measured: 76,698 rows
-- filtered to return 2).
--
-- WHY THE SECOND INDEX. The delete and update triggers remove a version's
-- entries by (id, created_at), so they read neither the deleted payload nor
-- the key list. Measured on run versions with 2 KB payloads: 20.2 us a deleted
-- row, against 19.5 with no trigger and 171 when the entries were worked out
-- from the payload.
SET LOCAL lock_timeout = '5s';

CREATE TABLE memory_lookup_keys (
  key        smallint PRIMARY KEY,
  name       text     NOT NULL UNIQUE,
  concept    text     NOT NULL,
  field      text     NOT NULL,
  partial    jsonb    NOT NULL DEFAULT '{}'::jsonb,
  -- filling: the job is writing and checking its entries; reads do not use it.
  -- ready: its entries are complete.
  state      text     NOT NULL DEFAULT 'filling' CHECK (state IN ('filling', 'ready')),
  -- A refill bumps it, so a pass that began before cannot mark the key ready.
  generation integer  NOT NULL DEFAULT 0,
  UNIQUE (concept, field, partial)
);
CREATE INDEX memory_lookup_keys_concept ON memory_lookup_keys (concept);

CREATE TABLE memory_lookup (
  key        smallint    NOT NULL,
  value      text        NOT NULL,
  id         text        NOT NULL,
  created_at timestamptz NOT NULL,
  PRIMARY KEY (key, value, id, created_at)
);
CREATE INDEX memory_lookup_version ON memory_lookup (id, created_at);

-- The one-way switch (reads move to the table), the job's lease and its clock.
-- singleton, enabled and next_check_at are the reader handshake's columns
-- (memory-nodes/liveness.go, enableObservationsWhenReady).
CREATE TABLE memory_lookup_storage (
  singleton     boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  enabled       boolean NOT NULL DEFAULT false,
  next_check_at timestamptz NOT NULL DEFAULT now(),
  reads_since   timestamptz,
  checked_at    timestamptz,
  lease_node    text,
  lease_until   timestamptz
);
INSERT INTO memory_lookup_storage DEFAULT VALUES;
CREATE TABLE memory_lookup_readers (node_id text PRIMARY KEY, seen_at timestamptz NOT NULL);

-- The one definition of the entry a version carries for a key: the field's
-- text when it is set and every condition of the key holds, else none. The
-- triggers, the job's fill and its check all call it, so they cannot disagree.
-- An empty string is no value: the engine never looks one up.
CREATE FUNCTION memory_lookup_value(field text, partial jsonb, payload jsonb) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT CASE
    WHEN COALESCE(payload ->> field, '') = '' THEN NULL
    WHEN partial <> '{}'::jsonb AND EXISTS (
      SELECT 1 FROM jsonb_each_text(partial) c WHERE payload ->> c.key IS DISTINCT FROM c.value) THEN NULL
    ELSE payload ->> field
  END
$$;

-- A new version: its entries, with its payload read once however many keys
-- its concept has. A concept with no key costs one lookup in the key list.
CREATE FUNCTION memory_lookup_on_insert() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
  p jsonb;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM memory_lookup_keys WHERE concept = NEW.concept) THEN
    RETURN NULL;
  END IF;
  p := NEW.payload #> '{}';
  INSERT INTO memory_lookup (key, value, id, created_at)
  SELECT k.key, memory_lookup_value(k.field, k.partial, p), NEW.id, NEW."createdAt"
    FROM memory_lookup_keys k
   WHERE k.concept = NEW.concept AND memory_lookup_value(k.field, k.partial, p) IS NOT NULL
  ON CONFLICT DO NOTHING;
  RETURN NULL;
END
$$;

-- A version rewritten in place (the account assignment job, an erasure, a
-- repair migration): the old version's entries go and the new one's are
-- written. A change to schema alone does not fire it (UPDATE OF below).
CREATE FUNCTION memory_lookup_on_update() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
  p jsonb;
BEGIN
  DELETE FROM memory_lookup WHERE id = OLD.id AND created_at = OLD."createdAt";
  IF NOT EXISTS (SELECT 1 FROM memory_lookup_keys WHERE concept = NEW.concept) THEN
    RETURN NULL;
  END IF;
  p := NEW.payload #> '{}';
  INSERT INTO memory_lookup (key, value, id, created_at)
  SELECT k.key, memory_lookup_value(k.field, k.partial, p), NEW.id, NEW."createdAt"
    FROM memory_lookup_keys k
   WHERE k.concept = NEW.concept AND memory_lookup_value(k.field, k.partial, p) IS NOT NULL
  ON CONFLICT DO NOTHING;
  RETURN NULL;
END
$$;

-- A version deleted (retention, a purge, an erasure): its entries go, found by
-- (id, created_at) through memory_lookup_version.
CREATE FUNCTION memory_lookup_on_delete() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
  DELETE FROM memory_lookup WHERE id = OLD.id AND created_at = OLD."createdAt";
  RETURN NULL;
END
$$;

-- A truncate empties the entries, and every key goes back to filling. A
-- truncate is not always the end of the rows: converting a plain table with
-- rows to a hypertable (create_hypertable with migrate_data, which an
-- installation that gains TimescaleDB later gets at its next start) copies
-- every row into chunks and then truncates the root, firing this trigger
-- (measured on TimescaleDB 2.29.0). Ready keys over an empty table would then
-- miss every row; filling keys read whole concepts until the job has written
-- the entries again from whatever rows there are.
CREATE FUNCTION memory_lookup_on_truncate() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
  TRUNCATE memory_lookup;
  UPDATE memory_lookup_keys SET state = 'filling', generation = generation + 1;
  RETURN NULL;
END
$$;

-- Row triggers: TimescaleDB copies each to every chunk, those created later
-- included. They are not ENABLE ALWAYS, which a new chunk's copy would not
-- inherit; a session that switches triggers off for itself is what the
-- job's daily check is for.
CREATE TRIGGER memory_lookup_insert AFTER INSERT ON "MemoryNodes"
  FOR EACH ROW EXECUTE FUNCTION memory_lookup_on_insert();
CREATE TRIGGER memory_lookup_update AFTER UPDATE OF payload, concept, id, "createdAt" ON "MemoryNodes"
  FOR EACH ROW EXECUTE FUNCTION memory_lookup_on_update();
CREATE TRIGGER memory_lookup_delete AFTER DELETE ON "MemoryNodes"
  FOR EACH ROW EXECUTE FUNCTION memory_lookup_on_delete();
CREATE TRIGGER memory_lookup_truncate AFTER TRUNCATE ON "MemoryNodes"
  FOR EACH STATEMENT EXECUTE FUNCTION memory_lookup_on_truncate();

-- The 32 keys, exactly memorynodes.LookupKeys (TestLookupKeysAreTheMigratedKeys
-- holds the two equal). Each is one concept's half of a lookup index the table
-- replaces; the job drops those 27 indexes once reads have moved.
INSERT INTO memory_lookup_keys (key, name, concept, field, partial) VALUES
  (1,  'library.artifact.folderId',                       'v1:library:artifact',           'folderId',          '{}'),
  (2,  'library.artifact.producedByRunId',                'v1:library:artifact',           'producedByRunId',   '{}'),
  (3,  'email.sendOperation.providerMessageId',           'v1:email:sendOperation',        'providerMessageId', '{}'),
  (4,  'work.run.ownerUserId',                            'v1:work:run',                   'ownerUserId',       '{}'),
  (5,  'work.run.goalId',                                 'v1:work:run',                   'goalId',            '{}'),
  (6,  'work.run.goalSignature.succeeded',                'v1:work:run',                   'goalSignature',     '{"status": "succeeded"}'),
  (7,  'work.run.automationName.reviseLibraryDocument',   'v1:work:run',                   'automationName',    '{"automationName": "reviseLibraryDocument"}'),
  (8,  'campaigns.recipient.emailDigest',                 'v1:campaigns:recipient',        'emailDigest',       '{}'),
  (9,  'campaigns.consentEvent.emailDigest',              'v1:campaigns:consentEvent',     'emailDigest',       '{}'),
  (10, 'platform.siteAccessSession.tokenHash',            'v1:platform:siteAccessSession', 'tokenHash',         '{}'),
  (11, 'platform.siteAccessSession.codeId',               'v1:platform:siteAccessSession', 'codeId',            '{}'),
  (12, 'platform.siteAccessCode.codeHash',                'v1:platform:siteAccessCode',    'codeHash',          '{}'),
  (13, 'calls.history.keyId',                             'v1:calls:history',              'keyId',             '{}'),
  (14, 'calls.seat.keyId',                                'v1:calls:seat',                 'keyId',             '{}'),
  (15, 'calls.seat.credentialId',                         'v1:calls:seat',                 'credentialId',      '{}'),
  (16, 'calls.credential.credentialDigest',               'v1:calls:credential',           'credentialDigest',  '{}'),
  (17, 'calls.simulatedWalletEntry.keyId',                'v1:calls:simulatedWalletEntry', 'keyId',             '{}'),
  (18, 'calls.room.fundingPassId',                        'v1:calls:room',                 'fundingPassId',     '{}'),
  (19, 'calls.credential.keyId',                          'v1:calls:credential',           'keyId',             '{}'),
  (20, 'calls.key.digest',                                'v1:calls:key',                  'digest',            '{}'),
  (21, 'calls.session.tokenDigest',                       'v1:calls:session',              'tokenDigest',       '{}'),
  (22, 'calls.room.guestDigest',                          'v1:calls:room',                 'guestDigest',       '{}'),
  (23, 'calls.scheduledCall.guestDigest',                 'v1:calls:scheduledCall',        'guestDigest',       '{}'),
  (24, 'calls.room.hostDigest',                           'v1:calls:room',                 'hostDigest',        '{}'),
  (25, 'calls.scheduledCall.hostDigest',                  'v1:calls:scheduledCall',        'hostDigest',        '{}'),
  (26, 'calls.seat.roomId',                               'v1:calls:seat',                 'roomId',            '{}'),
  (27, 'calls.queueEntry.roomId',                         'v1:calls:queueEntry',           'roomId',            '{}'),
  (28, 'calls.room.keyId',                                'v1:calls:room',                 'keyId',             '{}'),
  (29, 'calls.scheduledCall.keyId',                       'v1:calls:scheduledCall',        'keyId',             '{}'),
  (30, 'calls.room.mediaServerId.open',                   'v1:calls:room',                 'mediaServerId',     '{"status": "open"}'),
  (31, 'calls.room.mediaServerId',                        'v1:calls:room',                 'mediaServerId',     '{}'),
  (32, 'platform.inboundRequest.status.failed',           'v1:platform:inboundRequest',    'status',            '{"status": "failed"}');
