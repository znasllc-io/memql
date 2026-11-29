# MemoryNodes lookups: one shared table instead of an index per feature

Design record, 2026-11-29. Status: draft for the owner's review. Nothing here
is built and no schema has changed. The owner chose the same day to read a
design before any code ("Write the design first"). It follows the production
load investigation whose other fixes are on `main` as `6069fc3f6`, and it
leaves plan reuse for single-row reads (`memql_latest_node`) to the work
already under way.

Every number below says whether it is from production or from a local copy.
How the local ones were made is in the appendix.

## In short

- **The problem.** Every read of the main table is planned against 14 chunks
  times 45 indexes, and every write opens the 45. 29 of them are single-field
  lookups, one for each thing a feature needs to find (production).
- **The recommendation.** Move 27 of the 29 into one small table that the
  database itself keeps in step through triggers, and read that table where
  an index is read today. Keep the two whose readers need exact answers. Drop
  five more indexes that nothing needs. 45 indexes become 13.
- **The gain, measured locally** on a copy shaped like production: planning a
  read by id goes from 2.28 ms to 0.95 ms after the move and 0.75 ms after
  the drops, and the first plan on a new connection from 17.7 ms to 7.3 ms.
  Applied to production's 4 to 8 ms, that projects 1.3 to 2.6 ms.
- **The cost.** From the table's creation to the day the indexes go, both are
  kept, and an insert of a row that carries lookups costs up to 60% more. At
  the end it costs about what it costs today, and every other insert a third
  less. On production the table takes about 0.85 GB while 0.95 GB of indexes
  go.
- **The risk.** An index cannot be wrong. A table kept by a trigger can, and a
  missed entry would make a feature answer as if a row did not exist. Section
  3 is what stands against that, and the two lookups where a miss would be
  worst stay indexes.
- **The plan.** Five steps, each checked on its own and each reversible until
  the lookup indexes are dropped, which waits for the owner's word. All of it
  can ship in one engine release: about 8 to 11 working days to build, and
  then about 9 days on production before the main gain, because the indexes
  go only after the table has been checked there.
- **Five questions for the owner** are at the end.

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

This design moves 27 of those 29 lookups into one ordinary table beside the
main one. A feature that needs a lookup then adds rows to a small table, never
an index to the big one. Two lookups stay as indexes, because their readers
need an exact answer and not a list of candidates. The design also removes
five indexes that nothing needs: two have no reader at all, and three are
chosen by readers that another index serves just as well.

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

**Local, on a copy shaped like production: 14 weekly chunks and the same 45
indexes.** Median planning time on a warm connection:

| Indexes on the table | One row by id | A page of a concept | A lookup read |
|---|---|---|---|
| 45, as today | 2.28 ms | 1.93 ms | 3.43 ms |
| 18, the 27 lookups moved | 0.95 ms | 0.82 ms | 0.89 ms |
| 13, and five that nothing needs dropped | 0.75 ms | 0.68 ms | 0.77 ms |

On this copy the 27 lookup indexes that move account for more than half of
the planning of a read that has nothing to do with any of them. They are
partial indexes (each covers only some concepts), and Postgres has to prove
for each one, on each chunk, that the query cannot use it.

**Local, a second copy with small tables, to see how planning grows with the
number of chunks.** One row by id, median planning time:

| Chunks | 45 indexes | 18 indexes |
|---|---|---|
| 5 | 0.99 ms | 0.38 ms |
| 14, as today | 2.40 ms | 0.98 ms |
| 27, a year from now at four-week chunks | 8.28 ms | 1.92 ms |
| 53 | 17.63 ms | 6.74 ms |

Two more local figures explain the rest of the cost. Planning one read takes
694 locks on tables and indexes today and 289 with the lookups moved. Postgres
keeps 16 locks per session on a fast path and takes the rest through a shared
structure; on production, sessions spent 11.5% of their active time waiting on
that structure. And the first plan on a new connection, which has to load every
index's description, takes 17.7 ms with 45 indexes and 7.3 ms with 18.

## Goals, non-goals, anti-goals

**Goals**

1. Cut what every read of the table pays to be planned, by taking 27 lookup
   indexes and the indexes nothing needs off the table.
2. Make adding a lookup a matter of rows in a table. A feature should not
   again build an index on the big table to find its rows.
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
  wrong: a call key not recognized, an open room not counted, an unsubscribe
  not found. Most of this design is about making that impossible, and
  detectable if it happens anyway.
- A lookup that returns a row whose latest version no longer carries the
  value, or a row the caller may not see.
- A reader that treats the table as exact, or that treats "no row found" as
  permission. Such a reader keeps an index.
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
  read at their latest version and the filter rejects them there. So the
  index only proposes candidates, and the latest row decides.
- **Only three paths in the engine use a payload index:** the lookup, the
  newest-first walk for an owner's runs, and the Library page scan. The
  ordinary filter writes a field as `payload #>> '{field}'`, and Postgres does
  not match that to an index on `(payload->>'field')`. Confirmed locally: the
  same condition uses the index in the first spelling and scans the concept in
  the second.
- **Two lookups have readers that need more than candidates.**
  - *The work journal.* Seven hand-written statements in four files read the
    journal by `payload->>'runId'` and are served by the journal lookup index:
    `integrations/worktrace/reader.go` (two), `integrations/work/versions.go`,
    `integrations/library/training_availability.go` and
    `integrations/work/operational_retention.go` (three). They read versions,
    not candidates. One reads every version of a run's steps, and the three
    in retention decide which runs may be deleted and guard the delete.
  - *The sign-in session.* The check that blocks a revoked session
    (`NewSessionRevocationHTTPMiddleware`, `component/grpc`) looks the session
    up by its token hash and blocks the request only when it finds the row and
    the row is revoked. If no row is found, or the lookup fails, the request
    goes through.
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
  `memory_liveness` and never becomes a version. No lookup serves these
  concepts, and the engine refuses to use one for them (`latestScanKeys`).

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
database itself. Recommended.** The table holds what the lookup indexes hold
today, in one place. A trigger on the main table writes and removes entries
as versions are written and removed. Reads use the table where they use an
index today, and everything after that step is unchanged. It keeps today's
rule (find candidates by value, let the latest row decide), so the proof that
reads return the same rows carries over. It costs about 8 to 10 microseconds
per entry on the write path, though once the indexes are gone an insert costs
no more than today, and about 1.7 times the disk of the indexes it replaces.
What it gives up is that Postgres keeps an index right by itself, and a table
kept by a trigger is right only as long as the trigger runs and is
correct. Section 3 is about that.

**B. One lookup table holding only each row's current value.** Smaller, and a
range would hold only rows that carry the value now. Rejected for four
reasons. Knowing which version is the latest means every writer of a row
updates the same entry, so writers of one row wait on each other and can
deadlock, which they do not today. Deleting a row's latest version means
reading the main table again inside the delete. A read as of a past time
could not use it. And a row would be found through one entry only, where in A
any one of its versions is enough.

**C. Keep the indexes and merge the old chunks.** Planning depends on chunks
times indexes, so this attacks the other factor. Locally, going from 14 chunks
to 5 with all 45 indexes cut planning from 2.40 ms to 0.99 ms: about as much
as moving the lookups (0.98 ms). Doing both gives 0.38 ms. Its strength is
that nothing can go wrong with a read: the indexes stay exact. Not chosen as
the answer because it rewrites 17 GB of production data under locks that have
to be measured on TimescaleDB 2.29.1 first, it does nothing for the cost of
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
(GIN), which cannot return ids in order and is slower to write; and the
function that computes the terms would have the list of lookups written into
it, so adding a lookup would mean rebuilding the index on every chunk, which
is the rollout hazard this design is meant to end.

**G. Only drop what nothing needs.** Part of the recommendation, not an
alternative to it: five indexes can go without any new machinery (45 to 40),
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
  state    text  NOT NULL DEFAULT 'filling', -- filling | ready | retired
  index_state text NOT NULL DEFAULT 'present' -- present | retiring | gone (section 6)
);

-- one row per stored version that carries a value for a key
CREATE TABLE memory_lookup (
  key        smallint    NOT NULL,
  value      text        NOT NULL,  -- payload->>field of that version
  id         text        NOT NULL,  -- the row's id
  created_at timestamptz NOT NULL,  -- that version's createdAt
  PRIMARY KEY (key, value, id, created_at)
);
CREATE INDEX memory_lookup_version ON memory_lookup (id, created_at);
```

- **The primary key is what reads use.** For one key and one value the ids
  are one range, in order, each id's versions together. That is what today's
  index gives a reader, so the read keeps its shape.
- **The second index is what deletes use.** With it the entries of one version
  are removed by `(id, created_at)` alone, without reading the deleted row's
  payload or the key list. Locally that makes a delete cost what it costs
  today (section 8), adds 14% to the table's size, and changes nothing
  measurable on inserts.
- **A key is one field of one concept.** An index that serves two concepts
  today (a guest link's digest on a room and on a scheduled call) becomes two
  keys. The 27 indexes that move become 32 keys. A small number stands for
  the concept and field, which keeps an entry short.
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

**The rule.** A lookup moves only if every one of its readers treats what it
finds as candidates and lets the latest row decide. The engine's own lookup
read does that. A reader that needs every version, or that takes "nothing
found" as a yes, keeps an index, because an index cannot be incomplete.

**Move to the table: 27 lookup indexes** (production: 497 MB). Library folder
and run; the email provider id; a run's owner, goal, signature and revision;
the recipient and consent digests; the three access-code lookups; the 14
calls lookups; failed deliveries.

**Stay on the table: 13 indexes.**

| Index | Production size, scans | Why it stays |
|---|---|---|
| Primary key `(id, createdAt)` | 479 MB, 76 million | Uniqueness of a version, and what every insert checks |
| `(id, createdAt DESC)` | 478 MB, 9.65 billion | Not a duplicate of the primary key. Locally, reading the latest version of six ids with 5,200 versions each took 5.2 ms with it and 20.8 ms without |
| `(concept, id, createdAt DESC)`, the latest-row index | 564 MB, 2.1 billion | Every concept read |
| `(concept, createdAt, id)` | 684 MB, 516 million | Retention walks and reads since a point in time |
| `(concept)` | 41 MB, 613 million | In principle covered by the two above, but the planner chooses it 613 million times. Removing it needs plan checks on production. Left for later |
| The work journal lookup | 224 MB, 17.3 million | Seven hand-written statements read versions through it, among them the guards of retention's deletes. They need it exact |
| The sign-in session lookup | 13 MB, 103,576 | The revocation check lets a request through when it finds no row. A missed row there is a revoked session that still works |
| A run owner's newest-first walk | 215 MB, 6.9 million | An ordered feed, not a lookup. Its read must be exact page by page (`latestScanWalk`) |
| Library owner page | 5.5 MB, 34,848 | The Files page's own order |
| Retention by goal | 17 MB, 747,057 | The nightly work retention |
| Account | 13 MB, 56,458 | Account inventory and export. It will grow as rows are assigned |
| Document version history | 112 kB, 2,086 | One reader, in Library removal |
| Sign-in activity by retired token hash | 5 MB, 0 | No reader can use it: its one reader, the refresh-token reuse check, goes through the ordinary filter. So that check is unindexed today. Left alone here, because the fix is to give the check an index it can use, and by the rule above that has to be an index. A separate small change |

**Drop: 5 indexes** (production: 450 MB).

| Index | Production size, scans | Evidence |
|---|---|---|
| The JSON-search (GIN) index on `metadata` | 134 MB, 0 | No code filters on that column |
| The JSON-search (GIN) index on `provenance` | 58 MB, 119 | The engine compares one leaf (`provenance->>'kind' = ...`), which this kind of index cannot answer. No reader |
| Work recovery | 101 MB, 148,154, and 0 on a mid-October chunk | Built for the recovery reader, which now reads `work_run_heads`. The nightly work retention's parent check still picks it on chunks where it is nearly empty and uses the latest-row index on the others (seen locally), so that check does not need it |
| Sign-in activity by time | 1.1 MB, 95,606 | The prune asks for one concept before a time, which `(concept, createdAt, id)` answers. Locally a read of that shape already used that index on 12 of 13 chunks, and on all of them once this one was gone. Dropping it needs one more change, below |
| Plain `createdAt` | 156 MB, 18.0 billion | Not built by any migration: TimescaleDB made it when the table was first converted. No read is by time alone. The scans are the step that fetches one version by id and time: at production's page cost that step picks this index locally, with the id as a filter. Without it the step uses `(id, createdAt DESC)` with both columns, in the same time (0.117 against 0.120 ms locally). It is production's most-scanned index, so it goes last, alone, after production's plan for that step is read |

That is 45 today, 18 after the move, 13 after the drops.

**Why a new installation has no plain time index, and how to keep it so.**
When it converts the table, TimescaleDB adds a plain index on the time column
unless the table already has a one-column index on it. Today that one-column
index is the sign-in activity index by time, which is why a new installation
comes up with 44 indexes and production, converted before that index existed,
has 45. Checked locally: a table with such an index gets no default index, and
a table without one does. So dropping the sign-in activity index alone would
give every new installation, and every test database, the plain time index
this design removes. The conversion step is therefore told not to create
default indexes, in the same change.

### 3. How it is kept correct

**The database writes the entries, not the engine.** Three row triggers on
`"MemoryNodes"` keep the table: after an insert, after an update of
`payload`, `concept`, `id` or `createdAt`, and after a delete. A statement
trigger empties the lookup table when the main one is truncated. One SQL
function says what a version's entry for a key is, and the insert trigger,
the backfill and the checker all call it, so they cannot disagree.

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

**An entry is a fact about one version and nothing else.** The insert trigger
reads only the row it fired for and the small key list. It reads no other
version, compares no timestamps and takes no lock except on the rows it
writes. Four things follow.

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
- *A row is found through any one of its versions.* A row whose value does
  not change has one entry per version, and one is enough to find it. A row
  is missed only if every one of its versions lost its entry.

**Versions deleted by retention and purges.** The delete trigger removes the
version's entries by `(id, created_at)` through the second index. It reads no
payload and no key list, so it cannot leave an entry behind whatever the keys
were when the version was written. Checked locally: after the retention rule
for call rooms removed superseded versions, one media server's open-room
range went from 3,334 entries to 1, and the table matched the versions
exactly; after the rows were purged nothing was left.

**Rows rewritten in place.** The update trigger compares what the old and the
new payload give for each key, and writes only what changed. A change to
`schema` alone, which the schema compactor makes all day, does not fire it.
Checked locally for a rewrite that touches a key and one that does not.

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
added has ended. The account assignment job already holds its cursor back to
the oldest open transaction for the same reason
(`component/memql/account_assignment.go`). The alternative is to add the key
while briefly holding the lock that creating a trigger takes.

**Finding a hole if one opens anyway.** There are three ways the triggers can
fail to run, and they are found differently.

- *A trigger is disabled or dropped.* That changes the catalog. The engine
  checks at start and on a schedule that the four triggers exist and are
  enabled on the table and on every chunk, as `refresh_work_run_heads` checks
  its own on the table. If not, the keys go out of use (section 5).
- *A session switches triggers off for itself.* A privileged session can do
  that (`session_replication_role`), and it leaves no trace in the catalog.
  One development script that imports knowledge rows does it; no lookup
  concept is involved. Checked locally: such a write gets no entry. Marking
  the triggers to fire regardless does not close this: a chunk created
  afterwards got its copy of the trigger in the ordinary mode. Only the
  checker finds what such a session wrote.
- *A fault in the trigger function or the backfill.* Found by the checker,
  and before that by the tests, which can be exhaustive because an entry
  depends on one row only.

**The checker** compares, key by key, what the versions say the table should
hold with what it holds, in both directions. A full pass runs before a key is
first marked `ready`, and a nightly pass covers everything written in the
last two days and a rotating share of the rest. An extra entry is harmless
(the latest row decides) and is removed. A missing entry is repaired at once,
counted on a metric and logged; what happens to the key then is in section 5.
Locally the checker compared 2.16 million entries both ways in 26 seconds,
and found exactly the 181,993 entries I had left out on purpose and the
120,000 I had planted.

**Backups and restores.** Production's backups are physical, so both tables
come back together. The logical export and restore insert rows, and the
trigger writes their entries. The restore runbook gains one line: run the
checker.

### 4. How reads change

Only the first step changes. `latestLookupKeys` reads ids from the table
where it reads them from an index:

```sql
-- today
SELECT DISTINCT id FROM "MemoryNodes" WHERE concept = ? AND (payload->>'emailDigest') = ?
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
- **The list keeps two kinds of entry.** The journal and session lookups stay
  backed by their indexes and read as today. The other 27 are backed by the
  table. `payloadLookups` says which is which.
- **The walk and the Library page scan do not change,** and the walk does not
  depend on a key's state. It is chosen from the declaration of the owner
  lookup (`latestScanWalk` asks `lookupDrivers`), so the owner's feed keeps
  walking while the owner key is still filling.
- **The planner gets real numbers.** Today Postgres ignores a partial index's
  statistics when it estimates a payload equality, which is why the engine
  has rules about which index may drive a read. The table has ordinary
  statistics on key and value.
- **No hand-written SQL reads the table.** The seven statements that read the
  journal keep their index. A build check forbids hand-written SQL that
  filters the main table on a field whose lookup has moved, and forbids any
  reader of the table other than `latestLookupKeys`, the backfill and the
  checker.

What a lookup read costs, locally, with all 45 indexes still in place
(planning, then running, then pages touched):

| Read | Through its index | Through the table |
|---|---|---|
| One recipient by email digest | 4.07 ms, 0.145 ms, 73 | 2.56 ms, 0.103 ms, 58 |
| One call key by digest | 3.66 ms, 0.183 ms, 54 | 2.24 ms, 0.082 ms, 52 |
| The seats of one room | 3.79 ms, 0.172 ms, 80 | 2.38 ms, 0.121 ms, 57 |
| The runs of one goal | 3.49 ms, 0.145 ms, 109 | 2.39 ms, 0.103 ms, 77 |
| Failed deliveries (195) | 4.96 ms, 4.63 ms, 4,967 | 2.68 ms, 4.71 ms, 5,730 |

A lookup through the table is one descent of one index where today it is one
per chunk. With the 27 lookup indexes gone, the four point reads plan in
about 1 ms and run in 0.08 to 0.11 ms.

One more local result, on a range far larger than production has: 27,159
rooms open on one media server. Through the index the read took 15.5 seconds
and 6.3 million pages; through the table 0.46 seconds and 196,000. I would
not carry that ratio to production. It shows that the table degrades gently
on a large range.

### 5. Knowing a key can be used

Each key has a state in `memory_lookup_keys`.

- `filling`: entries are being written by the trigger and the backfill. Reads
  do not use the table for it.
- `ready`: the backfill finished and a full check found nothing missing.
  Reads may use it.
- `retired`: the trigger writes nothing and the entries are removed.

Every node reads the states at start and every few seconds after. A key is
retired only by a named retirement in code, never because a node's list lacks
it, so an older engine cannot retire a newer engine's key.

**What a node does for a key that is not `ready`** depends on whether the
key's index still exists, which the key's row records (`index_state`,
section 6). While the index is there, the node reads through the index, as
today, at no cost. Once the index is marked as going or gone, the node never
sends the index form of that lookup again. Without its index that statement
would read the payload of every version of the concept. The node enumerates
the concept the ordinary way, which is correct, slow for a small concept, and
a timeout for the three run lookups.

**What sends a key back to `filling`.**

- While its index exists: anything. A missing entry found by the checker, or
  triggers found disabled. Reads fall back to the index, so being careful
  costs nothing.
- After its index is gone, a missing entry does not take the key out of use
  by itself. The entry is repaired at once, the miss is counted and raises an
  alert, and a full pass of that key starts immediately; the key stays in
  use meanwhile. Taking it out of use would turn one repaired entry into
  slow or failing reads for a whole feature, and the readers that could not
  tolerate a miss were kept on indexes for that reason.
- After its index is gone, keys go out of use only when the table is not
  being kept: the triggers are missing or disabled, or a full pass finds more
  than a handful of entries missing. That is an emergency, and it pages the
  operator.

This last rule is a trade between a possibly missed row for a short time and
a slow or failing feature. It is put to the owner below.

The engine's own list (`payloadLookups`) remains what the planner reads. The
table's list is what the trigger reads. One declaration in Go produces both,
and a test holds them equal, as today's test holds the list to the indexes.

### 6. The migration

**The migration itself is small.** It creates two tables, one function and
four triggers, and inserts 32 key rows. Creating a trigger needs a brief lock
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

- Locally it filled 596,050 entries in 6.8 seconds, the journal included. The
  slow part is reading payloads stored out of line: 130,000 run versions with
  2 KB payloads gave 282,100 entries in 4.4 seconds.
- On production the 24 small lookups are seconds of work. The three large
  ones are all on runs, and mean reading about 1.5 million run versions once.
  An index build over the run payloads took 3 minutes 40 seconds there.
  Spread over batches with pauses that is tens of minutes. The builder
  measures it on data of production's size before the release, and the first
  production run is started in a quiet hour.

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
are, retires an index in this order.

1. It checks that every key the index serves is `ready` and that reads answer
   from the table, that the last nightly check found nothing missing, and
   that the operator has not held the step.
2. It marks those keys' index as `retiring`. From the moment a node has seen
   that mark it sends no index form of that lookup: not to compare, and not
   as a fallback.
3. It waits until every node that has not stopped has confirmed, within 30
   seconds, that it has loaded the mark. This is the reader handshake that
   liveness and account stamping use, carrying the mark a node has seen. An
   older engine does not confirm, so the step waits for it to be gone.
4. It drops the index, waiting at most five seconds for its lock, and marks
   it `gone`.

Dropping the 27 took 30 ms locally. Production holds this step. The owner
lifts the hold at least seven days after reads moved to the table on that
installation, after reading that the indexes' scan counts have stopped
moving.

A new installation still runs the old index migrations, because a migration
on `main` is never edited. They build 29 indexes on an empty table, and the
guarded step drops 27 of them as soon as its conditions hold.

**A rolling deploy stays correct at every step.**

| Running together | Why it is right |
|---|---|
| A version before the table and the one that adds it | Old pods write rows and the database writes the entries. Rows written before the triggers existed are filled by the backfill. Nobody reads the table yet |
| The version that adds the table and the one that reads it | One reads through the indexes and the other through the table. Both exist and hold the same versions |
| A version that reads the table and an older one, when an index is to be dropped | The index is not dropped while the older one runs: it never confirms the mark |
| Two versions that both read the table, while an index is dropped | Both saw the mark first, so neither sends the index form again |

**Rolling back.**

- Before reads switch: roll the engine back. The triggers keep running and
  nothing reads their work.
- After reads switch: set the hold, or roll the engine back. The indexes are
  still there and complete.
- After the indexes are dropped: an engine older than the one that reads the
  table would still answer correctly, but by reading whole concepts, which on
  the run lookups means timeouts. So the restore baseline in Cluster >
  Updates has to be at or after the release that reads the table before any
  index is dropped. The way back for the indexes is to rebuild them with the
  existing ensure functions: seconds for the small ones, minutes each for the
  three large ones, with the write pauses seen before. Rebuilding all 29 on
  the local copy took 9 seconds.
- At any time while an index exists, if the table is in doubt: put its keys
  back to `filling`. Reads use the index while the checker repairs.

### 7. Outside this repository

- **Bundle authors see no change.** No `.memql` file changes. A query keeps
  its filter and returns the same rows. Which fields have a lookup is still
  decided in the engine.
- **A bundle cannot declare a lookup today and still cannot.** What changes
  is that it becomes possible later: a declaration would add a row to a
  table, where today it would mean an engine migration and an index build on
  every installation. It stays a non-goal here.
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
| Indexes on each chunk | 45 | 18 | 13 |
| Plan one row by id, warm, local | 2.28 ms | 0.95 ms | 0.75 ms |
| The same on production | 4 to 8 ms measured | 1.7 to 3.3 ms projected | 1.3 to 2.6 ms projected |
| First plan on a new connection, local | 17.7 ms | 7.3 ms | not measured |
| The same on production | 25 to 57 ms measured | 10 to 23 ms projected | |
| Plan a lookup read, local | 3.43 ms | 0.89 ms | 0.77 ms |
| Locks to plan one read, local | 694 | 289 | not measured |

**Inserts.** Microseconds per single-row insert, local, best of five runs of
3,000. The five states were measured one after another on a fresh copy,
today's state first and last, because timings on the shared test server drift
through the day:

| Row written | Today | Phase 1 alone | Indexes and table both kept | End state |
|---|---|---|---|---|
| A concept with no lookup | 61 to 63 | 56 | 60 | 41 |
| A call seat, 3 keys | 83 to 100 | 66 | 101 | 69 |
| A work run, 4 keys, 2 KB payload | 92 to 100 | 76 | 109 | 83 |
| A call room, 6 keys | 83 to 89 | 75 | 133 | 89 |

Writing an entry through a trigger costs about 8 to 10 microseconds, where
adding it to an index costs about 2. So while indexes and table are both
kept, an insert of a row with lookups costs more: up to 60% for a room with
its six keys. At the end it costs about what it costs today, because 32 fewer
indexes are opened and tested, two of them indexes that every insert of every
row has to write. An insert of a row with no lookup costs a third less. At
production's 17 inserts a second these are small sums either way. The same
second holds 345 commits, most of them reads that each save milliseconds of
planning.

**Deletes and in-place rewrites.** Microseconds per row, local, on run
versions with 2 KB payloads:

| | No lookup trigger | With it |
|---|---|---|
| Delete a superseded version | 19.5 | 20.2 |
| Rewrite a payload in place, no key touched | 57.9 | 83.8 |

A first version of the delete trigger, which worked out the entries from the
deleted row's payload, cost 171 microseconds per row. The second index is
what brings it to 20.

**The write-ahead log** (what Postgres writes to disk for every change), per
row, local, in the end state against today, with full-page images off: a
third less for a row with no lookup (1.6 to 1.1 KB), about the same for a run
version (5.5 KB), and 44% more for a room version with its six keys (3.1 to
4.5 KB).

**Disk.** The table is larger than the indexes it replaces, because Postgres
stores a table's rows and its indexes separately: about 1.7 times, locally
(rows and primary key 1.5 times, the second index another 14%). On production
that is about 0.85 GB against the 497 MB of indexes that move. The five
dropped indexes free 450 MB. While both exist the installation carries about
0.85 GB more. At the end it carries about what it carries today.

**What does not change.** How long a read takes to run once planned, apart
from the lookup step. And the chunk factor: at 27 chunks a by-id read plans
in 1.92 ms locally with 18 indexes, against 8.28 ms with 45, but it still
grows.

**Beside plan reuse.** A single-row read that goes through `memql_latest_node`
stops paying for planning on a warm connection whatever the index count. It
still gains on a new connection and on every write. Every other read (a page
of a concept, a lookup, a walk, a count) is planned each time and gains as
shown.

### 9. Risks

1. **A missed entry makes a read wrong.** This is the price of the approach.
   What stands against it: the trigger cannot be skipped by code and commits
   with the row; the backfill and trigger together leave no gap; a row is
   found through any one of its versions; a key is used only after a full
   check, and first only compared with its index; the nightly check and the
   trigger check find a hole; and the two lookups whose readers cannot
   tolerate a miss stay indexes. What a miss would mean for the 27 that move
   is a feature answering as if a row did not exist: a call key not
   recognized, an open room not counted against a server's capacity, a
   delivery report with no send to attach to.
2. **Triggers switched off.** A disabled or dropped trigger is found at start
   and on a schedule. A session that switches them off for itself is not, and
   what it wrote is found by the checker within a day. The restore runbook
   runs the checker, and nothing in the product switches triggers off for a
   lookup concept.
3. **Once its index is gone, a key taken out of use is slow.** For the small
   concepts that is a slower read. For the three run lookups it is a timeout.
   Section 5 limits when that happens, and the owner decides the rule.
4. **Writes cost more while indexes and table are both kept.** Up to 60% for
   rows with lookups, measured above. That lasts from the install to the day
   the indexes are dropped.
5. **A fault in the trigger function fails writes.** It runs on every insert.
   It is small, reads one tiny table, and its tests cover every key and every
   kind of change. A value too long for an index entry already fails the
   write today, and still will.
6. **Production plans differently from the local copy.** The local server
   runs TimescaleDB 2.27.1 with a page cost of 1.1; production runs 2.29.1
   with 4. With the page cost set to 4 for a session, the table-based reads
   kept their plan locally: one range of the table's index, an index
   condition per id, no scan. The plan tests set production's values, and
   each switch waits for a read of production.
7. **Rolling back after the indexes are gone.** Guarded by the mark and the
   handshake, the hold, the seven days on production, the baseline rule and
   the owner's word.
8. **The backfill competes with a saturated database.** Small batches,
   pauses, a hold, a quiet hour, and a measurement on production-size data
   first.
9. **The five drops remove something a person uses by hand.** The provenance
   index has 119 scans from somewhere. Each drop is preceded by a second read
   of the scan counts, and each index can be rebuilt.

## Tests and acceptance

- The key list in Go equals the rows of `memory_lookup_keys`, both ways, and
  no key names a liveness concept. The journal and session lookups are marked
  as index-backed and have no key. Until the indexes are dropped the existing
  test still holds the list to them; afterwards it holds that only those two
  remain.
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
  table with several chunks, ends up with its entry: creating the triggers
  waits for it, and the backfill sees it.
- A row inserted by plain SQL, as an older engine or a maintenance job would,
  gets its entries.
- A key added while a write is in flight misses nothing: the write's entry is
  there once the key is `ready`.
- A read as of a past time returns what it returns today.
- The backfill resumes from its cursor on another replica. The checker
  catches a removed entry and a planted one. A trigger disabled on one chunk
  only is found.
- A node that has seen a key's index marked `retiring` sends no index form of
  that lookup, for comparison or as a fallback, and the index is not dropped
  while a node has not confirmed.
- The owner's feed still walks while the owner key is `filling`.
- A new installation has no plain time index once the sign-in activity index
  by time is gone.
- The work retention's parent check and the sign-in prune run as fast without
  the indexes they lose.
- The differential conformance lane is unchanged.

## Phases

Each phase lands and is checked on its own. A production read needs the
owner's word in that session. The effort figures are my estimates for
building and testing, in working days. They are estimates, not measurements,
and the least certain is phase 3, whose plan tests have to pass at
production's settings on TimescaleDB 2.29.1.

1. **Drop four indexes nothing needs.** The two JSON-search indexes, work
   recovery, and sign-in activity by time. The conversion step stops creating
   TimescaleDB's default index in the same change. One small migration, no
   new machinery; each drop waits at most five seconds for its lock, as the
   latest-row index's does. Before: read their scan counts again; run the
   sign-in prune and the work retention's parent check without their index,
   with the real statements. After: 41 indexes on each chunk. Locally this
   phase alone makes an insert 10 to 20% cheaper and cuts planning by about a
   twentieth, which is at the edge of what the measurement can show. It frees
   294 MB on production. Effort: half a day.
2. **The table, its triggers, the key list, the backfill and the checker.
   Nothing reads it.** After: the checker finds nothing missing for every
   key; the backfill's duration and its load on production; insert and delete
   duration and log volume against the figures above; the table's size.
   Effort: 3 to 4 days.
3. **Reads compared with the index, then answered from the table.** The 24
   small lookups first, then the three large run lookups. After the
   comparing step: no miss counted. After the switch: the per-query durations
   of the lookup reads (`memql_query_duration_seconds` for, say,
   `callsKeyByDigest`, `callsOpenRoomsOnServer`,
   `recipientInAudienceByDigest`), and the moved indexes' scan counts stop
   moving. Effort: 2 to 3 days.
4. **Drop the 27 lookup indexes,** the 24 small ones, then the three large
   ones, when the guarded step's conditions hold and the owner lifts the
   hold. After: 14 indexes on each chunk; planning time on production; the
   node's CPU and the share of time sessions wait for locks, against 64 to
   82% and 11.5%. Effort: 1 to 2 days for the guarded step.
5. **Drop the plain time index,** alone, by the same guarded step behind a
   hold of its own, after reading production's plan for the step that fetches
   one version by id and time. After: 13 indexes. Effort: half a day.

Before the release, one more day: a rehearsal on a copy of production's size,
for the backfill's duration, the cost of deletes whose payloads are not in
memory, and the plans on TimescaleDB 2.29.1.

Phases 1 and 5 need nothing from phases 2 to 4.

## Releases: what ships when

The owner decided on 2026-11-29 that the next engine release waits for this
work to be built. So the questions are what that one release can carry, and
how long production waits for each gain.

**All five phases can ship in one engine release.** Nothing here needs a
second release, because every step that has to wait for production is behind
a setting of the installation, not behind new code.

| | In the release | On production |
|---|---|---|
| Phase 1 | The migration | At install |
| Phase 2 | Tables, triggers, backfill, checker | Triggers at install. The backfill and the first full check within the hour |
| Phase 3 | The read path, held | The owner lifts the first hold when the checker is clean. Reads are compared for a day or two, then answer from the table |
| Phase 4 | The guarded step, held | The owner lifts the second hold at least seven days after reads moved, with the restore baseline already on this release |
| Phase 5 | The same step, with its own hold | After production's plan is read, any time after phase 1 |

**What has to wait, whatever the release holds:** dropping the 27 lookup
indexes, until the table has been checked against them on production and has
answered reads there for a while; and dropping the plain time index, until
production's plan has been read.

**How long.** Building and testing the five phases, with the rehearsal: 8 to
11 working days. Then, counted from the install:

| Day | What production gets |
|---|---|
| 0 | Phase 1: cheaper inserts and 294 MB back. The table starts filling. From here until the indexes go, inserts of rows with lookups cost more |
| 1 to 2 | Lookups answer from the table. A lookup read plans about 40% faster (3.43 to 2.06 ms locally). Nothing else changes yet |
| 9 to 10 | The 27 indexes go. This is the main gain: with phase 1's drops already made, the planning of every read falls to a little over a third (2.28 to 0.82 ms locally) |
| After a plan read | The plain time index goes (0.75 ms locally) |

So the lookup move's own gain reaches production about 9 days after the
install, not at the install. The seven days are a choice and not a need of
the mechanism, whose own conditions can be met within a day of the reads
moving. Fewer days bring the gain sooner and leave less time to notice a
lookup that misses.

**The smallest release that is safe on its own is phase 1.** Half a day of
work. It makes inserts cheaper and does almost nothing for planning, so it
does not relieve production's CPU by itself.

**If the wait is too long, the place to cut is after phase 2.** A release
with phases 1 and 2 is four to five days of work and changes no read. It
would reach production five or six working days sooner than the full one,
along with whatever else is waiting for that release. It brings the lookup
move's own gain only a day or two sooner, because the seven days still start
when reads move, and it costs a second release.

## Left to the builder

- Names of the tables, the function, the settings and the metrics.
- Whether the insert trigger reads the key list on each call or the function
  is regenerated from it. Locally the two cost the same for rows with lookups
  (110 against 117 microseconds for a room), and reading the list costs 4 to
  5 microseconds on a row without any. Reading the list is preferred, because
  a new key then needs no change to the function.
- Whether an in-place rewrite compares old and new entries, as measured here,
  or removes the version's entries and writes them again.
- How a new key waits out the transactions open when it was added.
- Batch size, pause, and the nightly check's share of old entries.
- How the backfill walks a concept, and how the checker is batched so no
  statement runs long.
- How many missing entries in a full pass count as "the table is not being
  kept".
- Autovacuum settings for the lookup table, so reads of fresh entries stay on
  the index.
- How long the comparison with the index runs, and whether it covers every
  read or a sample.
- The operator page and the entries in the harness decision map.

## Calls made without the owner (to check)

- An entry per stored version, not only the current value (approach A over
  B). The cost is disk, about 1.7 times the indexes replaced.
- The database writes the entries through triggers. The engine's write path
  does not change.
- 27 of the 29 lookups move. The journal and sign-in session lookups stay
  indexes, because their readers need exact answers. That keeps two partial
  indexes in every plan: about 0.1 ms of the 2.28 locally, going by the
  average cost of one.
- The three large run lookups move with the rest. Leaving them would keep 484
  MB of indexes where they are and three partial indexes in every plan.
- The table has a second index so that deletes read no payload.
- No lookup on the six liveness concepts, as today.
- The walk index, the Library page index, the account index and `(concept)`
  stay. `(id, createdAt DESC)` stays because it is not a duplicate.
- The index on the retired token hash is left alone, and the unindexed reuse
  check behind it is reported, not fixed here.
- The backfill is a background job with a hold. No migration reads the big
  table.
- Reads first only compare the table with the index, and answer from the
  table after a period with no miss.
- The indexes are dropped by a guarded step that marks first, waits for every
  node, then drops; held on production until the owner lifts it.
- Dropping the indexes nothing needs comes first, because it needs none of
  the rest.
- Everything can ship in one release. The steps that need evidence from
  production are behind settings of the installation, not behind a later
  release. The plain time index goes by the same guarded step.
- No declaration of lookups in the DSL. It stays a non-goal.

## Open questions for the owner

1. **The approach.** A lookup table kept by a database trigger for 27 of the
   29 lookups (recommended), or keep every lookup as an index and attack the
   chunk count instead (approach C). The first ends index builds on the big
   table and cuts the cost of every plan and write. The second can never
   answer a lookup wrongly. The trade is in section 9, risk 1.
2. **The four drops in phase 1, now.** Recommended: yes, as the first small
   release, after one more read of their scan counts on production. They
   need nothing else in this design.
3. **How cautious to be on production.** Recommended: hold both switches
   there (reads from the table, and dropping the indexes), lift each by hand
   after its checks, and drop the lookup indexes seven days after reads
   moved. It all ships in the one release. The alternative is fewer days, and
   the mechanism itself needs about one: the main gain arrives sooner, with
   less time to notice a lookup that misses.
4. **A missing entry found after an index is gone.** Recommended: repair it,
   raise an alert, re-check the whole key at once, and keep the key in use.
   The alternative is to take the key out of use until the re-check is clean:
   no chance of a second missed row meanwhile, and that feature's lookups are
   slow or time out for as long as the re-check takes.
5. **Merging the old chunks afterwards.** Recommended: decide after phase 4,
   with production's numbers. Locally it is worth about as much again as the
   whole lookup move, and it needs a rehearsal on a copy of production first.

## Appendix: how the local measurements were made

- **Where.** A Docker container on a laptop: PostgreSQL 16.14 and TimescaleDB
  2.27.1, with the image's default planner settings (page cost 1.1) and
  full-page images off. Production runs TimescaleDB 2.29.1 with a page cost
  of 4. Another session's tests ran on the same server at times, and timings
  drifted by up to a third over the session. Each table was therefore taken
  in one run; the best of several runs is reported for writes, and the median
  of 15 for planning.
- **Schema.** The repository's own migrations at `6069fc3f6`, in a scratch
  database, plus the plain `createdAt` index production carries and a fresh
  install does not. Chunks set to seven days, as production's existing chunks
  are.
- **Data.** 500,242 row versions over 13 weeks and the 1970 chunk, 14 chunks
  in all, in 24 concepts: 26,000 runs of five versions with 2 KB payloads
  that do not compress, their steps, observations and model calls, the calls,
  sign-in, campaign, access, email, Library and delivery concepts with their
  lookup fields, and three concepts no lookup serves, one of them with 5,200
  versions for each of ten ids. The write tests added to it, and it held 1.12
  million versions when the planning and read tables above were taken, in one
  run at the end. The second copy, for the chunk table, has 400 rows of two
  concepts in each weekly chunk.
- **Statements.** The engine's own, copied from
  `component/memql/executor_filter.go`, `latest_scan_keys.go` and
  `latest_scan_lookup.go`, with the lookup step swapped for the table read.
- **Planning time** is the figure `EXPLAIN` reports, the median of 15 runs on
  one connection. The first plan on a new connection is the median of nine
  new connections. Index sets were changed inside a transaction that was
  rolled back, except the end state, which was made for real.
- **Insert cost** is 3,000 single-row inserts in a loop, best of five. The
  insert table is one series on a fresh copy, taken within about ten minutes:
  today's state, phase 1 alone, both kept, the end state, and today's state
  again. Log volume is what `EXPLAIN (ANALYZE, WAL)` reports around a
  function that does the insert, so that trigger work is counted.
- **Delete and rewrite cost** is one statement over 8,000 or 10,000 run
  versions of one week, with the trigger and without it, on different weeks.
- **Sizes** are what Postgres reports for the tables and indexes. The ratio
  of 1.7 compares a table and indexes that were both filled by ordinary
  inserts.
- **Not measured:** anything on production for this design; TimescaleDB
  2.29.1; two engine replicas; the trigger under sustained concurrent
  writes (one two-session case was checked); deletes of versions whose
  payloads are not in memory; the backfill on payloads of production's size.

The scripts and their outputs are kept with the investigation's notes,
outside the repository.
