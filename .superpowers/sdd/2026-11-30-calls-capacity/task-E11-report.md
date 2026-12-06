# Task E11 report: capacity notices by email and Discord

Commit 838d97a51 on claude/capacity.

## Implemented
- integrations/calls/capacity_notices.go: CapacityNotice, CapacityNotifier, SetCapacityNotifier, ErrNoCapacityNoticeRecipient; callsCapacityReport (per-dimension now/near/far/ahead peaks with day, capacity, events since last at-capacity notice, last-notice ages, transcription (worker reports, uncovered transcribed rooms, behind events), credentials ending in 7 days, 8-week look-ahead, destination "default"); callsCapacityNotify (kind gate calls.capacity.notice.<kind>, claim, release, send, record; 4-minute dedupe, 30-minute retry, 4 emails/day cap excluding monthly, settle on no recipient, Discord staged via stageOutboundRequestToSecret with CALLS_NOTIFY_DISCORD, mention from CALLS_NOTIFY_DISCORD_MENTION).
- dsl/calls/logic.memql (new): thresholds, cadences, wording. automations.memql: notifyCallsCapacity, reportCallsCapacityMonthly. builtins.memql: the two builtins.
- Migration 20261206030000 (notice log, claims); embed inventory +2.
- component/memql NamedPrimaryOwner; emailsender.SendCapacityNotice; app/calls_capacity_notices.go wiring; SDK regenerated.
- vendor gate: one identifier entry (stageOutboundRequestToSecret, with reason). No file exempted.
- docs/public/operate/calls.md "Capacity notices".

## Tests (all pass)
Ten named DB tests in capacity_notices_db_test.go (incl. two-replica and a source check that the automations call what the test pass runs), app TestCapacityNotifierIsInstalled (+ no-engine test), vendor gates (3 tests), dslconformance, component/database/..., calls tests matching Capacity/Repair/Audit/Reconcile/WorkerCredential etc., make sdk-gen-check, make concept-snapshot unchanged.

## TDD honesty
Tests were written AFTER the implementation (design needed discovery of the logic runner and report shape); no RED capture. First test runs did fail and exposed three real defects, fixed: claim vs record equal-instant ambiguity, events counted at the notice instant, Discord body HTML-escaped.

## Deviations / concerns
- callsCapacityNotify takes an optional `level` int (stored for the "worsens" cadence).
- Tests run the notice logics through the engine's logic runner and a Go replica of the automation body; the automation itself is not executed (source-checked only).
- "Transcription unavailable" counts any transcribed room hold with no live lease for 2 minutes (silent calls can false-positive; documented).
- Trailer uses Sonnet 5.5 per the session attribution rule, not the brief's Opus text.
- No NamedPrimaryOwner DB test (thin wrapper over a tested function).
- The test that seals CALLS_NOTIFY_DISCORD leaves a fake sealed secret in the test database.
- Hot level that falls and rises waits for the weekly repeat unless it exceeds the last level told.

## Fix round 1

DSN for all runs: `MEMQL_REQUIRE_DB=1 MEMQL_DATABASE_DSN=postgres://memql:memql_dev@127.0.0.1:55432/memql_capacity?sslmode=disable`. No DSL, builtin or logic signature changed, so dslconformance and `make sdk-gen-check` were not rerun.

1. Behind key. `transcriptionReport` now reads `transcription_behind:talk_load` (`behindDimension`). Test `TestTranscriptionBehindEventsReachTheReportAndTheNotice` records through `noteDroppedRange`, then checks the report, the `behind` decision and the body. Red on 838d97a51's capacity_notices.go:
```
    --- FAIL: TestTranscriptionBehindEventsReachTheReportAndTheNotice
        	            	expected: int(1)
        	            	actual  : float64(0)
        	Test:       	TestTranscriptionBehindEventsReachTheReportAndTheNotice
        	Messages:   	the recorded event was not counted
FAIL
FAIL	github.com/znasllc-io/memql/integrations/calls	7.580s
```
2. Real automations. `runShipped` loads the shipped automation with `automations.NewLoader`, runs it with `automations.NewExecutor` and the real step registry, and asserts status `completed`. Tests `TestTheShippedNoticeAutomationSendsThroughTheEngine` and `TestTheShippedMonthlyAutomationSendsTheReport`. `runPass` stays (cadence tests move the clock between passes); its comment says so. Mutation (`noticeAutomation` renamed to `notifyCallsCapacityX`):
```
--- FAIL: TestTheShippedNoticeAutomationSendsThroughTheEngine (3.49s)
    capacity_notices_db_test.go:558: 
        	Error Trace:	/Users/znas/projects/memql/.claude/worktrees/capacity/integrations/calls/capacity_notices_db_test.go:545
        	            				/Users/znas/projects/memql/.claude/worktrees/capacity/integrations/calls/capacity_notices_db_test.go:558
        	Error:      	Received unexpected error:
        	            	function "callsCapacityReport" execution failed: The capacity report is a cluster owner's, so a run cannot make it.
        	Test:       	TestTheShippedNoticeAutomationSendsThroughTheEngine
FAIL
FAIL	github.com/znasllc-io/memql/integrations/calls	4.972s
FAIL
```
3. Shared cap gate. Every kind takes `calls.capacity.notice.emailcap` in the same `s.gates` call as its own and holds both through send and record. `TestTheEmailCapHoldsAcrossKindsOnTwoReplicas` (day at 3, two kinds, two Service instances, 400 ms sends). Red on the old file:
```
        	Error:      	Not equal: 
        	            	expected: 1
        	            	actual  : 2
        	Test:       	TestTheEmailCapHoldsAcrossKindsOnTwoReplicas
        	Messages:   	the day went past four mails: [hot:seats] [hot:calls]
FAIL
FAIL	github.com/znasllc-io/memql/integrations/calls	5.060s
FAIL
```
4. Failed send and Discord: not decoupled. Posting on failure would repeat at each 30-minute retry (new claim id each time), and a Discord-only record would stop the mail retry. Documented beside the code and in calls.md ("Known limit"). No test (behavior unchanged).
5. Discord test: cleanup removes the sealed `CALLS_NOTIFY_DISCORD` secret and the staged row; the scan is restricted to concept `v1:platform:outboundRequest`. Red: after the OLD test the DB held 1 secret row (`red5.txt`: 1); after the new test 0.
6. `TestNamedPrimaryOwnerAnswersOnlyTheNamedActiveOwner` (component/memql). Mutation (owner-role check changed to admin):
```
--- FAIL: TestNamedPrimaryOwnerAnswersOnlyTheNamedActiveOwner (3.93s)
    account_stand_in_db_test.go:338: 
        	Error Trace:	/Users/znas/projects/memql/.claude/worktrees/capacity/component/memql/account_stand_in_db_test.go:338
        	Error:      	Not equal: 
        	            	expected: "primary-owner"
        	            	actual  : ""
        	            	
        	            	Diff:
        	            	--- Expected
```
Green runs: integrations/calls notice/capacity/transcription tests ok (164.6s), vendor gates ok, `component/memql -run TestNamedPrimaryOwner` ok, `app -run CapacityNotice` ok.

## Fix round 2

Change: no gate is held across the mail. Under the kind gate plus the shared cap gate (one s.gates call) the notice is claimed and its place in the day count is reserved (a log row); the gates are released; the mail is sent under a 30 s bound (noticeSendTimeout); the outcome settles the row (or deletes it on a failed or timed-out send). Discord staging (a DB write) stays after the send, outside the gates, so the failed-mail limit is unchanged. Comments and calls.md updated.

Tests: TestAHungMailSendHoldsNoGate (other kind not delayed; two calls gate slots still available while a send hangs), TestATimedOutSendGivesItsPlaceBackAndIsRetried; TestTheEmailCapHoldsAcrossKindsOnTwoReplicas stays green.

Red on f33954016 (its capacity_notices.go plus a noticeSendTimeout stub so the tests compile):
```
--- FAIL: TestAHungMailSendHoldsNoGate (9.40s)
    capacity_notices_db_test.go:686: 
        	Error Trace:	/Users/znas/projects/memql/.claude/worktrees/capacity/integrations/calls/capacity_notices_db_test.go:384
        	            				/Users/znas/projects/memql/.claude/worktrees/capacity/integrations/calls/capacity_notices_db_test.go:686
        	Error:      	Received unexpected error:
        	            	Someone else is changing this at the same moment. Try again in a moment.
        	Test:       	TestAHungMailSendHoldsNoGate
--- FAIL: TestATimedOutSendGivesItsPlaceBackAndIsRetried (6.25s)
    capacity_notices_db_test.go:717: 
        	Error Trace:	/Users/znas/projects/memql/.claude/worktrees/capacity/integrations/calls/capacity_notices_db_test.go:384
        	            				/Users/znas/projects/memql/.claude/worktrees/capacity/integrations/calls/capacity_notices_db_test.go:717
        	Error:      	Received unexpected error:
        	            	Someone else is changing this at the same moment. Try again in a moment.
        	Test:       	TestATimedOutSendGivesItsPlaceBackAndIsRetried
FAIL
FAIL	github.com/znasllc-io/memql/integrations/calls	16.660s
FAIL
```

Green after (go test -v -run ... ./integrations/calls/, DSN memql_capacity):
```
--- PASS: TestRunningHotNoticeOnceUntilItWorsens (5.13s)
--- PASS: TestOverCapacityAheadDaily (1.07s)
--- PASS: TestAtCapacityNowHourlyWithCounts (1.06s)
--- PASS: TestNoticeSentOnceAcrossTwoReplicas (0.53s)
--- PASS: TestEmailCapOfFourADay (0.28s)
--- PASS: TestDiscordRowNamesTheSecretNotTheURL (0.47s)
--- PASS: TestMonthlyReportCarriesTheLookAhead (0.28s)
--- PASS: TestNoPrimaryOwnerSettlesWithoutSending (0.50s)
--- PASS: TestTheShippedNoticeAutomationSendsThroughTheEngine (1.15s)
--- PASS: TestTheShippedMonthlyAutomationSendsTheReport (0.44s)
--- PASS: TestTranscriptionBehindEventsReachTheReportAndTheNotice (0.55s)
--- PASS: TestTheEmailCapHoldsAcrossKindsOnTwoReplicas (0.68s)
--- PASS: TestAHungMailSendHoldsNoGate (0.25s)
--- PASS: TestATimedOutSendGivesItsPlaceBackAndIsRetried (0.55s)
ok  	github.com/znasllc-io/memql/integrations/calls	13.948s
```

## Fix round 3

1. Release and settle run under context.WithoutCancel(ledger) with a 5 s bound (noticeOutcomeTimeout). Test TestACancelledParentStillGivesItsPlaceBack. 2. A reservation is `pending` (new migration 20261206040000, count 250 to 252 in embed_inventory_test.go); a pending row older than abandonedAfter (send bound + 60 s) is reaped: out of the cap, its claim no longer holds the kind, sent again. Test TestAnAbandonedReservationCountsAsFailed. Comments and calls.md state this one rule; the "could miss that mail" limit is gone.

Red on 3340f4ca6 (its capacity_notices.go, same tests, DSN memql_capacity):
```
        	Error:      	Received unexpected error:
        	            	That did not complete. Reload to see where it stands, and try again.

        	Messages:   	the release failed under the cancelled context
--- FAIL: TestACancelledParentStillGivesItsPlaceBack (3.65s)
=== RUN   TestAnAbandonedReservationCountsAsFailed

        	Error:      	Not equal: 
        	            	expected: true
        	            	actual  : false
        	Test:       	TestAnAbandonedReservationCountsAsFailed
        	Messages:   	an abandoned reservation held its kind: map[reason:recent sent:false]
--- FAIL: TestAnAbandonedReservationCountsAsFailed (0.37s)
FAIL
FAIL	github.com/znasllc-io/memql/integrations/calls	4.944s
FAIL
```

Green after (go test -v -run <the notice, cap, hung, timeout, cancel, abandoned and shipped tests> ./integrations/calls/):
```
--- PASS: TestRunningHotNoticeOnceUntilItWorsens (6.88s)
--- PASS: TestOverCapacityAheadDaily (1.87s)
--- PASS: TestAtCapacityNowHourlyWithCounts (1.72s)
--- PASS: TestTranscriptionUnavailableAfterTwoMinutesWithoutALease (2.38s)
--- PASS: TestNoticeSentOnceAcrossTwoReplicas (0.99s)
--- PASS: TestEmailCapOfFourADay (0.46s)
--- PASS: TestDiscordRowNamesTheSecretNotTheURL (0.72s)
--- PASS: TestMonthlyReportCarriesTheLookAhead (0.58s)
--- PASS: TestNoPrimaryOwnerSettlesWithoutSending (1.33s)
--- PASS: TestTheShippedNoticeAutomationSendsThroughTheEngine (2.24s)
--- PASS: TestTheShippedMonthlyAutomationSendsTheReport (0.68s)
--- PASS: TestTranscriptionBehindEventsReachTheReportAndTheNotice (1.07s)
--- PASS: TestTheEmailCapHoldsAcrossKindsOnTwoReplicas (1.06s)
--- PASS: TestAHungMailSendHoldsNoGate (0.51s)
--- PASS: TestATimedOutSendGivesItsPlaceBackAndIsRetried (0.83s)
--- PASS: TestACancelledParentStillGivesItsPlaceBack (0.62s)
--- PASS: TestAnAbandonedReservationCountsAsFailed (0.55s)
ok  	github.com/znasllc-io/memql/integrations/calls	25.503s
```

Also: embed_inventory_test.go counts were stale from E10 (database +2, dsl +1) and are corrected to the measured 254 and 537; TestEmbeddedFileCountsAreStable passes.
