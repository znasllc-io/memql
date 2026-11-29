# Review invitation polling

This adds a bounded operator control; it does not alter invitation eligibility,
review moderation, request locking or delivery retries.

## Admission and expiry

The consuming package declares a minute cron on `node="agent"` with
`@mode(single)` and calls `reviewsPollDueRequests()`. The existing scheduler
placement lease selects the agent replica. This builtin takes a short shared
PostgreSQL gate, reads the singleton `reviews:invitationPolling:cluster` fresh,
and admits the existing `reviewsSendDueRequests()` scan only when due.

Normal admissions are 15 minute slots apart. An operator may select an integer
interval from 1 through 14 minutes and an integer duration from 1 through 1,440
minutes. Five hours (300 minutes) is an example, not a minimum. The server writes
the start and absolute expiry timestamps. An override is active only while
`startedAt <= serverNow < expiresAt`, with a valid interval and a duration no
longer than 24 hours. At the exact expiry instant, the interval is already 15.
Invalid saved override data also resolves to 15; an unreadable admission clock
or storage error refuses the scan.

The persisted `lastStartedAt` is the UTC minute slot of the last admission.
Minute precision prevents small cron callback timing differences from skipping
an entire interval. Override timestamps retain full server precision. The first
heartbeat with no recorded admission can scan immediately. Later scans become
eligible at that stored slot plus the effective interval; heartbeat delivery,
executor availability and ongoing work can delay execution. A status response's
`nextEligibleAt` is an eligibility time, not a dispatch guarantee.

Expiry requires no cleanup write, browser timer or restart hook. Each admission
uses server time and persisted state, so closing the UI, restarting an agent or
changing the elected replica does not extend an override. Expired timestamps
remain available to explain the return to normal operation.

## Cancellation and concurrent work

`reviewsCancelPollingOverride()` writes `intervalMinutes=0`, the durable normal
mode marker, while preserving the last admission slot. The status response
immediately reports 15 minutes. Historical start/expiry fields may remain in the
engine's merged row, but the normal marker suppresses them in the effective
status so cancellation never later appears as expiry. Starting a new override
writes fresh server timestamps and is a new explicit operator action.

The shared gate serializes start, cancel and scan admission across independent
providers. Every write carries the version read under that gate; a stale writer
cannot overwrite a later cancellation. The gate is released before scanning
orders, so cancellation does not wait for an ongoing scan or an email provider.
An already admitted scan may finish. Subsequent admissions use the 15-minute
interval from the previous admission slot. Cancelling does not disable review
requests, retract an invitation or cancel a provider submission.

The admission phase has a ten-second context; the existing gate acquisition
limit is shorter. A failure does not enter the order scan. A successful claim
followed by scan failure retains that claim; the next interval retries through
the existing three-day order window and request idempotency path. Local
`@mode(single)` continues to refuse overlapping fires. The admission gate
deduplicates concurrent claims for the same interval; it is not a scan-wide
lease. Across a leadership change an older admitted scan can still finish while
a later eligible scan starts, and the unchanged per-request gates and delivery
receipts protect individual invitations.

## Authority and API

`reviewsPollingStatus()`,
`reviewsStartPollingOverride(intervalMinutes, durationMinutes)` and
`reviewsCancelPollingOverride()` require a signed-in cluster operator, checked
before any row read or write. Business moderators cannot use these APIs.
`reviewsPollDueRequests()` requires internal origin. The singleton is
`@serverWritten`, cluster-owned, and persisted by a `@serverOnly` mutation, so
neither direct insertion nor direct mutation is a client bypass.

Successful operator responses include `mayManage`, `defaultIntervalMinutes`,
`intervalMinutes`, `overrideActive`, `overrideIntervalMinutes`, `startedAt`,
`expiresAt`, `lastStartedAt`, `nextEligibleAt` and `serverNow`. Timestamps are UTC
RFC3339 strings, empty when absent. This control governs the cluster-wide scan
of configured stores, separately from a store's whole-day eligibility delay.

## Workload arithmetic and validation

A healthy minute heartbeat attempts 1,440 small gate/read checks per day. Normal
15-minute admission allows approximately 96 expensive scans per day; a one-minute
override permits up to 1,440. Polling writes the admission row when it admits a
scan, plus operator start/cancel writes; skipped checks do not write. Status reads
from the operator UI are additional. Longer scans or missed heartbeats reduce
admissions. These are scheduling counts, not measured SQL statements, latency,
CPU, monetary cost or a benchmark. The underlying scan still revisits the
rolling three-day eligible-order window.

`polling_test.go` covers bounds, permission-before-storage, exact expiry,
cancellation, restart with shared state, independent concurrent providers,
callback jitter, invalid data and failures. `polling_db_test.go` uses two real
engines with separate caches and gate pools against an isolated test database.
It verifies persistence, fresh reads, concurrent claims, cancellation and expiry,
version fences and client-write refusals. Its scan settings source is empty, so
no order or email transport is reached. These tests do not establish production
performance or deployment behavior.
