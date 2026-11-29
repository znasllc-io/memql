# MemoryNodes lookups: one shared table instead of an index per feature

Design record, 2026-11-29. Status: built the same day, on the owner's go-ahead
("Yeah, let's go ahead and do that"), as described here. The code is
`component/database/memory-nodes/lookup_table.go` (the keys, the job, the
switch), migration `20261129040000_memory_lookup_table` (the tables and
triggers), `component/memql/latest_scan_lookup.go` (`lookupPlace`, the read)
and `component/memql/lookup_table_runner.go` (each node's half); the operator's
guide is `docs/public/operate/database-platform.md`, "MemoryNodes lookups".
Two details settled while building: the daily check reads the versions
written in the last two days, where a write the triggers did not see would be
(a full check is a refill), and a refill bumps a key's `generation`, so a pass
that began before it cannot mark the key ready.

This is the fast version. The owner read a cautious plan with waiting days
and holds, and replaced it the same day: "I don't want to be waiting, like
maybe not even a day. ... There's no one using it in production, so if we
have to re-index from the start, that's fine." The one limit: "I don't want
to delete any data that is necessary." The cautious plan, with its fuller
measurements, is this file at commit `34fe202f8`.

Every number says whether it is from production or from a local copy.

## In short

- **The problem.** Every read of the main table is planned against 14 chunks
  times 45 indexes, and every write opens the 45. 29 of them are single-field
  lookups, one for each thing a feature needs to find (production).
- **The change.** Move 27 of the 29 into one small table that the database
  keeps in step through triggers, and read that table where an index is read
  today. Drop five more indexes that nothing needs. 45 indexes become 13.
- **When.** All of it at install, by itself, the same day: the table is
  created, filled, checked once, reads move to it, and the old indexes are
  dropped. No waiting days and no go-ahead to give along the way.
- **The gain, measured locally** on a copy shaped like production: planning a
  read by id goes from 2.28 ms to 0.75 ms. The first plan on a new connection
  goes from 17.7 ms to 7.3 ms with the lookup indexes gone. An insert of a
  row with no lookup costs a third less.
- **What can be lost.** No row. The work drops 32 indexes and writes one
  table, and both can be rebuilt from the rows at any time.
- **The build.** About 5 working days.

## Why

**Production, 2026-11-29, read-only**

- `"MemoryNodes"`: 14 chunks, 45 indexes on each. Rows 4,940 MB, indexes
  3,687 MB, 17 GB with payloads stored out of line.
- Reading one row by id is planned in 25 to 57 ms on a new connection and 4 to
  8 ms on a warm one, then runs in 2 to 3 ms. Planning is the larger part.
- The database node ran at 40 to 45% CPU until engine 0.31.40 added 14 lookup
  indexes for calls on 2026-11-25, and at 64 to 82% from that day.
- The 29 lookup indexes are about 734 MB. Twenty of them are under 200 kB
  each, nearly empty, and each still costs every read the same planning as a
  large one.
- Building such an index reads the whole table during a rollout. That is what
  stranded the migration lock on 2026-09-26, 2026-10-30 and 2026-11-25.

**Local, on a copy shaped like production** (14 weekly chunks, the same 45
indexes). Median planning time on a warm connection:

| Indexes on the table | One row by id | A page of a concept | A lookup read |
|---|---|---|---|
| 45, as today | 2.28 ms | 1.93 ms | 3.43 ms |
| 13, after this work | 0.75 ms | 0.68 ms | 0.77 ms |

Planning one read takes 694 locks on tables and indexes today, and 289 with
the 27 lookup indexes gone (not measured at 13). On production, sessions
spent 11.5% of their active time waiting for locks of that kind.

## What moves, what stays, what goes

**Move to the table: 27 lookup indexes** (production: 497 MB). Library folder
and run; the email provider id; a run's owner, goal, signature and revision;
the recipient and consent digests; the three access-code lookups; the 14
calls lookups; failed deliveries.

**Stay as indexes: 2 lookups.** A lookup moves only if every reader treats
what it finds as candidates and lets the row's latest version decide. Two do
not:

- *The work journal* (224 MB). Seven hand-written statements read versions
  through it, among them the guards of retention's deletes
  (`integrations/work/operational_retention.go`). They need it exact.
- *The sign-in session* (13 MB). The check that blocks a revoked session lets
  a request through when it finds no row
  (`NewSessionRevocationHTTPMiddleware`). A missed row there would be a
  revoked session that still works.

**Drop: 5 indexes nothing needs** (production: 450 MB).

| Index | Production size, scans | Why it can go |
|---|---|---|
| JSON-search (GIN) index on `metadata` | 134 MB, 0 | No code filters on that column |
| JSON-search (GIN) index on `provenance` | 58 MB, 119 | The engine's comparison cannot use this kind of index |
| Work recovery | 101 MB, 148,154 | Its reader moved to `work_run_heads`. Retention's parent check picks it only where it is nearly empty, and uses the latest-row index elsewhere |
| Sign-in activity by time | 1.1 MB, 95,606 | `(concept, createdAt, id)` answers the same question |
| Plain `createdAt` | 156 MB, 18.0 billion | Used by the step that fetches one version by id and time, which `(id, createdAt DESC)` serves in the same time locally. A new installation has never had it |

The other 11 indexes stay as they are. That is 45 today and 13 after.

One line of code goes with the drops. TimescaleDB adds a plain time index
when it converts a table that has no one-column index on the time column, and
today the sign-in activity index is that index. So the conversion step is
told not to create default indexes, or every new installation would grow the
plain time index again. Checked locally.

## How it works

Two tables. A sketch:

```sql
CREATE TABLE memory_lookup_keys (       -- one row per lookup
  key     smallint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name    text  NOT NULL UNIQUE,        -- 'calls.key.digest'
  concept text  NOT NULL,
  field   text  NOT NULL,
  partial jsonb NOT NULL DEFAULT '{}',  -- {"status":"open"}: only versions that meet it
  state   text  NOT NULL DEFAULT 'filling'  -- filling | ready
);
CREATE TABLE memory_lookup (            -- one row per stored version that carries a value
  key        smallint    NOT NULL,
  value      text        NOT NULL,      -- payload->>field of that version
  id         text        NOT NULL,
  created_at timestamptz NOT NULL,
  PRIMARY KEY (key, value, id, created_at)
);
CREATE INDEX memory_lookup_version ON memory_lookup (id, created_at);
```

- **It holds what the indexes hold.** One entry for each stored version that
  carries a value, 32 keys for the 27 indexes (an index over two concepts
  becomes two keys). An empty field has no entry; the engine never looks one
  up.
- **The database writes it.** Row triggers on the main table add a version's
  entries when it is inserted, correct them when a row is rewritten in place,
  and remove them when it is deleted. An entry depends on its own version
  only, so two writers of one row never wait for each other. Checked locally:
  a second writer finished in 2 ms while the first held its transaction open.
- **Reads change in one place.** `latestLookupKeys` reads candidate ids from
  the table where it reads them from an index:
  `SELECT DISTINCT id FROM memory_lookup WHERE key = ? AND value = ?`.
  Everything after is unchanged: each id is read at its latest version, the
  whole filter (row authorization and the staged-data gate included) runs on
  that version, and `latestMatchingNodes` checks it again. So a lookup still
  cannot return a row whose latest version no longer carries the value, or a
  row the caller may not see.
- **Bundle authors see no change.** No `.memql` file changes. Nothing in the
  DSL declares a lookup today, and nothing does after this.

## What happens at install

Nobody has to do anything after starting the install.

1. **The migration only creates.** The two tables, the triggers, the 32 keys
   and one switch, in one transaction. It reads no rows, so it cannot outlive
   the engine's start-up deadline. Creating a trigger needs a brief lock on
   the main table; the migration waits at most five seconds for it and tries
   again at the next start.
2. **A background job on one node does the rest.** It first drops the five
   indexes nothing needs, each under a five-second lock wait. Then, concept
   by concept, it fills the table in
   short batches, checks that concept once (what the versions say the table
   should hold against what it holds, both ways), and marks its keys `ready`.
   If the job's node stops, another node starts the unfinished concept over.
   Writing an entry twice changes nothing.
3. **Reads move by themselves.** When every key is `ready` and every running
   node has said it can read the table, the switch turns on, one way. This is
   the reader handshake the liveness and account work already use. Every node
   sees it within seconds and reads the 27 lookups from the table.
4. **The job drops the 27 lookup indexes** a minute later, each under a
   five-second lock wait, retried until gone.

**How long.** Locally the fill wrote 714,336 entries in 10 seconds, the
check compared 2.16 million entries in 26 seconds, and dropping the 27
indexes took 30 ms. On production the 24 small lookups are seconds. The three
large ones are all on runs and mean reading about 1.5 million run versions
twice, once to fill and once to check. An index build over those payloads
took 3 minutes 40 seconds there. So: minutes after the last pod is up, well
within the hour.

**If a step fails, nothing is dropped.** Keys that are not `ready` keep the
switch off, reads stay on the indexes, and the job logs an error and tries
again.

## What it deletes, and how to undo it

- **No row of the main table is deleted or rewritten** by anything here. The
  triggers and the job write and delete entries of the lookup table only.
- **32 indexes are dropped.** Every one can be rebuilt from the rows with the
  statement that built it. Rebuilding all 29 lookup indexes took 9 seconds on
  the local copy; on production each large one takes minutes.
- **The table can be rewritten from the rows at any time.** Setting keys back
  to `filling` (one statement) makes the job rewrite and check their entries
  again. While that runs, those lookups read whole concepts: slow for small
  ones, and a timeout for the three run lookups, for the minutes it takes. As
  built, a refill does not empty the table first (2026-11-29, found while
  verifying): a node reads a key as ready until its next reading of the
  switch after it is marked, and an emptied key would answer nothing in that
  time. The fill adds and removes entries per stored version instead. Entries
  of versions that are no longer stored, which only a `drop_chunks` leaves,
  take a separate delete.
- **The triggers can be removed and put back.** If the trigger function ever
  failed a write, dropping the triggers restores writes at once. The table is
  refilled after they are put back.

**Later releases.** This work never blocks installing a later release.

**Rolling back.** One constraint remains: an engine older than this one,
started after the indexes are gone, would answer the 27 lookups by reading
whole concepts, so rebuild the indexes first.

## What was kept, and why

- **Triggers, not engine code.** About forty places change rows without
  passing through the engine's write path. The database is the only place
  that sees them all, and it is what keeps the table right from here on.
- **The second index.** With it a delete removes a version's entries without
  reading the deleted payload: 20.2 microseconds per row locally, against
  19.5 with no trigger and 171 without the index.
- **Two lookups stay indexes.** Their readers need exact answers.
- **Triggers before the fill, in one transaction with the keys.** Creating a
  trigger waits for writes in flight, so every version is either seen by the
  fill or written by the trigger. Checked locally.
- **One full check before reads move, and the same check every night.** It is
  the only way a hole is found. A missing entry is repaired, counted and
  logged (as a warning: see the review below).
- **The reader handshake.** Without it an old pod still running during the
  roll would send lookups against indexes that are gone.
- **No table read in a migration, and five-second lock waits.** The migration
  lock and the start-up deadline have been hit three times.
- **No collation of its own on the table's text columns.** With one, Postgres
  stopped using the latest-row index for the per-id step and filtered 76,698
  rows to return 2 (local).
- **No key on the six liveness concepts.** A heartbeat-only write never
  becomes a version, so no trigger fires for it. As today.

## Changed by the independent review, as built

An independent review of the build (2026-11-29) found six faults, none of which
returns a wrong row while the triggers are in place. Each is fixed with a test
that fails when the fix is undone:

- **A trigger outage left every key ready**, so lookups read a table that got
  no entries. Missing or disabled triggers (a trigger enabled for replica
  sessions only counts as disabled) now send every key back to filling, and
  the job refills them by itself when the triggers are back.
- **A truncate left every key ready over an empty table.** Converting a plain
  table with rows to a hypertable truncates it while the rows survive in the
  chunks (measured, TimescaleDB 2.29.0), so a truncate now sends every key back
  to filling too.
- **A drop waiting for its lock could stall the table again at every step.**
  It waits at most 500 ms now, and after one that timed out every drop waits
  30 seconds.
- **One drop that failed for good was retried first forever**, so nothing else
  ran. It is now set aside for ten minutes and the job goes on.
- **A pass that began before a refill reported its concept ready** although
  the generation guard had kept the key filling. It no longer reports it.
- **A node whose first reading of the switch failed waited a minute** with its
  lookups on indexes that may be gone. It now retries at every tick.

One finding stays documented rather than closed: a batch reads its versions in
one snapshot, so a version deleted or rewritten while the statement runs can
get back an entry its trigger removed. That changes no answer (every candidate
is read again) and is counted as a repair, which is why repairs are a warning.
Closing it would take a row lock on every version the fill reads. The five
unneeded drops are not gated by the reader handshake: the reads that could use
them are the same in the old engine and the new, so gating would change no
plan; the plans that replace them were measured locally only.

## What was cut

- The seven days of waiting, and every go-ahead between install and the drop.
- Comparing the table with the indexes on live reads before switching.
- Separate holds for each step, and the step that marked an index, waited for
  every node to confirm, and then dropped it.
- Taking a key out of use when the nightly check finds a hole. It is repaired
  and logged.
- A saved cursor and pauses in the fill. A restart starts that concept over.
- The rehearsal on a copy of production's size. One local run on production's
  TimescaleDB version takes its place.
- Waiting out open transactions when a key is added later. No key is added
  later by this work. The rule is recorded here for whoever adds the first:
  its fill must start after every transaction open at that moment has ended.

**What the cuts cost.** If the trigger or the fill has a fault that the tests
and the one check miss, a lookup can miss a row from the moment reads move
until the nightly check or a person notices. The remedy is a refill. The
owner accepted that on 2026-11-29, production having no users yet.

## Measurements

All local, on the production-shaped copy. Microseconds per single-row insert,
best of five runs of 3,000, measured back to back:

| Row written | Today | While table and indexes are both kept | After |
|---|---|---|---|
| A concept with no lookup | 61 to 63 | 60 | 41 |
| A call seat, 3 keys | 83 to 100 | 101 | 69 |
| A work run, 4 keys | 92 to 100 | 109 | 83 |
| A call room, 6 keys | 83 to 89 | 133 | 89 |

"Both kept" lasts minutes in this plan. Afterwards an insert costs about what
it costs today for a row with lookups, and a third less for any other row.

- **Lookup reads** through the table plan in about 1 ms and run in 0.08 to
  0.11 ms. Through their indexes today: 3.5 to 4 ms and 0.15 to 0.18 ms.
- **Disk.** The table is about 1.7 times the size of the indexes it
  replaces: about 0.85 GB on production, while 0.95 GB of indexes go.
- **Not measured:** anything on production for this design; TimescaleDB
  2.29.1 (the local server runs 2.27.1); two engine replicas; the fill on
  payloads of production's size.

## Build estimate

My estimates, in working days, for building and testing. They are not
measurements.

| Step | Days |
|---|---|
| The migration: tables, triggers, keys, the switch; the conversion flag; trigger tests for insert, rewrite, delete and purge | 1 |
| The job: the five drops, the fill, the one check, the nightly check | 1 to 1.5 |
| Reads from the table behind the switch; the existing lookup tests run against the table; a plan test; a two-replica test | 1.5 |
| The drop of the 27 indexes; the list test; the operator page and decision map | 0.5 |
| One end-to-end run locally on production's TimescaleDB version and planner settings | 0.5 to 1 |
| **Total** | **4.5 to 5.5** |

**The smallest version that is still correct** leaves out the nightly check
and the reader handshake, about half a day each: 3.5 to 4.5 days. It is right
on the day it is installed. It would not find a hole that opens later, and an
old pod still running during the roll would have slow lookups for a few
minutes.

## Open question for the owner

1. **Build it as described?** Recommended: yes, the version of about 5 days,
   with the nightly check and the handshake. They are about a day together,
   and the nightly check is what finds a hole once there are users. The
   alternative is the smaller version above, about a day shorter.

Not part of this work, and worth deciding while production still has no
users: merging the 14 old chunks into a few. Locally it is worth about as
much again as this whole change, and it rewrites 17 GB, which is easy now and
hard later.
