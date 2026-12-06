# Calls capacity: the reservation ledger, paid reservations and the speech worker credential

- **Status:** approved by the owner on 2026-11-30; building since 2026-12-01 on
  `claude/capacity`, cut from the consolidated client-approval branch at the coordinator's
  word.
- **Checked against:** `claude/client-approval-b` at 85a26cda7 (2026-12-01): client approval,
  the owner's Option A, the age check and the transcripts engine at d9f8bb9f9. Every function
  name this record and its plan rely on was found there.
- **Related:** the Callkey record `memql-callkey/docs/design/2026-11-30-capacity-and-transcription-server.md`
  (product behaviour, the transcription server, the worker's catch-up queue, rollout);
  the transcripts design `memql-callkey/docs/design/2026-11-29-transcripts.md` (decision 6:
  no vendor; its gate Task G1); `docs/public/operate/calls.md`; the capacity benchmark of
  2026-11-30 (memory notes `callkey-cost-measurement-2026-11-30`).
- **Marking:** a decision marked **Owner** was made by the owner on 2026-11-30, in the
  coordinator's chat or in this design's brainstorm. Every other decision is a proposal by the
  session that wrote this record; the ones that change what a person gets are listed again
  under [Calls to check](#calls-to-check).

## The problem

The calls capability lets a deployable (Callkey is the first) start and book video calls. It
does not know what time is already promised:

- **A booking reserves nothing.** A configured booking checks its quote, policy and the
  payer's calendar and writes the row (`integrations/calls/usage_schedule.go`); it sets aside
  neither capacity nor money. `calls.md` says so: "A booking does not reserve time".
- **Capacity is checked only at opening.** The commerce envelope counts open rooms
  (`MAX_OPEN_CALLS`, `MAX_PARTICIPANTS`, `commerceCapacity` in `commerce_admission.go`) and the
  media server's seats gate joins (`serverLoad.free`, `rooms.go`). Production refuses a start
  past the envelope (`call_capacity`) before the media line is ever reached, so "instant calls
  queue when full" does not happen there today.
- **The horizon is 30 days** by default (`component/calls/types.go`); the cluster bound is
  already 366 days (`integrations/calls/policy.go:102`).
- **Transcription capacity is 4 rooms per site** on a worker whose overload is not graceful:
  a segment that misses the supervisor's 10 s deadline restarts its child, which reloads the
  model, until the manager shuts down (benchmark, 2026-11-30).

## Owner decisions

1. **Owner.** Never a vendor for call audio or transcript text. Pinned by the transcripts
   design's decision 6 and its gate (below, [No vendor](#no-vendor)).
2. **Owner.** Scenario F: m1 (Hetzner CPX21) keeps carrying call media at a planning point of
   about 80 two-person calls at once; a dedicated Hetzner CCX33 runs transcription, about 16
   calls at once. The fixed cost (about $205 a month in total) is accepted.
3. **Owner.** Set F up in production.
4. **Owner.** Bookings up to one year ahead.
5. **Owner.** Capacity-aware reservations, built on the existing line and capacity settings,
   offering the next available times instead of a bare refusal.
6. **Owner.** Tell the cluster's primary owner when capacity is near or at its limit, without
   spamming. Thresholds are this design's.
7. **Owner** ("Keep, add queue"). Transcription stays phrase by phrase and nothing is ever
   recorded. The worker gets a bounded in-memory catch-up queue; live captions are
   best-effort; admission works from expected talk load, not a strict room count; sustained
   demand beyond one server is answered with another worker server.
8. **Owner.** Reserve freely. Never limit a reservation when it can be avoided; the company
   adds capacity ahead of the time it is used. The month being run must have room for all of
   its reserved time and for live calls, and the owner is told when it does not. No share of
   capacity is set aside for live calls by rule: 80% is a warning line, not a booking limit.
9. **Owner.** At go-live, the live limits rise to m1's planning point: 80 open calls and 160
   participants.
10. **Owner.** Capacity look-ahead travels in the notices; no new MemQL OS page. Notices go by
    email and to a Callkey Discord channel, and a monthly report comes before each month.
11. **Owner.** Paid reservations. A booking takes its maximum cost from the available balance
    into reserve. A cancellation, a call that never opens, or time not used returns it. The
    company plans servers only for reserved, paid time.
12. **Owner** (2026-12-01, "Fix after the push", relayed by the coordinator). The media worker's
    access is limited to the deployables that turned processing on, so processing works on a
    client account's deployable without the client admitting the operator. Client approval
    recorded the gap as a known limit (its commit cf3c7dce3); the worker credential below
    closes it.

## Capacity

### What is counted

A reservation holds load in three dimensions. Each has a capacity from configuration.
Capacity belongs to the cluster (one media server per installation, today's known limit), so
every calls deployable on it shares it; today that is only Callkey.

| Dimension | A call holds | Capacity |
| --- | --- | --- |
| Seats | Its participant limit: people and agents together in a configured call (`room.bounded()`), `maxPeople + maxAgents` in an unconfigured one | The lower of the media server's `seats` (`MEMQL_CALLS_MEDIA_SEATS`) and, with commerce on, `MAX_PARTICIPANTS` |
| Calls | One | `MAX_OPEN_CALLS` with commerce on; no limit otherwise |
| Talk load | A transcribed call only: 1.00 talker plus 0.01 per seat of its participant limit, kept in hundredths (`100 + limit`) | `MEMQL_CALLS_TRANSCRIPTION_TALKERS` (new), the sum over the speech worker servers |

**Why seats.** The benchmark's planning points (about 70% CPU of a CPX21, loss at or under
0.2%) are 80 two-person and 20 eight-person calls: 160 seats each. 160 seats allows 4
forty-person calls at once, not the 6-7 measured. That is deliberate while relayed (TURN) and
real-network traffic is unmeasured: the seat count stays the one number the engine already
uses for media (`serverLoad.free`) instead of a second, weighted unit.

**Why talk load.** Speech cost follows talk time, not head count: 0.35 vCPU per continuously
talking person on a CCX33, and 0.003 vCPU per microphone for voice detection (about 0.01 of a
talker). People take turns, so a transcribed call is expected to carry one talker; crosstalk and
bursts are absorbed by the worker's catch-up queue and by the CPU the planning point leaves
free (16 simultaneous continuous talkers ran at 69-78% CPU with no drops). One CCX33 is
configured at 16.5 talkers: 16 two-person calls (16.32), 15 eight-person calls (16.20) or 11
forty-person calls (15.40). Measured talk load per call replaces this estimate once real calls
exist (the monthly report shows it).

**Headroom is inside the numbers.** They are planning points, not hardware maximums. m1 would
reach 90% CPU at about 125-130 two-person calls; the worker drops speech from about 24
continuous talkers.

### The policy values

These are DSL values (policy thresholds belong in `.memql`, `integrations/CLAUDE.md`):

- **Warning line: 80%.** Reserved load above 80% at any moment ahead leaves less than 20% for
  live calls. It raises a notice; it never refuses anything (decision 8).
- **Near-term window: 14 days.** A booking or move whose start is less than 14 days away must
  fit under 100% at every moment of its window; a server cannot be added in time (adding media capacity means
  resizing m1 in a quiet window, since an installation runs one media server). Beyond it,
  every booking is accepted, even past today's capacity, and the notices ask for capacity.
- **Live calls are never cut, and a booked call is never refused at its own time.**

## The reservation ledger

### Storage

A new table, `calls_capacity_holds`, created by a migration in
`component/database/memory-nodes/migrations`, as the lookup table and `identity_callkey_links`
are. Holds are not engine rows because their one question is a time range ("what overlaps
this window?"), and `"MemoryNodes"` takes no new index (`TestMemoryNodesCarriesOnlyTheReviewedIndexes`;
the lookup table answers equality only). A hold carries ids, times and units, and no personal
data.

| Column | Is |
| --- | --- |
| `hold_id` text, primary key | `booking:<bookingId>:<generation>` or `room:<roomId>`: deterministic, so a retried write is the same row |
| `pool` text | The capacity pool: `media` while an installation runs one media server, whose seats (summed over active media servers) are its capacity |
| `site_id` text | The deployable, for reports |
| `kind` text | `booking` or `room` |
| `source_id` text, `generation` int | The booking or room, and the booking's move generation |
| `starts_at`, `ends_at` timestamptz | The half-open window |
| `seats`, `calls`, `talk_load` int | The load held (`talk_load` in hundredths of a talker) |
| `overrun` boolean | Held past capacity (below) |
| `created_at` timestamptz | |

An index on `(pool, starts_at)`. No hold is longer than 1,450 minutes (the longest
configured call, 1,440, plus the 10 minutes a booked call opens early), and an unconfigured
room's open-ended hold is written 24 hours long and extended while its room is open, so the
holds that overlap `[s, e)` all start within `[s - 1,450 min, e)`: one index range.

### What holds what

| Event | Hold |
| --- | --- |
| A booking is made | `[start - 10 min, end)`, its configuration's seats, one call, its talk load if transcribed |
| A booking moves | A new generation's hold is written; the old generation's is deleted after the booking row is |
| A booking is cancelled, or its end passes unopened | Deleted after the booking row says so |
| A booked call opens | The room's hold `[opened, opened + duration)` replaces the booking's. Opened after its start, the part past the booked end is checked: if it fits it is held, otherwise it is held anyway and marked `overrun` |
| An instant call is admitted | `[admitted, admitted + duration)` |
| A call ends, for any reason | Deleted after the room row says ended |
| The host stops transcription | The hold's talk load becomes 0 |

A booking's window starts 10 minutes early because its link opens then
(`callrules.ScheduledCallOpensEarly`), and a configured room's time limit is its opening plus
its duration (`configuredFunding`, `usage_quote.go:168`).

### When a reservation is accepted

A request fits when, at every moment of its window, the holds active then plus the request
stay within every dimension's capacity. A sweep over the holds that overlap the window
answers it.

- **Booking and moving** (`POST /schedule`, `/reschedule`, booking-page `book` and `move`,
  public scheduled calls, delegated schedules): beyond the near-term window, always accepted,
  and the hold is written even past capacity. Inside it, the request must fit.
- **Booking-page slots:** inside the near-term window, only times that fit are listed; beyond
  it, every time the host's hours allow.
- **Instant start:** the window `[now, now + duration)` must fit. What happens when it does
  not is under [Instant starts](#instant-starts-wait-in-line).
- **Opening a booked call** never fails for capacity.

### Answers instead of bare refusals

A refusal names what is short and offers what would work. New reason codes, stable for clients
and agents:

- `capacity_full`: the time is full in the near-term window. The answer carries `resource`
  (`seats`, `calls` or `talk_load`) and up to three `alternatives`, each
  `{startsAt, minutes, transcription}`: the next start times that fit the same call, searched
  forward from the requested start in 15-minute steps for up to 14 days. When talk load is the
  only short dimension, the first alternative is the same time without transcription.
- `capacity_reserved`: an instant call fits now but would run into reserved time. The answer
  carries `fitsNowMinutes` (the longest allowed duration that fits now, if any is 10 minutes or
  more) and the next start times for the full call.
- Agents get the same reason, data and a `retryAfterSeconds`: the seconds until the full call is
  guaranteed to fit if every call runs to its limit, never less than 30. Calls often end early,
  so it is an upper bound.

### Two replicas never take the last slot

Every ledger decision runs under `calls.commerce.admission`, the cluster-wide admission gate
every room opening already takes (`commerceGlobalGate`, `commerce_store.go:18`), named in the
decision's one complete gate set with its other gates, which `gates` takes in canonical order
(`service.go`). Booking, moving, cancelling, booking-page operations and a waiting call's
admission add it to their sets. Inside the gate the holds are read straight from the table (an
SQL read, never the result cache) and the hold is written before the gate is released, so a
second replica reads the first one's hold.

Writes run in the order that makes a failure part-way over-count and never under-count: the hold
before the row it covers, and its removal after. The reconcile pass (`reconcileCalls`, every 30
seconds on one bff replica behind the `calls-reconcile` lease) deletes a hold whose source is
gone, cancelled, ended or of another generation once it is two minutes old, extends open-ended
holds while their room is open, and deletes holds that ended more than 7 days ago. A daily
audit adds a hold for any upcoming booking or open room that has none, held even past capacity
and reported. At rollout the same audit fills the ledger from existing bookings and rooms.

The gate serializes bookings with openings cluster-wide. Bookings are rare beside joins and
polls, which stay on the media server's gate.

## Paid reservations

**Today**, an open configured call holds its maximum cost: the available balance is the
balance less the reserves of open metered rooms with no settlement (`usageWalletAmounts`,
`usage_meter.go:265`), and settlement at the end charges actual use and releases the rest. A
booking holds nothing; its balance is first checked when the call opens
(`configuredFunding`).

**With this design** (decision 11), a booking joins that reserve:

- The available balance is the balance less the reserves of open rooms **and of upcoming
  bookings**. Each reserve is its configuration's maximum cost
  (`callrules.PreviewReservation`).
- A booking or a move needs that much available, read fresh under the payer's account gate;
  otherwise `insufficient_balance`. The reserve is recorded on the booking row
  (`usageReservedCents`), not in the wallet journal: no money moves, it is set aside, as an
  open room's is.
- A move releases the old reserve and holds the new quote's in the same decision.
- When the call opens, the room's reserve replaces the booking's; the booking row records
  that it was handed over, so it is never counted twice.
- A cancellation, or a booked end that passes with the call unopened, releases the reserve.
- Settlement at the call's end is unchanged: actual use is charged, up to the reserve, and the
  rest returns.
- **Booking pages:** the host pays for calls booked on their page, so the reserve comes from
  the host's balance. A page whose host cannot cover a meeting type's maximum cost lists no
  slots for it and tells the visitor the host is not taking bookings right now; a visitor
  never sees a balance.
- **Agents:** a delegated booking's reserve comes from the delegating account and counts
  against the grant's spending limit as an open call's does.
- **Existing bookings at rollout** are given a reserve where the available balance covers it,
  and are otherwise left as they are (checked when they open, as today) and listed in the
  rollout record.
- The wallet cap ($500) bounds what one account can hold. Mock and real payments use the same
  accounting; this changes no provider flow.

The account snapshot's `reservedCents` includes bookings, so the client can show "Reserved
for upcoming calls" and the history entry of an upcoming booking can show its reserve.

## Instant starts wait in line

- **The call fits:** it opens as today and its hold is written.
- **Nothing fits now** (the holds active now leave no room): the room opens with no hold, and
  the host's seat waits in the existing line (`queue`, reason `capacity`, class new call). A
  waiting opener is admitted on its own poll when it is first among the new calls whose whole
  window fits, both the ledger and the media server's free seats; the hold is written then,
  and the room's time limit is set at that admission (`fundingDeadline = admitted + duration`),
  so waiting does not spend the call's time. Booked calls that are due still drain first.
- **It fits now but runs into reserved time:** `capacity_reserved` (above). The host re-quotes
  a shorter call or books.
- **Talk load is short but media is free:** the answer offers starting without transcription
  (a re-quote) or waiting for transcription, which waits in line for talk load only.

The envelope's open-call and participant checks move into the ledger; `commerceCapacity`
keeps its money checks (the call budget and the business reserve). A waiting room with no hold
therefore takes no capacity.

## Transcription capacity at run time

The ledger promises talk load; the worker spends it. The engine hands transcribed rooms to
worker managers so the promise and the worker agree:

- Each manager declares its capacity in talkers and reports its backlog (seconds of pending
  speech and the oldest segment's lag) on every lease call. The engine keeps the latest report
  per manager in a small table read by every replica.
- A lease is granted only while the manager's leased expected load plus the room's stays
  within its capacity and its lag is under the catch-up bound. Priority: rooms inside their
  reservation, then overruns, then calls waiting for transcription.
- `callsProcessingRooms` pages past its first 100 open rooms; today it never does.
- A transcribed room with no lease records the pause as a transcript gap (the transcripts
  design's rule). When a worker reports that it dropped speech past its bound, the dropped
  range becomes a gap, and transcription counts as full for new instant starts until the
  backlog clears.
- Production offers speech processing only: transcription and text tone, never visual
  processing on this worker.

The worker side (catch-up queue, supervisor, managers on one server) is in the Callkey record.

## The speech worker credential

No existing credential fits a production worker (checked 2026-11-30): a `service_account` JWT
is pinned to reads and lowered to the reader role, so it fails the processing builtins'
cluster-owner check; a worker token (`mql_wkr_`) reaches only `WorkerService`; the operator key
is a synthetic cluster owner, broader than today's device sign-in. So a narrow one is added:

- **A record per credential**, `v1:calls:workerCredential`: server-written, unreadable by any
  client, storing the token's digest only, with its label, scope (`speech`), who made it, when,
  its expiry (90 days at most), revocation and last use. It names no deployable: it belongs to
  the installation's transcription servers (owner decision 12).
- **Minted by a person**, `callsWorkerCredentialCreate(label)`, answering the token once
  (`mql_cwk_` and 43 characters). It is a person's act: it refuses the operator credential,
  connectors and runs. Because it reaches deployables in every account, it needs what reaches
  inside client accounts already, the owner role (on the stored role, the reach Option A gives
  that role), and `execute app:deployables/calls`. Listing and revoking take the same gate:
  `callsWorkerCredentials()` (never the token) and `callsWorkerCredentialRevoke(credentialId)`.
- **Presented on the existing stream**, `MemqlService.Stream`, as
  `Authorization: CallsWorker <token>`: no new HTTP route. The bff's stream interceptor finds
  the record by digest, reading fresh, and admits the stream as a synthetic actor that may send
  only the three processing builtins (`callsProcessingRooms`, `callsProcessingLease`,
  `callsProcessingPublish`); everything else is refused. The record is read again on every
  builtin call, so a revocation or expiry stops the worker at its next request, and the stream
  is closed then.
- **Reach: the deployables that turned processing on.** On each of the three calls the
  deployable named by `siteId` is read as the deployment, fresh, and its own processing switch
  (`processingEnabled`) must be on, or the call answers `processing_not_available`. The
  deployable's switch is the consent, so the client boundary does not stand between the worker
  and a client account's deployable; nothing else of that account is reachable, and a
  deployable that turns processing off stops the worker at its next call. The worker's
  configuration names the deployables it serves: adding one to a worker server is a step in
  the runbook, not a grant.
- **Speech only:** a lease for a worker credential carries microphone tracks only.
- **The processing builtins accept** a cluster owner, as today, for local acceptance (still
  read through the client boundary as today), or a worker credential for a deployable whose
  processing is on.
- **Audited:** minting, revocation and first use write audit events. Seven days before expiry,
  the capacity notices say so; rotation is mint, install, revoke.

The worker's bridge (`cmd/memql-call-worker-bridge`) sends this scheme and reconnects when its
stream drops.

**Built (E10), with these differences from the text above.** The token is 32 random bytes of
unpadded base64url (43 characters), not `callrules.NewToken`'s base32. `callsWorkerCredentialCreate`
takes `expiresInDays` (90 by default and at most), and the engine pins the three constructs
ahead of the capability gate (`calls_worker_pin.go`). Room discovery for a worker answers
`processing_not_available` when processing is off, where the cluster owner's path returns an
empty list. Reference: [calls-worker-credential.md](../../public/operate/auth/calls-worker-credential.md).

## Notices

A scheduled automation, `notifyCallsCapacity`, every 5 minutes on one bff replica behind the
lease `calls-capacity-notices`, does the telling, as `vendorKeysOwnerNotices` does
(`integrations/vendorkeys/notice.go`):

- `callsCapacityReport()` (Go) reads the ledger, the counts since the last notices and the
  worker reports, and answers the peaks per dimension now, within the near-term window and over
  the horizon, with their dates.
- DSL logic decides which notices are due from the thresholds below and composes their text.
- `callsCapacityNotify(kind, ...)` (Go) claims the notice under its write gate, releases the
  gate, sends, and takes the gate again to record it. Two replicas holding the lease for a
  moment send one notice; a failed send is tried again after 30 minutes.

**Where:** email to the cluster's primary owner, the active owner-role person the primary
account names (`namedPrimaryOwner`, `component/memql/account_stand_in.go`), through the
identity email sender; and a Discord post through the outbound queue's webhook transport, its
URL in the sealed global secret `calls.notify.discord` (memql#5480: a Discord webhook's token is
in its path). Urgent posts mention the owner by a Discord user id kept in a global variable, as
pipeline messages do.

| Notice | When | Again |
| --- | --- | --- |
| Running hot ahead | Reserved load passes 80% of a dimension at a moment within the horizon | When another day crosses, when the peak reaches 90% or 100%, or weekly while it stays |
| Over capacity ahead | Reserved load passes 100% at a moment ahead | Daily until it no longer does |
| At capacity now | A start waited, a booking was refused, a booked call held an overrun | At most hourly per dimension, with counts |
| Transcription behind | A worker dropped speech past its bound | At most hourly |
| Transcription unavailable | Transcribed calls are running and no worker has renewed a lease for 2 minutes, or the workers' reported capacity is below the configured talk load | At most hourly |
| Credential expiring | A worker credential expires within 7 days | Daily |
| Monthly report | The 20th of each month, 15:00 UTC | Monthly |

Email carries at most 4 capacity notices a day, besides the monthly report; Discord takes all
of them. Every notice carries the look-ahead (decision 10): the busiest day of each of the next 8
weeks per dimension against capacity, and what adds capacity. The monthly report adds next
month's day-by-day peaks, this month's real peaks, waits, refusals, overruns, transcription lag
and measured talk load per call. Notices carry no links.

Server CPU is not visible to the engine; the instance's own monitor reads it (Callkey record).

## Operator reads

- `callsCapacity(days)`: cluster owner. Each day's peak per dimension against capacity, for
  the runbook and for checking a rollout.
- `callsCapacityHolds(from, to)`: cluster owner. The holds in a window, for diagnosis.

## Configuration

| Value | Today (production) | At go-live |
| --- | --- | --- |
| `MEMQL_CALLS_MEDIA_SEATS` (Secret `memql-calls-media`) | 50 | 160 |
| `MEMQL_CALLS_COMMERCE_MAX_OPEN_CALLS` | 5 | 80 (decision 9) |
| `MEMQL_CALLS_COMMERCE_MAX_PARTICIPANTS` | 40 | 160 (decision 9) |
| `MEMQL_CALLS_TRANSCRIPTION_TALKERS` (new, every node) | none | 16.5 |
| Callkey's `scheduleHorizon` (`callsPolicySet`) | 30 days | 365 days |
| Callkey's `processingEnabled` | 0 | 1, at the transcription gate |
| Warning line, near-term window, notice cadence | none | DSL values above |

A bff reads its environment when it starts, so the Secret values reach it on its next
restart. `maxUpcomingScheduled` (20 per key) is unchanged.

## No vendor

The transcripts stream already pins this (its decision 6): the worker's `test_no_vendor.py`
(built) and the engine's `TestCallsNeverReachAVendorSpeechOrModelProvider`
(`integrations/calls/vendor_gate_test.go`, its Task G1, planned), which parses every non-test
file of `integrations/calls` and `component/calls` for imports of the speech, model-router and
AI packages and for `InvokeAI`-family calls, and `dsl/calls` for prompts, tools and model levels.
Every file this design adds lives in those trees, so the gate covers it with no change. MemQL OS
dictation (`AiTranscribe*`) is not reachable from a calls site: a calls session is not a MemQL
identity and opens no stream.

## What changes in the engine

- `component/calls`: the pure rules: hold windows, the sweep, the near-term rule, the
  alternatives search, talk load.
- `integrations/calls`: the ledger store and its gate use in schedule, booking pages, public
  scheduled calls, delegation, opening and the line; booking reserves; processing assignment,
  worker reports and discovery paging; the reconcile and audit additions; the notices; the
  operator reads; the worker credential builtins.
- `component/grpc` (bff stream interceptor) and `component/auth`: the `CallsWorker` scheme and
  its actor.
- `cmd/memql-call-worker-bridge`: the scheme and reconnection.
- Migrations: the holds table and the worker-report table.
- `dsl/calls`: the concepts, builtins, the automation and the thresholds.
- Docs: `calls.md` (booked calls, capacity and the line, environment, production media,
  processing, known limits), `env-vars.md`, the auth pages for the new credential, and the
  root CLAUDE.md's authentication summary for the new credential class.

## Tests

- **Pure rules:** the sweep at window edges and with touching holds, the near-term rule, the
  alternatives search, talk load rounding.
- **Against a real database** (`memql-testdb`, `MEMQL_REQUIRE_DB=1`):
  - bookings accepted and refused by window, moves, cancellations, booking-page slots;
  - booking reserves: book, move, cancel, expire unopened, open, settle; available never
    negative;
  - **two independent service instances racing** for the last seat, the last unit of talk load
    and the last available cent, one winner each time;
  - a waiting instant call admitted on the other replica, its time limit starting at admission;
  - an overrun held and counted;
  - reconcile removing an orphaned hold on another replica, and the audit restoring a missing
    one;
  - a notice sent once across two passes and two replicas, its email and Discord rows written;
  - the worker credential: shown once, refused for anything but the three builtins and for a
    deployable whose processing is off, reaching a client account's deployable that turned
    processing on, speech only, stopped at the next call after revocation or expiry;
  - processing assignment by talk load and backlog, and discovery past 100 rooms.
- **Gates:** the vendor gate above; the conformance suite for the new concepts.

## Known limitations

- One media server per installation. Media capacity grows by resizing m1, which needs a quiet
  window; several media servers is engine work not in this design.
- The seat count is conservative for large calls and untested for relayed and real-network
  traffic; talk load per call is an estimate until real calls are measured.
- A hold is bookkeeping derived from bookings and rooms, kept right by write order and the
  repair passes, not by one transaction.
- Server CPU is outside the engine's view.
- A worker server does not discover deployables that turn processing on: its configuration
  lists them, and the runbook adds one.

## Calls to check

Proposals in this record that change what a person gets:

1. The 14-day near-term window, and 100% as its limit.
2. The 80% warning line and the notice cadences.
3. The alternatives: three times, 15-minute steps, 14 days.
4. Talk load: one talker plus 0.01 per seat, and 16.5 talkers per CCX33.
5. 160 seats for m1, conservative for forty-person calls.
6. A host whose balance cannot cover a meeting type offers no slots for it.
7. A 90-day limit on a worker credential.
8. Only a person holding the owner role mints, lists or revokes a worker credential, since one
   credential reaches every account's deployables that turned processing on.
