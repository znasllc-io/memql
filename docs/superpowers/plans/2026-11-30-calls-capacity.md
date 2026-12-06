# Calls Capacity Implementation Plan (engine)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** The calls capability records every reservation in a capacity ledger, makes a booking set
aside its cost, lets an instant call wait for room, hands transcription to speech workers by talk
load under a narrow credential, and tells the owner by email and Discord when capacity runs hot.

**Architecture:** Pure rules in `component/calls/capacity.go` decide windows, fits and
alternatives. A new SQL table holds the reservations; every booking and opening path writes it
under the existing cluster-wide admission gate. A scheduled pass composes notices in DSL and sends
them through the identity email sender and the outbound queue. A new stream scheme lets a speech
worker call only the three processing builtins.

**Tech Stack:** Go 1.26, PostgreSQL + TimescaleDB through bun, MemQL DSL edition 2026, gRPC
`MemqlService.Stream`.

**Spec:** `docs/superpowers/specs/2026-11-30-calls-capacity-design.md`. Product wording and the
worker side: memql-callkey `docs/design/2026-11-30-capacity-and-transcription-server.md` and
its plan `docs/plans/2026-11-30-capacity-and-transcription-server-plan.md`.

## Global Constraints

- **Base:** `main`, merged into `claude/capacity` as 88d313b89 on 2026-12-06 (the branch started
  from `claude/client-approval-b` at 85a26cda7 on 2026-12-01), and merged again right before
  landing. Nothing is pushed to `main` before the owner says so. Main has since made the commerce
  configuration per site (`commerceConfig(siteID)`, `component/calls/destinations.go`), so
  `capacityOn(ctx, siteID)` applies the deciding site's envelope to the installation-wide pool
  (engine ledger Ruling 20). Re-check every name a task uses against the merged tree.
- Verify with `make test`, never `go test ./...`. Database tests run against the docker
  container `memql-testdb`:
  `MEMQL_REQUIRE_DB=1 MEMQL_DATABASE_DSN='postgres://memql:memql_dev@127.0.0.1:55432/memql_capacity?sslmode=disable' go test -count=1 -p=1 github.com/znasllc-io/memql/integrations/calls -run '<Test>'`
  (`memql_capacity_b` is the second database for a run beside another). The whole calls class
  takes over 20 minutes: run it in the background, iterate with `-run`. The commerce tests cap
  accounts at 900, so clear stale `v1:calls` rows and `cl-*` users before a broad run.
- No index on `"MemoryNodes"`. New tables carry their own indexes.
- No new HTTP route. Refusals travel on the existing calls routes and the UTCP agent route; the
  worker credential on `MemqlService.Stream`.
- Every calls decision names its complete gate set in one `s.gates(...)` call. A ledger decision's
  set includes `commerceGlobalGate`. Engine-row reads inside gates use
  `memql.ContextWithFreshRead`; hold reads are direct SQL.
- Write order: a hold before the row it covers; its removal after.
- Values: near-term window 14 days (site policy `capacityNearTermDays`, bounds 0-60); talk load
  `100 + participantLimit` hundredths for a transcribed call; transcription capacity from
  `MEMQL_CALLS_TRANSCRIPTION_TALKERS` (decimal talkers, `16.5` is 1650; unset is 0); alternatives
  3 times, 15-minute steps, 14 days; warning line 80% and notice cadences in DSL.
- A concept field added: `make concept-snapshot`. New concepts: `@belongsTo` like their calls
  neighbours, `@serverWritten`, on the client-unreadable list (`component/memql/site_access_guards.go`).
- A wire change (new refusal fields, new UTCP fields) is named in the commit body for the frontend.
- Docs change in the same task as the behaviour they describe. No emojis.
- Stage explicit paths. Commit trailer `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.
  Tasks never push; the controller lands the branch after E13.

## Review Focus

1. **Window edges.** A start exactly 14 days ahead is beyond the near term (`start < now + 14d` is
   near term); holds that touch (one ends 15:00, the next starts 15:00) do not overlap. Tests in E1.
2. **A move against its own hold.** A move that overlaps its old window never collides with its own
   hold; a move from beyond the near term into a full near-term time is refused. Tests in E4.
3. **Money under concurrency.** A booking on one replica while a settlement or another booking runs
   on the other never leaves the available balance negative or counts a reserve twice. Test in E6.
4. **A revoked worker on an open stream** stops at its next call; `Authorization: Bearer mql_cwk_...`
   is accepted by no path. Tests in E10.
5. **Capacity lowered under existing reservations.** Existing bookings and calls are untouched, new
   near-term bookings are refused, the over-capacity notice fires; an unconfigured room holds
   open-ended and is extended. Tests in E7, E8 and E11.

## File structure

| File | Responsibility |
| --- | --- |
| `component/calls/capacity.go` (new) | Load, capacity, holds, windows, the sweep, near term, alternatives |
| `component/calls/types.go`, `schedule.go` | Refusal fields, reason codes, `Policy.CapacityNearTerm` |
| `component/database/memory-nodes/migrations/20261206000000_calls_capacity.{up,down}.sql` (new) | `calls_capacity_holds`, `calls_capacity_events`, `calls_processing_workers` |
| `integrations/calls/capacity_store.go` (new) | SQL reads and writes of holds, events and worker reports |
| `integrations/calls/capacity.go` (new) | Capacity from configuration; reservation checks; refusals with alternatives |
| `integrations/calls/capacity_reconcile.go` (new) | Orphans, extension, trimming, the daily audit, operator reads |
| `integrations/calls/capacity_notices.go` (new) | The report, the notice claim and send, the notifier hook |
| `integrations/calls/worker_credential.go` (new) | Credential builtins and its resolver for the stream |
| `integrations/calls/{schedule,usage_schedule,booking_page,public_scheduled_call,delegation,service,host,reconcile,usage_meter,commerce_admission,processing*,config,policy,plugin}.go` | Ledger use in each path |
| `component/auth/calls_worker.go` (new), `component/grpc/calls_worker_stream_interceptor.go` (new) | The `CallsWorker` actor and scheme |
| `cmd/memql-call-worker-bridge/*` | The scheme and reconnection |
| `app/calls_capacity_notices.go` (new), app transport wiring | Email notifier; interceptor installation |
| `dsl/calls/{concepts,queries,mutations,builtins,automations}.memql` | Concepts, builtins, automations, thresholds |
| `docs/public/operate/calls.md`, `env-vars.md`, `auth/calls-worker-credential.md` (new), `CLAUDE.md` | Documentation |

---

### Task E0: Rebase and re-check names

**Files:** none changed unless a name moved.

Done 2026-12-01 by the controller: the design commits replayed onto 85a26cda7, every name was
found (`delegatedBookingAllowed` is a plain function in `delegation.go`, not a method), and the
spec header names the new base.

- [ ] **Step 1:** `git fetch && git rebase origin/main` on `claude/capacity`
  (`/Users/znas/projects/memql/.claude/worktrees/capacity`). Expected: the two design commits
  replay cleanly.
- [ ] **Step 2:** Confirm every name this plan relies on still exists:
  `grep -n 'func (s \*Service) \(Schedule\|bookGated\|Reschedule\|moveGated\|Cancel\|endBooking\|configuredSchedule\|checkConfiguredBookingSlot\|startConfigured\|Start\|startGated\|openRoom\|Queue\|endRows\|usageWalletAmounts\|commerceCapacity\|processingLease\|processingPublish\|publicScheduledWrite\|guestBookingPage\|delegatedBookingAllowed\)' integrations/calls/*.go`
  and `grep -n commerceGlobalGate integrations/calls/commerce_store.go`. For any that moved,
  update this plan and the spec's references in one commit.
- [ ] **Step 3:** Update the spec header's "Checked against" to the new main commit; commit.

### Task E1: Pure capacity rules

**Files:** Create `component/calls/capacity.go`, `component/calls/capacity_test.go`. Modify
`component/calls/types.go` (Policy field, reason codes, refusal fields).

**Interfaces (produces):**
- `type Dimension string` with `DimSeats = "seats"`, `DimCalls = "calls"`, `DimTalkLoad = "talk_load"`.
- `type Load struct{ Seats, Calls, TalkLoad int }` (TalkLoad in hundredths of a talker).
- `type Capacity struct{ Seats, Calls, TalkLoad int }` (Calls 0 means no limit).
- `type Hold struct{ ID string; Window Interval; Load Load; Overrun bool }`.
- `type Alternative struct{ StartsAt time.Time; Minutes int; Transcription bool }`.
- `func TalkLoadFor(c CallConfiguration) int`, `func ConfiguredLoad(c CallConfiguration) Load`,
  `func UnconfiguredLoad(p Policy) Load` (seats `MaxPeople + MaxAgents`, one call, no talk load).
- `func BookingHoldWindow(start, end time.Time) Interval` (`start - ScheduledCallOpensEarly`).
- `func PeakLoad(holds []Hold, w Interval) Load`.
- `func Shortfall(holds []Hold, w Interval, demand Load, c Capacity) (Dimension, bool)`: `"", true` when it fits.
- `func InNearTerm(now, start time.Time, window time.Duration) bool`.
- `func NextFits(holds []Hold, from time.Time, minutes int, demand Load, c Capacity, step, span time.Duration, limit int) []time.Time`.
- `func LongestFitNow(holds []Hold, now time.Time, demand Load, c Capacity, durations []int) int` (0 when none of 10 minutes or more fits).
- `Policy.CapacityNearTerm time.Duration` (default `14 * 24 * time.Hour` in `DefaultPolicy`).
- Reason codes `ReasonCapacityFull = "capacity_full"`, `ReasonCapacityReserved = "capacity_reserved"`.
- `Refusal` gains `Resource string`, `Alternatives []Alternative`, `FitsNowMinutes int`,
  `RetryAfter time.Duration`; `JoinResult` gains `Resource string`.

- [ ] **Step 1: Write the failing tests** in `capacity_test.go`:

```go
func TestTalkLoadIsOneTalkerPlusOneHundredthPerSeat(t *testing.T) {
	// transcribed 2-person: 102; 40-person: 140; not transcribed: 0
}
func TestPeakLoadSweepsOverlapsAndIgnoresTouchingHolds(t *testing.T) {
	// holds [14:00,15:00) seats 10 and [15:00,16:00) seats 10 -> peak over [14:00,16:00) is 10, not 20
	// a third hold [14:30,15:30) seats 5 -> peak 15
}
func TestShortfallNamesTheFirstShortDimension(t *testing.T) {
	// capacity {Seats:160, Calls:80, TalkLoad:1650}; holds fill TalkLoad to 1600; demand TalkLoad 102 -> DimTalkLoad, false
	// demand with TalkLoad 0 -> "", true
	// Calls 0 never limits
}
func TestNearTermIsStrictlyBeforeTheWindowEnd(t *testing.T) {
	// start = now+14d-1s -> true; start = now+14d -> false
}
func TestNextFitsStepsFifteenMinutesWithinTheSpan(t *testing.T) {
	// a full hour at 15:00-16:00; request 15:00 for 60 min -> 16:00, 16:15, 16:30 (limit 3)
	// nothing within span -> empty
}
func TestLongestFitNowChoosesTheLongestAllowedDuration(t *testing.T) {
	// reserved time starts in 35 min; durations {10,15,30,45,60} -> 30; starts in 5 min -> 0
}
func TestBookingHoldWindowOpensTenMinutesEarly(t *testing.T) {}
```

- [ ] **Step 2: Run** `go test -count=1 github.com/znasllc-io/memql/component/calls -run 'TalkLoad|PeakLoad|Shortfall|NearTerm|NextFits|LongestFitNow|BookingHoldWindow'`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** the interfaces above. `PeakLoad`: collect the window-clipped start and end
  points of the overlapping holds, sort ends before starts at equal instants, and sum while sweeping;
  keep the maximum per dimension. `NextFits` tries `from + k*step` for `k = 1..span/step` and keeps
  the first `limit` whose `[t, t+minutes)` fits. Keep `purity_test.go` green (standard library only).
- [ ] **Step 4: Run** the same command. Expected: PASS. Then `go vet github.com/znasllc-io/memql/component/calls`.
- [ ] **Step 5: Commit** `component/calls/capacity.go component/calls/capacity_test.go component/calls/types.go` ("calls: pure capacity rules for reservations").

### Task E2: The ledger tables and store

**Files:** Create `component/database/memory-nodes/migrations/20261206000000_calls_capacity.up.sql`
and `.down.sql`, `integrations/calls/capacity_store.go`, `integrations/calls/capacity_store_db_test.go`.
Modify `integrations/calls/plugin.go` (hand the store the plug-in's bun DB).

**Interfaces:**
- Consumes: E1 types.
- Produces: `type holdRow struct{ HoldID, Pool, SiteID, Kind, SourceID string; Generation int; Window callrules.Interval; Load callrules.Load; Overrun bool }`;
  `func bookingHoldID(bookingID string, generation int) string`; `func roomHoldID(roomID string) string`;
  `const mediaPool = "media"`;
  `(s *Store) holdsOverlapping(ctx, pool string, w callrules.Interval) ([]holdRow, error)`;
  `(s *Store) putHold(ctx, h holdRow) error` (upsert by id);
  `(s *Store) deleteHold(ctx, holdID string) error`;
  `(s *Store) setHoldTalkLoad(ctx, holdID string, talk int) error`;
  `(s *Store) extendHold(ctx, holdID string, end time.Time) error`;
  `(s *Store) holdsPage(ctx, after string, limit int) ([]holdRow, error)`;
  `(s *Store) deleteHoldsEndedBefore(ctx, t time.Time, limit int) (int, error)`;
  `(s *Store) recordCapacityEvent(ctx, kind, dimension, siteID string, at time.Time) error`;
  `(s *Store) capacityEventCounts(ctx, since time.Time) (map[string]int, error)`.

The `pool` column is `media` while an installation runs one media server (the spec's `server_id`).
Tables: `calls_capacity_holds` (columns as the spec, `pool` for `server_id`), index
`(pool, starts_at)`; `calls_capacity_events (id bigserial, at timestamptz, kind text, dimension text, site_id text)`,
index `(at)`; `calls_processing_workers` (Task E9 fills it; created here so one migration owns the
tables) with the columns of E9's `workerReport`: `manager_id text primary key`,
`credential_id text`, `capacity int`, `leased int`, `backlog_seconds int`,
`oldest_lag_ms bigint`, `dropped int`, `at timestamptz`, index `(at)`.

- [ ] **Step 1: Write the failing db tests:** `TestHoldsOverlappingReadsOnlyTheWindow` (a hold ending at
  the window's start and one starting at its end are not returned; a 1,450-minute hold starting before
  the window is); `TestPutHoldIsIdempotentByID`; `TestDeleteHoldsEndedBeforeTrimsInBatches`;
  `TestCapacityEventCountsSince`.
- [ ] **Step 2: Run** them with the db command. Expected: FAIL.
- [ ] **Step 3: Implement** the migration and the store. The overlap query is
  `pool = ? AND starts_at >= ? AND starts_at < ? AND ends_at > ?` with the lower bound
  `w.Start - 1450 minutes`. Check the schema test the migrations package keeps (`main_dbschema_test.go`
  runs `dbtest.EnsureSchema`).
- [ ] **Step 4: Run** again. Expected: PASS.
- [ ] **Step 5: Commit** ("calls: the capacity ledger tables and store").

### Task E3: Capacity from configuration

**Files:** Modify `integrations/calls/config.go` (`MEMQL_CALLS_TRANSCRIPTION_TALKERS`),
`integrations/calls/policy.go` (`capacityNearTermDays`, bounds 0-60, default 14),
`integrations/calls/commerce_config.go`; create `integrations/calls/capacity.go`,
`integrations/calls/capacity_test.go`. Docs: `docs/public/operate/env-vars.md`, `calls.md`
environment table.

**Interfaces:**
- Produces: `func TranscriptionTalkersFromEnv(getenv func(string) string) (int, error)` (hundredths;
  rejects negatives and more than two decimals); `(s *Service) capacityOn(ctx context.Context) (callrules.Capacity, error)`:
  seats = the sum of active media servers' `Seats`, lowered to `MaxParticipants` when commerce is on;
  calls = `MaxOpenCalls` when commerce is on, else 0; talk load = the configured talkers.

- [ ] **Step 1: Failing tests:** `TestTranscriptionTalkersParsesDecimals` (`"16.5"` -> 1650, `""` -> 0,
  `"-1"` and `"16.555"` refused); `TestCapacityTakesTheLowerOfSeatsAndEnvelope` (seats 160, envelope
  participants 40 -> 40; commerce off -> 160); `TestPolicyNearTermBounds` (61 days refused, default 14).
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement.** The bff reads the variable at start, beside the media values; document it.
- [ ] **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** ("calls: capacity from the media seats, the envelope and the speech talkers").

### Task E4: Reservations in booking and moving

**Files:** Modify `integrations/calls/schedule.go` (`bookGated`, `moveGated`, `Cancel`,
`endBooking`), `usage_schedule.go` (`configuredSchedule`), `public_scheduled_call.go`
(`publicScheduledWrite`, `publicScheduledCancel`), `booking_page.go` (`guestBookingPage` book, move,
cancel), `delegation.go` (delegated schedules), `capacity.go`; `component/server/calls_handler.go`
(serialize the new refusal fields); `dsl/calls/concepts.memql` (`scheduledCall.capacityGeneration`);
`component/conceptfields/concept-fields.snapshot.json`. Tests: create `integrations/calls/capacity_booking_db_test.go`.

**Interfaces:**
- Consumes: E1, E2, E3.
- Produces: `(s *Service) reserveBooking(ctx context.Context, b bookingRow, demand callrules.Load, now time.Time, policy callrules.Policy) (holdRow, error)`
  (called inside the decision's gates; checks only when `InNearTerm`; returns a `*callrules.Refusal`
  with `ReasonCapacityFull`, `Resource` and up to three `Alternatives`; when the short dimension is
  talk load and the call is transcribed, the first alternative is the same time without transcription);
  `(s *Service) releaseBooking(ctx, b bookingRow) error`.

- [ ] **Step 1: Failing db tests:**
  - `TestNearTermBookingIntoAFullTimeIsRefusedWithAlternatives` (fill seats at 15:00-16:00 tomorrow;
    a booking at 15:00 answers 409 `capacity_full`, `resource` `seats`, alternatives 16:00, 16:15, 16:30).
  - `TestFarAheadBookingIsAcceptedPastCapacity` (same fill 20 days out: accepted, hold written).
  - `TestTranscriptionFullOffersTheSameTimeWithout`.
  - `TestMoveDoesNotCollideWithItsOwnHold` and `TestMoveIntoAFullNearTermTimeIsRefused` (Review Focus 2).
  - `TestCancelReleasesTheHold`; `TestRetriedBookingWritesOneHold`.
  - `TestTwoReplicasBookTheLastSeat` (two `Service` values over one database, as the existing
    race tests build them: exactly one succeeds).
- [ ] **Step 2: Run** with `-run 'NearTermBooking|FarAheadBooking|TranscriptionFull|MoveDoesNot|MoveInto|CancelReleases|RetriedBooking|TwoReplicasBook'`. Expected: FAIL.
- [ ] **Step 3: Implement.** Add `commerceGlobalGate` to every booking path's gate set; inside the
  gates read the holds, call `reserveBooking`, write the hold, then the booking row (with
  `capacityGeneration`), then delete a moved booking's previous generation. Map the refusal fields
  in `calls_handler.go` to JSON (`resource`, `alternatives[{startsAt,minutes,transcription}]`,
  `fitsNowMinutes`); a refusal's `RetryAfter` travels as the calls error reply's existing
  `retryAfterMs` field and the `Retry-After` header, as the other limited answers do.
  Record a `booking_refused` capacity event on refusal.
- [ ] **Step 4: Run** again. Expected: PASS. `make concept-snapshot` and check the diff adds only
  `capacityGeneration`.
- [ ] **Step 5: Commit** (body names the new refusal fields for the frontend).

### Task E5: Booking-page slots that fit

**Files:** Modify `booking_page.go` (the `slots` operation), `component/calls/booking_availability.go`
if slot generation lives there; tests in `integrations/calls/booking_page_db_test.go`.

**Interfaces:** Consumes `holdsOverlapping`, `Shortfall`, `InNearTerm`, `capacityOn(ctx, siteID)`,
and E6's `(s *Service) availableExcept(ctx, site callrules.SiteRef, keyID, except string) (int64, error)`.
**Runs after E6** for that reason (build order E4, E6, E5). E6's fix round already made the
`slots` operation answer `host_not_taking_bookings` (engine ledger Ruling 15; never
`host_unavailable`) when the host's available balance does not cover the type's reserve, so
E5's new work is the capacity half; it keeps and tests the funding half. A slot's capacity check
uses its HOLD window, which opens 10 minutes before the slot (`BookingHoldWindow`, Ruling 10), and
a slot list for a booking being moved leaves out that booking's own holds, as `reserveBooking`
does.

- [ ] **Step 1: Failing tests:** `TestSlotsInTheNearTermSkipFullTimes`; `TestSlotsBeyondTheNearTermListEveryOpenHour`;
  `TestHostWhoCannotCoverAMeetingTypeListsNoSlots` (the page answers `host_not_taking_bookings`, never a balance);
  a slot whose hold window's first 10 minutes run into a full time is left out; a full time
  booked through one `Service` is left out of slots read through a second `Service` on the same
  database.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement:** one holds read for the slot range; drop near-term slots that do not fit the
  meeting type's load; drop all slots of a type whose maximum cost exceeds the host's available balance.
- [ ] **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit.**

### Task E6: Paid reservations

**Files:** Modify `usage_meter.go` (`usageWalletAmounts`), `usage_schedule.go`,
`public_scheduled_call.go`, `booking_page.go`, `delegation.go`, `dsl/calls/concepts.memql`
(`scheduledCall.usageReservedCents`), snapshot; create `integrations/calls/booking_reserve.go`,
`integrations/calls/booking_reserve_db_test.go`; builtin `callsReservationBackfill` in
`dsl/calls/builtins.memql`.

**Interfaces:**
- Produces: `(s *Service) availableCents(ctx, site callrules.SiteRef, keyID string) (int64, error)`
  (balance less open-room reserves less the `usageReservedCents` of the key's bookings whose status is
  scheduled and whose end is after now); `func bookingReserve(c callrules.CallConfiguration) int64`
  (`callrules.PreviewReservation(c)`).
- A booking counts while it is scheduled and not ended. Opening marks it started (as today), so the
  room's reserve takes over with no extra field.

- [ ] **Step 1: Failing db tests:** `TestBookingSetsAsideItsMaximumCost`; `TestBookingRefusedWhenAvailableDoesNotCover`
  (`insufficient_balance`); `TestMoveRepricesTheReserve`; `TestCancelReturnsTheWholeReserve`;
  `TestUnopenedBookingReleasesAtItsEnd`; `TestOpeningHandsTheReserveToTheRoomOnce` (never counted twice);
  `TestSettlementChargesUseAndReturnsTheRest`; `TestBookingAndSettlementOnTwoReplicasNeverGoNegative`
  (Review Focus 3); `TestDelegatedBookingCountsAgainstTheGrantLimit`; `TestBackfillReservesWhatTheBalanceCovers`.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement.** Booking and move check `availableCents` under the payer's `accountGate`
  (added to the gate set), store `usageReservedCents`. The account snapshot's `ReservedCents` includes
  bookings. `callsReservationBackfill()` (cluster owner, refuses runs) reserves upcoming configured
  bookings the available balance covers and answers the ones it left.
- [ ] **Step 4: Run.** Expected: PASS. `make concept-snapshot`.
- [ ] **Step 5: Commit** (body names `reservedCents` now including bookings).

### Task L1: Late fixes before the openings

Added 2026-12-06 (engine ledger Ruling 22): E6's late finding and the merge analysis's gaps G5 and
G6. Runs after E5 and before E7, which builds on all three.

**Files:** Modify `funding.go` (pass activation), `capacity.go` (`capacityOn`, `capacityFrom`),
`usage_quote.go` (`quoteCall`), `usage_schedule.go` (`configuredSchedule`),
`docs/public/operate/calls.md`; tests in `funding_db_test.go`, `capacity_booking_db_test.go` and
beside the private-visit and camera-watch db tests.

Rules:
1. **A pass spends only the available balance.** Pass activation compares its cost with the
   balance (`funding.go`, `entry.BalanceCents < cost`), so it can spend money that upcoming
   bookings set aside, and the booked call is then refused `insufficient_balance` when it opens,
   against owner decision 11 ("a booked call always opens"). It compares with the available balance
   (E6's `availableCents` / `availableExcept`) instead, under the gates every decision that reads
   the available balance holds (`booking_reserve.go`, "WHICH GATES"). A pass the available balance
   does not cover gets the refusal an unfunded pass gets today.
2. **No capacity decision on an invalid envelope (G5).** The production destination without live
   mode answers `{Mode: live, Invalid: true}` with zero limits (`commerce_config.go`); a live
   envelope that does not parse gives the same, and one missing `MAX_OPEN_CALLS` or
   `MAX_PARTICIPANTS` lifts that limit alone. `capacityFrom` asks only `enabled()`, and
   `Shortfall` reads `Calls = 0` as no limit, so bookings are judged against no call limit while
   every opening is refused `admission_unavailable`. When the deciding site's commerce is on and its
   envelope is invalid or refuses admission, `capacityOn(ctx, siteID)` refuses to decide with the
   refusal the envelope gives (`admission(now)`), never zero limits read as none. A site whose
   commerce is off keeps the media seats and talk load alone (Ruling 20). A configured booking
   without Insights or Resources, by the key or its agent, asks the envelope as the booking page
   and public bookings do (`public_scheduled_call.go`), in `quoteCall` and `configuredSchedule`.
3. **Ruling 17 for the new openers (G6).** A private visit and an agent's camera watch open through
   the shared `configuredFunding` and need the available balance to cover their own reserve, as an
   ad hoc opening does. Tests only, unless they fail.

- [ ] **Step 1: Failing db tests:** `TestPassActivationLeavesTheBookingsReservesAlone` (a pass the
  balance covers and the available balance does not is refused, and the booked call then opens);
  `TestCapacityOnRefusesToDecideOnAnInvalidEnvelope`; `TestConfiguredBookingIsRefusedWhileTheEnvelopeIsInvalid`;
  `TestPrivateVisitIsCheckedAgainstTheBookingsReserves` and its camera-watch twin.
- [ ] **Step 2: Run.** Expected: FAIL (a G6 test that already passes stands as a regression test;
  say so in the report).
- [ ] **Step 3: Implement**, with the rationale beside the code and in calls.md.
- [ ] **Step 4: Run** the new tests and `-run 'Pass|Reserve|Capacity|Private|Watch|Schedule|Booking'`.
  Expected: PASS.
- [ ] **Step 5: Commit** (body names what a person can now be refused: a pass while bookings hold
  the money; a configured booking while the envelope is invalid).

### Task E7: Openings, instant starts and the line

**Files:** Modify `service.go` (`openRoom`, `Start`, `startGated`, `Queue` and its admission),
`usage_start.go` (`startConfigured`), `schedule.go` (`openGated`), `host.go` (`endRows`; the host's
stop-transcription action), `commerce_admission.go` (`commerceCapacity`), `funding_allowance.go`;
create `integrations/calls/capacity_open_db_test.go`; update `commerce_capacity_mock_db_test.go`.

**Interfaces:**
- Consumes: E1-E3.
- Produces: `(s *Service) holdOpening(ctx, room roomOpening, demand callrules.Load, now time.Time) (admit bool, refusal error)`;
  `JoinResult.Resource` on a capacity queue answer.

Rules (spec, "Instant starts wait in line"): a booked opening replaces its booking's hold with
`[now, now+duration)` and marks the part past the booked end `overrun` when it does not fit, never
refusing; an instant start that fits writes its hold before the room row; one where even 10 minutes
do not fit opens the room with no hold and queues the host (`queue`, reason `capacity`, `resource`);
one that fits now but not for its length is refused `capacity_reserved` with `FitsNowMinutes` and
alternatives. A waiting opener is admitted on its own poll when it is first among the new-call
waiters whose whole window fits; the hold is written and `fundingDeadline` set to
`admitted + duration`. Every capacity answer to a start (queue or `capacity_reserved`) carries
`RetryAfter`: the time until the first `NextFits` result for the full call, at least 30 seconds.
`commerceCapacity` drops its open-call and participant checks (now in the
ledger) and keeps the call budget and business reserve. `endRows` deletes the room's hold after the
room row; stopping transcription sets its talk load to 0.

- [ ] **Step 1: Failing db tests:** `TestBookedCallOpensEvenWhenFull`; `TestLateBookedCallHoldsItsOverrun`;
  `TestInstantStartThatFitsHolds`; `TestInstantStartWaitsWhenNothingFitsNow`;
  `TestWaitingStartIsAdmittedWhenACallEndsAndItsTimeStartsThen` (on the other `Service` instance);
  `TestInstantStartIntoReservedTimeOffersAShorterCall`; `TestStopTranscriptionFreesTalkLoad`;
  `TestEndingACallReleasesItsHold`; `TestLoweredCapacityKeepsRunningCalls` (Review Focus 5);
  `TestUnconfiguredRoomHoldsOpenEnded`.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement** as the rules say; record `start_waited` and `overrun` capacity events.
- [ ] **Step 4: Run** the new tests and the existing `-run 'Commerce|Queue|Start|Booked'` tests. Expected: PASS.
- [ ] **Step 5: Commit** (body names `capacity_reserved` and `resource`).

**Amendments (2026-12-06: the merge analysis, ledger Rulings 21 and 23, owner decisions 1 and 2
of 2026-12-06).** Main's private rooms and the agent's camera watch open through `startGated` too.
These join the rules and Step 1 above:
- **Where the decision sits.** The ledger decision goes after `privateOpeningAllowed` in `openRoom`
  and after `startPrivate`'s ungated rule, so a stranger naming a private room on a full
  installation still gets the one 404 (`TestAStrangerNamingAPrivateRoomOnAFullInstallationLearnsNothing`).
- **No seats from the hold.** `holdOpening` writes no seats: `private_seat_writers_test.go` pins
  exactly three `createSeat` callers (`openRoom`, `joinGated`, `startResource`). A visit holds its
  full size, `ParticipantLimit` seats and one call (code-guest places, the agent place and the
  camera seat, used or not; private rooms record, "Known limits this design keeps").
- **Joins wait with the opener (Ruling 21, G2).** While a call's opener waits for capacity, nobody
  else enters it (an instant call's guest link, a private visit's code guest, its approved agent):
  `privateCodeJoinAllowed` counts a waiting owner as present (`private_codes.go`), and `joinGated`
  admits anyone past the lock while the media server has a free seat. Each waits until the opener
  is admitted and the hold is written (`TestNobodyEntersACallWhoseOpenerWaitsForCapacity`).
- **The answer lives in the poll (G3).** `startConfigured` and `startPrivate` discard
  `startGated`'s answer and reply from `Queue`, so the ledger admission, `resource` and
  `retryAfter` live in `pollGated` / `answerWaiting`, not only in `openRoom`'s first answer
  (`TestConfiguredAndPrivateStartsWaitingForCapacityAnswerTheResource`). The waiting-start test of
  Step 1 uses a configured start and a private visit, not only an unconfigured one.
- **A waited-for call runs its whole length (G4).** The deadline is `admitted + duration`
  wherever it is pinned to the opening: `configuredFunding`, `fundingRoomAllowed`
  (`funding_allowance.go`, which processing eligibility asks too), `messages.go` and
  `observations.go` (`OpenedAt + 24h`), `messages_store.go` and `questions.go` (`OpenedAt + 25h`),
  and `family.go`'s invitation cap. Otherwise a waited-for call is refused `allowance_unavailable`
  and a 1,440-minute call loses messages before its end
  (`TestADayLongCallAdmittedAfterAWaitRunsItsWholeLength`, configured and private).
- **A private visit or an agent's watch that fits now but not for its whole length** is refused like
  any other start (owner decision 1): `capacity_reserved` with `FitsNowMinutes` and the next times
  the whole visit fits. The remedy is the room's own visit length (a setting the owner can shorten
  before entering again), not a re-quote, so the answer offers no shorter configuration.
- **An agent's camera watch with nothing free now is refused, never queued** (owner decision 2):
  `RetryAfter`, nothing opens and nothing is set aside, and the rule that closes a private room
  whose owner is away is unchanged (`TestAgentWatchOpeningOnAFullInstallationLeavesNoClosedVisitBehind`:
  two services, fill the ledger, agent start, a reconcile pass, no room and no reserve left). An
  owner entering a private visit waits in the line as any opener does (private rooms record: the
  media server's line "still applies to the people entitled to enter").
- **What stays elsewhere.** After E7, `commerceCapacity` keeps the money checks and per-site
  admission, and `capacityOn` per site (Ruling 20) is the only call and participant limit. An
  agent's capacity refusal lands after `reserveDelegated`; the grant op it keeps for a same-key
  retry is what `RetryAfter` frees. Camera places stay first come, first served: no hold of a
  camera place (owner decision 3).

### Task E8: Repair, audit and operator reads

**Files:** Create `integrations/calls/capacity_reconcile.go`, `capacity_reconcile_db_test.go`. Modify
`reconcile.go` (call the hold repair once per pass), `dsl/calls/automations.memql` (`auditCallsCapacity`,
`@trigger(schedule="0 50 4 * * *", node="bff", lease="calls-capacity-audit")`),
`dsl/calls/builtins.memql` (`callsCapacityAudit`, `callsCapacity`, `callsCapacityHolds`).

**Interfaces:** Produces `(s *Service) repairHolds(ctx, now time.Time) (removed, extended, trimmed int, err error)`;
`(s *Service) auditHolds(ctx, now time.Time) (added int, err error)`;
`(s *Service) capacityDays(ctx, from time.Time, days int) ([]capacityDay, error)` with
`type capacityDay struct{ Day time.Time; Peak callrules.Load; Capacity callrules.Capacity }`.

- [ ] **Step 1: Failing db tests:** `TestRepairRemovesOrphanHoldsAfterTwoMinutes` (run on a second
  instance); `TestRepairKeepsAFreshHold`; `TestRepairExtendsAnOpenEndedHold`; `TestRepairTrimsHoldsEndedAWeekAgo`;
  `TestAuditRestoresAMissingHoldEvenPastCapacity`; `TestCallsCapacityIsClusterOwnerOnly`.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement.** The audit pages bookings by key through existing queries; the operator
  reads refuse runs and anyone but a cluster owner.
- [ ] **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit.**

**Amendment (2026-12-06, Ruling 23).** Visit holds are bounded (at most 1,440 minutes) and never
extended. The daily audit gives no hold to a call whose opener waits for capacity, private visits
included (`TestAuditLeavesAWaitingCallWithoutAHold`). `capacityDays` has no site; its brief decides
which site's envelope it reports (Ruling 20), as E11 does.

### Task E9: Transcription by talk load

**Files:** Modify `processing_operator.go` (`handleProcessingRooms` paging, `processingLease`
capacity), `processing_publish.go` (dropped ranges), `dsl/calls/builtins.memql` (lease arguments
`capacityTalkers`, `backlogSeconds`, `oldestLagMs`, `managerId`; rooms `cursor`), `capacity_store.go`
(worker reports); tests `integrations/calls/processing_capacity_db_test.go`.

**Interfaces:** Produces `(s *Store) putWorkerReport(ctx, r workerReport) error`,
`(s *Store) workerReports(ctx, since time.Time) ([]workerReport, error)` with
`type workerReport struct{ ManagerID, CredentialID string; Capacity, Leased int; BacklogSeconds int; OldestLag time.Duration; Dropped int; At time.Time }`.

- [ ] **Step 1: Failing db tests:** `TestLeaseRefusedPastTheManagersTalkLoad`;
  `TestLeaseRefusedWhileTheManagerLagsPastTheBound`; `TestRoomsInsideTheirReservationLeaseFirst`;
  `TestProcessingRoomsPagesPastOneHundred`; `TestDroppedRangeBecomesATranscriptGap`;
  `TestWorkerLeaseCarriesMicrophonesOnly`; `TestBehindWorkerClosesNewTranscribedStarts` (while a worker
  reported dropped speech in the last 2 minutes, `capacityOn` answers talk-load capacity equal to the
  load already leased, so a new transcribed start waits or starts without transcription; bookings are
  unaffected).
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement.** Store each lease call's report; grant while leased expected load plus the
  room's stays within the declared capacity and the lag is under 3 minutes; a dropped-range event writes
  the transcripts stream's gap type for that range and records a `transcription_behind` event.
  **The dropped-range wire shape** (the worker's Task W2 builds against it): a
  `callsProcessingPublish` event of the existing kind `incomplete` with `reason`
  `"catch_up_dropped"`, the speaker's `track_id` and the usual identity fields, and
  `start_sample` / `end_sample` on the same 16 kHz track clock a `transcript` event uses; those
  two fields are accepted on `incomplete` only with that reason. The engine notes it as a
  `"paused"` transcript gap (`noteTranscriptPause`) over the range's wall-clock span. A worker
  report's `CredentialID` is the calling credential's id once E10 exists, empty before.
- [ ] **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit** (body names the new lease and rooms arguments for the worker).

**Amendment (2026-12-06, Ruling 23).** A private call is never processed (`processing.go`) and
carries talk load 0.

**Amendment (2026-12-06, Rulings 12 and 13, both repositories).** A transcript event carries an
optional `live` boolean: E9 accepts it (false = saved to the transcript, never pushed as a live
caption), because the engine decodes events with DisallowUnknownFields and its epoch is a counter,
not a clock, so it cannot tell a late line from a live one otherwise; the worker (W4) sends it.
`callsProcessingRooms` takes an optional `cursor` and answers
`{limit: 100, rooms: [...], cursor: <string, absent on the last page>}`; `callsProcessingLease`
takes `managerId`, `capacityTalkers`, `backlogSeconds` and `oldestLagMs` (W3 is built to these
names). Add `TestAdmissionLeaseOnAnotherManagersRoomIsBusy`: an admission lease on a room another
manager holds is refused `processing_lease_busy` across managerIds (W3's exclusivity rests on it).

### Task E10: The speech worker credential

**Files:** Create `component/auth/calls_worker.go`, `component/grpc/calls_worker_stream_interceptor.go`
and its test, `integrations/calls/worker_credential.go`, `integrations/calls/worker_credential_db_test.go`,
`docs/public/operate/auth/calls-worker-credential.md`. Modify `dsl/calls/{concepts,queries,mutations,builtins}.memql`
(`v1:calls:workerCredential`; `callsWorkerCredentialCreate`, `callsWorkerCredentials`,
`callsWorkerCredentialRevoke`), `component/memql/site_access_guards.go`, `memorynodes.LookupKeys`
(digest lookup) with its migration row, the processing builtins' authorization,
`cmd/memql-call-worker-bridge/{config,sdk,main}.go`, the app transport wiring that installs stream
interceptors, `CLAUDE.md` (authentication summary).

**Interfaces:**
- Produces: `type CallsWorker struct{ CredentialID, OwnerUserID string }` (no site: owner decision
  12 in the spec, 2026-12-01);
  `func ContextWithCallsWorker(ctx context.Context, w CallsWorker) context.Context`;
  `func CallsWorkerFrom(ctx context.Context) (CallsWorker, bool)`;
  `func NewCallsWorkerStreamInterceptor(resolve func(ctx context.Context, token string) (auth.CallsWorker, error), logger *slog.Logger) grpc.StreamServerInterceptor`
  (scheme `CallsWorker`, falls through on any other scheme, like `NewOperatorAwareStreamInterceptor`);
  `(i *Integration) ResolveWorkerCredential(ctx, token string) (auth.CallsWorker, error)`.
- Builtins `callsWorkerCredentialCreate(label)`, `callsWorkerCredentials()`,
  `callsWorkerCredentialRevoke(credentialId)`: a person's session holding the owner role on the
  stored role and `execute app:deployables/calls`; the operator credential, a connector and a run
  are refused.
- The engine refuses every construct but `callsProcessingRooms`, `callsProcessingLease` and
  `callsProcessingPublish` for a context carrying `CallsWorker`. The three accept it for any
  deployable whose `processingEnabled` is on, read fresh on every call as the deployment
  (`processingOperator` resolves the site under internal origin for a worker instead of under the
  caller, so the client boundary does not refuse a client account's deployable); processing off
  answers `processing_not_available`. A cluster owner keeps today's path, boundary included. The
  builtins' `@requiresCapability("execute", "app:deployables/calls")` must admit the worker
  context for these three only. A worker's lease owner is `worker:<credentialId>:<managerId>`.
- The bridge takes the credential in `MEMQL_WORKER_CALLS_CREDENTIAL` and sends
  `Authorization: CallsWorker <token>`; exactly one of it and `MEMQL_WORKER_OPERATOR_TOKEN` is set,
  or the bridge refuses to start.
- Docs: remove the "known limit, on a deployable in a client account" paragraph client approval
  added to `calls.md` (its commit cf3c7dce3) and say in the client-approval design record that the
  worker credential closed it.

- [ ] **Step 1: Failing tests:** `TestWorkerCredentialIsShownOnce`; `TestWorkerCredentialNeedsTheOwnerRoleInAPersonsSession`
  (refuses a developer, the operator credential, a connector and a run); `TestWorkerStreamRefusesEveryOtherConstruct`;
  `TestWorkerCredentialReachesOnlyDeployablesWithProcessingOn` (off answers `processing_not_available`;
  turning it off stops the next lease and publish); `TestWorkerProcessesAClientAccountDeployableWithoutAdmittingTheOperator`
  (the client-approval known limit, now passing; the cluster owner's own sign-in is still refused there);
  `TestRevokedCredentialStopsAtTheNextCall` and
  `TestExpiredCredentialStops` (Review Focus 4); `TestBearerSchemeNeverAcceptsAWorkerToken`;
  `TestMintRevokeAndFirstUseAreAudited`; bridge: `TestBridgeSendsTheCallsWorkerScheme`,
  `TestBridgeRefusesBothCredentials`, `TestBridgeReconnectsAfterTheStreamDrops`.
- [ ] **Step 2: Run** the calls db tests and
  `go test -count=1 github.com/znasllc-io/memql/component/grpc -run CallsWorker` and the bridge tests.
  Expected: FAIL.
- [ ] **Step 3: Implement.** Tokens are `mql_cwk_` plus 43 characters from `callrules.NewToken`;
  store `callrules.Digest(pepper, token)`; expiry at most 90 days; resolve reads fresh on stream open and
  on every processing call; the stream closes once the record says revoked or expired.
- [ ] **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit**, then request the security review the controller runs for a new credential class.

**Amendment (2026-12-06, Ruling 23).** The still capture's hidden sampler connection is bound to
a viewing, not a lease (`media_signal_auth.go`): the lease count and the reconcile exemption keep
the two apart. Before E10 the controller merges `main` again and reads the mint gate against main's
account switching.

### Task E11: Notices by email and Discord

**Files:** Create `integrations/calls/capacity_notices.go`, `capacity_notices_db_test.go`,
`app/calls_capacity_notices.go` (+ wiring test like `app/vendor_key_notices_wiring_test.go`). Modify
`dsl/calls/automations.memql` (`notifyCallsCapacity`, `@trigger(schedule="0 */5 * * * *", node="bff", lease="calls-capacity-notices")`;
`reportCallsCapacityMonthly`, `@trigger(schedule="0 0 15 20 * *", node="bff", lease="calls-capacity-monthly")`),
`dsl/calls/builtins.memql` (`callsCapacityReport`, `callsCapacityNotify`), `dsl/calls/logic.memql` if the
thresholds and wording live in a logic; `component/memql` (export
`func (e *MemQLEngine) NamedPrimaryOwner(ctx context.Context) (userID string, err error)` over
`namedPrimaryOwner`).

**Interfaces:**
- Produces: `type CapacityNotifier func(ctx context.Context, n CapacityNotice) error` and
  `(i *Integration) SetCapacityNotifier(n CapacityNotifier)` (vendor-key pattern);
  `type CapacityNotice struct{ Kind, Subject, Body string; Mention bool }`.
- `callsCapacityReport()` answers per dimension: peak and date now, within the near term and over the
  horizon; capacity; event counts since each kind's last notice; worker reports; credentials expiring
  within 7 days; and the look-ahead (the busiest day of each of the next 8 weeks).
- The DSL decides: running hot ahead (80%, again at 90% and 100%, or weekly), over capacity ahead
  (daily), at capacity now (hourly per dimension), transcription behind or unavailable (hourly),
  credential expiring (daily), and composes subject and body.
- `callsCapacityNotify(kind, subject, body, mention)` claims under gate `calls.capacity.notice.<kind>`,
  releases, sends the email (at most 4 a day besides the monthly report) to the named primary owner and
  stages the Discord post with `stageOutboundRequestToSecret` (`targetSecret` `calls.notify.discord`,
  internal origin), then records it; a failed send is tried again after 30 minutes. Mentions use the
  global variable `calls.notify.discordMention`.

- [ ] **Step 1: Failing tests:** `TestRunningHotNoticeOnceUntilItWorsens`; `TestOverCapacityAheadDaily`;
  `TestAtCapacityNowHourlyWithCounts`; `TestTranscriptionUnavailableAfterTwoMinutesWithoutALease`;
  `TestNoticeSentOnceAcrossTwoReplicas`; `TestEmailCapOfFourADay`; `TestDiscordRowNamesTheSecretNotTheURL`;
  `TestMonthlyReportCarriesTheLookAhead`; `TestNoPrimaryOwnerSettlesWithoutSending`; app:
  `TestCapacityNotifierIsInstalled`.
- [ ] **Step 2: Run.** Expected: FAIL.
- [ ] **Step 3: Implement** as above.
- [ ] **Step 4: Run.** Expected: PASS.
- [ ] **Step 5: Commit.**

**Amendment (2026-12-06, Ruling 23).** Notices report one capacity (Ruling 20) and name which
destination's envelope it is.

### Task E12: Agents and documentation

**Files:** Modify `component/calls/utcp*.go` (refusal fields in the agent schemas; manual version up
one minor), `docs/public/operate/calls.md` (Booked calls: a booking reserves capacity and money; Seats,
the lock and the line; Production media server: seats 160; Environment; Consented processing contracts:
the worker credential and talk load; Known limits: one media server, the ledger's repair passes),
`docs/public/operate/env-vars.md`.

- [ ] **Step 1: Failing test:** extend the UTCP manual test so an agent's start, schedule and join schemas
  carry `resource`, `alternatives`, `fitsNowMinutes` and `retryAfterSeconds`.
- [ ] **Step 2: Run** `go test -count=1 github.com/znasllc-io/memql/component/calls -run UTCP`. Expected: FAIL.
- [ ] **Step 3: Implement** the schema fields and the docs. Remove "A booking does not reserve time".
- [ ] **Step 4: Run.** Expected: PASS. Run the docs gates: `go test -count=1 github.com/znasllc-io/memql/docs/...`.
- [ ] **Step 5: Commit** (body names the UTCP version for the Callkey contract snapshot).

**Amendments (2026-12-06, Ruling 23 and owner decision 3).** The UTCP manual is at 2.14.0, so it
moves to 2.15.0; it carries only `utcp_version`, `manual_version` and `tools`, and policy lives in
`AgentPolicyDocument` (`/_memql/calls/agent-policy.json`). The private start and camera watch tools
(`component/calls/utcp_camera_watch.go`, served from `integrations/calls/utcp_camera_watch.go`)
carry the same refusal fields. The Callkey client pins the manual version, so engine and client
release together. calls.md's "Known limits of private rooms" says how a visit holds capacity (its
full size for its whole visit length; refused, never queued, for an agent's watch), and its camera
section says camera places are first come, first served: no booking, private visit or watch sets
one aside. The design record's environment table labels `MEMQL_CALLS_TRANSCRIPTION_TALKERS`
"(new, bff)"; every node parses it, so the label says so.

### Task E13: Whole-branch verification

- [ ] **Step 1:** `make test`. Expected: PASS.
- [ ] **Step 2:** The calls and memql database classes, as `scripts/ci/db-gated-packages.sh --trees`
  lists them, against `memql-testdb`, in the background. Expected: PASS within their budgets.
- [ ] **Step 3:** The go-checks lanes the repository memory names before a push (sdk-gen-check,
  gitleaks, module integrity, the tag lanes) and `go build -tags <type> .` for every node type.
- [ ] **Step 4:** The transcripts stream's `TestCallsNeverReachAVendorSpeechOrModelProvider` passes and
  names no new file.
- [ ] **Step 5:** Hand the branch head to the controller for the whole-branch review and landing.
