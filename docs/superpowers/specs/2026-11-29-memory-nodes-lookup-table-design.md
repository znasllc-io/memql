# MemoryNodes lookups: one shared table instead of an index per feature

Design record, 2026-11-29. Status: draft for the owner's review. Nothing here
is built and no schema has changed. The owner chose the same day to read a
design before any code ("Write the design first"). It follows the production
load investigation whose other fixes are on `main` as `6069fc3f6`, and it
leaves plan reuse for single-row reads (`memql_latest_node`) to the work
already under way.

Every number below says whether it is from production or from a local copy.
How the local ones were made is in the appendix.

## Intent

On 2026-11-29 production's Postgres, on two virtual CPUs, was saturated with
almost nobody using it. One cause is built into how rows are stored, and it
gets worse with every feature and every week.

The main row table, `"MemoryNodes"`, is stored as one piece per time window (a
chunk). Every chunk carries its own copy of every index. Before Postgres runs
a query it works out how to run it (planning), and to do that it looks at
every index of every chunk the query could touch. Production has 14 chunks and
45 indexes, so every read of the table, whatever it is for, is planned against
630 indexes, and every write opens the 45 on its chunk.

29 of the 45 exist so that one feature can find rows by one payload field: a
call key's digest, an access code's hash, a recipient's email digest, the runs
of a goal. They are the `memory_nodes_*_lookup_idx` family. A feature that
needs to find a row by a field adds another, and each is built by reading the
whole table during a rollout. An index build of that kind is what stranded the
migration lock on 2026-09-26, 2026-10-30 and 2026-11-25.

This design moves those lookups into one ordinary table beside the main one.
A feature that needs a lookup then adds rows to a small table, never an index
to the big one. It also removes six indexes that nothing needs: three have
no reader at all, and three are chosen by readers that another index serves
just as well.

## The problem in numbers

**Production, 2026-11-29, read-only**

- `"MemoryNodes"`: 14 chunks, 45 indexes on each. Rows 4,940 MB, indexes
  3,687 MB, 17 GB with payloads stored out of line. 17 inserts and 345 commits
  a second.
- Reading one row by id is planned in 25 to 57 ms on a new connection and 4 to
  8 ms on a warm one, then runs in 2 to 3 ms. Planning is the larger part.
- The database node ran at 40 to 45% CPU until engine 0.31.40 was installed on
  2026-11-25. That release added 14 lookup indexes for calls, in six
  migrations. From that day the node ran at 64 to 82%.
- The 29 lookup indexes are about 734 MB together. Four of them are 708 MB of
  that: the work journal, and a run's owner, goal and signature. Twenty are
  under 200 kB each, 3 MB together. They are nearly empty, and each still
  costs every read of the table the same planning as a large one.
- They are used very unevenly: the recipient digest lookup 56.6 million times,
  the failed-delivery lookup 649,000, the open-room lookup 162,000; the goal
  lookup 1,658 times and the host digest lookup twice.

**Local, on a copy shaped like production: 14 weekly chunks, the same 45
indexes, 500,000 row versions.** Median planning time on a warm connection:

| Indexes on the table | One row by id | A page of a concept | A lookup read |
|---|---|---|---|
| 45, as today | 2.56 ms | 2.00 ms | 4.05 ms |
| 16, the 29 lookups moved | 0.82 ms | 0.75 ms | 0.78 ms |
| 10, and six that nothing needs dropped | 0.59 ms | 0.57 ms | 0.59 ms |

On this copy the 29 lookup indexes account for two thirds of the planning of
a read that has nothing to do with any of them. They are partial indexes
(each covers only some concepts), and Postgres has to prove for each one, on
each chunk, that the query cannot use it.

**Local, a second copy with small tables, to see how planning grows with the
number of chunks.** One row by id, median planning time:

| Chunks | 45 indexes | 16 indexes |
|---|---|---|
| 5 | 1.02 ms | 0.37 ms |
| 14, as today | 3.82 ms | 0.94 ms |
| 27, a year from now at four-week chunks | 12.06 ms | 2.05 ms |
| 53 | 28.24 ms | 4.90 ms |

The two tables come from two different local copies. Compare numbers within a
table, not across them.

Two more local figures explain the rest of the cost. Planning one read takes
694 locks on tables and indexes today and 259 with the lookups moved. Postgres
keeps 16 locks per session on a fast path and takes the rest through a shared
structure; on production, sessions spent 11.5% of their active time waiting on
that structure. And the first plan on a new connection, which has to load every
index's description, takes 18.4 ms with 45 indexes and 6.8 ms with 16.

## Goals, non-goals, anti-goals

**Goals**

1. Cut what every read of the table pays to be planned, by taking the 29
   lookup indexes and the indexes nothing needs off the table.
2. Make adding a lookup a matter of rows in a table. No feature should again
   build an index on the big table to find its rows.
3. Every lookup read returns exactly the rows it returns today, including a
   read as of a past time.
4. Roll out in steps that can each be checked and undone, with old and new
   engine versions running side by side.

**Non-goals**

- Plan reuse for single-row reads. That is separate work in progress.
- Merging old chunks. It is a real gain with its own risks; see Approaches.
- The indexes that are not single-field lookups: the newest-first walk index,
  the Library page index, the account index and the two retention indexes
  stay where they are.
- A table holding each row's latest version.
- A way to declare a lookup in the DSL.
- `"SecretMemoryNodes"`. It carries no lookup index.

**Anti-goals.** Each of these makes the work a failure even if it is faster.

- A lookup that misses a row whose latest version matches. Today a missing
  index makes a read slow. A missing entry in a side table would make it
  wrong: a session not found, a key not recognized. Most of this design is
  about making that impossible, and detectable if it happens anyway.
- A lookup that returns a row whose latest version no longer carries the
  value, or a row the caller may not see.
- A migration that reads the big table while holding the migration lock.
- Writers waiting on each other where they do not wait today.
- A step that can only be undone by rebuilding indexes, taken without the
  owner's word.

## How it works today

- **The list.** `payloadLookups` in `component/memql/payload_lookup.go` names
  the 29 lookups: an index, a field, the concepts it serves, and for four of
  them a condition the versions must meet (only succeeded runs, only open
  rooms, only failed deliveries, only one automation's runs). A test holds the
  list equal to the indexes the migrations build.
- **The index.** Each is `((payload->>'<field>'), concept, id, "createdAt"
  DESC)` over the versions of its concepts
  (`component/database/payload_lookup_index.go`). It holds every stored
  version, not only the latest.
- **The read.** When a query's filter requires a listed field to equal a
  value, or to be one of a list, `latestLookupKeys`
  (`component/memql/latest_scan_lookup.go`) reads the ids in that index range.
  Each id is then read at its latest version, the whole filter is applied to
  that latest version (who may see the row, whether its concept is published,
  every other condition), and `latestMatchingNodes` reads each id's latest
  version once more and applies the filter again. Because the index holds
  every version, it also finds ids by values they no longer carry. Those are
  read at their latest version and the filter rejects them there.
- **Only three paths in the engine use a payload index:** the lookup, the
  newest-first walk for an owner's runs, and the Library page scan. The
  ordinary filter writes a field as `payload #>> '{field}'`, and Postgres does
  not match that to an index on `(payload->>'field')`. Confirmed locally: the
  same condition uses the index in the first spelling and scans the concept in
  the second.
- **Hand-written SQL depends on one of them.** Seven statements in four files
  read the work journal by `payload->>'runId'` and are served by the journal
  lookup index: `integrations/worktrace/reader.go` (two),
  `integrations/work/versions.go`, `integrations/library/training_availability.go`
  and `integrations/work/operational_retention.go` (three).
- **Nothing in the DSL declares a lookup.** The list is engine code, and each
  entry is backed by an engine migration. A product bundle writes queries; the
  engine uses a lookup when a query's filter requires a listed field of a
  listed concept. The task that started this record assumed bundles declare
  lookups in the DSL. They cannot today.
- **Rows change in about forty places that do not pass through the engine's
  write path** (`executeWrite`). An inventory for this design found: inserts
  by an hourly sweep, a migration and the backup restore; in-place rewrites of
  payloads by the account assignment job (every five seconds), the erasure
  jobs of the Shopify connector and the reviews pack, and about fifteen
  one-time migrations, one of which rewrites rows' ids and concepts; and
  deletes by the hourly retention sweep, the nightly work retention, five
  calls retention passes, the sign-in activity prune, the node purges and
  Library removal.
- **Six concepts keep their latest observation in a second table.** For
  machines, cluster nodes, module readiness, custom domains, sync state and
  pipeline runs, a write that only changes heartbeat-like fields is diverted
  by a trigger (a function the database itself runs when a row changes) into
  `memory_liveness` and never becomes a version. No lookup
  serves these concepts, and the engine refuses to use one for them
  (`latestScanKeys`).

## Constraints

- **The repository is multi-node by default.** Two replicas write the same
  row at once, and during a rollout two engine versions run together.
- **A migration on `main` is never edited,** and one that outlives the
  engine's start-up deadline has stranded the migration lock three times.
  Building an index also makes writes to the chunk being read wait: 16 writes
  failed in pauses of 15 to 18 seconds on production on 2026-11-01, and writes
  on every pod failed for eight minutes on 2026-11-25.
- **Production has two virtual CPUs for the database** and request pools of
  four connections. Background work has to be gentle and resumable.
- **A plan measured locally is not production's plan.** That has been wrong
  twice (the owner feed on 2026-11-01). Every switch below is gated on a read
  of production, which needs the owner's word in that session.
- **TimescaleDB refuses compression on a table whose DELETE trigger uses a
  transition table.** Row triggers are accepted. One existing trigger already
  blocks compression; this design must not add another.
- **Storage is described precisely and nothing more.** This record is public.

## Approaches

**A. One lookup table with an entry per stored version, written by the
database itself. Recommended.** The table holds exactly what the 29 indexes
hold today, in one place with one index. A trigger on the main table writes
and removes entries as versions are written and removed. Reads use the table
where they use an index today, and everything after that step is unchanged.
It keeps today's rule (find candidates by value, let the latest version
decide), so the proof that reads return the same rows carries over. It costs
about 10 microseconds per entry on the write path, and a third to a half more
disk than the indexes it replaces.

**B. One lookup table holding only each row's current value.** Smaller, and a
range would hold only rows that carry the value now. Rejected for three
reasons. Knowing which version is the latest means every writer of a row
updates the same entry, so writers of one row wait on each other and can
deadlock, which they do not today. Deleting a row's latest version means
reading the main table again inside the delete. And a read as of a past time
could not use it. It is a new meaning to get right, where A is a copy of the
old one.

**C. Keep the indexes and merge the old chunks.** Planning depends on chunks
times indexes, so this attacks the other factor. Locally, going from 14 chunks
to 5 with all 45 indexes cut planning from 3.82 ms to 1.02 ms: about as much
as moving the lookups (0.94 ms). Doing both gives 0.37 ms. Not chosen as the
answer because it rewrites 17 GB of production data under locks that have to
be measured on TimescaleDB 2.29.1 first, it does nothing for the cost of
writes or for the index builds that strand rollouts, and its gain erodes: the
indexes grow with features (14 in one release) and the chunks with time. It is
worth doing afterwards as its own decision.

**D. Fewer, wider chunks alone.** Already decided and on `main`: four-week
chunks from now on. It slows the growth from 52 chunks a year to 13. It does
nothing for the 14 that exist.

**E. A second table holding only each row's latest version, payload
included.** Reads of current state would never touch history, and planning
would stop depending on chunks at all. It is the largest gain and the largest
change: every write would store its payload twice, every one of the forty
writers above would have to keep it right (with the ordering problems of B),
every read path would change at once (the engine reads the main table through
a dozen statements, and integrations through hand-written SQL), and it
overlaps `memory_liveness`. It cannot be rolled out feature by feature. Not
now. Nothing in A blocks it later, and A's contract (find candidates, let the
latest row decide) would still hold.

**F. One generic index on the main table in place of the 29.** A single index
over a computed list of "field=value" terms. Postgres would keep it right by
itself, with no trigger. Rejected: it still exists once per chunk and the
lookup still runs once per chunk; it has to be the JSON-search kind of index
(GIN), which cannot return ids in order and is slower to write; and the function that computes
the terms would have the list of lookups written into it, so adding a lookup
would mean rebuilding the index on every chunk, which is the rollout hazard
this design is meant to end.

**G. Only drop what nothing needs.** Part of the recommendation, not an
alternative to it: six indexes can go without any new machinery (45 to 39),
but the lookup family is what costs the most.

## The design

### 1. The table

Two tables. A sketch, for the builder to finish:

```sql
-- one row per lookup: which field of which concept, and its condition if any
CREATE TABLE memory_lookup_keys (
  key      smallint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  name     text  NOT NULL UNIQUE,          -- 'calls.key.digest'
  concept  text  NOT NULL,
  field    text  NOT NULL,
  partial  jsonb NOT NULL DEFAULT '{}',    -- {"status":"open"}: only versions that meet it
  state    text  NOT NULL DEFAULT 'filling' -- filling | ready | retired
);

-- one row per stored version that carries a value for a key
CREATE TABLE memory_lookup (
  key        smallint    NOT NULL,
  value      text        NOT NULL,  -- payload->>field of that version
  id         text        NOT NULL,  -- the row's id
  created_at timestamptz NOT NULL,  -- that version's createdAt
  PRIMARY KEY (key, value, id, created_at)
);
```

- **One index, the primary key.** For one key and one value the ids are one
  range, in order, each id's versions together. That is what today's index
  gives a reader, so the read keeps its shape.
- **A key is one field of one concept.** An index that serves two concepts
  today (a guest link's digest on a room and on a scheduled call) becomes two
  keys. The 29 indexes become 37 keys. A small number stands for the concept
  and field, which keeps an entry short.
- **An entry is written only when the version carries a value.** An absent or
  empty field has no entry. The engine never looks up an empty value
  (`payloadLookupTermOf` refuses one), so nothing is lost, and the
  near-empty indexes become no rows at all.
- **A condition is kept.** A key with `{"status":"open"}` gets an entry only
  from versions whose status is open, exactly like the partial index it
  replaces.
- **The value is the same expression the index uses,** `payload->>'<field>'`.
  Top-level fields only, as today.
- **`id` and `value` take no collation of their own** (a collation is the
  rule a column uses to compare and order text). Found while measuring: with
  a different one on `id` than the main table's, Postgres stopped using the
  latest-row index for the per-id step and filtered 76,698 rows to return 2.
  A test pins the plan.

### 2. What moves, what stays, what goes

**Move to the table: the 29 lookup indexes** (production: 734 MB). Everything
in `payloadLookups`: Library folder and run; the email provider id; the work
journal's run; a run's owner, goal, signature and revision; the sign-in
session hash; the recipient and consent digests; the three access-code
lookups; the 14 calls lookups; failed deliveries.

**Stay on the table: 10 indexes.**

| Index | Production size, scans | Why it stays |
|---|---|---|
| Primary key `(id, createdAt)` | 479 MB, 76 million | Uniqueness of a version, and what every insert checks |
| `(id, createdAt DESC)` | 478 MB, 9.65 billion | Not a duplicate of the primary key. Locally, reading the latest version of six ids with 5,200 versions each took 5.2 ms with it and 20.8 ms without |
| `(concept, id, createdAt DESC)`, the latest-row index | 564 MB, 2.1 billion | Every concept read |
| `(concept, createdAt, id)` | 684 MB, 516 million | Retention walks and reads since a point in time |
| `(concept)` | 41 MB, 613 million | In principle covered by the two above, but the planner chooses it 613 million times. Removing it needs plan checks on production. Left for later |
| A run owner's newest-first walk | 215 MB, 6.9 million | An ordered feed, not a lookup. Its read must be exact page by page (`latestScanWalk`) |
| Library owner page | 5.5 MB, 34,848 | The Files page's own order |
| Retention by goal | 17 MB, 747,057 | The nightly work retention |
| Account | 13 MB, 56,458 | Account inventory and export. It will grow as rows are assigned |
| Document version history | 112 kB, 2,086 | One reader, in Library removal |

**Drop: 6 indexes** (production: 455 MB).

| Index | Production size, scans | Evidence |
|---|---|---|
| The JSON-search (GIN) index on `metadata` | 134 MB, 0 | No code filters on that column |
| The JSON-search (GIN) index on `provenance` | 58 MB, 119 | The engine compares one leaf (`provenance->>'kind' = ...`), which this kind of index cannot answer. No reader |
| Work recovery | 101 MB, 148,154, and 0 on a mid-October chunk | Built for the recovery reader, which now reads `work_run_heads`. The nightly work retention's parent check still picks it on chunks where it is nearly empty and uses the latest-row index on the others (seen locally), so that check does not need it |
| Sign-in activity by retired token hash | 5 MB, 0 | Its one reader, the refresh-token reuse check, goes through the ordinary filter and cannot use it. That check is unindexed today. It becomes a key in the table (section 4) |
| Sign-in activity by time | 1.1 MB, 95,606 | The prune asks for one concept before a time, which `(concept, createdAt, id)` answers. Locally a read of that shape already used that index on 12 of 13 chunks, and on all of them once this one was gone |
| Plain `createdAt` | 156 MB, 18.0 billion | Not built by any migration: TimescaleDB made it when the table was first converted, and a fresh install has none (the local copy came up with 44 indexes). No read is by time alone. The scans are the step that fetches one version by id and time: at production's page cost that step picks this index locally, with the id as a filter. Without it the step uses `(id, createdAt DESC)` with both columns, in the same time (0.117 against 0.120 ms locally). It is production's most-scanned index, so it goes last, alone, after production's plan for that step is read |

That is 45 today, 16 after the move, 10 after the drops.

### 3. How it is kept correct

**The database writes the entries, not the engine.** Three row triggers on
`"MemoryNodes"` (after insert; after an update of `payload`, `concept`, `id`
or `createdAt`; after delete) call one function. It reads the keys of the
row's concept from `memory_lookup_keys` and writes or removes that version's
entries. A statement trigger empties the lookup table when the main one is
truncated. One SQL function says what a version's entry for a key is, and the
trigger, the backfill and the checker all call it, so they cannot disagree.

Why a trigger and not the engine's write path:

- It runs in the same transaction as the row by construction, for the
  ordinary single-statement write as well. The engine would have to turn
  every write into a transaction of several statements.
- It covers the forty places that change rows without passing through
  `executeWrite`, including the erasure jobs. A deleted row leaves no digest
  behind.
- It covers an older engine version during a rollout, and after a rollback.
  An old engine writes a row and the database writes the entry. This is what
  lets old and new versions run together with no agreement between them about
  writes.

The repository already keeps derived tables this way (`memory_liveness`,
shared row schemas, `work_run_heads`).

**An entry is a fact about one version and nothing else.** The trigger reads
only the row it fired for and the small key list. It reads no other version,
compares no timestamps and takes no lock except on the rows it writes. Three
things follow.

- *Writers on different replicas.* Two writers of the same row write two
  different versions and so two different entries. Neither waits for the
  other and there is nothing to order. The entry commits or rolls back with
  its version, so a reader that sees the version sees its entry. Checked
  locally with two sessions: while one writer held its transaction open for
  four seconds, a second writer of the same row finished in 2 ms.
- *Backfill and repair are safe to repeat.* An entry's key is its content, so
  writing it twice changes nothing.
- *A field whose value changes.* The old version keeps its entry and the new
  version gets one for the new value, as in today's index. A read that asks
  for the old value finds the id, reads its latest version, and the filter
  rejects it there. Nothing ever returns a version found in the lookup. It
  only returns an id, read again at its latest. So a lookup cannot return a
  row whose latest version no longer carries the value. This is the argument
  written in `latest_scan_lookup.go`, unchanged, because the table holds what
  the index holds.

**Versions deleted by retention and purges.** The delete trigger removes that
version's entries. Checked locally: after the retention rule for call rooms
removed superseded versions, one media server's open-room range went from
3,334 entries to 1, and the table matched the versions exactly; after the
rows were purged nothing was left.

**Rows rewritten in place.** The update trigger removes the old version's
entries and writes the new one's, and does nothing when no key's value
changed. A change to `schema` alone, which the schema compactor makes all
day, does not fire it. Checked locally for a rewrite that touches a key and
one that does not.

**The six liveness concepts get no lookup,** as today. An observation-only
write never becomes a version, so no trigger fires for it. The key list
refuses a key on those concepts, and a test holds that.

**Nothing is missed between the trigger and the backfill.** The migration
creates the triggers and inserts the first keys in one transaction. Creating
a trigger waits for every write in flight on the table to finish, and every
write after it fires the trigger and sees the keys. So each version was
either committed before the triggers existed, and the backfill that starts
afterwards sees it, or was written after, and the trigger wrote its entry.
Checked locally: creating a trigger on the table waited 2.9 seconds for a
write whose transaction was held open that long, and then went through.

**A key added later needs the same care.** A write that was already in flight
when a new key's row is committed may not have seen the key, and may commit
after the backfill has passed its row. So a new key's backfill and its first
full check start only once every transaction that was open when the key was
added has ended. Postgres can be asked that directly, and it is what building
an index without blocking writes waits for too. The alternative is to add
the key while briefly holding the lock that creating a trigger takes.

**Finding a hole if one opens anyway.** Triggers can be switched off by a
session with enough rights (one development script that imports knowledge
rows does it; no lookup concept is involved). So:

- The engine checks at start and on a schedule that the four triggers exist
  and are enabled, as `refresh_work_run_heads` does for its own. If not,
  every key goes back to `filling` and reads stop using the table.
- A checker compares, key by key, what the versions say the table should hold
  with what it holds, in both directions. A full pass runs before a key is
  first marked `ready`, and a nightly pass covers everything written in the
  last two days and a rotating share of the rest. An extra entry is harmless
  (the latest row decides) and is removed. A missing entry is repaired,
  counted on a metric, logged, and sends that key back to `filling` until a
  full pass is clean. Locally the checker compared 2.16 million entries both
  ways in 26 seconds, and found exactly the 181,993 entries I had left out on
  purpose and the 120,000 I had planted.

**Backups and restores.** Production's backups are physical, so both tables
come back together. The logical export and restore insert rows, and the
trigger writes their entries. The restore runbook gains one line: run the
checker.

### 4. How reads change

Only the first step changes. `latestLookupKeys` reads ids from the table
where it reads them from an index:

```sql
-- today
SELECT DISTINCT id FROM "MemoryNodes" WHERE concept = ? AND (payload->>'tokenHash') = ?
-- with the table
SELECT DISTINCT id FROM memory_lookup WHERE key = ? AND value = ?
```

- A list of values is `value IN (...)`. A read as of a time adds
  `created_at <= ?`. A key with a condition is chosen by the same rule as
  today (`payloadLookupFor`: the read must require the condition). The rule
  that a coarse term (a run's owner) starts a read only when no finer one
  serves it stays.
- When several fine-grained terms are served, the id must appear under each
  key. Today the terms must hold on one and the same version. Under each key
  separately is slightly looser, so it can only add candidates, and the
  latest row still decides.
- **Everything after is as it is.** Each id is read at its latest version
  through the latest-row index. The whole compiled filter runs on those
  latest rows in SQL: row authorization, the staged-data gate, every other
  condition. Paging, order and cursors are untouched. `latestMatchingNodes`
  still re-reads each id's true latest version and applies the filter and
  the staged-data check again. The lookup table holds no payload and no row
  ever leaves it; it yields candidate ids inside one statement.
- **The walk and the Library page scan do not change.** Their indexes stay.
- **The planner gets real numbers.** Today Postgres ignores a partial index's
  statistics when it estimates a payload equality, which is why the engine
  has rules about which index may drive a read. The table has ordinary
  statistics on key and value.
- **The seven hand-written statements** that read the journal by run move to
  one helper that reads the table, before their index is dropped. A build
  check forbids a new hand-written equality on a lookup field of the main
  table.
- **The reuse check gets a lookup.** `authActivityByRetiredHash` becomes a
  key in the table. It is the first lookup that never has an index.

What a lookup read costs, locally, with all 45 indexes still in place
(planning, then running, then pages touched):

| Read | Through its index | Through the table |
|---|---|---|
| One session by token digest | 4.39 ms, 0.165 ms, 70 | 2.78 ms, 0.111 ms, 52 |
| The runs of one goal | 4.61 ms, 0.223 ms, 111 | 3.05 ms, 0.136 ms, 76 |
| The seats of one room | 4.74 ms, 0.195 ms, 77 | 3.32 ms, 0.158 ms, 55 |
| The steps of one run | 4.61 ms, 0.254 ms, 93 | 3.16 ms, 0.169 ms, 62 |
| Failed deliveries (195) | 3.61 ms, 4.55 ms, 4,779 | 3.36 ms, 5.27 ms, 5,542 |

A lookup through the table is one descent of one index where today it is one
per chunk. With the lookup indexes gone, the four point reads plan in about
1 ms and run in 0.11 to 0.14 ms.

One more local result, on a range far larger than production has: 27,159
rooms open on one media server. Through the index the read took 15.5 seconds
and 6.3 million pages; through the table 0.46 seconds and 196,000. I would
not carry that ratio to production. It shows that the table degrades gently
on a large range.

### 5. Knowing a key can be used

Each key has a state in `memory_lookup_keys`.

- `filling`: entries are being written by the trigger and the backfill. Reads
  do not use it.
- `ready`: the backfill finished and a full check found nothing missing.
  Reads may use it.
- `retired`: the trigger writes nothing and the entries are removed.

Every node reads the states at start and every few seconds after. A node
that has not yet seen a key become `ready` reads the way it did before, which
is right either way: through the index while the index exists, and by
enumerating the concept afterwards (slow, never wrong). A key sent back to
`filling` reaches every node within the same few seconds, and whatever sent
it back has already repaired the entries it found missing. A key is retired
only by a named retirement in code, never because a node's list lacks it, so
an older engine cannot retire a newer engine's key.

The engine's own list (`payloadLookups`) remains what the planner reads. The
table's list is what the trigger reads. One declaration in Go produces both,
and a test holds them equal, as today's test holds the list to the indexes.

### 6. The migration

**The migration itself is small.** It creates two tables, one function and
four triggers, and inserts 37 key rows. Creating a trigger needs a brief lock
on the main table and its chunks, so the migration waits at most five seconds
for it and tries again at the next start, as the pipeline run observation
migration does. It reads no rows. Nothing in it can outlive the engine's
start-up deadline.

**The backfill is a background job, not a migration.** One replica at a time
claims it, as the account assignment job is claimed. It works key by key in
small batches, each its own transaction, with a pause between them. Its
cursor is saved after every batch, so a restart or another replica carries
on. It reads rows the way any query does and holds no lock that a writer
waits for. That is the difference from an index build, which makes writes to
the chunk being read wait. An operator can hold it with a setting.

- Locally it filled 596,050 entries in 6.8 seconds. The slow part is reading
  payloads stored out of line: 130,000 run versions with 2 KB payloads gave
  282,100 entries in 4.4 seconds.
- On production the 25 small lookups are seconds of work. The four large ones
  mean reading about 1.5 million run versions and the journal once. An index
  build over the run payloads took 3 minutes 40 seconds there. Spread over
  batches with pauses that is tens of minutes. The builder measures it on
  data of production's size before the release, and the first production run
  is started in a quiet hour.

**Reads switch per key in two steps, and the indexes stay until the end.**
Once a key is `ready`, the engine first only compares: a lookup read still
answers from its index, and the same statement also reads the table and
checks that the table finds every id the index finds. A miss is counted and
logged, with the value hashed. Being one statement, a write in between cannot
make the two differ. After a period with no miss, reads answer from the
table. An operator setting holds each step on an installation.

**The lookup indexes are dropped last, by a guarded step.** Not in a
migration: a migration runs when the first new pod starts, while old pods
still serve. A start-up step, as the compression and chunk-interval steps
are, drops an index only when all of these hold:

- every key that replaces it is `ready` and reads answer from the table;
- every node that has not stopped has said within 30 seconds that it reads
  lookups from the table (the reader handshake that liveness and account
  stamping use);
- the last nightly check found nothing missing;
- the operator has not held it.

Each drop waits at most five seconds for its lock. Dropping all 29 took 70 ms
locally. Production holds this step. The owner lifts the hold at least seven
days after reads moved to the table, after reading that the indexes' scan
counts have stopped moving.

A new installation still runs the old index migrations, because a migration
on `main` is never edited. They build 29 indexes on an empty table, and the
guarded step drops them as soon as its conditions hold.

**A rolling deploy stays correct at every step.**

| Running together | Why it is right |
|---|---|
| A version before the table and the one that adds it | Old pods write rows and the database writes the entries. Rows written before the triggers existed are filled by the backfill. Nobody reads the table yet |
| The version that adds the table and the one that reads it | One reads through the indexes and the other through the table. Both exist and hold the same versions |
| Any two versions that read the table, while indexes are being dropped | Neither uses the indexes |

**Rolling back.**

- Before reads switch: roll the engine back. The triggers keep running and
  nothing reads their work.
- After reads switch: set the hold, or roll the engine back. The indexes are
  still there and complete.
- After the indexes are dropped: an engine older than the one that reads the
  table would still answer correctly, but by reading whole concepts, which on
  the work journal means timeouts. So the restore baseline in Cluster >
  Updates has to be at or after the release that reads the table before any
  index is dropped. The way back for the indexes is to rebuild them with the
  existing ensure functions: seconds for the small ones, minutes each for the
  four large ones, with the write pauses seen before.
- At any time, if the table is in doubt: put the keys back to `filling`.
  Reads fall back, slow and correct, while the checker repairs.

### 7. Outside this repository

- **Bundle authors see no change.** No `.memql` file changes. A query keeps
  its filter and returns the same rows. Which fields have a lookup is still
  decided in the engine.
- **A bundle cannot declare a lookup today and still cannot.** What changes
  is that it becomes possible later: a declaration would add a row to a
  table, where today it would mean an engine migration and an index build on
  every installation. Whether to offer that is a question below.
- **Product code with its own SQL.** A pack in a product repository that
  filters the main table on `payload->>'<a lookup field>'` in hand-written
  SQL would slow down when that index is dropped. I cannot see those
  repositories from here. They are searched before the drop.
- **Operators** get two tables, one job and two metrics, described in
  `docs/public/operate/database-platform.md`.

### 8. Expected gain

Production figures are projections: the local ratio applied to what was
measured on production. Each is confirmed or corrected by the measurement
named in the phases.

| | Today | After the move | After the drops too |
|---|---|---|---|
| Indexes on each chunk | 45 | 16 | 10 |
| Plan one row by id, warm, local | 2.56 ms | 0.82 ms | 0.59 ms |
| The same on production | 4 to 8 ms measured | 1.3 to 2.6 ms projected | 0.9 to 1.8 ms projected |
| First plan on a new connection, local | 18.4 ms | 6.8 ms | not measured |
| The same on production | 25 to 57 ms measured | 9 to 21 ms projected | |
| Plan a lookup read, local | 4.05 ms | 0.78 ms | 0.59 ms |
| Locks to plan one read, local | 694 | 259 | not measured |

**Writes.** Microseconds per single-row insert, local, best of five runs of
3,000:

| Row written | Today | Indexes and table both kept | End state |
|---|---|---|---|
| A concept with no lookup | 54 | about 60 | 50 |
| A call seat, 3 keys | 64 | 121 | 82 |
| A work run, 4 keys, 2 KB payload | 81 | 142 | 105 |
| A call room, 6 keys | 69 | 146 | 110 |

An insert of a row with lookups gets slower, by 18 to 41 microseconds here.
Writing an entry through a trigger costs about 10 microseconds, where adding
it to an index costs about 2. An insert of any other row gets slightly
faster, because 29 fewer indexes are opened and tested. At production's 17
inserts a second, the worst case adds 0.7 ms of CPU each second. The same
second holds 345 commits, most of them reads that each save milliseconds of
planning.

The write-ahead log (what Postgres writes to disk for every change) is
unchanged per row for rows without lookups, 9% larger for a run version (5.3
to 5.8 KB) and 16% larger for a room version (3.4 to 4.0 KB), local, with
full-page images off.

**Disk.** The table is larger than the indexes it replaces, because Postgres
stores a table's rows and its index separately: 369 MB against 281 MB locally
after a rewrite, 182 against 122 before one. On production that is about 1.0
to 1.1 GB against 734 MB. The six dropped indexes free 455 MB. While both
exist the installation carries about 1 GB more. At the end it carries 0.1 to
0.2 GB less than today.

**What does not change.** How long a read takes to run once planned, apart
from the lookup step. And the chunk factor: at 27 chunks a by-id read plans
in 2.05 ms locally with 16 indexes, against 12.06 ms with 45, but it still
grows.

**Beside plan reuse.** A single-row read that goes through `memql_latest_node`
stops paying for planning on a warm connection whatever the index count. It
still gains on a new connection and on every write. Every other read (a page
of a concept, a lookup, a walk, a count) is planned each time and gains as
shown.

### 9. Risks

1. **A missed entry makes a read wrong.** The trigger cannot be skipped by
   code. The backfill and trigger together leave no gap. A key is used only
   after a full check. The nightly check and the trigger check find a hole,
   and the keys fall back to the slow, correct path. During the first period
   every lookup is answered from the index and compared.
2. **Triggers switched off by hand or by tooling.** Detected at start and on
   a schedule. The restore runbook runs the checker.
3. **Writes of rows with lookups cost more.** Measured above. Roughly double
   while indexes and table are both kept.
4. **A fault in the trigger function fails writes.** It runs on every insert.
   It is small, reads one tiny table, and its tests cover every key and every
   kind of change. A value too long for an index entry already fails the
   write today, and still will.
5. **Production plans differently from the local copy.** The local server
   runs TimescaleDB 2.27.1 with a page cost of 1.1; production runs 2.29.1
   with 4. With the page cost set to 4 for a session, the table-based reads
   kept their plan locally: one range of the table's index, an index
   condition per id, no scan. The plan tests set production's values, and
   each switch waits for a read of production.
6. **Rolling back after the indexes are gone.** Guarded by the handshake, the
   hold, the seven days on production, the baseline rule and the owner's
   word.
7. **The backfill competes with a saturated database.** Small batches,
   pauses, a hold, a quiet hour, and a measurement on production-size data
   first.
8. **The six drops remove something a person uses by hand.** The provenance
   index has 119 scans from somewhere. Each drop is preceded by a second read
   of the scan counts, and each index can be rebuilt.

## Tests and acceptance

- The key list in Go equals the rows of `memory_lookup_keys`, both ways, and
  no key names a liveness concept. Until the indexes are dropped the existing
  test still holds the list to them; afterwards it holds that none exists.
- After inserts, in-place rewrites, deletes of superseded versions and a
  purge, the checker finds nothing missing and nothing extra (db-gated).
- Every existing lookup test passes through the table and through the index
  while both exist: `latest_scan_lookup_db_test.go`, the calls capacity, the
  inbound retry, the work run goal and owner, and the site access tests.
- At production's planner settings, over ten or more chunks, on TimescaleDB
  2.29.1: a lookup read is one range of the table's index, the per-id step is
  an index condition on the latest-row index, and nothing sorts the range.
- Two replicas over one database: a row written on one is found by a lookup
  on the other straight after the commit, and two writers of the same row do
  not wait for each other.
- A write that is in flight when the triggers are created, on the chunked
  table with several chunks, ends up with its entry: creating the triggers waits
  for it, and the backfill sees it.
- A row inserted by plain SQL, as an older engine or a maintenance job would,
  gets its entries.
- A key added while a write is in flight misses nothing: the write's entry is
  there once the key is `ready`.
- A read as of a past time returns what it returns today.
- The backfill resumes from its cursor on another replica. The checker
  catches a removed entry and a planted one. Disabled triggers send the keys
  back to `filling` and reads fall back.
- The seven hand-written readers return the same rows through the helper.
- The differential conformance lane is unchanged.

## Phases

Each phase lands and is checked on its own. A production read needs the
owner's word in that session.

1. **Drop five indexes nothing needs.** The two JSON-search indexes, work
   recovery, and the two sign-in activity indexes. One small migration, no new
   machinery; each drop waits at most five seconds for its lock, as the
   latest-row index's does. Before: read their scan counts again; run the
   sign-in prune and the work retention's parent check without their index,
   with the real statements. After: 40 indexes on each chunk; the by-id
   read's planning time on production, against 4 to 8 ms.
2. **The table, its triggers, the key list, the backfill and the checker.
   Nothing reads it.** After: the checker finds nothing missing for every
   key; the backfill's duration and its load on production; write duration
   and log volume against the figures above; the table's size.
3. **Reads compared with the index, then answered from the table.** The 25
   small lookups first, then the four large ones with their seven
   hand-written readers. The reuse check gets its key. After the comparing
   step: no miss counted. After the switch: the per-query durations of the
   lookup reads (`memql_query_duration_seconds` for, say,
   `authSessionByTokenHash`, `callsOpenRoomsOnServer`,
   `recipientInAudienceByDigest`), and the lookup indexes' scan counts stop
   moving.
4. **Drop the lookup indexes,** the 25 small ones, then the four large ones,
   when the guarded step's conditions hold and the owner lifts the hold.
   After: 11 indexes on each chunk; planning time on production; the node's
   CPU and the share of time sessions wait for locks, against 64 to 82% and
   11.5%.
5. **Drop the plain time index,** alone, after reading production's plan for
   the step that fetches one version by id and time. After: 10 indexes.

Phases 1 and 5 do not depend on the others.

## Left to the builder

- Names of the tables, the function, the settings and the metrics.
- Whether the trigger reads the key list on each call or the function is
  regenerated from it. Locally the two cost the same for rows with lookups
  (110 against 117 microseconds for a room), and reading the list costs 4 to
  5 microseconds on a row without any. Reading the list is preferred, because
  a new key then needs no change to the function.
- Batch size, pause, and the nightly check's share of old entries.
- How the backfill walks a concept, and how the checker is batched so no
  statement runs long.
- Autovacuum settings for the lookup table, so reads of fresh entries stay on
  the index.
- How long the comparison with the index runs, and whether it covers every
  read or a sample.
- The helper for the seven hand-written readers.
- The operator page and the entries in the harness decision map.

## Calls made without the owner (to check)

- An entry per stored version, not only the current value (approach A over
  B). The cost is disk, a third to a half more than the indexes replaced.
- The database writes the entries through triggers. The engine's write path
  does not change.
- All 29 lookups move, the four large work ones included. Leaving those four
  would keep 708 MB of indexes where they are and four partial indexes in
  every plan.
- No lookup on the six liveness concepts, as today.
- The walk index, the Library page index, the account index and `(concept)`
  stay. `(id, createdAt DESC)` stays because it is not a duplicate.
- The refresh-token reuse check gets a lookup. It was outside the request. It
  is unindexed today and the index meant for it serves nothing.
- The backfill is a background job with a hold. No migration reads the big
  table.
- Reads first only compare the table with the index, and answer from the
  table after a period with no miss.
- The indexes are dropped by a guarded step, held on production until the
  owner lifts it.
- Dropping the indexes nothing needs comes first, because it needs none of
  the rest.

## Open questions for the owner

1. **The approach.** The per-version lookup table kept by a database trigger
   (recommended), or one of the others in Approaches.
2. **The five drops in phase 1, now.** Recommended: yes, as the first small
   release, after one more read of their scan counts on production. They
   need nothing else in this design.
3. **How cautious to be on production.** Recommended: hold both switches
   there (reads from the table, and dropping the indexes), lift each by hand
   after its checks, and drop the indexes in a release of its own at least
   seven days after reads moved. The alternative is to let both run by
   themselves as they would on a new installation: sooner, with no pause to
   look.
4. **Declaring a lookup in the DSL.** Recommended: not now. Nothing asks for
   it, and the table makes it cheap to add later.
5. **Merging the old chunks afterwards.** Recommended: decide after phase 4,
   with production's numbers. Locally it is worth about as much again as the
   whole lookup move, and it needs a rehearsal on a copy of production first.

## Appendix: how the local measurements were made

- **Where.** A Docker container on a laptop: PostgreSQL 16.14 and TimescaleDB
  2.27.1, with the image's default planner settings (page cost 1.1) and
  full-page images off. Production runs TimescaleDB 2.29.1 with a page cost
  of 4. Another session's tests ran on the same server at times, so write
  timings carry noise of about a tenth; the best of several runs is reported
  for those.
- **Schema.** The repository's own migrations at `6069fc3f6`, in a scratch
  database, plus the plain `createdAt` index production carries and a fresh
  install does not. Chunks set to seven days, as production's existing chunks
  are.
- **Data.** 500,242 row versions over 13 weeks and the 1970 chunk, 14 chunks
  in all, in 24 concepts: 26,000 runs of five versions with 2 KB payloads
  that do not compress, their steps, observations and model calls, the calls,
  sign-in, campaign, access, email, Library and delivery concepts with their
  lookup fields, and three concepts no lookup serves, one of them with 5,200
  versions for each of ten ids. The second copy, for the chunk table, has 400
  rows of two concepts in each weekly chunk.
- **Statements.** The engine's own, copied from
  `component/memql/executor_filter.go`, `latest_scan_keys.go` and
  `latest_scan_lookup.go`, with the lookup step swapped for the table read.
- **Planning time** is the figure `EXPLAIN` reports, the median of 15 runs on
  one connection. The first plan on a new connection is the median of nine
  new connections. Index sets were changed inside a transaction that was
  rolled back, except the final state, which was made for real.
- **Insert cost** is 3,000 single-row inserts in a loop, best of five. Log
  volume is what `EXPLAIN (ANALYZE, WAL)` reports around a function that does
  the insert, so that trigger work is counted.
- **Sizes** are what Postgres reports for the tables and indexes.
- **Not measured:** anything on production for this design; TimescaleDB
  2.29.1; two engine replicas; the trigger under sustained concurrent
  writes (one two-session case was checked); the backfill on payloads of
  production's size.

The scripts and their outputs are kept with the investigation's notes,
outside the repository.
