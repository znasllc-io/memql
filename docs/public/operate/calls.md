---
title: Calls
audience: public
status: stable
area: operate
sinceVersion: 0.31.40
owner: znas
description: Video calls on a deployable -- how a call works, turning calls on, the routes a page calls, the media servers calls take place on, and what to check when a call fails.
---

# Calls

A deployable can hold video calls. A person with a key starts a call or books one and
shares its link, and whoever opens the link joins it, with no sign-in and no MemQL
account. A call's video and sound travel between each participant's browser and a media
server (LiveKit), never through MemQL: MemQL decides who may take a seat, hands each
participant a short-lived pass, drives the server through its control API, and hears
what happens on it through the server's webhooks (the `livekit` source of
[inbound delivery](inbound-delivery.md)).

Calls are off on every deployable until an operator turns them on
([Turning calls on for a deployable](#turning-calls-on-for-a-deployable)). The media
servers are outside the cluster in every installation: locally three containers beside
k3d ([The local media server](#the-local-media-server)), and for a cloud installation a
rented server ([Production media server](#production-media-server)). How the edge serves
a calls deployable -- its routes, their budgets, the session cookie and the page
policy -- is in [Calls on a deployable](site-hosting.md#calls-on-a-deployable).

## How a call works

### Keys, sessions, links and passes

- **A key** opens calls on one deployable: `ck_` and 28 symbols of Crockford base32 (no
  `i`, `l`, `o` or `u`, and case does not matter), the last two a checksum that catches
  any one mistyped symbol and any two swapped neighbours. MemQL stores only a keyed
  digest of it (HMAC-SHA256 under the cluster's key pepper), so a key is shown once, when
  it is minted, and a lost key is replaced, never recovered. A key belongs to the
  deployable's owner, whoever minted it, and is `active`, `frozen` (it opens no new call)
  or `banned`.
- **A session** is what a browser holds: a key's, opened by unlocking the key, or a
  seat's, opened by a first join through a call's link. It rides the
  `__Host-memql_calls` cookie (`HttpOnly`, `Secure`, `SameSite=Strict`, `Path=/`), lasts
  a day, and opens nothing on any other deployable. A session is not a MemQL identity: it
  carries no JWT, opens no stream and reaches no other route. Leaving a call does not end
  it: a key holder starts the next call on it, and a guest who hung up comes back on the
  same seat.
- **A call's two links** are handed out once, when the call is started or booked: the
  guest link `https://<host>/#j=<guest token>`, and the host link, which adds
  `&h=<host token>`. `<host>` is the deployable's live custom domain when it has one, and
  its own hostname otherwise. The tokens are in the fragment, so no server log and no
  `Referer` carries them, and a page joins with one of them: the host token alone for a
  host link.
- **A pass** is what a participant connects to the media server with: a LiveKit token
  for one seat in one room, signed with the server's key pair and good for `passTtl`
  (120 seconds) to connect with. A person's pass grants the microphone, the camera, the
  screen share and its sound, and never the right to rename itself. New relay-enabled
  rooms explicitly disable peer data publishing; bounded application messages use the
  native relay below. Existing room/token grants are not silently upgraded or revoked.
  A previously issued pass may still reconnect, and LiveKit can refresh token lifetime:
  native seat reconciliation is not immediate transport revocation.

### Ephemeral application messages

New rooms carry `callkey.application.v1`. Their participant tokens explicitly set
`canPublishData:false`, including agent and avatar seats. The general `MintPass` API
keeps its prior contract for unrelated consumers; existing rooms keep their old grants.
A client must fail closed when `session.messages.available` is false and explain that
legacy calls need a new call to use the relay. Do not terminate or recreate a user's
call automatically. Already issued JWTs are not retroactively invalidated.

The browser uses `POST /_memql/calls/messages`; an agent uses `callkey_message` with
explicitly approved `message` scope. Both accept only current `roomId`, media `identity`,
positive integer `sequence`, and one closed variant: `kind:"chat"` with plain `text`,
`kind:"reaction"` with an exact catalog `reaction`, `kind:"hand"` with `raised`,
`kind:"signal"` with `raised` and, when raising, one `signal`, or `kind:"clear"` with a
list of `signals` and an optional `target` ([signals](#signals-and-who-may-lower-them)).
Chat allows 2000 UTF-16 units / 8000 UTF-8 bytes; controls except tab/newline are refused.
The immutable reaction catalog is available at `/reaction-identifiers.json`; its
SHA-256 is advertised in `application_messages` at `/_memql/calls/agent-policy.json` and in session capabilities.
There are no arbitrary topics, recipients, claimed sender names, or message history API.

An admission has one shared sequence across these variants. Use exactly
`messages.nextSequence`. The server attributes the event to the current native seat
and selects current admitted recipients, excluding known revoked credentials/grants.
Recipients are an authorization snapshot, not a replacement for transport revocation.
The room and sender gates remain held through a bounded two-second provider send.
Per-admission limits are one chat/second, one reaction/second, and one hand change, one
signal change and one clear per 400 ms.
Shared version-fenced counters allow at most 20 attempts/second per room and 32/second
per media server, with respectively 2 MiB and 8 MiB of payload multiplied by recipient
count in each one-second window. A conflict or uncertain counter write can spend quota
without delivery; it never grants additional quota. Counter conflicts retry at most
three times and otherwise refuse without fanout. Provider packets are capped at 10 KiB.

A native opaque attempted receipt is persisted before provider I/O. `published` means
the provider accepted the send, not that every participant received it. A timeout returns
`delivery_uncertain`; retry only the same sequence and exact body. `duplicate` means
that this attempt was already recorded and is **not** delivery confirmation. No duplicate
redispatch occurs. `stale` requires a fresh session snapshot; `rate_limited` supplies
`retryAfterMs` and HTTP `Retry-After`. `unavailable` and `delivery_uncertain` use HTTP 503,
`stale` uses 409 and `rate_limited` uses 429. An explicit new user intent may use a fresh
sequence after reconciling the current session; automatic new-sequence retry is unsafe.

The fixed data topic and protocol are `callkey.application.v1`. Packet `publishedAt`
and `expiresAt` are Unix seconds with a 30-second lifetime. Trust only a genuine server
packet: in the pinned browser SDK the participant object must be absent **and** the
raw sixth callback identity must be exactly the empty string. Unknown peer identities
can also have an absent participant object, so that check alone is insufficient.
Deduplicate the server `eventId`. The session's `hands` and `handSequences` expose
current identities and their last native hand sequence, including lowered hands;
ignore a delayed hand event at or below its snapshot sequence. `observedAt` is Unix
milliseconds. A fresh admission has fresh identity, receipt and sequence.

#### Signals and who may lower them

A signal is a standing statement a participant makes without speaking. The vocabulary
is closed (`component/calls/signals.go`): `hand` (wants to speak), `yes` and `no` (an
answer to a question asked aloud), `done` and `more_time` (progress on a task), `help`,
`slower`, `cannot_hear`, `away` and `flag` (marks this moment for a look). A signal
grants nothing: it opens no microphone, moves no step and admits nobody.

- **A person holds a raised hand and one other signal at once.** The hand keeps its own
  kind, which every earlier client and agent already speaks. `kind:"signal"` with
  `raised:true` names the signal; raising the one already held keeps its place, and
  raising another replaces it and takes a new time. `raised:false` names no signal and
  lowers whichever is held.
- **The room reads one order.** `session.messages.handRaisedAt` gives each raised hand's
  time, and `session.messages.signals` lists `{identity, signal, raisedAt}` first raised
  first, in Unix milliseconds on the server's clock. Raising a raised hand again does not
  move it. `signalSequences` is each member's last signal message, raised or lowered, and
  orders a delayed packet against a read exactly as `handSequences` does for hands. A
  packet's own times are whole seconds, so two raised within one second are ordered by
  the next read.
- **Only whoever runs the call lowers what another person holds.** `kind:"clear"` is
  accepted from a host seat or from the seat the room's skill names as its facilitator, a
  person or an approved agent, and refused `message_clear_not_allowed` from anybody else
  without spending a sequence. It names the signals to lower (`hand` names raised hands)
  and optionally one `target` identity; with no target it lowers them for everybody in the
  call, the sender included. A target who holds none of them, or who has left, changes
  nothing. The change is made to each holder's receipt inside the room gate every message
  holds, and the holder's own sequences are left as they are: the next read is what tells
  every client the signal is down, and the `clear` packet lets a client show it at once.
- **A skill names the signals its call offers** in `definition.signals`
  ([skills](#skills-workflow-controls-and-resource-publication)). The list is what a room
  shows, not what the relay accepts: a signal is as harmless as a chat line, so the relay
  admits any signal in the vocabulary and a client draws the ones the running skill offers.
- Nothing lowers a signal on its own. It stays until its holder lowers it, somebody running
  the call clears it, or the holder leaves the call.

Regression tests: `TestMessageRelaySignalsAndTheFacilitatorsClear` and
`TestMessageRelayHandsKeepTheOrderTheyWereRaised` (`integrations/calls/messages_db_test.go`),
`TestApplicationMessageValidationOfSignalsAndClear` (`component/calls/signals_test.go`).

Message text and reactions exist only in process/provider memory, never DSL rows or
run journals. Each admission's compact receipt stores keyed body/event digests, the
last attempted sequence, rate timestamps and the current hand and signal state (at most
1024 bytes of receipt JSON). Hand and signal changes do not append seat versions. Old receipt and shared counter
versions have a one-hour retention policy; latest receipt metadata remains through an
immutable deadline 25 hours after room opening. Sending stops by hour 24 or any earlier
call deadline. Scheduled maintenance then removes **all** receipt versions in bounded
256-row transactions, retaining the latest until the final batch. Counter latest versions
also expire after one hour. Maintenance delay delays physical reclamation; it cannot
reset an active admission or reopen an expired room. A missing active receipt fails
closed. Database indexes, WAL and backup overhead remain deployment capacity costs.

A dedicated pinned LiveKit 1.13.7 fixture verified raw `RTCDataChannel.send` user packets,
stream headers and stream chunks are not delivered from restricted tokens, while an
allowed control and native `SendData` still work. This closes accepted application-message
and recipient-fanout bypasses. It does **not** establish hostile ingress-byte/CPU shaping,
per-publisher AV bitrate ceilings, or revocation of old media tokens; those remain
separate qualification gates.

### Seats, the lock and the line

Every participant takes a seat in the call's room. A join is decided against the room and
its media server, in this order:

1. A call that has ended refuses it (`call_ended`).
2. The attempt counts toward the room's join rate, `roomJoinsPerMinute` (30) a minute, a
   rejoin and a refused attempt included; past that it is refused (`rate`, answered
   `429`), and nothing else is decided.
3. A seat a host removed is refused (`removed`). A session already seated in the call
   rejoins on its own seat with a fresh pass, counted against no room or server limit,
   and one waiting to come in keeps its place. A session seated in another call still
   open is refused (`in_another_call`).
4. A room holds `maxPeople` people (8) and `maxAgents` agents (2); past that a join is
   refused (`room_full`, `agent_seats_full`), a host's too.
5. In a locked call a newcomer waits (`wait`, reason `locked`) until a host admits them
   or unlocks the call.
6. A media server carries the seats `MEMQL_CALLS_MEDIA_SEATS` gives it, across every call
   on it. With none free, a join takes a place in the server's line (`queue`, reason
   `capacity`). A call whose opener still waits for the capacity ledger lets nobody in
   ([Opening a call holds capacity](#opening-a-call-holds-capacity)): every join waits
   with the opener, in the same line. The line drains by class -- people joining a call already running, then
   booked calls that are due, then new calls -- and by arrival within a class. A waiter
   polls (`GET /queue`) every `queuePoll` (3 seconds), keeps its place for
   `queueEntryTtl` (10 minutes) after its last poll, and is let in on its own poll, the
   only answer that can carry its pass. A waiter whose call is locked while it holds a
   place keeps its arrival, and the place comes back when the lock lifts; one that waited
   behind the lock from the start joins the back of the line then.

A host passes the lock -- the key holder who started the call, anyone who joins with its
host link, and a seat a host admitted -- and is decided against the room's size and the
server's seats as anybody else is. One key holds one call at a time: a start is refused
while a call of the key is open (`key_in_call`).

**Every join records an adult's declaration and accepted terms version.** The
participant selects adults only, or children present with an explicit supervision
and authority acknowledgment. Legacy confirmations without a participation scope
still require the adults-only declaration. The acknowledgment is not evidence of
parental/school authority or legally sufficient child consent. An unattended child
account and a complete child-safety processing system are not implemented here.

**A join into a transcribed call also carries the transcript agreement**: the
version of the transcript notice the person agreed to, every join, the host's start
and every rejoin included (see [Transcribed calls](#transcribed-calls)).

**Every pass is handed out once its call's media room is open.** The media server opens no
room a connection names (`room.auto_create` is off), and it can lose a room a call still
holds: it closes one that has stayed empty, and forgets them all when it restarts. So
MemQL opens the call's media room again, with the call's limits (`maxPeople` +
`maxAgents` + 1 connections), before it hands out each pass, and everybody who reconnects
after a restart gets a room that exists. A media server that cannot open the room hands
out no pass, and the seat keeps its place for the next ask.

### Opening a call holds capacity

Opening a call takes its share of the capacity ledger (`calls_capacity_holds`, the ledger
[bookings hold](#booking-holds-capacity)) before its room is written, under the cluster-wide
admission gate every booking decision holds, so two replicas never both take the last of
it. **The ledger is the one limit on how many calls are open and how many seats they
take**: the seats of every media server not removed, the speech worker's talk load
(`MEMQL_CALLS_TRANSCRIPTION_TALKERS`) and, on a deployable whose commerce is on, the
admission envelope's `MAX_OPEN_CALLS` and `MAX_PARTICIPANTS`
([Admission configuration](#admission-configuration)). Commerce admission decides money
only: the call budget and the business reserve. A deployable's limits are read for each
decision; an envelope that is invalid or stale refuses the decision with its own reason
and is never read as "no limit".

**What a call holds**, from its opening for its length:

- a configured call: its configuration's seats, one call and, when transcribed, its talk
  load, for its configured minutes;
- a call with no configuration: the deployable's room (`maxPeople` plus `maxAgents`
  seats) and one call, for its booking's length when it is a booked call, 180 minutes for a
  usage preview, and otherwise a day. Such a call has no end of its own, so the hold repair
  keeps its hold ahead of it while the room is open (see "Keeping the ledger true" below);
- a private room's visit: its configuration's seats (its `ParticipantLimit`) and one call.

The hold goes after the room row says the call ended; a removal that fails is logged.
Stopping a call's transcript sets its talk load to 0 for the rest of the call. Both are
best effort for the same reason: a hold left behind over-counts until the repair pass
removes it ([Keeping the ledger true](#keeping-the-ledger-true)), and never lets more in
than the ledger carries.

**A booked call always opens.** Its booking has held its time since it was made, so what
filled the pool since (a server's seats lowered, another booked call opened late) is no
reason to refuse the call its booking promised. Its room's hold replaces the booking's:
written before the room, the booking's removed after. A call opened late still runs its
whole length from its opening, so its hold can reach past the booked end; when that part
does not fit beside the other holds, the hold is written anyway and marked `overrun`, and
an `overrun` capacity event is counted for the dimension that was short. A booked call is
still refused for money or admission, by the checks before this one.

**An instant start gets one of four answers:**

1. **Larger than the whole installation** (it would not fit with nothing else running):
   `409` `capacity_full` with `resource`. No wait would let it in, so it is not queued.
   When talk load alone is short and the call is transcribed, the one alternative is the
   same call now without transcription.
2. **It fits** for its whole length beside the holds and the claims of the openers
   waiting ahead of it: its hold is written before its room, and it starts as before.
3. **It fits now, but only for a shorter call** (10 minutes or a multiple of 15):
   `409` `capacity_reserved` with `resource`, `fitsNowMinutes`, up to three
   `alternatives` (the next 15-minute steps at which the whole call can be booked, its
   hold opening ten minutes early) and `retryAfterMs`. Nothing is opened or held. A
   private visit and an agent's camera watch cannot be booked and take their length from
   the saved room, so they are offered the next times the whole visit fits if it is started
   then, and never a shorter configuration. A call with no configured length is offered no
   `alternatives`, `retryAfterMs` alone (below).
4. **Nothing is free for even 10 minutes**: the room opens with no hold, marked
   `capacityWaiting`, and its opener waits in the capacity line (`queue`, reason
   `capacity`, `resource` naming what is short, `position`, `retryAfterMs` and up to three
   `alternatives`, the next times the whole call fits: below). A `start_waited` capacity
   event is counted once, at the opening, never on a poll. An agent's camera watch is the
   exception: nobody would wait for it, so it is refused `409` `capacity_full` with
   `retryAfterMs`, and it opens nothing and sets nothing aside (the agent's delegated
   operation stays reserved for a retry of the same operation).

A plain start answers the wait in its own reply. A configured start and a private visit
answer through the opener's poll that follows, with the same fields. An owner entering a
visit waits like any opener.

**What a waiting opener is offered.** The opener's own answer, at the opening and on every
poll of its own, carries up to three `alternatives`, each `{startsAt, minutes,
transcription}` as on a capacity refusal: the next times its whole call fits, searched as a
refusal's are, in 15-minute steps over the next 14 days and never past the deployable's
`scheduleHorizon`, beside every hold the search can meet and what the openers ahead of it
in the line would take. A call that can be booked is offered the times it can be booked,
its hold opening ten minutes early as a booking's does; a private visit, which cannot be
booked, is offered the times its whole visit fits if it is started then. The holds are read
once the decision is made and its gates released, so an offer can be a moment out of date,
and a booking made from one is judged again. When they cannot be read, the answer carries
no `alternatives` and is otherwise the same. Nobody else's answer carries any, and neither
does an opener the ledger has room for that waits only for a media seat (below).

**A call with no configured length is offered no times**, on its `capacity_reserved`
refusal and on its waiting answer, which carry `retryAfterMs` alone. Such a call (a plain
start, with no configuration) holds a day, or a usage preview's 180 minutes: a length
nobody chose, and a day is longer than any call a deployable lets anybody book
(`maxScheduledMinutes`, 480 minutes by default), so times to book it at would name a call
the booking refuses.

**Starting without transcription instead.** `resource` names the first dimension that is
short over the call's whole length, asking seats first, then calls, then talk load, so a
`talk_load` wait means the seats and the calls fit. The first alternative offered to such
an opener of a transcribed call is the same call now without transcription (`startsAt`
now, `transcription` false). A page that offers it takes it in place, in the same call,
with the host control that stops transcription, sent while the opener waits:

1. `POST /host` with `{"action":"stop_transcription"}` on the opener's session. It answers
   `204` as it does in a running call: the call's transcript is stopped for good, and since
   a waiting call holds nothing, what the stop changes for capacity is that the call's talk
   load is no longer counted.
2. The opener's next `GET /queue` is judged without transcription: when its seats and its
   call fit, as a `talk_load` wait says they did, and its media server has a seat, it
   answers `admit` with a pass, and the call's hold is written from then, for its length,
   with no talk load. Otherwise it answers the capacity wait as before, for the resource
   still short, and any `alternatives` it carries are times to book the call without
   transcription.

Everything else about the call stays as it was: its links, its configuration, its guests
already waiting in it (they come in by their own polls once the opener is in, as always),
and the money set aside for it, so nothing is set aside again and nothing is refused
`key_in_call`. Its transcription stops as a running call's does when its host stops it
([Transcribed calls](#transcribed-calls)): nothing is transcribed, a later join asks for no
transcript agreement, and every seat's session shows `transcript.status: "stopped"` once it
is in. Only the opener can send it while the call waits: anybody else, a host who came by
the host link and waits with it included, is refused `403` `not_host` until the call is
admitted, as before. A page that offers the change should say before it sends the control
that transcription cannot be turned back on for this call.

**The capacity line.** The openers waiting for capacity on a media server stand in that
server's queue order. A waiting opener is let in on its own poll (`GET /queue`, or a join
again on its own seat) when it is first among the waiters whose whole window fits and its
media server has a seat for it: every opener ahead whose whole window fits now claims it,
the poller's must fit beside the holds and those claims, and the server's own line must
seat the opener were the call admitted then. An opener too big for what is free therefore
does not block a smaller one behind it, nobody behind takes what an opener ahead gets on
its next poll, and a new start stands behind the whole line. Only the opener's own seat
takes the turn. Everyone else who comes to a waiting call (a guest by link, a guest by a
private room's code, an approved agent) waits with it, answered `queue`, reason
`capacity`, no `resource` and no `alternatives`, and comes in by their own poll once the
opener is admitted. A host who comes back to the call on another session waits with them.
A guest by a private room's code waits in this line, not at the visit's lock: its own poll
passes the lock as its join did (see [Who may take a seat](#who-may-take-a-seat)).

**An opener whose media server is full.** When the ledger has room for the whole call but
the call's media server has no seat for its opener, the opener is not admitted, and
nothing is written: no hold, no admission and no deadline. It is answered `queue`, reason
`capacity`, `resource` `seats` (the media server's), no `alternatives` (the ledger would
offer now) and `retryAfterMs` 30 seconds, since a media seat frees when somebody leaves,
which no hold predicts. Its call's time starts once it is in, as the waiting screen says,
never while it waits for the server. It keeps its place in the capacity line but not in the
media server's own line, so somebody who comes to the server later can take the first seat
that frees.

The admission writes the hold, from now for the call's length, and then the room
(`capacityWaiting` false, `capacityAdmittedAt` set), so a crash between the two leaves a
hold that the opener's next poll writes again, and that the repair removes once it is two
minutes old if no poll comes (the ledger's repair, below), never an admitted call with no
hold. **A call's time starts at its
admission**: a waiting call's funding deadline does not run, and is set to the admission
plus the call's length when it is admitted; every other limit counted from a call's start
(messages, questions, reports, processing, the transcript's span) counts from the
admission. A waiting call is never processed.

**When to ask again.** Every capacity answer to a start carries `retryAfterMs`, except
the refusal of a call larger than the whole installation, which no wait changes. For an
opener waiting on the ledger, it is the time until its whole window first fits beside what
is held, an exact time because the load falls only when a hold ends, at least 30 seconds
and otherwise at most half the deployable's `queueEntryTtl`, so an opener who asks when
told keeps its place. Every queue entry of a waiting call lives at least 60 seconds
whatever `queueEntryTtl` says, so the shortest answer still keeps it. An opener waiting
only for a media seat is told 30 seconds. Everyone else waiting in the call is told 30
seconds, or half `queueEntryTtl` when that is shorter: once the opener is admitted, their
places live `queueEntryTtl` again, and a waiter told 30 seconds would find its place lapsed
on its first poll after the admission. For a refusal, it is the time until the whole call
first fits over the 14 days alternatives are searched in (14 days when nothing fits
there), at least 30 seconds.

The room row records the wait in `capacityWaiting` and `capacityAdmittedAt`; a room that
never waited carries neither.

**Rolling updates and rolling back.** An engine that predates these two fields refuses
every write to a room that carries them (a room's schema admits no field it does not
declare, and a write validates the merged row), and the room carries them for good. During
a rolling update an older replica therefore cannot admit, end or settle a call that waited,
and after a rollback no replica can: roll back only once every call that waited has ended
and settled. An engine that predates the ledger also writes no holds, so the ledger does not
count the calls an older replica opens during the roll. **Not verified against an older
replica:** read from the code, and no test runs two versions side by side.

Regression tests are in `integrations/calls/capacity_open_db_test.go`, listed in the note of
`capacity_open.go`; among them `TestOpenCallLimitIsTheLedgers`,
`TestAWaitingOpenerIsAdmittedOnlyWhenItsMediaServerSeatsIt`,
`TestAWaitingOpenerIsOfferedTheNextTimesItsWholeCallFits`,
`TestAGuestOfAWaitingCallAsksAgainWithinHalfItsPlacesLifetime`,
`TestStartingAWaitingCallWithoutTranscription`,
`TestOnlyTheOpenerStopsAWaitingCallsTranscription` and
`TestACallWithNoConfiguredLengthIsOfferedNoTimes`. A private room's code guest:
`TestACodeGuestBehindAFullMediaServerWaitsInLineNotAtTheLock`
(`private_code_db_test.go`). A booking's alternatives:
`TestAlternativesSkipATimeAHoldOutsideTheAskedWindowFills` (`capacity_booking_db_test.go`).

### Keeping the ledger true

A hold is written before the row it covers and removed after it, so a crash leaves a hold
that over-counts and never a row that holds nothing. Two passes bring the ledger back to the
rows (`integrations/calls/capacity_reconcile.go`):

- **The repair**, inside the reconcile pass every 30 seconds, over the media servers and open
  rooms that pass has already read. It **removes** a hold whose
  source is gone, cancelled, ended, started (a booking), of another generation (a booking
  that was moved) or still waiting for capacity (a room), once the hold is two minutes
  old: a younger hold may only be a row not yet written. It **extends** the hold of a call
  with no end of its own (no configuration, not booked, not a usage preview, not a
  private room's visit) while its room is open: when under 12 hours of it is left it
  is moved to a day from now, so a call open for three days still counts and no hold is ever
  longer than 1,450 minutes. A call that is configured, booked or a preview is never
  extended: its hold is as long as the call may run. It **trims** holds that ended more than
  seven days ago. Each removal and extension is made under the cluster-wide admission gate
  and the source's own gate, after reading both again.
- **The audit**, daily at 04:50 (`auditCallsCapacity`) and on demand (`callsCapacityAudit`).
  It gives a hold to every upcoming booking and every open, admitted call that has none,
  **even where the pool is already past capacity**: the booking was accepted and the call is
  running, and leaving them out would let the next decision overbook the pool. Each
  restoration is counted as a `hold_restored_booking` or `hold_restored_room` capacity event.
  A call whose opener waits for capacity is given none, a private visit included. A call
  restored this way holds the window its opening held, from now on: a booked call with no
  configuration its booking's length from its opening (so one that opened late and still runs
  keeps counting to the end of that length, not to the booked end), a configured call or
  a preview its own length, a call with no end of its own a day, and the part before now is
  dropped. A call whose window has already ended gets none. The audit reads the bookings
  through `callsLiveBookings`, one paginated server-only read of every booking still to come,
  once a day, instead of a read per key: a key's reads cover every booking the key ever had.
  The audit is also how the ledger is first filled: **rooms and
  bookings already open when this engine version first starts hold nothing until the audit
  restores their holds**, so right after a release an operator can run `callsCapacityAudit`
  once instead of waiting for 04:50 (and check the result with `callsCapacity`).

### Retention of the capacity tables

The speech worker's leases and the notices write three side tables beside the ledger's holds,
and the hold repair pass (every few minutes, `repairHolds`) trims each in batches, like the holds:

| Table | Kept | Why |
|---|---|---|
| `calls_processing_room_leases` | until a day after the lease expired | an expired row counts for nothing already; the day lets a diagnosis see who held a room. The notice pass reads this table by `expires_at` with no index on it (none was added: the trim keeps the table near a day of transcribed rooms) |
| `calls_capacity_events` | 35 days | nothing reads past 24 hours today; 35 days leaves a month's events for a report and a week of slack |
| `calls_processing_workers` | until a week after the manager last reported | a running worker reports every few seconds; this drops only managers that are gone |

A saturated or lagging worker asks again every second, so a refused lease (`transcription_refused`)
is recorded at most once a minute per room and manager on a replica. Tests:
`TestDeleteCapacityEventsBeforeTrimsInBatches`, `TestDeleteRoomLeasesExpiredBeforeTrimsInBatches`,
`TestDeleteWorkersNotReportedSinceTrimsInBatches`, `TestTheRepairPassTrimsTheSideTablesByTheirRetention`.
Not measured: the notice pass's database cost at production size (do it before switch-on).

### Capacity notices

The owner hears about capacity by email and Discord instead of finding out from a refusal
(plan task E11). Two engine automations, placed on one bff replica each behind a cluster
lease, do it: `notifyCallsCapacity` every five minutes (lease `calls-capacity-notices`) and
`reportCallsCapacityMonthly` every 30 minutes (lease `calls-capacity-monthly`), which sends the
monthly report once a month, from 15:00 UTC on the 20th (below).

**One capacity, named.** The report is the installation-wide pool under the envelope of the
installation's default commerce destination, as `callsCapacity` is (Ruling 32); every notice
says "default destination" so its limits are not taken for the production destination's.

**Go reads and sends, the DSL decides.** `callsCapacityReport` answers numbers: per dimension
(seats, calls, talk load) the load now, the peak within the near term (14 days) and beyond it
with its day, the capacity, the refusals counted since the last at-capacity notice, and how
many seconds ago each kind of notice last went; the speech worker's reports; transcribed calls
with no lease; worker credentials ending within 7 days; the busiest day of each of the next 8
weeks. "Busiest time ahead" and "over capacity ahead" look 90 days ahead (bookings go a year
ahead, but a longer look would read more of the ledger on every five-minute pass). The
near-term window the notices name, in days, is the default destination's policy (14 days),
the one the report is under; a site's own window needs a site and the report has none.
The thresholds, cadences and wording are in `dsl/calls/logic.memql` and use no prompt
and no model:

| Notice | When | Repeats |
|---|---|---|
| running hot ahead (`hot:<dim>`) | busiest time ahead at 80%, 90% or 100% | when the level rises, when another day becomes the busiest at that level, or after a week |
| over capacity ahead (`over:<dim>`) | more than 100% reserved ahead | daily |
| at capacity now (`atcap:<dim>`) | calls were turned away (a booking refused, an instant start refused, a start made to wait, a booked call kept past its time) at ANY fill, or the pool is full right now; counts each since the last one | hourly per dimension |
| envelope refused (`envelope_refused`) | the default destination's commerce envelope is stale or invalid, so new calls are refused until it is renewed | daily |
| transcription behind / unavailable | a worker dropped speech or its oldest speech is a minute old; a transcribed call open two minutes with no live lease | hourly each |
| credential ending (`credential:<id>`) | a worker credential ends within 7 days | daily |
| monthly report (`monthly_report`) | due from 15:00 UTC on the 20th until it has been sent once that month, with the look-ahead | monthly |

A level that falls and rises again waits for the weekly repeat unless it passes the last level
told or another day becomes the busiest (the design's "when another day crosses"; the hot
notice records the day beside its level), so a pool hovering at 80% on one day is not told on
every crossing.

**A turn-away is counted where it happens, once per opening attempt.** A booking refused
(`booking_refused`), a start made to wait (`start_waited`) and a booked call kept past its time
(`overrun`) were already counted. An instant start turned away at once (`start_refused`:
`capacity_full`, or `capacity_reserved` when it fits now only for a shorter time, and an agent's
watch with nothing free) is now counted too, under the dimension the refusal names; a waiting
opener's repeated poll is not a new refusal. The subject says which case it is ("are at
capacity now", or "calls were turned away for lack of seats" when the pool is not full).

**A refused envelope is data, not a failure.** When the default destination's commerce
envelope is stale or invalid every new call is refused, and that is when the owner most needs
telling. The report then carries `envelope.refused` (the reason), leaves the capacity sections
(dimensions, look-ahead) empty because limits cannot be worded under an envelope that is not in
force, and still builds the transcription and credential sections, so an expiring worker
credential or a worker that is down is told as before. A ledger that cannot be read is still an
error. **The monthly report.** The automation fires every 30 minutes and the DSL decides it is
due: from 15:00 UTC on the 20th until it has been sent once for that month, from the report's
`monthly.ageSeconds` and `monthly.periodSeconds`. A fire lost to a rollout or a failed send is
made up by a later one, and the claim and dedupe keep it to one send. With the envelope refused
it waits (there are no limits to report) and the envelope notice says why. A fresh installation
that has never sent one gets its first report on its first fire. Tested:
`TestTheMonthlyReportSurvivesAMissedFireAndGoesOnce`,
`TestARefusedEnvelopeStillSendsTheCredentialNotice`. **Known approximation:**
"unavailable" fires too when the speech workers that reported in the last two minutes carry
less in all than the configured talk load; it counts a transcribed call (a hold with a talk load) with no live lease; a
transcribed call nobody speaks in has the same hold, so a silent one can read as unserved and
cost one hourly notice.

**Sending (`callsCapacityNotify`).** The kind is claimed under two gates taken in one call: its
own, `calls.capacity.notice.<kind>`, and `calls.capacity.notice.emailcap`, shared by every kind.
Under them the notice is claimed and its place in the day's mail is RESERVED (a row in
`calls_capacity_notice_log` that the count reads), then both gates are released and the mail is
sent outside every gate under a 30 second bound. No gate is held across a network send: a hung
mail server would otherwise make every other kind fail with a busy gate and hold one of the
process's two calls write-gate slots, slowing call admission. The reservation keeps the cap
exact without the gate: two different kinds sent at once from two replicas against a day already
at 3 yield one mail and one capped notice, never a fifth. A failed or timed-out send gives its
place back (the cap counts mails sent), and the outcome is written even when the caller's
context was cancelled mid-send (a shutdown, a lost lease), under its own 5 second bound, so the
kind is retried by the first pass after 30 minutes. One rule covers a process that dies mid-send: a reservation
with no recorded outcome (`pending`, migration `20261206040000`) older than the send bound plus
a minute counts as a failed send. It no longer counts toward the day's cap, and the kind is sent
again on the next pass; an owner may hear twice, never not at all. A second replica finds the claim, or a send of the kind in the last 4 minutes (shorter than
any real cadence), and sends nothing. A failed send records nothing and is tried again after 30
minutes (the five-minute pass reaches it within about 35; the monthly report by its next 30-minute fire). **Known limit:** a failed mail also skips the Discord post for that window; posting on
failure would repeat the post at every 30-minute retry (each claim has its own request id), and
recording a Discord-only notice would stop the mail from being retried. Mail goes to the person the primary account names as its owner, an active user holding
the owner role (`MemQLEngine.NamedPrimaryOwner`), and nobody else; with none, or no address,
the notice is settled (recorded, nothing sent) so it is not asked about again. At most 4 emails
go in any 24 hours besides the monthly report: a notice past the cap still goes to Discord and
is recorded. The Discord post is a `v1:platform:outboundRequest` staged with
`stageOutboundRequestToSecret` naming the globalSecret `CALLS_NOTIFY_DISCORD` (the row never
holds the URL), and nothing is staged while that secret does not exist. The globalVariable
`CALLS_NOTIFY_DISCORD_MENTION` leads the post when the notice asks for a mention (over capacity,
at capacity now, transcription trouble, a full pool). The notice log and claims are the
`calls_capacity_notice_log` and `calls_capacity_notice_claims` tables (migration
`20261206030000`). Not verified in production: no real webhook or mailbox was configured.
The transcription report counts dropped-speech events under their recorded key
`transcription_behind:talk_load`. Tests: the shipped automations are run by the engine's own
executor (`TestTheShipped...`), the cap under concurrency
(`TestTheEmailCapHoldsAcrossKindsOnTwoReplicas`), the behind key
(`TestTranscriptionBehindEventsReachTheReportAndTheNotice`),
`component/memql/account_stand_in_db_test.go` (`NamedPrimaryOwner`),
`integrations/calls/capacity_notices_db_test.go`, `app/calls_capacity_notices_wiring_test.go`.

What the repair reads, and why (Ruling 34). A room's hold is judged on every 30-second pass,
from the open rooms the reconcile pass already read (a room that is not among them is read by
id), because a room ends, waits or changes within a pass. A **booking's** hold is judged at
most once every 10 minutes per replica, and a hold whose window has ended is never read at
all (a no-show stays `scheduled`, so its hold would otherwise cost a read a pass for the week
it is kept). That is enough because a booking hold's source changes only through booking
writes, and each of them removes or moves the hold under the same gates in the same step: the
repair is the backstop for a crash between the two writes. The cost is that a hold such a
crash leaves can over-count for up to about 12 minutes (ten plus the two-minute age) instead
of 2.5. The rejected alternative is one indexed read per booking hold every 30 seconds, which
grows with everything booked inside the horizon on a path whose only job is that backstop.
Not verified against a live cluster: the audit's daily `callsLiveBookings` walk and the
by-id reads of the 10-minute booking pass at a production-sized booking count; measure before
a deployable books far more than a few thousand calls ahead.

### Hosts

A host control is made by a host seat in the call now: the key holder who started it,
anyone who joined with its host link, or a key holder the call was handed to. A call can
have several hosts, and any of them acts. One control has one more maker: the opener of a
call that waits for capacity may send `stop_transcription` while it waits, and nobody else
waiting may (see [Starting without transcription instead](#opening-a-call-holds-capacity)).
The controls are `POST /host` with an `action` and, for one done to a seat, the `seat`:

| Action | Does |
|---|---|
| `mute` | mutes the seat's microphone; only its holder unmutes it |
| `camera_off` | turns the seat's camera off |
| `stop_share` | stops the seat's screen share and its sound |
| `remove` | takes the seat out of the call for the rest of it |
| `lock`, `unlock` | a locked call makes every newcomer wait for a host |
| `admit` | lets one waiting seat in past the lock |
| `end` | ends the call for everyone in it |
| `stop_transcription` | stops a [transcribed call](#transcribed-calls)'s transcription for everyone, for the rest of the call; names no seat; a second stop is no failure, and a call that is not transcribed refuses it `409 conflict` `transcription_not_on`; also sent by a waiting call's opener, which then stops counting the call's talk load |
| `invite` | sends one guest invitation through the configured MemQL email transport; takes `email` and `token`, never `seat` |
| `invitation_link` | recovers a guest invitation for the current host; takes its admitted media `identity`, never `seat`, `email` or `token` |
| `spotlight` | selects or clears shared layout guidance; takes the revision-bound nested `spotlight` object described below |

**Shared spotlight** is separate from a viewer's private pin and never changes
camera or publication permission. Current admitted sessions receive
`spotlight: {revision, participant?}`; the participant contains `seat`, `identity`
and `displayName`. A current host posts `action: "spotlight"` with a nested object
containing `roomId`, their own `actorIdentity`, the current `revision`, a stable
`requestId`, and the target `seat` and `identity`. Empty target strings clear it.
The request ID is 16–128 ASCII letters, digits, underscores or hyphens.

Authority and target admission are rechecked under the room gate. A departed,
removed or re-entered target disappears from the shared projection; an old
admission cannot inherit a selection. Identical selections and the latest exact
retry do not write another room version. Stale revisions conflict, and distinct
changes share a 30-per-minute fixed room budget. Agent hosts use `callkey_host`
under approved `control` scope with the same nested object and checks. Clients
may preserve their own private pin and view preference over this shared guidance.

**Invitation recovery** lets a host keep inviting after a browser refresh, when
its original fragment has already been removed. Post
`{"action":"invitation_link","identity":"<current admitted media identity>"}`
to the same host route with the existing session cookie. The response is only
`{"guestToken":"<guest token>"}`, with `Cache-Control: no-store`. Build the usual
guest fragment on the canonical site origin. Keep it in page memory only.

The service rechecks the session, occupying host seat and open room under the room
gate. The identity must match that seat, so a stale tab cannot recover a link for
another call after its cookie changes. A guest, waiter, removed participant or
expired session cannot recover it. Recovery neither sends mail nor grants hosting.
It deterministically derives one guest-only alias per owner/site/room and stores
only its keyed digest and room binding. Repeated requests and different hosts get
the same alias; both original guest and co-host links remain valid. The alias uses
normal guest admission, locks and room lifetime checks. A co-host capability is
never returned, and swapping guest links cannot bypass email deduplication.

**Email invitations** reuse this host route, reached at
`POST /_memql/calls/host` on the deployable. The body is
`{"action":"invite","email":"guest@example.test","token":"<guest token>"}`.
Only a current host seat in an open call can send. The service checks the guest
token against that room; a host token or another call's link is refused. The
browser cannot supply a subject, HTML, sender, origin or custom link. The fixed
HTML/plain-text template uses the trusted site title (deployable name as fallback),
its canonical public host and a bundled `/favicon.png` logo. Ship that PNG in the
site bundle. The sender mailbox and From identity remain the installation's
configured email identity; a site title does not override a verified provider sender.
An invitation to a transcribed call, started or booked, carries one more line, in
both bodies, and so does the confirmation of a booking for a transcribed meeting type
(a cancellation does not): "This call is transcribed. Everyone in the call, and the
people whose agents are in it, get the transcript." Regression test:
`TestTranscribedInvitationSaysSo` (`integrations/calls/transcript_delivery_db_test.go`).

The response is `{status,duplicate}`. `sent` means the provider accepted the mail;
`captured` means the explicitly configured capture transport stored it in the
restricted local Email inbox and sent nothing externally. `pending` and `unknown`
never claim a send. Log-only transport is refused with 503 and does not log the
recipient or link. A local installation with `MEMQL_EMAIL_TRANSPORT=capture` keeps
that mode; the route cannot turn real delivery on.

A private, durable receipt coalesces the normalized recipient within one call
across hosts, replicas, reloads and retries. Sending starts only after that receipt
is committed. A canceled browser request cannot erase an already authorized attempt.
A crash or ambiguous provider response never triggers a blind resend; a provider's
retained outcome can confirm acceptance, otherwise the receipt stays unknown.
Only a provider refusal that proves it did not accept the message is retryable,
after at least 30 seconds. Rate budgets count retries as well: 10 attempts per site
per minute, 100 per 24-hour window, and at most 20 distinct recipients per room.
The minute and day windows start with their first reserved attempt after expiry.
Transcript emails go through the same receipt path on a budget of their own, so
neither kind of mail spends the other's (see
[Closing the transcript and sending copies](#closing-the-transcript-and-sending-copies)).
Duplicates consume no new attempt. Timed limits return 429 with the actual wait;
`409 conflict` / `invitation_full` is the permanent room cap, for which sharing the
existing guest link remains available.

**The roster** is how a host sees whom the controls name. `GET /session` answers it to a
host seat in an open call: whether the call is locked (so the host is offered Lock or
Unlock, not both), the seats in the call, each with its media identity, which is the
media server's participant identity, and the seats waiting to come in, in line order. A
host's page polls it about every 3 seconds; nothing else tells a page who is knocking,
since a waiter is not in the media room. Any other session's answer carries no roster.

**Who hosts** is told the same way. Every seat's `GET /session` says `host: true` while
the seat hosts its open call, so a key holder the call was handed to learns that it hosts
it without a new pass, and its page can show the host controls.

One screen share at a time: a new one stops every other participant's share in the call.

### How a call ends

A call's room records why it ended (`endReason`):

- **`ended`**: a host ended it.
- **`host_left`**: nobody hosting it has been in it for `hostLeftGrace` (5 minutes). A key
  holder still in the call takes it over at once instead, and a host who comes back
  within the grace stops the countdown. For an ad hoc call whose host never got past
  the capacity queue, the grace starts when that host hangs up or their queue lease
  expires (10 minutes after the last recorded poll by default). A host still polling in
  line has not abandoned the call. Every replica derives the same deadline from the
  saved leave/poll times, so a delayed reconciliation does not extend it. Once the
  host abandons the queue, requeueing or repeatedly leaving cannot restart the grace:
  the host must actually be admitted again to clear it.
- **`empty`**: the last person in it left with nobody waiting to come in.
- **`allowance_exhausted`**: a simulated-funded room reached its persisted time
  ceiling. The original sponsor stays fixed; an unrelated key holder does not
  automatically take over that room or reset its allowance.
- **`owner_left`**: a [private room](#private-rooms)'s visit, when its last owner seat
  left. It ends at once, with no grace and no countdown
  ([How a visit ends](#how-a-visit-ends)).

**A booked call is its host's until its booked end.** A host who opens it early to check
it and leaves is counted from the booked start, so the call never ends before it begins.
A host who never came has not left: a guest who opens the call, early, on time or late,
waits behind its lock, nothing counts down before the booked end, and a host who arrives
late is let in by the host link and runs the call. A room its guest opened names no host
seat until then: the first host seat admitted to it becomes the room's host seat, which
is what makes that person the call's facilitator (they run the booking's skill and decide
what is presented) and is the seat family supervision takes as the guardian's. A later
holder of the host link is a cohost; the room keeps the seat it names. After the booked
end a call whose host
never came is counted from the end: it ends `host_left` the grace later if somebody still
waits in it, and `empty` if nobody does. **It ends empty only after its booked end**:
before that, a booked call that empties stays open for the people still to come. A call
that runs past its booked end is not cut off merely because the booking ended;
a simulated pass's expiry and room-time allowance still apply.

**Every seat is told the countdown.** While it runs, every seat's session says when the
call ends unless a host is back first (`countdownEndsAt`, below), the instant the
reconcile pass ends it at, so every page can show the same countdown.

**An explicit host departure can choose the room's policy.** The leave dialog
sends `POST /leave` with `mode` (`keep_running` or `wrap_up`), the current
session's opaque `leaveToken`, and a stable `idempotencyKey`. Guests can use the
same bound request without `mode`. The token and operation key must stay unchanged
through an uncertain reply; do not generate a new request to retry a timeout.
The server verifies the session, seat, admission and host authority again under
the room gates. A success is `204`; a stale or changed request is
`409 leave_changed`, which requires a fresh deliberate choice. A guest promoted
while confirming a mode-less bound leave receives `409 leave_choice_required`:
refresh its host status and ask which continuation policy to use.

- `keep_running` requires an existing finite `allowanceEndsAt`. It suppresses the
  automatic host-absence grace, keeps charging the original payer under the same
  reservation, and never changes that hard deadline. An empty room still ends by
  the usual empty-room rule. Legacy unbounded rooms cannot select this option.
- `wrap_up` commits a **firm five-minute deadline**, capped by the original hard
  deadline if earlier. Another host staying, a host returning, a later Keep choice
  and repeated requests cannot cancel or extend it. Every seat sees
  `countdownKind: "wrap_up"` and the same `countdownEndsAt`; the legacy countdown
  instead says `countdownKind: "host_left"` and still stops when a host returns.

The policy and leave receipt are stored in the same version-fenced seat mutation
as `status: left`. They survive replica changes and rejoining. The earliest firm
commitment across seats wins. Seats retain these commitments for the room's
lifetime. Admission and refreshed media tokens refuse an elapsed firm deadline;
reconciliation disconnects the room, and settlement is capped at that exact
saved instant even when reconciliation or media deletion was delayed. Existing
connected media still depends on the reconciliation loop and provider deletion;
a provider outage does not extend the billed interval. The unchanged `{}` leave
body and involuntary disconnections retain the original host-left behavior.

**Admission-specific media identities:** reconnecting an occupied seat refreshes
its existing media identity. Leaving and returning preserves the seat/history but
creates a fresh random media identity. Provider cleanup and late webhooks from an
earlier admission therefore cannot target the new connection. A delayed media-room
creation response must also recheck that the seat still occupies the room under
the same identity before returning a media pass. Provider I/O remains outside the
shared write gates; another room's admission never waits on this cleanup. Old
unexpired tokens remain subject to webhook/reconciliation removal and cannot take
over the later identity. Departure receipts and firm deadlines survive re-entry.

Regression coverage: `integrations/calls/departure_db_test.go` exercises concurrent
cross-replica retries, host return/co-hosts, guest authority, immutable admission
binding, failed writes, earlier hard deadlines, empty rooms and settlement cleanup.
`integrations/calls/admission_generation_db_test.go` blocks provider removal or
creation while a second replica leaves/rejoins, then checks the surviving new
connection and refusal to issue a retired admission's pass.

**A media disconnect is not a leave.** A browser disconnects from the media server the
same way when its page is refreshed, its tab is closed or its call is hung up, so the
media server's report of a disconnect only records the seat's last sign of life. Only
the leave route, `POST /leave`, the hang-up, closes a seat at once. A seat whose
participant stays gone is closed by the reconcile pass once it has been missing for one
pass lifetime (`passTtl`), counted from the first pass that found it missing, and it is
closed as having left when it was last seen: a host seat closed so starts the countdown
from then, and the empty rule applies then. A pass that misses a seat only records that
(`absentSince`), so neither a refresh, which reconnects within seconds, nor a media
server restart that a pass lands in the middle of, ends a call.

### Booked calls

A key's session books a call (`POST /schedule`): a start, a length in minutes (at most
`maxScheduledMinutes`, 480) and an optional title of up to 80 grapheme clusters and
2,048 UTF-8 bytes, at most
`scheduleHorizon` (30 days) ahead, at most `maxUpcomingScheduled` (20) upcoming per key,
and not overlapping another booking of the key. The answer carries the call's two links,
once, and a calendar file (`ics`) with the guest link.

Until 10 minutes before the start, a link answers `not_yet` with the time until it
opens. From then, the first join opens the call's room, locked: guests wait for a host,
and the host link passes the lock. Moving a booking (`POST /reschedule`) replaces both
links, so the old ones open nothing, and hands out a calendar file with the first one's
UID. A booking can be cancelled (`POST /cancel`) only before its
room opens; its links then answer `cancelled`, and those of a booking whose end passed
unopened answer `call_ended`.

#### Booking holds capacity

Every booking, move and cancel (the host routes, booking pages, public scheduled calls and
delegated schedules alike) runs under the cluster-wide admission gate and writes to the
capacity ledger (`calls_capacity_holds`). A booking holds `[start - 10 minutes, end)`, the
span its link is open, with its configuration's seats, one call and, when transcribed, its
talk load; a call booked without a configuration holds the policy's room (`maxPeople` plus
`maxAgents` seats). **A start less than `capacityNearTermDays` (14) away must fit under every
capacity dimension; a later one is always accepted** and still writes its hold, so it counts
against later near-term bookings. Live calls are never cut. A move writes the next
generation's hold (`scheduledCall.capacityGeneration`) before the row, never counts its own
old hold against itself, and removes the old generation after the row; a cancel removes the
hold after the row says cancelled, and a retried cancel removes one left behind. A hold that
outlives its booking over-counts until the reconcile pass removes it and never under-counts.
When the booked call opens, its room's hold replaces the booking's and the call is never
refused for capacity ([Opening a call holds capacity](#opening-a-call-holds-capacity)).

The seats a booking is held to are those of every media server that is not removed, active
or draining: a drain for a resize is temporary and does not make the next 14 days
unbookable. An installation with no such server has no media capacity, and near-term bookings
are refused there. Placing a live room still uses active servers only.

A booking that does not fit answers `409 conflict` with reason `capacity_full` and three
more fields: `resource` (`seats`, `calls` or `talk_load`), `alternatives` (up to three
`{startsAt, minutes, transcription}`, the next 15-minute steps that fit for up to 14 days,
within the schedule horizon), and, on an instant start refused `capacity_reserved`,
`fitsNowMinutes` (an instant start with no configured length carries no `alternatives`).
When talk load is the only short resource and the call is transcribed, the first
alternative is the same time with `transcription: false`. A refusal that carries a retry
wait sends it as `retryAfterMs` and `Retry-After`; a booking refusal normally carries
none, and a capacity answer to a start carries one unless the call is larger than the
whole installation. Each refusal is counted as a `booking_refused` capacity event.

**An agent gets the same refusal.** The agent route answers a refusal with the same body
the other calls routes use, so the wait is `retryAfterMs` (with `Retry-After` in whole
seconds), not a seconds field. Since manual version 2.16.0 the `callkey_start`,
`callkey_schedule`, `callkey_reschedule` and `callkey_join` tools publish the refusal under
`refusal` (`reason`, `resource`, `alternatives`, `fitsNowMinutes`, `retryAfterMs`), and a
join that waits for capacity carries `resource` and `alternatives` on its `queue` answer. A
private-room start is the same `callkey_start` tool, and an agent's camera watch is never
queued: with nothing free it is refused. The camera watch tools (`callkey_view`,
`callkey_frame`, `callkey_notify`, `callkey_private_lease`) decide no capacity. The Callkey
client pins the manual version, so the engine and the client release together. Regression
test: `TestManualDescribesCapacityRefusalsOnTheToolsThatCanBeRefused`.

**A site whose commerce is on and whose envelope is invalid decides nothing.** When the
deciding site's commerce envelope does not parse, is stale, is the production destination
without live mode, or lacks `MAX_OPEN_CALLS` or `MAX_PARTICIPANTS`, every capacity decision
for that site (a booking, a move, the slot list) answers the envelope's own refusal
(`admission_unavailable` or `admission_stale`), never zero limits read as "no limit" while
every opening is refused. A configured booking and its quote, with or without Insights or
Resources, ask the envelope the same way the booking page and public bookings do. A site
with commerce off keeps the media seats and talk load alone. Regression tests:
`TestCapacityOnRefusesToDecideOnAnInvalidEnvelope`,
`TestConfiguredBookingIsRefusedWhileTheEnvelopeIsInvalid`.

**A booking page's slot list offers only what a booking would accept.** In the near term a
slot is left out when its hold window (which opens 10 minutes before the start) would not
fit beside the holds already there, judged exactly as a booking of that slot is, against the
capacity the page's site sees. Slots later than the near term are listed whenever the host
is free, because capacity planning, not refusal, governs them. The holds are read once for the
whole list, and a list for a booking being moved leaves out that booking's own holds. A host
whose available balance does not cover the type lists no slots at all (the call answers
`host_not_taking_bookings`, never a balance), and a failure to read the balance or the holds
fails the request rather than answering "no slots". The list is a courtesy, not a promise: a
book or move decides again under its gates and may still answer `slot_unavailable` or
`capacity_full`. A visitor sees only the times; nothing says why a time is missing.

#### Host booking pages

The browser uses the existing `POST /_memql/calls/schedule` route with
`Content-Type: application/json; profile=booking-page`. Its JSON body wraps
one typed operation in `{"bookingPage": {...}}`. The host uses a verified
Callkey account session for `settings`, `publish` and `calendar_status`. A visitor uses the
published page ID for `page`, `slots`, and `book`. The confirmation contains a
guest join link and a private management token for `manage`, `slots`, `move`,
and `cancel`. Keep this token in the management link’s fragment. Guest operations
ignore any host cookie that happens to accompany the request.

A meeting type defines its format, offered durations, and optional published
Skill version. Weekly hours use the host’s named time zone. Slot values are UTC
instants, including both occurrences of a repeated hour. The invitee chooses a
display time zone. The booking and move operations check the selected instant
again against current host hours, native scheduled calls and the host’s linked MemQL Calendar. With this profile,
both edge and BFF cap the request at 64 KiB, and the edge applies separate
per-address and per-site budgets. Ordinary scheduling retains its 4 KiB cap.

A holder links their Callkey in **Dashboard → Settings → Link to MemQL**.
After both passkey approvals, busy periods on that person's MemQL Calendar
block guest reservations and direct scheduling. Two Callkeys linked to the
same person share the conflict check. Guests receive available times only.
The conflict check uses the same recurring event times as the MemQL Calendar
agenda, including events that started before the requested window. A reminder
with no duration leaves the time free. If a busy series has an unsupported
rule, or the calendar cannot be read, the availability check returns an error.

Linking also queues existing upcoming bookings. Creating, moving and cancelling
a booking update its calendar copy. The booking row records pending delivery
with the new time or cancellation. The calls maintenance pass retries an
interrupted delivery with a stable event identifier. Personal calendar events
show the booking title and time. Call admission and management links stay on
the Callkey surfaces.

**Dashboard → Calendar** shows bookings for the signed-in Callkey and calls
it hosted or joined. The feed uses Callkey records only. Linking a MemQL
account keeps its personal events and other linked keys’ bookings out of this
view. Archived and purged calls stay hidden for the person who removed them.
Restoring an archived call makes it visible again.

Manual calendar-file import and download are available. Live Google Calendar
and Microsoft Calendar connections are planned for a later release.

### Simulated room-time allowance

When an operator enables simulated funding for a site, a secured key with a
simulated wallet needs an active pass to open or book a call, unless the operator
also enables the bounded usage preview described below. Disabling the switch
does not convert that wallet into an unlimited legacy key. Existing operator-minted
test and paid keys keep their previous behavior. This local testing mode does not
charge a card or settle real funds.

Each funded room snapshots its original pass, participant cap and time ceiling.
Only one room may be open per sponsored key, including a scheduled room first
opened by a guest. The pass admits at most eight total participants, including the
host and any agents using participant invitations; separate machine seats add no
extra capacity. A top-up does not replace an active pass or extend an existing room.

Time begins at the first admitted media seat, not at booking or while everybody
is queued or in the waiting room. It then counts elapsed room time, including
host-left grace, once per room. Ending early caps usage at the saved end time.
Reconnecting, changing sessions, archiving history or joining through a different
host link cannot reset it. Interrupted admission is repaired from the original
persisted seat time. Private history is never the allowance's source.

The daily limit resets at midnight **UTC**, independently of the pass's total
limit. A room can continue through midnight when its remaining allowance reaches
that boundary and the next day's allowance, total budget and expiry permit it.
There is no unconditional midnight disconnect. Booking or moving a call requires
its full planned span to fit the current pass and known allowance. A booking reserves
installation capacity ([Booking holds capacity](#booking-holds-capacity)) and, when it is
configured, sets aside its maximum cost from the available balance
([Configured metered simulation](#configured-metered-simulation)). It does not reserve the
pass's time: opening checks the pass and allowance again after any intervening usage.

At the persisted ceiling, joins and token renewals are refused. Reconciliation
deletes the media room before marking it ended; a failed provider deletion is
retried and the still-open room blocks replacement-pass activation. Cleanup runs
periodically, so provider outages cannot promise exact real-time disconnection.
Its recorded usage stops at the authorized ceiling even when cleanup is delayed.
New media tokens are limited to that ceiling as well.

The simulation reads at most 1,000 operational room records for one pass. An
incomplete or invalid usage read fails closed with `allowance_unavailable`; it
never assumes missing usage is zero. This bounded simulation is not a production
financial metering ledger. Missing or expired passes return `pass_required`,
exhausted time returns `allowance_exhausted`, and another open sponsored room
returns `key_in_call`. An unexpired exhausted pass remains visible until expiry.

### What the media server reports, and the reconcile pass

The media server sends four events to `https://api.<domain>/inbound/livekit`. Each is
verified with the webhook key pair, applied by the `applyMediaEvent` automation, and
applied only when it is newer than what the rows record:

- `participant_joined` puts the seat in the call (`in_call`) and records it as seen.
- `participant_left` records when the seat was last seen, and nothing else (above).
- `track_published` of a screen share stops every other share in the call.
- `room_finished` ends a call only when the empty rule would; otherwise the next pass
  opens the room again.

The media server's own list of participants is the truth, and the events only follow it.
So every 30 seconds one bff replica, the holder of the cluster lease `calls-reconcile`,
repairs every open call against that list: it closes the seats whose participant has
stayed gone for `passTtl` (above), disconnects every participant that holds no seat of
the call (a pass cannot be revoked, so this is what keeps a removed person out), expires
the places in line nobody polls, applies the countdown and ends the calls nobody is in.
It hands out no pass.

### What is stored

Every calls row is server-written and unreadable by any client: the routes and the
builtins below are the only ways in, and a secret is stored only as its digest. A
deployable's rows belong to the deployable's owner.

| Concept | One row per |
|---|---|
| `v1:calls:key` | key: its digest, kind and status |
| `v1:calls:session` | session: its token's digest; deleted 30 days after it is written |
| `v1:calls:room` | call: its media server, lock, host-left time and how it ended; its superseded versions are deleted a day after they are written, and its newest stays |
| `v1:calls:seat` | participant in a call: kind, status, confirmations, when last seen and when a pass found it missing |
| `v1:calls:queueEntry` | place in a media server's line; deleted after 30 days |
| `v1:calls:scheduledCall` | booked call: its links' digests and its status |
| `v1:calls:mediaServer` | media server: the cluster's, and no deployable's |
| `v1:calls:policy` | deployable's limits, where they differ from the defaults |
| `v1:calls:invitationReceipt` | call and normalized recipient, identified by keyed digest: send state and message fingerprint; or one part of a transcript email (call, Callkey and part): send state and a fingerprint of the part's identity, never of its words, deleted with the transcript 30 days after the call; no raw address, link or words |
| `v1:calls:invitationBudget` | site and kind of mail: minute/day attempt counters, one row for invitations and booking confirmations, one for transcript emails |
| `v1:calls:invitationLink` | room that has recovered invitations: guest alias digest and immutable site/owner/room binding; no raw token |
| `v1:calls:privateRoom` | saved [private room](#private-rooms): its name, camera ids, visit length and revision, no secret; and one row per Callkey listing its rooms. A visit's `v1:calls:room` row names its saved room (`privateRoomId`) |

The key pepper and the media server's two key pairs are sealed global secrets
(`calls.key-pepper`, `calls.media.bootstrap`, `calls.media.webhook`). Captured invitation
mail contains its guest link inside the existing encrypted email capture record;
only a signed-in operator can read the restricted Email inbox. It is not stored
in the general outbound-request queue or exposed by raw calls concept reads.

## Turning calls on for a deployable

Four builtins. The three that name a deployable are a person's acts, as Deployables makes
them: they refuse the operator credential, a connector and any call made inside a run,
and they need `execute app:deployables/calls` (the owner and developer roles hold it, and
an organization's group can be granted it), judged in that deployable's organization, on
a deployable the caller can read. The fourth, the media server list, is a cluster owner's
read.

```
builtin callsSiteEnable(siteId: "<deployable>", on: true)
builtin callsTestKeyCreate(siteId: "<deployable>", label: "Reviewers")
builtin callsPolicySet(siteId: "<deployable>", maxPeople: 4)
builtin callsMediaServers()
```

- **`callsSiteEnable`** switches a deployable's calls on or off. Turning them on needs a
  deployable with an owner, since every calls row belongs to the owner; a system-owned
  deployable holds no calls. Switched off, every calls route answers `404`: the edge drops
  its copy of the deployable through the change feed, and the bff checks the switch again
  on the row it reads before it acts on a request, which it does for every request that
  carries a key, a link or a session of a shape MemQL issues. People already in a call
  keep their media connections until they leave, and nobody joins or starts another.
  A deployable that belongs to no organization is refused with a sentence that says so:
  the engine lets no person change an existing record without an organization, a
  cluster owner included, so give the deployable one first.
- **`callsTestKeyCreate`** mints a test key and answers `{keyId, key}`, the key shown this
  once. A test key spends no balance; nothing mints any other kind yet. It needs a media
  server configured on the cluster, because the key pepper exists only once one has
  been. The label is the operator's name for the key and is never sent to a caller.
- **`callsPolicySet`** sets any of a deployable's limits. A limit not named keeps its
  value, and one never set is the default. Counts are whole numbers and durations whole
  seconds, each held to the cluster's bounds, so no deployable claims more than the
  cluster allows. A media room keeps the participant cap it was opened with, so a call
  already open keeps its old cap on the media server.
- **`callsMediaServers`** lists the active media servers,
  `{id, provider, publicUrl, region, seats, state, createdAt}`: never a credential and
  never the control address.
- **`callsCapacityAudit`**, **`callsCapacity`** and **`callsCapacityHolds`** are the capacity
  ledger's operator acts, a cluster owner's and refused inside a run (the calls part is the
  surface; the handler is the gate). `callsCapacityAudit()` restores the hold of every
  upcoming booking and open call that has none and answers `{added}`; the engine's own
  `auditCallsCapacity` automation runs it daily at 04:50 and an operator runs it once right
  after a release. `callsCapacity(days)` (1 to 90, 14 when absent) answers, for each UTC day
  from today, its peak seats, calls and talk load beside the installation's capacity:
  `{destination: "default", days: [{day, peak, capacity}]}`. A calls limit of 0 means **no
  limit on calls** (commerce is off), so then `capacity.callsLimited` is false and
  `capacity.calls` is left out, rather than a 0 that reads as a pool already full. The pool is the installation's
  one, but its limits are a commerce envelope's and the envelopes differ by destination, so
  the read reports under the envelope of the DEFAULT destination (the one a deployable that
  is neither the sandbox nor the production destination resolves, which is commerce off when
  destinations are installed) and names it; the production destination's own limits are not
  what it shows. `callsCapacityHolds(from, to)` lists the holds overlapping an RFC 3339
  window of at most 62 days, soonest first, at most 500 with the `total`.
- **`callsReservationBackfill`** is the one-time rollout of paid reservations (see the
  reserve rules under the wallet). A cluster owner's act, refused inside a run: it sets
  aside the maximum cost of each upcoming configured booking that has none, where the
  payer's available balance covers it, and returns `{reserved, leftCount, left: [{bookingId, siteId,
  keyId, startsAt, reserveCents, availableCents}]}`.

| Limit | Default | Bounds |
|---|---|---|
| `maxPeople` | 8 | 1 to 1000 |
| `maxAgents` | 2 | 0 to 100 |
| `roomJoinsPerMinute` | 30 | 1 to 10000 |
| `maxUpcomingScheduled` | 20 | 0 to 1000 |
| `maxScheduledMinutes` | 480 | 1 to 1440 |
| `hostLeftGrace` | 300 s | 0 to 86400 s |
| `passTtl` | 120 s | 10 to 900 s |
| `scheduleHorizon` | 2592000 s (30 days) | 0 to 31622400 s |
| `capacityNearTermDays` | 14 days | 0 to 60 days |
| `queueEntryTtl` | 600 s | 10 to 86400 s, and longer than `queuePoll` |
| `queuePoll` | 3 s | 1 to 60 s |

To try a deployable, mint a test key, switch its calls on, open the deployable and unlock
with the key, start a call, and open its guest link in a second browser.

### Making these calls

MemQL OS has no screen for these yet. They are made over the stream as a signed-in
person, with the Go SDK (`sdk/go/client`), the way
`TestTwoPeopleHoldACallThroughTheFrontDoor` makes them. The operator credential is refused,
and so is a personal access token, which the bff does not take, so the call carries your
own access token, from a sign-in as a person who holds `execute app:deployables/calls`
(the owner and developer roles do). You need `curl`, `jq`, Go and a checkout of this
repository.

1. **Sign in by the device flow**, as the editor's built-in client, which every cluster
   knows. Ask for a code:

   ```bash
   domain=<the installation's domain>
   curl -sS -X POST "https://identity.$domain/device/code" -d client_id=memql-vscode
   ```

   It answers a `device_code`, a `user_code` and a `verification_uri`. Open the
   `verification_uri` in a browser where you are signed in to the cluster, check that the
   page names the request you just made, enter the `user_code` and approve it. Then trade
   the device code for your access token, which this keeps out of the terminal and the
   shell's history:

   ```bash
   export MEMQL_TOKEN="$(curl -sS -X POST "https://identity.$domain/oauth/token" \
     -d grant_type=urn:ietf:params:oauth:grant-type:device_code \
     -d client_id=memql-vscode -d device_code=<device_code> | jq -r .access_token)"
   ```

   `MEMQL_TOKEN` reading `null` means the approval had not landed yet: run the same
   command again after a few seconds. The token lasts 15 minutes by default, and the code
   expires after 10 ([Device code](auth/sign-in-paths.md#device-code)).

2. **Write the calls as a program** in the checkout, at `calls-setup/main.go` at the top of
   the repository, so it is part of the module that holds the SDK:

   ```go
   package main

   import (
   	"context"
   	"fmt"
   	"os"
   	"time"

   	memqlclient "github.com/znasllc-io/memql/sdk/go/client"
   )

   func main() {
   	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
   	defer cancel()
   	conn, err := memqlclient.Connect(ctx, memqlclient.ConnectConfig{
   		Endpoint: "https://api." + os.Getenv("MEMQL_DOMAIN"),
   		Token:    os.Getenv("MEMQL_TOKEN"),
   	})
   	if err != nil {
   		fmt.Fprintln(os.Stderr, "connect:", err)
   		os.Exit(1)
   	}
   	defer conn.Close()
   	qc := memqlclient.NewQueryClient(conn.Dispatcher())
   	site := os.Getenv("MEMQL_SITE")

   	if _, err := qc.CallsSiteEnable(ctx, memqlclient.CallsSiteEnableArgs{SiteId: site, On: true}); err != nil {
   		fmt.Fprintln(os.Stderr, "callsSiteEnable:", err)
   		os.Exit(1)
   	}
   	if _, err := qc.CallsPolicySet(ctx, memqlclient.CallsPolicySetArgs{SiteId: site, MaxPeople: 4}); err != nil {
   		fmt.Fprintln(os.Stderr, "callsPolicySet:", err)
   		os.Exit(1)
   	}
   	minted, err := qc.CallsTestKeyCreate(ctx, memqlclient.CallsTestKeyCreateArgs{SiteId: site, Label: "Reviewers"})
   	if err != nil {
   		fmt.Fprintln(os.Stderr, "callsTestKeyCreate:", err)
   		os.Exit(1)
   	}
   	fmt.Println(memqlclient.RowString(minted.Single(), "key"))
   }
   ```

   Leave out the calls you do not want: `callsPolicySet` is only for limits other than the
   defaults, and an argument it is not given keeps its value. Switching calls off is
   `On: false`.

3. **Run it** with the deployable's site id, the last part of its address in MemQL OS
   (`/deployables/<site id>`):

   ```bash
   MEMQL_DOMAIN=$domain MEMQL_SITE=<site id> go run ./calls-setup
   ```

   It prints the test key, once: put it where the people testing the deployable can read
   it. Then delete `calls-setup/`, and `unset MEMQL_TOKEN`.

## The routes

A page calls the fixed routes on its own deployable's origin, under `/_memql/calls/`. Every
POST sends a JSON object (`Content-Type: application/json`) from the deployable's own
origin, holding no field the route does not take. Every answer carries
`Cache-Control: no-store`, and every answer the bff or the edge's own checks give is JSON;
the one exception is a `502` the edge gives as plain text when it cannot reach the bff at
all, so a page must not assume a JSON body on a `5xx`.

| Route | Sends | Answers |
|---|---|---|
| `POST /unlock` | `{"key"}` | the key's session, and sets the cookie |
| `GET /session` | nothing | what the cookie holds; to a seat in an open call, whether it hosts it and, while the countdown runs, when the call ends; to a host, the roster too |
| `POST /start` | `{"name", "confirm", "title"?}`; for a [private room](#private-rooms), `{"privateRoomId", "quoteId", "idempotencyKey", "name", "confirm"}` | `{"call": {"id", "guestToken", "hostToken"}, "join"}`; a private room's visit answers `{"call": {"id"}, "join"}` and no token |
| `POST /schedule` | `{"start", "minutes", "title"}` | the booking: `id`, `start`, `end`, `title`, `guestToken`, `hostToken`, `guestLink`, `hostLink`, `ics` |
| `POST /reschedule` | `{"id", "start", "minutes", "title"}` | the booking, with new links |
| `POST /cancel` | `{"id"}` | `204` |
| `POST /join` | one of `{"token"}`, `{"hostToken"}`, authenticated `{"historyId"}` or authenticated `{"privateRoomId"}` (the owner's other device, [private rooms](#private-rooms)), with `"name"` and `"confirm"`; none, to rejoin on the session's current seat | a join, and the cookie of a new session |
| `GET /queue` | nothing | a join: a waiter's poll, or a fresh pass for a seat already in |
| `POST /host` | `{"action", "seat"}` | `204` |
| `POST /leave` | `{}` (legacy), or `{ "leaveToken", "idempotencyKey", "mode"? }` | `204`: leave this admission; host mode optionally commits the room policy |
| `GET /history` | bounded query parameters below | the authenticated key's private history and overview |
| `POST /history` | a closed `rename`, `archive_preview`, `archive` or `restore` action, or a [transcript action](#after-the-call-reading-email-and-removal) (`transcript_status`, `transcript_read`, `transcript_email`, `transcript_remove`) | the updated history row or archive confirmation; a transcript action answers `{"transcript": {...}}` |

`confirm` is `{"adult": true, "noMinors": true, "terms": "<version>"}`, plus
`"transcript": "<notice version>"` when the person agreed to a transcribed call's
notice, and `start` an RFC 3339 time. A session's answer is `{kind, keyId, seatId, roomId, expiresAt, expiresInMs}`,
its ids bare, and never its token; to a seat in an open call it adds `host: true` while
the seat hosts the call, `countdownEndsAt` (an RFC 3339 time) while the host-left
countdown runs, and to a host the `roster`, each absent otherwise. `expiresAt` less
`expiresInMs` is the server's clock, which a page counts `countdownEndsAt` down from.
An admitted or in-call seat of a [transcribed call](#transcribed-calls) also receives
`transcript`: `{"status": "on"|"stopped", "stoppedAt"?, "historyId"}`, where `stoppedAt`
(RFC 3339) is there once a host stopped transcription and `historyId` is the seat's own
Callkey's history entry for the call, which the history transcript actions take; it is
absent in a call that is not transcribed and for a seat with no Callkey. An admitted or
in-call seat also receives its media `identity` and opaque
`leaveToken`. Match `identity` to the displayed admission before accepting a token;
never decode it in the client or use it without the session cookie. These fields
are absent while waiting, after leaving, or after the room ends. The seat also receives `openedAt`, the open room's persisted start
in RFC 3339. Every participant receives the same start, including late joiners and
reconnects, so elapsed call time uses this start and the server clock rather than the
browser's join time. Waiting, departed and removed seats, ended rooms and sessions
without a seat omit it. This is elapsed room time, not a billing counter. A placed
seat in an open room also receives its plain-text `title`, including while waiting.
For a simulated-funded room it also receives `allowanceEndsAt`, its persisted
RFC 3339 ceiling, independently of `countdownEndsAt`. Before the first admission
this ceiling is the pass expiry; admission fixes the room's available-time ceiling.
Use the same server clock for both countdowns. Unfunded or ended rooms omit it.
Titles collapse whitespace and control characters to spaces; invalid UTF-8 is
refused. Instant start, schedule and rename all enforce 80 grapheme clusters and
2,048 UTF-8 bytes. A blank title becomes `Call · 20 Nov 2026`, using the room's opening
date or the booking's start date in UTC. `POST /host` with
`{"action":"rename","title":"Review","identity":"<current media identity>"}`
returns `{"title":"Review"}` only for the current occupying host. The identity
prevents an old tab from renaming another call after its cookie changes. A
join's answer is
`{outcome, url, pass, identity, host, expiresInMs, retryAfterMs, position, reason, resource, alternatives}`:
`admit` with the media server's address, the pass and the seat's media identity, or
`wait` (behind the lock) or `queue` (with the place, counted from one), each with when to
ask again, in `Retry-After` too. `resource` and `alternatives` are on a waiting opener's
own `queue` answer whose reason is `capacity`, and on no other answer
([Opening a call holds capacity](#opening-a-call-holds-capacity)): `resource` names what
is short (`seats`, `calls` or `talk_load`), and `alternatives`, when present, are up to
three next times the whole call fits, each `{startsAt, minutes, transcription}`. A host's
roster:

```json
"roster": {
  "locked": false,
  "inCall": [{"seat": "<seat id>", "displayName": "Ada", "kind": "person", "host": true, "status": "in_call", "identity": "<media identity>"}],
  "waiting": [{"seat": "<seat id>", "displayName": "Lin", "kind": "person", "since": "2026-11-19T12:00:00Z"}]
}
```

A refusal is `{"error", "reason", "retryAfterMs"}`, its reason stable for a page to
switch on:

| Status | `error` | When |
|---|---|---|
| 400 | `invalid` | a body that cannot be read, a missing confirmation, an unlock whose key does not parse (refused unread, so a page can tell a mistyped key from one that opens nothing), `transcription_consent_required` (a join into a transcribed call without the transcript agreement; show the notice and resubmit with it), and `in_past`, `beyond_horizon`, `too_long`, `title_too_long`, `minutes_invalid` |
| 401 | `no_session` | no session, or one that ended or expired; the cookie is taken back |
| 401 | `invalid_key` | an unlock whose key opens nothing |
| 403 | `forbidden` | `removed`, `key_not_active`, `not_host`, `transcript_not_reader` (a Callkey that may not read the call's transcript), a session that may not do this, and the edge's `foreign_origin` |
| 404 | `not_found` | nothing here: calls off, a link or a booking that opens nothing; every miss is the same 404 |
| 409 | `conflict` | `capacity_full` (with `resource` and `alternatives`), `room_full`, `agent_seats_full`, `in_another_call`, `key_in_call`, `no_media_server`, `overlaps`, `too_many_upcoming`, `started`, `not_waiting`, `transcript_reader_limit` (a join, or a waiter's poll when its turn has come, whose Callkey would be one reader too many; the seat stays waiting), `agent_transcript_declaration_missing` (a person opening a transcribed call an agent booked whose grant no longer carries its person's agreement to the transcript; showing the notice again does not help, the agent's person must approve the grant again with it), `transcription_not_on` (a host's stop, or a transcript action, in a call that is not transcribed), `transcript_closed` (an email request or a removal after the transcript closed), `transcript_remove_in_call` (a removal while one of the Callkey's seats is still in the call), and `not_yet` with when the call opens |
| 410 | `ended` | `call_ended`, `cancelled` |
| 413, 415 | `too_large`, `not_json` | a body over the route's cap, a POST that is not JSON |
| 429 | `limited` | the room's join attempts for this minute, or one of the edge's budgets, with when to ask again |
| 502 | `failed` | anything else, which the bff logs with the route and the deployable |

A private room adds reasons of its own, listed in [its refusals](#refusals).

The bff serves the routes at `/calls/*` and answers only what the edge forwards: the edge
stamps the deployable and its owner, and the bff reads the deployable again under that
owner and requires its calls switch to be on before it reads anything else. Nothing is
read until a key, a link or a cookie of a shape MemQL issues is presented.

### Private call history and archive

History belongs to the session's authenticated key, including an unclaimed guest key
created by an anonymous join. A later passkey claim keeps that key and its history.
It is not a deployable-wide roster: another key cannot read, rename, archive or restore
its rows, even when both keys joined the same call. `accountId` is the opaque key id;
neither key text, invitation tokens nor participant names are returned. A frozen key
may read its history; expired or revoked session authority is refused.

An active history entry can reopen its **existing** call through
`POST /join {"historyId":"<history id>","name":"Returned","confirm":...}`.
It requires the current account cookie; `historyId` is mutually exclusive with
either invitation token. The server resolves the private entry to its current
room, or an already-opened booking's room, and repeats ownership and live-state
checks under account/key/admission gates. It never exposes an invitation or
opens a new room from history. An unopened booking still needs its invitation.

Recovery reuses that key's current or most recently updated seat, preserving its
media identity and waiting-room position across a new sign-in or another replica.
The room's owning key or the seat's current host authority determines controls;
the history role grants nothing. Removed seats, inactive keys, archived/deleted
entries, ended rooms and sessions in another active call are refused. Repeated
recovery requests share the existing seat and the usual join-rate budget.
Regression coverage: `TestHistoryJoin*` in `integrations/calls` and
`TestCallsHistoryJoinRequiresCookieAndForwardsOnlyClosedJoinBody` in
`component/server`.

`GET /history` accepts only `archive=0|1`, `limit=1..50` (default 20),
`period=7|30|90` (default 30), `search` (at most 256 UTF-8 bytes), `role=host|guest`,
`status=active|ended|scheduled|cancelled`, RFC 3339 `from` inclusive and `to` exclusive,
and an opaque `cursor` (at most 4,096 bytes). The complete query is at most 6,144 bytes;
unknown or duplicate parameters are refused by both edge and BFF. This route forwards
only this validated query; other calls routes do not forward query strings.

The response is `{accountId,calls,nextCursor?,collecting,overview}`. A row has
`{id,title,role,status,startedAt?,endedAt?,durationSeconds,costCents,canRename,canArchive,archivedAt?,deleteAt?,transcript?}`,
`transcript` only on a [transcribed call](#after-the-call-reading-email-and-removal)'s
entry.
`host` means the key created or booked the call; later receiving host controls does
not claim earlier hosted time. A scheduled call and its opened room use one history
entry. Titles are plain text. `durationSeconds` is a completed room's elapsed time,
not time attended or billable usage; `costCents` is unavailable (`null`). The active
call's rename still requires its occupying host; an ended room or unopened booking
can be renamed only by its original owning key. An archived title is a fixed snapshot
until restored.

Pages use an immutable source timestamp and opaque id tie-breaker, never an offset.
A cursor is signed for this key, site and filters and expires after 30 minutes;
`cursor_invalid` means restart the list. A new call appears on a refreshed first page
without moving previously paged rows. A filtered page can be empty and still carry a
`nextCursor`, so clients continue until the cursor is absent. Successful start, join
and queue admission attempt their projection after releasing room/account gates,
with a two-second bound. Bookings do the same. Every relevant
source write atomically sets its private `historyPending` bit; only a successful
projection of that exact source version clears it. A crash, timeout or competing
update therefore leaves durable evidence that totals are incomplete on every replica.
The service also observes the current or most recent seat immediately and repairs at
most 20 older source records per read. While `collecting` is true, a client may continue
bounded, non-overlapping reads. Overview totals remain unavailable until the first
source cycle completes and all source bits are clear; pending sources are checked
again after the aggregate read. Ended bookings that never opened a room count as no
hosted call and have no duration.

`overview` is independent of list filters and archive selection. It returns the
requested `periodDays`, `currency:"USD"`, nullable `hostedCalls`, `joinedCalls` and
`hostedSeconds`, and UTC daily `series` of `{date,calls,durationSeconds,costCents}`.
Counts include retained active and ended hosted/joined calls in that period, not
scheduled or cancelled bookings. Duration totals and daily durations include completed
**hosted** rooms only. Archived history remains included until its deadline. A scan
exceeding 1,000 retained rows or 20 native pages in either history list returns
unavailable totals rather than partial totals. The list follows actual native
continuation even when an operator configures a smaller result window; a short
page alone does not prove that history is complete.

Monetary fields come from the authoritative wallet independently of retained call
history. `availableCents` and `reservedCents` reflect a coherent wallet snapshot;
`spendCents` and daily `costCents` count immutable posted debits on their UTC posting
date. Pending checkouts, reservations and estimated call costs are excluded.
`overview.ledger` declares `basis:"posted_wallet_entries"`, a status of `complete`,
`incomplete` or `limited`, and nullable `creditedCents`, `usageDebitedCents`,
`passDebitedCents` and `financialReview`. The pass field describes existing legacy
records. Refund/dispute callbacks can place funding under review; these totals are
wallet entries, not a net-cash or refund statement. History deletion does not erase
posted charges or recreate deleted call details. A stable account without a wallet
has a known zero balance. Changed snapshots are retried at most three times; a scan
that cannot finish within five native cursor pages of at most 200 rows exposes
unavailable totals rather than a partial sum.

`overview.usage` declares `basis:"retained_hosted_call_configuration"`, the same
three status values, and nullable `insightsCalls`, `resourcesCalls` and
`agentHostedCalls`. These count the configuration of retained hosted calls, not
measured inference or media processing. The opening host's kind is immutable;
handover cannot reclassify an earlier human-hosted call. Missing legacy facts stay
unknown. Financial and call-configuration statuses are independent, so clients may
show known wallet totals while history is still collecting. Final response checks
revalidate current account or delegated authority after all reads.

To archive finished or cancelled history, first post
`{"action":"archive_preview","id":"<history id>"}`. The server returns `deleteAt`
and a signed `confirmationToken` bound to the key, row version and exact deadline.
Display that deadline and require explicit acknowledgment, then post
`{"action":"archive","id":"<history id>","confirmationToken":"...","acknowledged":true}`.
The preview expires after five minutes; its deadline is exactly 30 days after preview
creation and does not move when the request is retried. A changed row or stale
confirmation returns `archive_changed`; get a fresh preview and ask again. Replaying
the same successful archive is idempotent and returns the same deadline. Active or
scheduled calls return `history_not_finished`.

`{"action":"restore","id":"<history id>"}` restores metadata before the deadline;
repeating it is harmless. At or after `deleteAt`, reads hide the row and restore returns
`history_expired`. The bounded hourly retention pass physically removes every version
of the expired history entry under the same cross-replica gate used by restore. It
requires a matching suppression receipt and preserves records if that proof is
missing. The receipt retains only an opaque keyed id, site/owner scope and deadline,
so source repair cannot recreate deleted history. Operational room, seat, key,
safety and wallet records are untouched; their separate retention policy still
governs their titles and other operational data. Backup retention is also separate.

`{"action":"rename","id":"<history id>","title":"Review"}` returns `{call:...}`
after checking the source's owner and current live host authority. Archive and restore
also return `{call:...}`; archive includes its unchanged `deleteAt`. Neither a claimed
history role nor a browser-supplied account id is authorization.

## Environment

| Variable | Read by | Is |
|---|---|---|
| `MEMQL_CALLS_MEDIA_PROVIDER` | bff | `docker-local` or `hetzner`, recorded on the media server and decided on by nothing |
| `MEMQL_CALLS_MEDIA_API_URL` | bff | the control API: http, https, ws or wss |
| `MEMQL_CALLS_MEDIA_PUBLIC_URL` | bff | where browsers connect: wss or https |
| `MEMQL_CALLS_MEDIA_SEATS` | bff | how many participants the server carries at once |
| `MEMQL_CALLS_MEDIA_API_KEY`, `MEMQL_CALLS_MEDIA_API_SECRET` | bff | the key pair rooms and passes are signed with; the secret 32 characters or more |
| `MEMQL_CALLS_MEDIA_WEBHOOK_KEY`, `MEMQL_CALLS_MEDIA_WEBHOOK_SECRET` | bff | the key pair the server signs its webhooks with, the secret 32 characters or more. Use a key other than the API key: LiveKit holds one secret per key, so a server given the same key twice cannot keep both secrets, and `memql-media configure` refuses it (the bff does not check) |
| `MEMQL_CALLS_TRANSCRIPTION_TALKERS` | every node (the plug-in is on every node type) | how many talkers the speech worker can transcribe at once, a decimal with at most two places (`16.5`; unset is 0). With the media seats and, when commerce is on, the admission envelope's open calls and participants, it is the capacity every booking and every opening is held to, so unset refuses every transcribed call (`capacity_full`, `talk_load`); a bad value refuses the boot of any node that reads it |
| `MEMQL_CALLS_MEDIA_HOST_SUFFIX` | edge | the DNS name every media server's host is at or under, which a calls page's policy admits |

**All eight or none.** With none set the bff records no media server, and on a cluster
that never had one a call can be neither started nor opened (`no_media_server`); a
server recorded before stays recorded and is still placed on
([Removing a server](#removing-a-server)). A partial set refuses the bff's boot, naming
what is missing. The eight come from the `memql-calls-media` Secret, which
the bff reads optionally (`deploy/k8s/components/calls-media`), so an installation
without it starts unchanged. At boot the bff records the server the values name and
seals its key pairs into the `calls.media.bootstrap` and `calls.media.webhook` global
secrets, and the first boot that finds no key pepper generates `calls.key-pepper`. The
pepper is never replaced: every key's digest depends on it. A pod reads its environment
when it starts, so a Secret created or changed afterwards reaches the bff when it
restarts.

**The suffix** is derived as `media.<domain>` in every overlay, so set it only when the
media servers live under another name. Unset, or not a host name, a calls page's policy
names no media server: the routes answer and passes are minted, but the browser refuses
to connect to the call, and the edge's one warning at boot is the clue.
[Environment variables](env-vars.md) lists all nine.

### The local media server

Locally the media server is three containers beside k3d, from `deploy/media/compose.yaml`:
LiveKit, its Redis, and Caddy terminating TLS with the front door's mkcert pair at
`wss://media.<domain>:7443`.

```bash
make media-up     # start it; make up runs this last
make media-down   # stop it and remove its rendered configuration; make down runs this first
make up MEDIA=0   # bring the cluster up without it
```

`make secrets` seeds the `memql-calls-media` Secret whether or not the media server runs,
so with `MEDIA=0` or after `make media-down` the bff still places calls on a server that is
not running, and a join fails when the call's room is opened; `make media-up` starts it
again and nothing needs restarting.
[Reproduce the cloud locally](reproduce-the-cloud-locally.md#the-calls-media-server) has the
rest.

## A deployable on its own domain

A calls deployable can answer on a domain of its own (a custom domain binding), and the
links its calls hand out then name that domain. When the domain sits behind a fronting
proxy such as Azure Front Door, the binding declares the front in `frontedBy`, so that its
pointing check accepts the CNAME chain through the front's endpoint:
[Behind Azure Front Door](front-door.md#behind-azure-front-door). The edge's same-origin
check compares a POST's `Origin` with the request's `Host`, so the front must forward the
`Host` header unchanged, as that section configures it. The media server is never behind
the front: browsers connect to it directly.

**Behind a front, the edge's budgets are the front's.** The edge counts its calls budgets
(10 unlocks/account authentication mutations, 30 joins, 120 host controls, hang-ups and
explicit logouts, and 600 reads/other requests a minute per
address, on each replica) by the right-most `X-Forwarded-For` address, and behind a front
that address is the front's, not the visitor's. So every visitor arriving through one
front address shares those budgets: one of them sending 10 unlocks a minute keeps the rest
from unlocking, and enough polling pages behind one address use up its 600 between them.
Hanging up, the host's controls and logout have their own 120, so polling, joining and
authentication attempts never spend their budget. Account GETs use the ordinary read
budget. Only a small account POST containing exactly `{"action":"logout"}` receives
the control budget; ambiguous, extra-field and other account payloads remain subject to
the authentication limits. The front's own per-address rate limit
([Behind Azure Front Door](front-door.md#behind-azure-front-door), step 4) is what bounds
each visitor until the edge can learn the visitor's address behind a proven front.

## Production media server

A production media server is one Hetzner Cloud server in a US location (`ash`,
Ashburn, or `hil`, Hillsboro) running LiveKit, the Redis it keeps room state in, and
Caddy with the layer-4 module in front of both. The engine reaches it through the eight
`MEMQL_CALLS_MEDIA_*` values in the installation's `memql-calls-media` Secret:

| Value | On a Hetzner server |
|---|---|
| `MEMQL_CALLS_MEDIA_PROVIDER` | `hetzner`, recorded on the media server and decided on by nothing |
| `MEMQL_CALLS_MEDIA_API_URL` | `https://m1.media.<domain>`: the control API, through Caddy |
| `MEMQL_CALLS_MEDIA_PUBLIC_URL` | `wss://m1.media.<domain>`: where browsers connect |
| `MEMQL_CALLS_MEDIA_SEATS` | how many participants the server carries at once |
| `MEMQL_CALLS_MEDIA_API_KEY`, `MEMQL_CALLS_MEDIA_API_SECRET` | the key pair rooms and passes are signed with |
| `MEMQL_CALLS_MEDIA_WEBHOOK_KEY`, `MEMQL_CALLS_MEDIA_WEBHOOK_SECRET` | the key pair the server signs its webhooks with |

**Sizing the seats.** `MEMQL_CALLS_MEDIA_SEATS` is the number every booking and every
opening is held to ([Opening a call holds capacity](#opening-a-call-holds-capacity)), so it
is the server's planning point and not a guess. The benchmark's planning points for a
CPX21 server (about 70% CPU, packet loss at or under 0.2%) are 80 two-person calls or 20
eight-person calls: 160 seats each. Set **160** for a server of that size. Seats are one
number for every call shape, so 160 allows four forty-person calls at once, fewer than the
six or seven measured, on purpose while relayed (TURN) and real-network traffic is
unmeasured. A smaller server gets a lower value. The value reaches the bff when it
restarts; a lowered value never cuts a call or a booking that already holds capacity
([Keeping the ledger true](#keeping-the-ledger-true)).

An installation runs one media server for now: the eight values name exactly one, and
every call is placed on it. `<domain>` below is the installation's domain, and `m1` the
server's name.

You need a Hetzner Cloud project with your SSH public key in it (Security > SSH keys)
and a read-write API token for it (Security > API tokens); the instance's DNS; a way to
set the instance's Secrets; and `curl`, `jq`, `openssl` and `ssh` on your machine.

### 1. Provision the server

`scripts/media/provision-hetzner.sh` reads the API token from `HCLOUD_TOKEN` in your
environment. Read it without echoing it, so it lands in neither the terminal nor the
shell's history:

```bash
read -rs HCLOUD_TOKEN && export HCLOUD_TOKEN
```

Look first, then create:

```bash
scripts/media/provision-hetzner.sh --name=m1 --location=ash --server-type=<type> \
  --ssh-key=<key name> --dry-run=true
scripts/media/provision-hetzner.sh --name=m1 --location=ash --server-type=<type> \
  --ssh-key=<key name> --confirm=provision-m1
```

`--server-type` is a type the location offers (Hetzner's console lists them). Size it by
a load test; until one has run, start with at least 4 GB of memory. `--image` defaults
to `ubuntu-24.04`, the only image the server's first boot is written for.

The dry run calls nothing and needs no token: it prints the two requests a run would
send and, on stderr, the cloud-init the server would boot with. A run without
`--confirm=provision-<name>` is refused before anything is called, because the server
is billed by the hour. A run:

1. creates the firewall `memql-media`, once, and applies it to every server labelled
   `memql-media`;
2. creates the server, labelled `memql-media=m1`, with an IPv4 and an IPv6 address and
   your SSH key;
3. answers `{serverId, ipv4, ipv6}`. `ipv6` is the server's own address, the first in
   the /64 Hetzner routes to it.

Run again, it answers the server it made and creates nothing. It refuses a server or a
firewall of that name that it did not make, and a server it made that is somewhere
else or of another type: it never changes an existing server to match.

The firewall opens these ports, and the server's own firewall (ufw) opens the same:

| Port | For |
|---|---|
| 22/tcp | SSH, for step 3, which hands the server its keys |
| 80/tcp | certificate issuance (the ACME HTTP challenge) |
| 443/tcp | signalling, the control API and TURN over TLS, routed by server name |
| 7881/tcp | media over TCP |
| 7882/udp | media over UDP |
| 3478/udp | TURN over UDP, which also serves participants as STUN |
| ICMP | ping, and path MTU discovery |

The script creates the firewall and never rewrites one that exists, so you may narrow
the SSH rule to your own address in the Hetzner console (and the matching `ufw` rule on
the server).

The server's first boot installs Docker from Ubuntu's archive, writes the media
server's files to `/etc/memql-media`, opens the host firewall and pulls the pinned
images. It starts nothing: the server cannot run before it has its keys.

### 2. Add the DNS records

| Name | A | AAAA |
|---|---|---|
| `m1.media.<domain>` | `ipv4` | `ipv6` |
| `turn.m1.media.<domain>` | `ipv4` | Do not publish |

The first is where browsers connect and the engine drives the server; the second is
its TURN server, which LiveKit offers browsers at port 443 under that name. This
provisioned TURN path uses the server's IPv4 `rtc.node_ip` and LiveKit's IPv4 relay
bind address. Publish **only A for the TURN name**, even when the media hostname has
both A and AAAA. Caddy preserves the original connection addresses through PROXY
v2; advertising IPv6 for this TURN path can select an address family its relay
allocator cannot bind. The pinned LiveKit configuration does not expose Pion's
`StrictAddressFamily` option; adding an unsupported YAML field is not a repair.

For an existing installation, compare the exact TURN record before removing its
AAAA record and preserve the media hostname's A/AAAA records. Wait for the old
record's TTL to expire, then qualify authenticated TURN allocation and a real relay
connection through the public hostname. A successful TLS certificate handshake
alone does not qualify allocation. This script reports server addresses but never
writes DNS. Dual-stack TURN requires a separately supported and tested relay
configuration before advertising AAAA.

Caddy obtains a certificate for each name as soon as it starts, so both names must
point at the server before step 3. Any published AAAA record must be reachable;
a certificate authority may prefer IPv6 when it finds one.

**The server's public host must sit under the media host suffix**, which is
`media.<domain>` unless you set it otherwise (step 4): a calls page's policy lets the
browser connect only to hosts under that suffix, and the browser refuses any other host
without telling the page why. The TURN name is the public host with `turn.` in front,
so it is under the suffix too. The suffix's own host, `media.<domain>`, is reserved:
no deployable can take it.

### 3. Make the eight values, hand them to the server, and put them in the Secret

Write the eight values to a file only you can read, one `NAME=value` a line with no
quotes (the format `kubectl` reads and the server's command reads). `echo` is built
into the shell, so the new secrets appear in no command line:

```bash
umask 077
{
  echo "MEMQL_CALLS_MEDIA_PROVIDER=hetzner"
  echo "MEMQL_CALLS_MEDIA_API_URL=https://m1.media.<domain>"
  echo "MEMQL_CALLS_MEDIA_PUBLIC_URL=wss://m1.media.<domain>"
  echo "MEMQL_CALLS_MEDIA_SEATS=<seats>"
  echo "MEMQL_CALLS_MEDIA_API_KEY=callsapi$(openssl rand -hex 12)"
  echo "MEMQL_CALLS_MEDIA_API_SECRET=$(openssl rand -hex 32)"
  echo "MEMQL_CALLS_MEDIA_WEBHOOK_KEY=callshook$(openssl rand -hex 12)"
  echo "MEMQL_CALLS_MEDIA_WEBHOOK_SECRET=$(openssl rand -hex 32)"
} > media.env
```

Hand them to the server, over SSH, on the standard input of the command its first boot
installed (the first connection asks you to confirm the server's host key):

```bash
ssh root@<ipv4> memql-media configure --domain=<domain> < media.env
```

`memql-media configure` waits for the first boot to finish, checks the values (all
eight, the provider `hetzner`, the control API at the public host over TLS, secrets of
32 characters or more, two different keys), renders LiveKit's configuration from the
same template the local target uses (`deploy/media/livekit.yaml.tmpl`, with the
server's public IPv4 from Hetzner's metadata, the webhook URL
`https://api.<domain>/inbound/livekit`, and its TURN server on), renders Caddy's for the
two names, starts the server, and waits until both names answer through Caddy: LiveKit
health at the public host, and a TLS handshake with a certificate for the TURN name (what
answers behind that name is TURN, so the handshake is the whole check; each attempt
gives up after 10 seconds, so a name that never completes TLS cannot hold the command).
If it reports either missing, the server is started but Caddy has no certificate for
that name yet: check the records from step 2 and that ports 80 and 443 reach the server,
then run the same command again, which changes nothing already in place and checks
again.

Then put the same file in the instance's `memql-calls-media` Secret, the way the
instance keeps its Secrets: an entry in its secret store that its ExternalSecret reads,
or directly:

```bash
kubectl create secret generic memql-calls-media --namespace=memql --from-env-file=media.env
```

The bff reads the Secret optionally: an installation without it starts unchanged, and a
join answers that no media server is configured. Delete `media.env`, or keep it only
where the instance keeps its secrets; it holds both key pairs.

**Why the keys travel this way.** The server's user data, which its first boot runs, is
kept by Hetzner and handed out again (through its API and console, and through the
metadata service to every process on the server), so the cloud-init carries no key,
token or secret, and the provision script never reads the media server's values at all.
The keys arrive on the command's standard input instead: `ssh` carries it encrypted to
the server it authenticated, the values are in no command line (which every process on
a machine can read), in no container's environment, and in no file on the way, and the
credential copies are the configuration the server runs on: the two key pairs in
`/etc/memql-media/livekit.yaml`, and the purpose-derived native signalling guard in
`/etc/memql-media/caddy.json`, both mode 0600 in a 0700 directory. What runs on the server
can sign passes with those keys, so the server is the one place outside the cluster
that holds them.

### 4. Check the media host suffix

The edge's `MEMQL_CALLS_MEDIA_HOST_SUFFIX` is derived from the installation's domain as
`media.<domain>` (`deploy/k8s/components/calls-media`), so a server named
`m1.media.<domain>` needs nothing set. Override it only when the media servers live
under another name: patch the value on the edge Deployment in the instance's overlay,
to a DNS name every server's public host is under. `memql-media configure` warns when
the public host is not under `media.<domain>`.

### 5. Sync

Sync the instance (its ArgoCD Application), then restart the bff so it reads the Secret:
a pod reads its environment when it starts, so a Secret created or changed after the bff
started reaches only the pods started after it.

```bash
kubectl rollout restart deployment/bff --namespace=memql
kubectl logs deployment/bff --namespace=memql | grep "calls: media server ready"
```

At boot the bff records the media server the values name and seals its credentials, and
the `callsMediaServers` builtin (a cluster owner's read) lists it with provider
`hetzner` and its public URL. Calls are then switched on deployable by deployable, with
`callsSiteEnable`.

### Draining a server

MemQL does not yet move calls between servers or mark one as draining, so a server leaves
service only when no call is open on it. To drain it:

1. Switch calls off on every deployable that has them on (`callsSiteEnable` with
   `on: false`). Their calls routes then answer `404`, so nobody starts or joins a call;
   people already in a call keep talking until they leave.
2. Wait until the server holds no room:

   ```bash
   ssh root@<ipv4> memql-media rooms
   ```

   It prints how many rooms LiveKit holds; drained is `0`.

### Rotating the keys

Rotating restarts LiveKit with the new keys, which ends every call on the server, and
until the bff restarts too a pass it mints is signed with the old key. So:

1. Drain the server.
2. Write a new `media.env`: the same first four values, two new key pairs.
3. Hand it to the server: `ssh root@<ipv4> memql-media configure --domain=<domain> < media.env`.
4. Replace the instance's `memql-calls-media` Secret with it, and restart the bff (step 5):
   at boot it seals the new credentials over the old ones.
5. Switch calls back on.

### Replacing a server

A server keeps what its first boot wrote and pulled: the LiveKit template, the compose
file, `memql-media` itself and the pinned images. `memql-media configure` renders from
those files, never from the repository. Updating the repository alone changes nothing
on an existing server. Use a reviewed drained upgrade for the fixed configuration
boundary below, or replace the server when changing its infrastructure. To move the
installation from `m1` to `m2`:

1. Drain `m1`.
2. Create `m2` from the new revision: steps 1 to 3 under its own name, with its own DNS
   records and a `media.env` of its own, with new key pairs.
3. Put `m2`'s values in the `memql-calls-media` Secret and restart the bff (step 5): the
   media server MemQL records takes `m2`'s addresses and keys.
4. Check that a call works, then switch calls back on.
5. Remove `m1`, below.

### Upgrading the fixed signalling boundary on an existing server

The cloud renderer routes only `GET /rtc`, `/rtc/validate`, `/rtc/v1` and
`/rtc/v1/validate` through `https://api.<domain>/media/rtc...`, with a fixed Host and
verified TLS server name. Caddy removes a caller's `X-MemQL-Media-Signal` before that
forward. The native BFF validates the issued token's native proof and current authority,
journals the handshake, and calls the same configured media API URL with a private
purpose-derived guard. Only the exact guard selects the loopback LiveKit RTC upstream.
This prevents an issued participant JWT alone from selecting that upstream and avoids
a proxy loop. The guard is SHA-256 of `memql-media-signal-v1:` plus the registry API
secret. It is distinct from participant JWTs, but is **not** an independently random
credential. API-secret rotation changes it on both sides.

The existing public API URL is retained. Its exact POST RoomService methods and
`/twirp/livekit.Ingress/{Create,List,Delete}Ingress` remain protected by LiveKit's
administrative JWT checks; the private signal guard does not authorize control RPCs.
There is no wildcard control route. Other methods and paths return 404, except exact
root GET health. Raw LiveKit HTTP binds only `127.0.0.1:7880`; Caddy's intermediate HTTP
listener binds only `127.0.0.1:7884`. Neither is a public listener. TURN's TLS SNI route,
media UDP, and the existing public port 443 are unchanged. The base does not activate an Ingress publisher merely by allowing its control
methods. The separate, explicit resource profile below enables the bounded worker.

Perform this as maintenance on the existing host; it does not require provisioning a
new billed server, new DNS names, or a device-control service:

1. Deploy and verify the matching engine and front-door routes first. Confirm the
   fixed native `/media/rtc` routes are served and the registry retains this media
   server's exact API URL and credentials. Keep the matching client unpublished.
2. Record the exact reviewed engine commit. Render `provision-hetzner.sh` with
   `--dry-run=true` and the existing nonsecret server arguments; this makes no provider
   request. From the returned `user_data`, extract only these three `write_files`
   entries with a YAML parser: `/usr/local/sbin/memql-media`,
   `/etc/memql-media/compose.yaml`, and `/etc/memql-media/livekit.yaml.tmpl`.
   Retain their SHA-256 hashes with the commit. Do not execute the entire cloud-init
   document on an existing host or replace its firewall, Docker daemon configuration,
   certificate directory, or Secret.
3. Drain the server as above and verify `ssh root@<ipv4> memql-media rooms` reports
   zero. This configuration change recreates containers and interrupts media.
   Preserve a private backup of the current three files and rendered configurations.
   Copy only the three reviewed files over the existing authenticated owner SSH
   connection, and install their declared modes. This is operator deployment access;
   it adds no SSH endpoint to the application.
4. Retrieve the existing eight-value media environment from the installation's
   protected Secret or recovery store without printing it. Run
   `ssh root@<ipv4> memql-media configure --domain=<domain> < media.env`.
   Do not rotate credentials accidentally or include the environment in Git, argv,
   evidence receipts, user data, or logs. Re-running unchanged input is idempotent.
5. Before publishing, verify raw HTTP ports are unreachable remotely, anonymous and
   participant-JWT control requests are denied, public RTC reaches native admission,
   a valid native call connects without a proxy loop, and issued/refreshed-token
   reentry after revocation is denied with provider cleanup readback. Exercise both
   protocol paths, validation while connected, reconnect, and TURN. Record exact
   engine/client/template versions and served results. Health alone proves none of
   these authority properties. Unknown cleanup remains pending.

#### Rolling back a drained media upgrade

Keep calls disabled and confirm zero provider rooms, no active ingress pipeline,
and completed native cleanup before rollback. Record whether the optional
`resources` profile was enabled. Restore one reviewed backup bundle with its
matching helper, Compose file, template and rendered configuration; preserve the
current operator credentials and certificate directory. An enabled resource
profile also needs its matching private `ingress.yaml`. Preserve ingress's
`logging.driver: none` even when restoring older files.

Restoring files alone does not replace running containers. The helper can report
an unchanged configuration when Compose or helper files were replaced, so run an
explicit recreation from the restored bundle. Use exactly the command matching
the recorded profile. For an enabled resource worker:

```bash
docker compose --project-name memql-media --file /etc/memql-media/compose.yaml --profile resources up --detach --wait --force-recreate --remove-orphans
```

When resources were not enabled:

```bash
docker compose --project-name memql-media --file /etc/memql-media/compose.yaml up --detach --wait --force-recreate --remove-orphans
```

A profile change requires separate drained publisher removal; omitting the
profile flag alone does not prove an existing ingress container stopped.
Preserve the certificate directory, volumes, firewall rules and Secret during
this recreation. Check the actual image/config versions, enabled service set,
ingress log driver, private raw ports, public health/TURN, native-admission
routing and cleanup before enabling calls again.

A backup with legacy direct RTC routing is not a guarded rollback. Keep calls
and the matching client disabled until the fixed admission boundary is restored
and independently verified. Never reopen legacy direct RTC while that client is
active. Record the rollback source versions and served evidence separately from
the failed upgrade; health alone is insufficient.

Offline configuration tests and pinned-Caddy validation are not production acceptance:

```bash
GOMAXPROCS=2 go test -p 2 ./scripts/media -count=1
MEMQL_TEST_MEDIA_CLOUD_GUARD=1 GOMAXPROCS=2 go test -p 2 ./scripts/media -run '^TestCloudSignallingGuardPinnedCaddyValidation$' -count=1
```

The opt-in starts a disposable, network-disabled container from the pinned production
Caddy image with synthetic credentials. It validates the full rendered configuration
without obtaining certificates or contacting a cloud provider. Only actual target
checks establish that the upgraded production boundary is active.

### Optional WHIP resources on the existing host

After the fixed signalling upgrade, `memql-media configure --ingress=true` enables the
`resources` Compose profile on that same host. It uses LiveKit Ingress 1.6.0 pinned to
digest `sha256:8417446ede56ed378a83fc97bcdc335a328d62b5fb5b1061377f56741b3c276e`.
The private `ingress.yaml` reuses the current operator API key pair, connects only to
loopback LiveKit/Redis, and supplies the existing public media host as the native
WHIP base URL. The owner still separately starts an exact approved resource lease;
enabling the worker neither starts a publisher nor accesses a device. A subsequent
configure without the flag retains an already configured worker. `--ingress=false`
is refused; draining and removing an active publisher requires explicit maintenance.

Only these WHIP paths reach the fixed local worker:

| Methods | Path |
|---|---|
| POST, OPTIONS | `/whip` or `/whip/<streamKey>` |
| PATCH, DELETE, OPTIONS | `/whip/<streamKey>/<resourceId>` |

The identifiers must be 1–256 letters, digits, underscores or hyphens. The provider
checks the native-created stream key; a participant JWT does not authorize resource
input. Request bodies are capped at 128 KiB. Caddy removes the private signalling
header, retains WHIP's stream-key authorization, and exposes no worker health,
debug, RTMP, relay, URL-pull, or arbitrary proxy route. OPTIONS is the provider's
bounded browser preflight, not a publication grant. RTMP is explicitly disabled
(`rtmp_port: -1`), UDP URL pull is off, and the native adapter only creates WHIP input.
The worker's internal HTTP relay binds loopback. Its raw WHIP HTTP port is private
behind both firewalls; the provider itself listens on port 8080, so remote denial
must be verified instead of assuming that listener is loopback.

This optional input needs **UDP 7885** to the existing host in both its Hetzner
firewall and UFW, in addition to the existing media rules. Review/add only that rule
on the existing firewalls and preserve their SSH restrictions and other rules;
configure deliberately does not rewrite either firewall. Keep raw TCP 8080, 8081,
9090 and 1935 unreachable remotely. No new server, DNS name or public TCP listener
is required. Existing TURN continues serving call participants; this WHIP worker's
UDP input needs its own qualification on the owner's network.

The worker is capped at **1.25 CPU, 1536 MiB and 256 processes**. The
[pinned provider schema](https://github.com/livekit/ingress/blob/v1.6.0/pkg/config/config.go)
`cpu_cost` assigns 1.0 CPU to a WHIP request and keeps a 0.1 idle ratio; this is the
provider's measured-load admission, **not a hard one-publisher semaphore**. The
native resource contract retains transcoding and its approved output codec, source,
dimensions, FPS and bitrate bounds. These container limits do not prove an inbound
RTP bandwidth ceiling. Do not raise the server's seat or resource capacity from
these configuration numbers.

Both local and cloud ingress use the provider's `logging.level: error` setting
and an ingress-only Docker `logging.driver: none`. The pinned provider logs raw
stream keys in warnings, and its child/SDK error output is not a redacted interface.
The level suppresses known key-bearing warnings; Docker's setting prevents retained
stdout/stderr at every level. Other containers keep their existing log policy.
Use sanitized native resource status, provider publication/cleanup readback, and
container CPU, memory, exit and restart state for qualification. Do not attach or
persist provider output with real credentials. Recreate an existing ingress container
through the drained upgrade to apply its logging driver; configuration files alone
do not change a running container. This prevents future Docker retention and does
not erase historical logs or copies. Any historical key known to have been exposed
must be revoked through the resource lifecycle.

On the existing host, first record its actual available CPUs and memory; do not
infer them from an instance-type label. Qualify one bounded synthetic resource plus
an ordinary two-person call. Record host/container CPU, memory and restart state,
publication/recipient delivery, source bounds, stop/delete readback, old stream-key
reentry refusal, and continuity of the ordinary call. If the worker refuses
capacity, cannot sustain the test, or cleanup is unknown, keep resource availability
pending and stop that test; do not bypass admission, increase the instance, or incur
new provider charges. A rendered profile and the offline upgrade regression do not
establish this target's capacity.

### Removing a server

Drain it first. MemQL repairs a call's seats from what its media server reports, and a
server that is gone reports nothing, so a call still open on a removed server is never
repaired: its seats stay in the call.

- **To replace it**, follow [Replacing a server](#replacing-a-server), which removes the
  old server last.
- **To leave the installation without one**, keep calls off. With the eight values gone
  from the Secret the bff records nothing new, but it keeps the media server it recorded
  last and places calls on it, so switching calls on again would place them on a server
  that is not there, and every join would fail when its room is created.

Delete the server in the Hetzner console, or with `hcloud server delete m1`, and remove
its four DNS records. The `memql-media` firewall stays for the other media servers;
delete it with the last one.

### What runs on the server

| Container | Image | Does |
|---|---|---|
| `livekit` | `livekit/livekit-server:v1.13.7`, pinned by digest | signalling and the control API on loopback port 7880, media on 7881/tcp and 7882/udp, TURN on 3478/udp and behind Caddy on 5349 |
| `redis` | `redis:7.4-alpine`, pinned by digest | room state, on loopback, none of it kept: a restarted server starts empty and MemQL repairs its calls' rows |
| `caddy` | `livekit/caddyl4:v2.11.3`, pinned by digest | port 443, routed by TLS server name: the public host to the fixed HTTP guard on loopback 7884, the TURN name to its TURN server with the client's address in a PROXY header; the certificates for both |
| `ingress` (optional `resources` profile) | `livekit/ingress:v1.6.0`, pinned by digest | bounded WHIP input through Caddy, UDP 7885, trusted loopback publishing; RTMP disabled |

The base services and optional worker run on the host's network, from
`/etc/memql-media/compose.yaml`, and Docker restarts them after a reboot. Docker runs
with `live-restore`, so a restart of the Docker daemon, which Ubuntu's unattended
security updates make when they update Docker, leaves the containers and their calls
running. The base containers log to the system journal (Docker's `journald` log driver),
and the journal keeps nothing past six days and at most 1 GB, and does not forward to
syslog, whose file Ubuntu keeps for about five weeks
(`/etc/systemd/journald.conf.d/90-memql-media.conf`), so LiveKit's logs, which name
participants' identities and rooms, live less than a week; `docker logs` and
`docker compose logs` read them there. The optional ingress container uses driver
`none`, because its provider diagnostics can contain credentials. A
server is made with the LiveKit and Redis versions the local target runs, and keeps them
until an explicit drained upgrade or replacement: an upgrade of LiveKit
is reviewed first, for both targets. The Caddy build is LiveKit's own, Caddy with the
layer-4 and YAML modules.

A server made from a revision matches that revision's local target wherever the two can
agree: rooms exist only once MemQL creates them, the codecs are Opus with redundancy,
VP8 and H.264 with retransmission, a participant receives at most 10 video tracks at
once, and the webhook sends only the four events MemQL applies. Unlike the local target,
it runs its own TURN server, so a participant whose network lets out only HTTPS still
reaches it.

## Troubleshooting

- **Every calls route answers `404` `not_found`.** The deployable's calls switch is off,
  the deployable is not live or is system-owned, or the edge has no
  `MEMQL_EDGE_API_TARGET`. When the edge forwarded a request and the bff answered `404`,
  the bff logs `calls surface: a request was answered 404, see reason`, with the reason:
  the stamped owner reads no row of the deployable, the read answered another deployable,
  the stamped owner is not the deployable's owner, or its calls switch is off.
- **A start or a join answers `409` `no_media_server`.** The cluster has no active media
  server: the `memql-calls-media` Secret is missing, or the bff started before it existed
  and needs a restart. `callsMediaServers` lists what the cluster places calls on.
- **A start or a join answers `502` `failed`, and the bff logs
  `calls surface: a request failed` with an error about opening the call's media room.**
  MemQL could not reach the media server's control API. Locally, run `make media-up`; in
  production, check the server, its Caddy and `MEMQL_CALLS_MEDIA_API_URL`.
- **A page is handed a pass, and the browser never connects.** The page's policy does not
  admit the media server: its public host must be under `MEMQL_CALLS_MEDIA_HOST_SUFFIX`,
  and the edge warns at boot when the suffix is unset or not a host name. Or the browser
  does not trust the server's certificate, or, in production, the participant's network
  lets out only HTTPS and the TURN name has no certificate: `memql-media configure`
  checks both names and says which one does not answer.
- **Seats read `in_call` only up to 30 seconds after their participants connect, and a
  participant who left stays listed until a pass closes the seat.** The media server's
  webhooks are not arriving. The reconcile pass still repairs every call every 30
  seconds -- it moves a seat whose participant it sees to `in_call` and closes one that
  has stayed gone -- so calls work, with that lag. Check that the server reaches
  `https://api.<domain>/inbound/livekit` (locally, the LiveKit container trusts the
  mkcert root and maps `api.<domain>` to the host), and that the bff answers there: one
  with no media server configured answers `404`.
- **The bff's boot is refused, naming `MEMQL_CALLS_MEDIA_*` values.** A partial set of
  the eight: set them all, or none.
- **A join answers `429` `limited`.** The room has taken its `roomJoinsPerMinute` join
  attempts for this minute, or one of the edge's budgets ran out; the answer says when to
  ask again.
- **A call ended.** Its room's `endReason` says why: a host ended it (`ended`), the
  host-left countdown ran out (`host_left`), or the last person left with nobody waiting
  (`empty`). A booked call ends neither of the last two ways before its start, nor, when
  its host never came, before its booked end.
- **Everybody's connection dropped at once.** The media server restarted, or the call's
  media room was closed. Each page asks for a fresh pass (a poll or a rejoin), and each
  pass opens the call's media room again first, so everybody comes back into a room that
  exists. A reconcile pass that lands before they are back closes nobody: it records each
  seat missing, and closes only one still missing `passTtl` later, so everybody back
  within that keeps their seat. On a production server Docker runs with `live-restore`,
  so a restart of Docker alone, which an unattended security update can make, leaves
  calls running; a restart of LiveKit ends them.
- **A person a host removed is back.** A pass cannot be revoked, so the reconcile pass
  disconnects their identity again within 30 seconds whenever the media server shows it.
  A person who cleared their session and came back through the link has a seat of their
  own ([Known limits](#known-limits)).
- **A page's background blur does not start.** A calls page's policy allows compiling
  WebAssembly (`'wasm-unsafe-eval'` in `script-src`) and nothing more, so the policy lets
  it run; the page has to load the model the blur runs from its own origin.

## Known limits

- One media server per installation, and calls are not moved between servers. Capacity is
  the sum of the seats of the servers recorded, so a second server is a change to the seat
  value and the plan for it, not a second ledger. The ledger is kept true by the repair
  pass (every 30 seconds) and the daily audit (04:50), described in
  [Keeping the ledger true](#keeping-the-ledger-true); between passes a hold can over-count
  and never under-counts.
- Private rooms have their own limits, among them how a visit holds capacity and that camera
  places are first come, first served
  ([Known limits of private rooms](#known-limits-of-private-rooms)).
- No operation drains or removes a media server. A media server's row has a state
  (`active`, `draining`, `removed`), but only the boot that records the server writes it,
  as `active`, so a server leaves service by being [drained](#draining-a-server) by hand. A
  call still open on a server that is gone is never repaired.
- One webhook credential. Every media server's webhooks are verified with the one
  `calls.media.webhook` key pair, so a second server with webhook keys of its own needs
  the engine to find the credential by the webhook's issuer first.
- A removed person who clears their session and comes back through the call's link takes
  a new seat: nothing identifies a person across sessions yet.
- A booked call whose host never came holds the key's one call until its booked end
  and the grace while guests wait behind its lock. An ad hoc call whose queued host
  abandons it is bounded by the host-left grace after leaving or queue-lease expiry;
  `TestAdHocCallWhoseQueuedHostGivesUpHasBoundedGrace` covers both paths on independent
  service instances, along with return and key-holder handover regressions.
- Everything calls keeps for a deployable belongs to the owner it had when it was
  written. After a deployable changes owner, its keys, bookings and calls open nothing
  (they are read as the new owner), `callsPolicySet` on it fails for good (its policy row
  keeps the old owner), and it runs on the default limits. Part 1 moves no calls
  deployable to a new owner; this is to be fixed before part 2, where a transfer would
  strand paid keys. Client approval changes no owner either: a deployable's paid keys
  stay its owner's, also when that owner is a primary person the deployable's client
  account has removed or never added.
- A call on a deployable whose owner is not in its client account still starts and
  sets up its media: every calls row is read and written for the site's account,
  under a mark, in the owner's name (client approval;
  `TestACallIsStartedOnASiteWhoseOwnerIsNotInTheAccount`,
  `TestACallSetsUpMediaWhenTheSitesOwnerIsNotInTheAccount`). A call's rows follow
  their site, so that owner, in their own session, reads none of them. Two gaps
  remain: a linked calendar key on such a site reads as not active, and its bookings
  do not count toward the owner's busy time (`nativeCalendarKeys` names no account);
  and for a room filed before account recording began, its media saves after the
  first go unmarked until the account assignment job records the room's account. A
  transcribed call's transcript is read and written the same way: its state, segments
  and emailed copies, for the account of the room or the site on the call's own paths and
  for the account the transcript state records in the per-minute pass and the purge's
  mark. A transcript state filed before account recording began marks nothing there until
  the assignment job records its account.
- Behind a fronting proxy every caller arriving through one front address shares the
  edge's calls budgets ([A deployable on its own domain](#a-deployable-on-its-own-domain)),
  until the edge can learn a visitor's own address behind a front it can prove, which is
  to come before public traffic.
- A waiter held behind the lock keeps no record of its polls, so one who closed the page
  stays in the host's roster until the call ends or a host removes them, and a waiter
  whose place ran out is listed in its old place until the place is marked expired.
- A waiter a host has just admitted holds no place in line until its next poll, so a call
  whose last person leaves in that moment ends with that waiter still asking.
- A screen share's event that is worked after a newer share began, but before the newer
  one's own event arrives, stops both shares, and the newer sharer starts again.
- Events are ordered by the media server's clock against the engine's, so a skew between
  the two moves which events count as newer; the reconcile pass repairs what that misses.
- A participant's traffic is capped only as far as LiveKit's configuration (at most 10
  video tracks received at once) and the page's own publish settings go: there is no
  per-participant bitrate limit.
- Media over UDP uses one port. LiveKit can spread it over a range of ports sized to the
  server's cores; the load test decides whether that is needed.
- The provision script creates and answers servers; it does not delete them or change
  their type.
- What runs on a real Hetzner server (the first boot, the certificates, TURN through
  Caddy) is the layout LiveKit documents, with configuration both programs load, and is
  first exercised in full by an installation's first call.
- Every join, poll and leave of the calls on one media server is decided under that
  server's one lock, whichever replica takes it, so the server admits as fast as one lock
  serves; no ceiling has been measured. In each process calls decisions hold at most two
  of its four write-gate connections and the rest wait in the process, so a burst cannot
  take the connections the process's other features need, and a decision that waits more
  than six seconds answers `502` `failed`.
- The capacity line of [waiting openers](#opening-a-call-holds-capacity) is kept per media
  server while the ledger is one pool for the installation, so with more than one server
  the openers waiting on different servers are not ordered against each other. An opener
  the ledger has room for but its media server cannot seat keeps its place in the capacity
  line, not in the server's own line, so somebody who comes to the server later can take
  the first seat that frees.
- A waiting opener's `alternatives` are read after its decision, outside the gates every
  capacity decision holds, so they can be a moment out of date; a booking made from one is
  judged again.
- Starting a waiting call without transcription keeps it the call it was configured and
  quoted as: the stop changes nothing of its money, and what was set aside for it stays set
  aside, as when a host stops transcription in a running call.
- Only a waiting call's opener, on the seat that opened it, takes the call's turn at the
  ledger, and only the opener can stop its transcription while it waits. A host who comes
  back on another session, or who came by the host link, waits with the guests, and a call
  whose opener's session is gone is left to its countdown. A waiting opener's poll that
  cannot read the deployable's limits (its commerce envelope is stale or invalid) is
  refused with the envelope's reason and its place is not refreshed, so a place outlived by
  a stale envelope lapses.
- `retryAfterMs` on a capacity answer assumes every call runs to its limit, so a call that
  ends early lets a waiter in sooner, at that waiter's next poll. A waiting call's size is
  worked out from its deployable's policy as it is when the call is admitted, not when it
  opened.
- An orphan hold (one whose call ended without removing it, or whose room was never
  written) counts until the repair pass removes it: about 2.5 minutes after it was written
  for a room's hold (the repair runs every 30 seconds and leaves a hold under two minutes
  old alone), and up to about 12 minutes for a booking's, which a replica judges once every
  10 minutes. A call open longer than a day keeps counting, because the repair
  extends an open-ended call's hold while its room is open. Rooms already open when this
  engine version first starts hold nothing until the audit restores their holds (the
  bookings are covered the same way), so they are not counted in the meantime; an
  operator can run `callsCapacityAudit` once right after a release rather than wait for
  the 04:50 run.
- The capacity count reads a media server's open rooms and the rooms open on it within
  the last day (a room's superseded versions are deleted after a day). A key's own reads,
  its open rooms when it starts a call and its bookings when it books or moves one, still
  read every room and booking the key ever had; part 1's operator-minted keys keep them
  small.

## Checking it end to end

`TestTwoPeopleHoldACallThroughTheFrontDoor` (`test/clustere2e/calls_live_test.go`) holds a
call on the local two-replica cluster and its media server. It writes a deployable, mints a
test key, switches calls on and checks that every edge replica has the switch within 10
seconds, unlocks and starts through the front door, joins a guest by the call's link,
connects both to the media server, checks that each receives the other's microphone within
10 seconds and that both seats read `in_call` on every bff replica, and ends the call. It
runs only with its build tag, never in `make test`, and skips, naming what to start, without
the cluster, the media server, a cluster owner's token or the cluster's database:

```bash
make up SERVERS=2 && make scale N=2       # make up starts the media server last
kubectl port-forward -n memql svc/bff 50051:50051 &
kubectl port-forward -n memql svc/memql-db-rw 55433:5432 &
MEMQL_E2E_TOKEN=<a cluster owner's JWT> \
MEMQL_E2E_DATABASE_DSN='postgres://memql:memql_dev@127.0.0.1:55433/memql?sslmode=disable' \
  go test -tags clustere2e -count=1 -timeout=600s ./test/clustere2e/ \
  -run TestTwoPeopleHoldACallThroughTheFrontDoor -v
```

The machine it runs on has to trust the mkcert root (`mkcert -install`), since the media
server's client trusts the system's roots alone.

## Deployable key accounts and passkeys

`GET /_memql/calls/account` returns an uncached account snapshot and capability
flags. `POST` on the same path accepts one bounded action: `register_begin`,
`register_finish`, `login_begin`, `login_finish`, `verify_begin`, `verify_finish`,
`add_begin`, `add_finish`, `claim_begin`, `claim_finish`, `revoke`, or `logout`.
This owner-authorized extension of the calls HTTP family is deployable-local;
it neither creates a MemQL operator identity nor authenticates any other route.

New deliberately created keys require discoverable WebAuthn credentials with
user verification. The server derives the exact RP and origin from the site's
persisted public hostname, never a request header, and verifies the actual
attestation/assertion. Challenge state uses the existing shared Postgres
WebAuthn substrate: five-minute expiry, ceremony/site binding, and atomic
single-use consumption across replicas. Begin replies carry `challengeId`,
`expiresAt`, and direct `creationOptions` or `requestOptions`; finish requests
carry the challenge handle and the browser credential JSON.

Account ids are opaque calls key ids. A separately random user handle identifies
the key to the authenticator. All credentials for that key share its permissions
and balance. Up to twenty active passkeys may be named (64 characters each).
Adding or removing one requires a successful existing-passkey assertion within
five minutes, bound to the same account and session. The last passkey cannot be
removed. Removing the credential that authenticated the current session requires
signing in with a different credential first. Re-verification refreshes the
session's proof time without changing its original credential binding.

Successful anonymous invitation admission creates an unclaimed, zero-balance
`guest` key. It neither starts/schedules calls nor qualifies for automatic host
handover. Its placeholder spelling is undisclosed and cannot unlock a session.
The HttpOnly browser session may claim that same key after leaving the call;
`claim_begin`/`claim_finish` require that session, a new verified passkey, and a
single-winner account gate. Claim preserves the key id and history, rotates the
placeholder digest to a visible key shown once, and invalidates unclaimed
sessions. A key spelling or invitation alone never authorizes passkey enrollment.
The optional `requirePasskeys` policy is off by default; setting it to `1`
requires a current credential-backed session at join. Legacy key sessions and
unclaimed guest sessions do not satisfy it, while `0` permits guest access.
It is not necessary to enable that policy to secure created or claimed keys.

Account snapshots include `authenticated`, `capabilities`, `account`, and
`credentials`. Account metadata carries `accountId`, `keyId`, masked `keyLabel`,
`createdAt`, `balanceCents`, `credentialCount`, `legacy`, `unclaimed`, and
`canHost`. An unclaimed session is authenticated only as that browser-held
unfunded guest key; it has no passkey or hosting entitlement. Legacy operator
keys remain explicitly marked and retain their existing unlock path. A known
legacy key at `login_begin` answers `legacy_key`; passkey-bound and guest keys
are always refused by raw-key unlock. Registration creates no payment or credit:
`payments` is false, new guest balances are zero, and legacy balances are unknown.
Only the explicit local simulation described below can add simulated credit.

Logout and account replacement refuse an occupying or waiting seat with
`in_another_call`; leave first. Successful replacement retires the previous
cookie, using a session version fence against a concurrent join. Cookies remain
Secure, HttpOnly, SameSite=Strict, and limited to the calls surface by the edge.
The current session lifetime is 24 hours. An unclaimed guest has no recovery
once that cookie is lost or expires; keeping it with a passkey before that point
provides discoverable sign-in. Unclaimed-key inactivity deactivation remains a
separate policy decision; no funded-balance expiry or account purge is introduced.

Revoking a credential invalidates its stored sessions on every fresh read and
binds cleanup to only its seats. The revoke response attempts media removal
outside the account gate, within a three-second total budget. Durable room
reconciliation also cancels its waiting seats and disconnects its live media
identities on the normal thirty-second schedule, retrying provider failures.
This cadence is not a hard guarantee during worker or provider outages.
Previously issued media passes retain their cryptographic TTL (normally 120
seconds); while a room remains open, reconciliation removes replayed identities
that no longer hold a valid seat. Recovery codes and credential migration for
legacy operator keys are not implemented.

Regression evidence is in `integrations/calls/accounts_db_test.go` (real signed
WebAuthn ceremonies, shared challenges, account isolation, first-claim races,
revocation/media cleanup), `component/server/calls_account_handler_test.go`
(stamps, body caps, cookie secrecy), and the account lookup/migration tests.

## Persistent local funding simulation

This is a local review facility, not a payment processor or real-money balance.
It is off by default. An authenticated human site operator opts in with
`callsPolicySet(siteId: "<site id>", simulatedFunding: 1)`; that builtin merges
only the named field into the current policy under its write gate. Use it only
on the intended local site after all application nodes have the updated private
concept guards. Setting `simulatedFunding: 0` prevents further simulated funding
and hosting; it does not disguise stored simulated credit as real funds or erase
receipts. Existing room deadlines continue to apply.

The Go convenience builder omits zero-valued optional integers. To disable the
simulation explicitly for the local `callkey` site, use the supported raw call:

```go
qc.ExecuteNamed(ctx, "callsPolicySet", `builtin callsPolicySet(siteId: "callkey", simulatedFunding: 0)`)
```

For another site, encode its identifier as a MemQL string rather than concatenating
untrusted text. The TypeScript builder also preserves an explicit
`simulatedFunding: 0`. Do not rely on `CallsPolicySetArgs{SimulatedFunding: 0}`
to send a change.

The account capability `simulatedFunding` exposes that switch. Authenticated
snapshots include `fundingMode` (`unfunded`, `simulation`, or `legacy`), integer
`balanceCents`, and an optional unexpired `activePass` with its fixed grant,
expiry, total/day remaining seconds and UTC daily reset. `canHost` is the server's
current decision. A pass remains visible until expiry even when exhausted.

Simulated credit only comes from a payment result in the purchase-first
commerce lifecycle (see
[Purchase-first adult verification](#purchase-first-adult-verification-and-provider-test-modes)):
a simulated checkout applied with a tester's access code in `mock` mode, or a
provider test payment in `sandbox`. The earlier direct
`simulate_topup` action is retired: it is refused with `checkout_required` in
every configuration, and existing simulated balances and receipts remain.

One bounded `POST /_memql/calls/account` action, `activate_pass`, spends existing
credit. It is available only to a current credential-backed, claimed guest key;
legacy operator keys cannot mix in this simulated ledger. It requires `accountId`
matching the authenticated cookie, plus a 16–128 character `idempotencyKey`
containing only letters, digits, `_`, or `-`. The expected account is a stale-tab
guard, never authority to choose a different key. It takes only the
server-catalog `plan`: `day` costs 150 cents for 24 hours and three room-hours;
`month` costs 800 cents for thirty days, twenty room-hours total and three per
UTC day. Both allow eight total participants, including the host and AI guests.
No recurring billing, overage, referral award or discount is simulated.

A pass is paid from the AVAILABLE balance (the balance less what open metered rooms and
upcoming bookings have set aside), so activating one never spends money a booking holds
and a booked call still opens. A pass the available balance does not cover is refused
`insufficient_balance`, the refusal an unfunded pass gets. Regression test:
`TestPassActivationLeavesTheBookingsReservesAlone` (two replicas).

Added credit preserves the current pass and its deadlines. Activation debits once
and refuses an unexpired pass or any still-open hosted room. One immutable,
private entry contains both the resulting wallet state and its receipt.
Account/key gates serialize concurrent requests across replicas; the
version-fenced operation identity makes retries durable across restart or a lost
response. Repeating the same operation and payload returns its original receipt
with `replayed: true` and the **latest** account snapshot, whose balance can
differ from the historical receipt. Reusing an operation for changed payload
returns `idempotency_conflict`.

Clients retain the same operation after an uncertain network/server response.
Receipt lookup precedes `active_pass`, `insufficient_balance` and
`hosted_room_open`, so those refusals prove the requested operation was not
applied. Prechecks such as `account_changed`, `simulation_disabled` and lost
authentication do not prove that an earlier attempt failed. Local credit has no
cash value and cannot become real payment credit. Stripe and financial compliance
remain separate work. Funding regression tests cover activation replay, lost
replies, concurrent debits, account isolation, expiry and logout/sign-in
persistence.


### Bounded usage preview

For local prepaid-usage UI review, an operator may additionally enable
`callsPolicySet(siteId: "<site id>", simulatedFunding: 1, usagePreview: 1)`.
Both flags default off; `usagePreview` alone grants nothing. Apply the additive
calls schema and updated application binaries before enabling the flag. This
mode is a local resource authorization, not participant metering, a payment
processor, or a production commercial entitlement.

The account capability `usagePreview` is true only while both flags are enabled.
A claimed, active key with a live passkey and positive simulated balance receives
`hostingMode: "usage_preview"` and can start or schedule without buying a calendar
pass. Credit arrives only through payment results. Preview
calls never debit balance, activate a pass, or write estimated history costs.
The UI must distinguish illustrative usage estimates from charged amounts.

A preview admits at most eight total participants and one open room per payer key.
Each room stores immutable `fundingMode: "usage_preview"`, its participant ceiling
and a deadline at most 180 minutes after creation. A scheduled preview is at most
180 minutes, and ordinary booking-end and host-left limits still apply. Queueing,
refresh, rejoin, added credit, process retry and host transfer cannot extend that ceiling.
The original payer gate serializes openings across replicas, including a guest
opening a scheduled call. A retained pending room therefore reserves that key's
single preview slot until normal cleanup or its deadline.

Authorized call sessions expose `fundingMode: "usage_preview"` alongside
`allowanceEndsAt`, allowing the UI to call it a preview time limit. Token renewal
and admission enforce the same deadline. Reconciliation attempts media deletion
before participant listing when the ceiling is due. Failed deletion leaves the
room open and prevents another funded room until cleanup succeeds; provider
outages can delay physical disconnection beyond that bounded retry schedule.

Existing pass receipts, balances and rooms are unchanged. A pass room opened
before enabling preview keeps its original deadline and allowance accounting.
New preview rooms consume no old pass allowance. Disabling preview prevents new
preview openings while existing bounded rooms retain their stored deadline;
valid old passes remain usable when simulated funding is still enabled.

`usage_preview_db_test.go` exercises persisted credit and sign-in, bounded
admission, cross-replica opening races, booking limits, deadline and cleanup
failures, first-admission repair, unchanged balance/history cost, old pass
compatibility and host-left cleanup. Actual participant billing and optional
transcription or sentiment processing are separate capabilities; this flag does
not implement or enable them.

### Configured metered simulation

The separate operator opt-in `callConfiguration: 1`, together with
`simulatedFunding: 1`, enables configured prepaid **simulation**. Install the
additive calls schema and matching binaries on every application node before
using `callsPolicySet` on the intended local site. A local site permitting the
full preview range also sets `maxPeople: 100`. The existing
`maxScheduledMinutes` continues to control legacy bookings; configured bookings
use their explicit 1440-minute ceiling. No real payment, paid media processing,
transcription, sentiment processing or commercial billing is enabled.

The account capability `callConfiguration` and `hostingMode:
"usage_metered_preview"` distinguish this mode. A claimed key can request an
account `quote_call` with its expected `accountId`, `participantLimit` (1–100),
`durationMinutes` (10, or a multiple of 15 through 1440), `insights`, and
`resources`. The host, human/AI guests and an optional managed source share that
participant ceiling. The current, unexpired commerce envelope must enable the
requested capability. Insights enables deterministic session guidance, not
unconfigured transcription, sentiment analysis or model inference.

`transcription` (with `insights`) makes the call's speech a transcript for
everyone in it. It is sealed in the quote and never taken from a start or
schedule request. A quote, start, schedule or booking refuses it without
Insights (`transcription_requires_insights`), without the site's
`processingEnabled` policy (`transcription_unavailable`), and in a supervised
family call (`family_features_unavailable`). It is priced at the Insights rate.
The account snapshot offers it as `capabilities.transcription`, true only when
Insights is offered and processing is on. A published meeting type may carry
`transcription`, which books Insights and transcription; publishing one with
processing off is refused. If a site turns processing off after such a type is
published, the page stays published, a new booking of the type is refused
`transcription_unavailable` before anything is written, and opening an existing
booked call is refused `transcription_unavailable` rather than opening
untranscribed; the host can reschedule it without transcription. Regression
tests (`integrations/calls/transcript_config_db_test.go`):
`TestQuoteRefusesTranscriptionWithoutProcessing`,
`TestQuoteRefusesTranscriptionWithoutInsights`,
`TestTranscribedQuoteStartsAndSchedules`,
`TestTranscribedMeetingTypeTurnsInsightsOn`,
`TestAccountSnapshotOffersTranscription`, `TestFamilyCallRefusesTranscription`
and `TestTranscriptionTurnedOffAfterPublish`.

A quote is an authenticated, site/key-bound five-minute configuration snapshot,
not a reservation. Its result includes `quoteId`, the configuration,
`rateVersion`, integer `rateMicroDollarsPerMinute`, `maxCostCents`, `expiresAt`
and `expiresInMs`. Clients use the server amount and may use the relative lifetime
with a monotonic clock. The local illustrative rate version
`preview-2026-11-20-v1` uses marginal participant bands: 2500 microdollars per
participant-minute for the first eight, 1500 for the next seventeen, 1000 for the
next twenty-five, and 500 for the next fifty. These are simulation rates, not a
production catalog. The maximum reservation rounds up to a cent; final usage
retains fractional cents and rounds once to the nearest cent, capped by that
reservation. Ten minutes is the shortest configured **ceiling**, not a minimum
charge. This simulation rounds each completed call independently: a one-person,
one-minute call costs 0.25 cents before rounding and settles at zero cents.
**Production billing must not ship with that repeated-short-call arbitrage.**
It must retain and carry sub-cent usage across calls on the same wallet before
charging whole cents, with durable replay-safe precision. No minimum charge is
introduced by this preview; final real-money rounding and its customer wording
remain a launch requirement.

Start, schedule and reschedule accept the quoted `quoteId` and a durable
16–128 character `idempotencyKey` using letters, digits, `_` or `-`. Scheduling's
existing `minutes` must equal the quote duration. Changed configuration requires
a fresh quote and operation. Lookup of an already committed operation precedes
quote expiry. Operation identifiers and payload fingerprints survive process
and token-pepper changes; invitation tokens remain secret-derived. A booking
retains its last configuration and up to 100 operation fingerprints, refusing
further revisions rather than forgetting old retries. A superseded or cancelled
operation cannot restore old configuration or resurrect a booking.

The payer key gate serializes starts, scheduled openings, top-ups and settlement
across replicas. One payer supports one open room. The room is written **last**,
after the opener's session, seat, optional queue entry and booking: a failed
initial write therefore creates no monetary hold. The room itself is the durable
reservation; no separate wallet-debit/reservation-write gap exists. An immutable
configured room stores its participant ceiling, rate version, maximum reserve
and creation-time deadline. Waiting, queueing, rejoin, host transfer, top-up and
retry never extend that deadline. A configured booking **sets aside its maximum cost** from
the payer's available balance when it is saved or moved (`usageReservedCents` on the
booking, the configuration's maximum reserve; no wallet entry is written and no money
moves), and is refused `insufficient_balance` when the available balance does not cover
it. A move releases the old amount and holds the new quote's in the same decision. The
amount counts only while the booking is scheduled and its booked end is ahead: opening
marks the booking started, which hands the amount to the room's own reserve (it is
never counted twice by a decision under the payer's account gate; a read holding no gate that spans the hand-over can count it zero times for an instant, over-reporting the available balance until its next read), a cancellation returns it, and an unopened booking returns it the
moment its end passes, with no sweep and no second write. Every booking and move
decides under the payer's account gate and the cluster-wide admission gate, so two
bookings of one payer on two replicas never read the same balance together. A
settlement takes neither gate: the payer's key gate serializes it with a key-holder,
delegated or page booking, and a decision holding no key gate (the reservation backfill)
relies on the stability loop below. A booking page's
host pays, and a type the host's available balance does not cover lists no slots, and a
visitor's book or move that it cannot cover answers `host_not_taking_bookings` (never
`insufficient_balance` or a balance). A delegated booking draws on the
delegating account and counts against its grant's limits. The room checks again when it opens, against the AVAILABLE balance: an ad hoc call
cannot take money an upcoming booking holds, and a booked opening leaves out its own
booking's reserve, which its room's replaces. Availability is read as a stable snapshot
(the wallet read again after the rooms, receipts and bookings, retried while it moved,
and `wallet_snapshot_changed` rather than a guess when it keeps moving), because a
settlement takes neither the account gate nor the cluster gate. Its stored quote version remains authoritative after the short
confirmation token expires. Bookings made before reservations existed hold nothing until
a cluster owner runs `callsReservationBackfill()`, which reserves each upcoming
configured booking the available balance covers, soonest first, and answers
`{reserved, leftCount, left}` (`left` names the first 100): the bookings it could not cover are left as they were (checked when
they open) and are written nowhere, so the answer is their only record.

`balanceCents` is total unspent simulated credit; `reservedCents` covers open rooms and
upcoming bookings, and `availableCents + reservedCents` equals that total (availability
reads zero if a balance has fallen below what bookings hold). A hold does not debit balance. Settlement writes one
deterministic immutable wallet entry carrying the final debit and complete new
wallet state, then ends the room. A committed settlement receipt releases its
hold even if the final room write fails; reconciliation completes the end without
debiting again. Wallet snapshots validate the immutable head around the hold
read and retry a concurrent change. Archiving private history cannot release a
hold, refund a call or affect billing authority. History projects final simulated
cost only for the payer; ongoing or legacy costs remain unknown rather than zero.

The usage journal contains **connection metadata only**: authenticated provider
connection SIDs, opaque seat identities and timestamps. It contains no audio,
video, transcript or chat. Provider join/disconnect events and authenticated
participant lists establish continuous per-connection intervals. Reconciliation
persists proven bounds before advancing; provider disconnects may shorten an
earlier observation. Settlement unions overlapping connections for each identity
and recalculates the marginal rate at every concurrency boundary. It never
multiplies the current participant count by the call's earlier elapsed time.
Browser clocks, browser counters and seat admission alone cannot create usage.

Final provider checkpoints run before explicit leave, removal, end and deadline
cleanup. When a provider read fails or join/disconnect evidence is missing, the
last proven bound is retained: gaps are **undercharged**, never extrapolated as
billable time. This conservative local preview is not a qualified production
meter. Provider clock disagreement, missing events and process/provider outages
remain production qualification work. The journal is bounded to 4096 connections;
reaching that limit refuses further admissions and reconciliation closes and
settles the room. Media deletion failure preserves the open hold until retry;
physical disconnection still depends on the existing reconciliation/provider
availability rather than a hard real-time guarantee.

Older `usage_preview` rooms remain uncharged with their original eight-seat,
180-minute bound. Existing day/month receipts and rooms keep their original
semantics. There is no destructive conversion, automatic pass activation or
fabricated historical debit. Disabling the new flag prevents new configured
operations; existing rooms retain their stored deadline and settlement mode.
Regression coverage includes `usage_metered_db_test.go`, the pure configuration
and usage-meter tests, the existing pass/preview tests and
`history_current_db_test.go`.

### Transcribed calls

**Everyone agrees at every join.** A join into a transcribed call carries
`confirm.transcript`, the version of the transcript notice the person agreed to:
guests, the host's Start and every rejoin, a join from History, a booked call's first
join and agents alike. Without it the join is refused `400 invalid`
`transcription_consent_required` before any session, key, seat, queue entry, room or
booking row is written, the room's join count included, and an opening places no media
room; the page then shows the notice and an unticked box and resubmits. The version is
checked like the terms version (at most 64 characters, no control characters) and is
recorded on the seat as sent, at every join. The check runs where seats are written,
under the room's gate, from the call's configuration and a fresh read of its transcript
state: a call that is not transcribed asks nothing, and neither does one whose host
stopped transcription (a later joiner agrees to nothing, and a seat's recorded version
is then empty). A booked call whose site turned processing off is refused
`transcription_unavailable` first, since it cannot open at all.

**Agents carry the approving person's declaration.** A grant may carry
`transcriptNotice`, the notice version the person who approved it agreed to on the
agent's behalf. A delegated start, schedule or join into a transcribed call, and a
guest agent's join into one, is refused `transcription_consent_required` without it:
a start or schedule before anything is reserved, and again under the payer lock against
the current grant, so an approval that removed it also stops a booking the agent made
earlier from opening; a guest agent's review request before it is recorded, so the host is
never asked to review an agent whose join would be refused; and a guest agent's join before
its admission attempt is recorded, so a declaration removed after the review spends no host
review. A booking the agent made opens only while its grant still carries the declaration,
asked before a media room is placed: the agent's own opening is refused
`transcription_consent_required`, and a person opening it (a guest, the host) `409 conflict`
`agent_transcript_declaration_missing`, because the grant lacks the agreement, not the
person, so the page does not ask them to agree again. When a person approves an agent's
proposal, the approval's own `transcriptNotice` replaces whatever the proposal named: only
the approving person's own agreement counts, and approving without it leaves the grant
without it.

**Readers are recorded at admission.** When a seat is admitted to a transcribed call,
its Callkey is recorded as a reader of the transcript, under the same room gate, on
whichever replica admits it; an agent's seat records the Callkey that delegated it and
the agent's grant. A seat that only waits in the lobby is not a reader until it is
admitted. The record lives in the call's transcript state row (`v1:calls:transcriptState`,
never in memory), which the call's first admission writes (for a started call, the
host's own at the opening). A call takes at most
1,000 readers: a join whose Callkey would be one more is refused `409 conflict`
`transcript_reader_limit` before anything is written. So is a waiter's own poll when its
turn has come (a waiter is admitted by its poll, a host's admission past the lock
included): the bound is asked before the admission is written, the seat stays waiting, and
every later poll asks again. A refused poll does not refresh the waiter's place in line, so
it keeps that place, ahead of later waiters, until the queue entry lapses (`queueEntryTtl`,
10 minutes by default, after its last recorded poll). If the reader record fails after an
admission was written, the join fails; the seat stays admitted without being a reader until
a later admission of it records the reader (the client's retry, or a poll that hands it a
fresh pass). Regression
tests (`integrations/calls/transcript_consent_db_test.go`):
`TestTranscribedJoinRequiresAgreement`, `TestTranscribedRejoinAsksAgain`,
`TestUntranscribedCallAsksNothing`, `TestStoppedTranscriptionAsksNothing`,
`TestDelegatedAgentNeedsTheDeclaration`,
`TestBookingOfAnAgentWithoutTheDeclarationRefusesItsOpeners`,
`TestReadersAreRecordedAtAdmission`, `TestTranscriptReaderBoundRefusesBeforeWriting` and
`TestTranscriptReaderBoundLeavesAWaiterWaiting`.

**Speech is captured from these rows.** The processing lease takes a seat's
microphone only while the transcript is open, the seat's latest join recorded the
agreement and its Callkey is a reader that has not removed its words; it keeps the
microphone leased while muted and across other seats' joins and leaves. See
[Continuous capture: the lease](#continuous-capture-the-lease).

**Every accepted segment is saved, once.** A transcript the worker publishes is
saved, inside the room gate the publish holds and before the caption is broadcast,
as a `v1:calls:transcriptSegment` row: the seat's server-stamped name and Callkey
(never the worker's attribution), the track and its sample positions, the words and
the time the engine received them. Its id derives from the room and a receive
sequence, which the room's processing rate row takes in the same write that spends
the publication: that row is already written under the room gate on every publish,
so a sequence costs no extra write, two replicas take sequences in the gate's order,
and segments are found by id with no index. The track's receipt is written with the
sequence before the segment, so the worker's retry of a result whose segment failed
to save is a duplicate that saves it under the same sequence, at the time it was
first received, without broadcasting it again; a sequence whose publication failed
before its receipt is a hole readers skip. A call saves at most 10,000 segments and
512 KiB of text: past either the caption is still broadcast, nothing more is saved
for the rest of the call, and the transcript notes one `limit` gap saying when.
Nothing is saved in a call that is not transcribed, after a stop, for a seat that
recorded no agreement, or for a Callkey that removed its words or was removed. No
transcript text goes to a vendor speech or model service, as a fallback or
otherwise (design decision 6).

**A host can stop transcription, never start it.** `stop_transcription` on the host
route (and the agent route's `host` action with the `control` scope) acts under the
room gate with the host asked again fresh: the transcript state becomes `stopped`
with a `stopped` gap, then a processing lease holding speech is revoked and its
sampler disconnected once the gate is released, so the worker loses the media at
once and a segment in flight is refused and not saved. What was said before the
stop stays in the transcript. A later join asks for no agreement, a rejoin does not
restart it, and every seat's session shows `transcript.status: "stopped"` with
`stoppedAt`. The opener of a call that waits for capacity may stop it too, before anybody
is in: that is how a call waiting for talk load starts without transcription
([Starting without transcription instead](#opening-a-call-holds-capacity)). Nothing is
revoked, since no lease runs yet, and the transcript records the call's start at its
admission, not while it waited, since the close of a transcript whose call never ended is
measured from that start.

**Missing time is stated.** A grant or a no-track answer from the worker that comes
more than 20 seconds after its last answer covered the room (the journal's
`CoveredUntil`; the room's opening for a room no worker answered yet) notes the
uncovered time as a `paused` gap, but only the stretches in which a seat with speech
authority was in the call: an occupying seat from its admission, a seat that left
from its admission to its leaving. A room nobody in it can be transcribed in (nobody
admitted yet, everyone gone, the last seat's sign-in revoked) is not discovered by
the worker, so its coverage lapses without an outage, and that time is not noted. A
pause that overlaps the last one extends it (a note retried after a failed lease
write), and past 100 gaps a new pause merges into the last one. Regression tests
(`integrations/calls/transcript_publish_db_test.go`, `transcript_capture_test.go`):
`TestPublishedSegmentIsSavedOnce`, `TestNothingIsSavedOutsideTheRules`,
`TestHostStopsTranscription`, `TestPausesAreNoted`,
`TestSessionCarriesTranscriptStatus`, `TestTranscriptTakeStopsAtEitherBound` and
`TestTranscriptGapsAreNotedOnceAndBounded`; the routes in
`component/server/calls_transcript_handler_test.go`. Known limitations: a seat row
keeps only its latest stint, so an earlier stint of a seat that rejoined during an
outage is not counted in a pause; a seat still in the call that lost its speech
authority before the grant (a revoked sign-in or grant) contributes no time to the
pause, though it could have been transcribed for part of the outage. An outage that
lasts until the call ends is noted by the transcript's close, by the same rule, from
where the coverage ended to the call's end (see
[Closing the transcript and sending copies](#closing-the-transcript-and-sending-copies)).

### After the call: reading, email and removal

**Who reads.** A reader is a Callkey recorded when one of its seats was admitted (an
agent's seat records the Callkey that delegated it), that the host has not taken off,
asking through its own history entry for the call. The entry must not be archived:
archiving is how a person ends their own access, and restoring it gives the access back
while the transcript lasts. A Callkey whose seats only waited in the lobby has no entry
for the call (`404`), and one with an entry that is no reader is refused `403 forbidden`
`transcript_not_reader`. The entry id is the session's `transcript.historyId`; an entry
the projection has not written yet is projected from the session's seat first. A call
that is not transcribed refuses every transcript action `409 conflict`
`transcription_not_on`.

**The actions** are history actions on `POST /history`, each answering
`{"transcript": {...}}`, never an empty body:

| Action | Body | Effect |
|---|---|---|
| `transcript_status` | `{"action", "id"}` | the transcript's status, no lines |
| `transcript_read` | `{"action", "id", "cursor"?}` | the status and, once available, one page of lines |
| `transcript_email` | `{"action", "id", "email"}` | asks for this Callkey's copy by email, until the transcript closes |
| `transcript_remove` | `{"action", "id", "acknowledged": true}` | removes everything this Callkey's seats said, after leaving and until the transcript closes |

The answer is `{status, availableAt?, deleteAt?, title?, startedAt?, endedAt?,
removedParticipants, wordsRemoved, email?, gaps?, lines?, cursor?}`. `status` is `pending`
until the transcript closes (ten minutes after the call ends; `availableAt` says about when
once the call has ended), `available` once it closed (`deleteAt` is 30 days after the call,
and `gaps` lists the time a reader should not take as silence), and `unavailable` once it
was deleted. A transcript past its `deleteAt` reads as deleted (`unavailable`, no lines, in
the actions and in History alike) whether or not the purge has reached it yet, so the 30-day
promise holds at read time. `removedParticipants` counts the participants who removed their words and never
names them; `wordsRemoved` says this Callkey did. `email` is `{address, status}` for this
Callkey's own copy and nobody else's, `address` empty once the send finished. A history row
of a transcribed call carries `transcript: {status, availableAt?}`: `pending` while the call
runs and, for a reader, until the close (with `availableAt` once the call ended), `available`
to a reader after it, and `unavailable` to a Callkey that is no reader or that the host
removed, on an archived entry, and once the transcript was deleted or passed its deadline.
The summary is a read beside the entry: when it cannot be read (a transcript state that does
not decode, a room that cannot be found) that entry's summary says `unavailable` and the
failure is logged, and neither the list nor a rename, archive or restore already written
reports a failure.

**Reading is paged.** `lines` are `{sequence, at, speaker, text}` in receive order: one page
covers the receive sequences from `cursor` (the first when absent) for 200 sequences, each
read by its derived id, so a page holds at most 200 lines and costs at most two reads by id.
A sequence with no row (a publication that failed before its receipt) is skipped, and so is
every line of a Callkey that removed its words, at once, whether or not the purge has deleted
its rows. A page also ends early before its lines take 256 KiB encoded, so no answer is too
large to read. `cursor`, when present, is the next sequence in decimal and asks for the next
page; a cursor outside the transcript is refused `400 invalid` `cursor_invalid`.

**Email requests.** The address, checked as an invitation's recipient and lowercased, is
sealed on this Callkey's delivery row for the call (`v1:calls:transcriptDelivery`) and the
Callkey joins the transcript's email list, under the history entry's and the room's gates
with fresh reads. One address per Callkey per call: another request replaces it, and the same
address again writes nothing. After the close the request is refused `409 conflict`
`transcript_closed`. Sending is the per-minute close-and-send pass's (see
[Closing the transcript and sending copies](#closing-the-transcript-and-sending-copies)).
Archiving the call's History entry ends reading in History but does not cancel a copy
already asked for: the person asked for it, and the send reads no History entry.

**Remove my words.** After leaving the call, and until the transcript closes, a participant
removes everything their Callkey's seats said in it, the seats of agents it delegated
included. While any seat of the Callkey is in the call the request is refused `409 conflict`
`transcript_remove_in_call`: leaving is how a person stops being transcribed, so a removal
has no later speech to exclude. It must carry `acknowledged: true` (`400 invalid` otherwise),
cannot be undone, and after the close is refused `transcript_closed`, since copies may
already have been emailed. Under the history entry's and the room's gates, it records on the
transcript state the Callkey, when, and the room's current receive sequence (read from the
processing rate row the publish writes under the same room gate), which bounds what the purge
deletes. From that write every reader's copy leaves the Callkey's lines out, a segment of
theirs still in flight is refused and not saved, and a return to the call is admitted with
the agreement but its microphone is not leased: nothing of the Callkey is transcribed again
in that call. A second removal writes nothing. Deleting the lines already saved is the
[native purge's](#deletion-the-native-purge).

**A participant the host removes** leaves the readers and their pending email request is
cancelled, its address cleared, under the room gate the removal holds; their in-flight
segments are refused, and they can neither read nor ask for email. Readers are Callkeys, so
a Callkey with another seat still in the call (a host removing their own agent, a person
whose agent was removed) keeps reading and being transcribed until its last seat is removed.
An agent the host removes stops reading in any case: its grant leaves the transcript's agent
grants, so the agent route refuses it `transcript_not_reader`, while its person, still in the
call, keeps reading as a person. A host who admits the same agent again records its grant
again. A Callkey that is no reader (its seats only waited) has nothing recorded. This record is
written before the seat's removal: if it fails, the removal fails, the seat stays in the call
and in the host's roster, and the host removes it again; once the seat's removal is written,
its media identity is disconnected even if a later write fails (the failure is still
answered). A second removal of a removed seat writes nothing. Known limitation: a Callkey
taken off stays off for the rest of the call, even if a host later admits another seat of it.

**Agents** read a transcript only under the separately approved `transcripts` scope (see the
agent route's scopes): `{"action": "transcript", "id": "<history id>", "cursor"?}` on the agent
route answers the same object as `transcript_read`, without `email`, for a call one of the
grant's own seats was admitted to (`transcript_not_reader` otherwise), and only what its
delegating Callkey may read. Without the scope it is refused `delegation_scope`. The agent
cannot ask for email or remove words; its person does that in History.

Nothing here lives in process memory: every write takes the history entry's and the room's
gates together and reads the session, the entry, the room, the state, the seats, the rate row
and the delivery again, fresh, so a request on one replica and a read on another agree.
Regression tests (`integrations/calls/transcript_history_db_test.go`):
`TestReadersReadAfterClose`, `TestTranscriptEmailRequest`, `TestRemoveMyWords`,
`TestHostRemovalEndsReading`, `TestHostRemovalFailureLeavesARetry`,
`TestHistoryAgentRemovedByTheHostReadsNothing`, `TestHistoryListShowsTranscript`,
`TestHistoryPageStopsAtItsByteCapAndResumes` (a page cut at its byte cap resumes at the
first line it left out), `TestTranscriptPastItsDeadlineReadsAsDeleted`,
`TestTranscriptSummaryFailureDegrades` and `TestAgentReadsWithTheTranscriptsScope` (an
agent's read leaves out removed words too); the wire in
`component/server/calls_transcript_handler_test.go`
(`TestTranscriptHistoryActionsKeepTheirFields`,
`TestAgentTranscriptActionCarriesItsEntryAndCursor`). These tests close a transcript by
writing its state, as the per-minute pass does, so each can close at the moment its case
needs; the pass itself is held by the tests in the next section, and the deletion is the
native purge's, below.

### Closing the transcript and sending copies

**A pass every minute.** The engine's own `deliverCallTranscripts` automation runs every
minute on one bff replica at a time, behind the cluster lease `calls-transcripts`. Its builtin
`callsTranscriptsDeliver` reads the transcripts with work left (not closed, an email request
pending, or a removal of words not yet purged), every deployable's, as the cluster acting, and
acts on each as the site owner its state names, under a mark for the account the state records
(client approval: a transcript is a record of its site, as every calls row is). The automation
then hands each transcript the pass answers (a removal not yet purged, or a deletion date
passed) to the [native purge](#deletion-the-native-purge) through `callTranscriptPurge`, which
answers how many removals it purged and the version of the transcript's state it read them
from; when it purged one, `callsTranscriptPurged` marks purged every removal the state held at
that version. A purge or a mark that fails for one call leaves it due and does not stop the
others. The three builtins refuse every caller but that automation at internal origin, declare
no capability and reach no vendor. No statement result names a Callkey: the pass answers sites
and rooms, the purge a count and a state version, the mark a count, because the automation's
run journal keeps every statement's result, archived, where a cluster owner reads it, and
removals are counted, never named. A transcript the pass cannot close or send is logged by its
room and left for the next
pass.

**A bounded pass.** The pass closes every due transcript before it sends anything, then sends
the copies that are due, the one that has waited longest first, and starts no new copy once 30
seconds of the pass have gone: the rest wait, pending, for the next pass, which reaches them
among the first. So a slow or hanging mail provider delays no close of the pass's own, and its
purges are answered within it. The bound is on starting a copy, not on the pass: a copy already
started finishes its parts, each send bounded at 30 seconds and its receipt's last write at 10, so
a copy started near the end of the window can carry the pass past its minute. The automation
skips the next minute's run while a pass is still running, so a close or a purge that comes due
then waits a minute more, longer for a copy of several parts on a slow provider. A stopped pass
still answers every purge it found.

**The close.** Ten minutes after the call ends, under the room's gate with every row read
fresh, one write of the transcript state records `closed`, the call's end, when it closed,
the deletion date 30 days after the end (canonical UTC, which the purge compares), and the
room's last receive sequence from its processing rate row, which every saved segment is at or
below (when that row has expired, the highest sequence found by reading every derived segment
id). When the media worker stopped covering the call before it ended while somebody could be
transcribed, the same write notes that time as a `paused` gap, by the rule a pause during the
call is noted by. A call whose room cannot be found, or that never ended, closes 25 hours after
it opened and is taken to have ended 24 hours after it opened, the longest a call can run. A
call in progress costs the pass one read of its room and never its room's gate. From the close
the transcript takes no new segment, email request or removal, so what a copy holds is fixed.

**Each requested copy**, from the close on:

1. goes only to a Callkey that still reads the transcript. A host removal records the reader's
   removal and then cancels the request; when that cancel failed, the pass cancels it, the
   address cleared, and the reader rules are asked again before every part is sent. Archiving
   the call's History entry does not cancel a copy.
2. with nothing in it (no line saved, or every line a Callkey's that removed its words) ends
   `not_sent`, the address cleared.
3. is sent when its retry time has come and no part waits on a wait the provider named: the
   transcript budget is reserved for all of its parts at once, then the parts are sent in order.
   A part the provider refuses for good, a refusal about the message or its recipient, ends the
   copy `not_sent` at once, the address cleared. A refusal about the installation (a rotated
   access key, a credential without the permission, a sender or resource the provider does not
   find, a sender no longer verified) refuses every message until an operator fixes it, so the
   copy waits on its schedule instead and goes once the installation is fixed within the day.

**The message** is plain text with no link, image, HTML or tracking: the call's title, its date
and UTC time range, the speakers of its lines, "Automatic transcript; some words may be missing
or wrong; times are approximate.", the gaps ("Transcription paused from 14:05:10 to 14:06:00
UTC.", "Transcription was stopped by the host at 14:30:00 UTC.", "Transcription reached its
limit at 14:40:00 UTC."), how many participants removed their words ("One participant removed
their words.") and then `[HH:MM:SS] Name: text` lines in receive order, every time UTC. A
Callkey that removed its words has no line and is not among the speakers; every reader is sent
the same lines. The subject is `Transcript: <title>`. A copy longer than 192 KiB is split into
numbered parts of whole lines, each with the same head and `Part i of n.`, subject
`Transcript: <title> (part i of n)`. The title is the one the call had when the transcript
closed: the close records it on the transcript state, and every part is composed from it, so a
host renaming the ended call changes no part, and a part retried after a rename repeats or drops
no line at its boundary.

**One receipt per part, never twice.** Each part goes through the invitation receipt path,
its receipt keyed by the room, the Callkey and the part and written `attempting`, under its own
gate and the room's, before the provider is asked. A repeated pass, a second replica or a lease
hand-over that finds the receipt answers from it: in flight for 30 seconds, then sent if the
provider's own record says it took the message, sent again on the copy's schedule if the record
says the provider never took it, and otherwise unknown. A part accepted or captured is never sent
again. A part whose outcome nobody can know (an answer that says nothing, a crash after the send
with no provider record) ends the copy `uncertain`, the address cleared, and no later part is
sent; before that, the provider's record is asked once more, and a part it says it took counts as
sent. When only the write of a part's final status was lost (its lock, read or write failed after
the provider answered), or the receipt cannot be read again after the send, the request stays
pending however long ago the attempt began, and a later pass decides the part from the receipt
and the provider's record: sent, so the parts after it follow, or `uncertain` when the record
answers that it does not know. A pass that cannot ask the record at all (no sender can be
reached, the record cannot be read, or what it says cannot be written down) leaves the copy
pending, its address kept, and the next pass asks again; only the end of the retry window ends
such a copy `uncertain`. A part's receipt keeps no fingerprint of the words:
its fingerprint covers the part's key, its number, the copy's part count and a composition
version, and the receipt is deleted with the transcript at its deadline (see
[Deletion: the native purge](#deletion-the-native-purge)).

**Budget and retries.** Transcript email has its own budget, separate from invitations: 30
attempts per site per minute and 1,000 per 24 hours, in its own counter row under its own lock.
It is reserved for all of a copy's parts together, so a long transcript is never split across
budget windows; an attempt reserved and then not made stays spent. A refused reservation, a part
the provider did not accept, a sender that is not available or a busy provider makes the
request wait: it is tried again after 1, 2, 4 and 8 minutes and then every 15, until 24 hours
after the close, when it ends `not_sent`, the address cleared. The schedule is counted from the
start of each pass, so a retry comes in the pass it names however long a pass takes. A part
the provider asked to wait for (a throttle's `Retry-After`) is not tried before that wait is
over: the copy waits for the later of its schedule and the provider's wait, and no budget is
reserved for it meanwhile; a throttle that names no wait holds the part for a minute, the time
Azure itself holds such a delivery. A part the provider refuses for good (a refusal it says it
would make again for the same message) about the message or its recipient ends the copy
`not_sent` at once rather than being retried for a day; a refusal about the installation is
retried on the schedule, as above. With the site's transcript budget used up, a copy nothing of
which was tried waits on its schedule without the transcript being read. The pass sends through the
installation's configured email transport, which it looks up when it sends, as the campaign
sender does; with the capture transport a copy ends `captured` in the restricted Email inbox.

**How a copy ends.** `sent` when the provider accepted every part (`captured` when the local
capture transport stored every one); `not_sent` when there was nothing to send, the provider
refused a part for good for a reason about the message or its recipient, or the retry window
passed; `uncertain` when a part's outcome is unknown, or could not be learned before the window
passed; `cancelled` when the host removed the reader. A copy some of whose parts were accepted
before a later part was never accepted within the window ends `not_sent`, since it did not
arrive whole (the reader can download the transcript from History), and the delivery row's
`parts` records how many parts the provider took. The address is cleared from the delivery row
at every one of these; the row's earlier versions keep the sealed address until the transcript
is deleted, 30 days after the call (see [Deletion: the native purge](#deletion-the-native-purge)).

**Across nodes.** Nothing lives in process memory: each decision reads its rows fresh under the
gate it holds (the room's gate for the state and the requests, the transcript budget's own lock,
each part's receipt gate), every write is fenced on the version it read, and no gate is held
across a provider call. Two passes at once close a transcript once and send each part at most
once; a budget reservation both made for the same parts is counted twice.

**No vendor, held by the build.** No part of the calls code reaches a speech or model provider
(design decision 6), and `integrations/calls/vendor_gate_test.go` fails the build on a way to.
In the Go code of the calls integration and `component/calls` it refuses:

- an import, or an entry point of the engine or of the plug-in context, that reaches
  speech-to-text, a model, a prompt, a tool, the engine's logic runner, the provider registry
  or a provider, and reflection that reaches a method or a field by its name;
- a lookup of another integration by name except the installation's email transport, named by
  a literal or by a constant of its own package;
- a call of an integration's capability list or a read of a capability's handler;
- naming the engine's own type, `memql.MemQLEngine`, anywhere but the conversion of nil that
  pins its integration lookup, and asserting a value to an interface that declares a method
  outside a reviewed list (that lookup, the engine's readiness channel, and the calls code's
  own media, mail, payment and storage backends): the engine is also handed over untyped, and
  an assertion reaches every method of the type it asserts to;
- any statement handed to an engine method whose name starts with `Execute` that is not a
  construct call rendered by the language's `RenderCall` in the same function (or a plain
  equality read of one concept's rows), so the names it calls can be checked: a query, a
  mutation or a builtin of the calls or retention purge executor, declared in `dsl/calls` or
  one of the reviewed platform and calendar constructs the calls code uses.

In `dsl/calls` it refuses declaring a prompt, a tool, an action, a capability, a provider, a
policy or a rule; a call from any body of a prompt, a tool, an agent, an action, an automation
or a capability; a call of a builtin on another executor, of a logic declared outside
`dsl/calls`, or of a query, a mutation or a builtin declared outside it and not reviewed (a
write of another domain can start that domain's automations, one of which may call a model);
publishing an event; and an import from such a file. Each rule is proved against a file that
takes its way around it (`TestCallsNeverReachAVendorRulesCatchTheirFixtures`). What the gate
cannot see is listed in the test's NOT CHECKED, chiefly code outside these packages (a package
the calls code hands the engine to, `integrations/siteaccess` among them, or one added later),
a value such code hands the calls code under a type of its own, and an automation of another
domain that a write of the calls code starts.

Regression tests (`integrations/calls/transcript_delivery_db_test.go`):
`TestTranscriptClosesTenMinutesAfterTheCall`, `TestOneEmailPerRequest`,
`TestUnknownSendIsNeverRepeated`, `TestALostFinalStatusIsDecidedFromTheProvidersRecord`,
`TestEmptyTranscriptSendsNothing`, `TestCancelledRequestIsNotSent`,
`TestArchivingDoesNotCancelACopy`, `TestTranscriptMailHasItsOwnBudget`,
`TestTranscriptRetriesKeepTheirScheduleWhenThePassTakesTime`,
`TestTranscriptRetriesKeepTheirScheduleWhicheverSecondAPassStarts`,
`TestTranscriptAttemptDueTakesHalfAPassOfSlack`,
`TestAProvidersWaitOrRefusalSpendsNoBudget`, `TestAnInstallationRefusalRetriesOnTheSchedule`,
`TestOnlyARefusalAboutTheMessageOrTheRecipientEndsACopy`,
`TestAProvidersRecordThatCannotBeAskedLeavesTheCopyPending`,
`TestASlowSenderHoldsBackNoCloseOrPurge`, `TestTheSendHalfStartsWithTheOldestCopy`,
`TestAPartReceiptHoldsNoWords`, `TestAFullBudgetReadsNoLines`, `TestARenameAfterTheCloseChangesNoPart`,
`TestLongTranscriptSplitsIntoNumberedParts`, `TestTranscriptMailBody`,
`TestPurgeRequestsAreMarkedAfterThePurge`, `TestAPurgeMarksOnlyTheRemovalsItRead`,
`TestTranscribedInvitationSaysSo` and
`TestThePassSendsThroughTheInstallationsEmail`; speech the worker drains after End call is
saved, counted by the close and mailed (`TestSpeechAfterEndCallIsSavedAndSent`,
`transcript_end_call_speech_db_test.go`); the gate by `vendor_gate_test.go`; invitations
unchanged by
`TestInvitationPermanentRefusalIsUnchanged` (`invitation_db_test.go`) and the shared counter
row's site check by `TestInvitationBudgetReadRefusesAnotherSitesRow`
(`invitation_store_test.go`); the automation's recipe in
`component/automations/steps/automation_calls_transcripts_corpus_test.go`
(`TestDeliverCallTranscriptsHandsEachPurgeOver`) and its placement in
`app/automation_schedule_placement_test.go` (`TestCallTranscriptDeliveryRunsOnlyOnElectedBFF`).
These tests act on their own call only: the pass is cluster-wide, so a test counts only the
messages for its own call's copies and fails only on a pass error naming its own room.
Known limitations: a copy whose parts are composed by two engine versions (a release deployed
between them) would mix the two compositions; a transcript closed before the close recorded its
title is composed from the call's title as it stands; a refusal about the installation that the
email integration names only in a sentence, without a status code or a sender class (another
organization's Azure connection, missing Azure receipt storage, an endpoint that cannot be built),
still ends a copy at once, since the error gives the pass nothing else to tell it apart by; a call
left open past a day is measured for its
final pause from a processing journal that keeps one day, so it may be noted as paused from its
opening; a budget reservation made twice by overlapping passes is counted twice; a pass whose
closes alone take longer than 30 seconds starts no copy (it takes thousands of due transcripts);
and a transcript state that cannot be decoded stays due: it is logged by its room on every pass,
never closed, never given a deletion date and never purged, and a copy whose lines or receipts
can never be read keeps its sealed address until its transcript is deleted. That needs a corrupt
row, which no writer produces, and there is no backstop.

### Deletion: the native purge

A transcript's rows (its segments, its delivery records and its state) are deleted by
retention's native purge (`component/retention/calls_transcripts.go`): never by the calls
integration, which has no delete path, and never by a `@retention` age, because a transcript
lives until 30 days after its call ended, which only the close knows. Every physical version
of a removed row goes, because every version of a segment holds its words and every version
of a delivery the sealed address.

- **At the deadline.** The close records `deleteAt` (the call's end plus 30 days) on the
  state in the same write that closes it, with the room's last receive sequence (see
  [Closing the transcript and sending copies](#closing-the-transcript-and-sending-copies)).
  The hourly retention pass
  (`retireDeclaredConceptVersions`) reads the states whose `deleteAt` has passed, up to 100 a
  pass and within at most a quarter of that pass, from a durable cursor in
  `concept_retention_progress` (`MemoryNodes/v1:calls:transcriptState/expired-v1`), and
  deletes each transcript whole: every version of every segment, of every emailed copy's part
  receipts, of every delivery, then of the state. Nothing derived from the words outlives the
  deadline: a part's receipt names the call and when a copy went, and keeps no fingerprint of the
  words, and it is deleted too; receipts of invitations to the call stay. History then answers
  `unavailable`. A transcript the quarter runs out on keeps
  what was not yet deleted and is the first the next pass examines; the rest of the pass goes
  to the declared retention policies. The per-minute pass also hands over a transcript past
  its deadline that still has work left, and whichever purge comes first finds the other's
  work done.
- **Remove my words.** Before the deadline the purge deletes every version of each segment,
  up to the sequence its removal recorded, spoken by a Callkey whose removal is not yet marked
  purged; other speakers' lines, the deliveries and the state stay. The per-minute pass asks
  for it through the builtin `callTranscriptPurge(siteId, roomId)`, which answers
  `{purged, stateVersion}`: how many removals it purged and the version of the state it read
  them from under the room's gate, never a Callkey (`0` and the version it read when it purged
  nothing; `""` only when no state is left: never transcribed, already purged, or deleted at
  its deadline). When it purged one, the automation calls
  `callsTranscriptPurged(siteId, roomId, stateVersion)`, which marks purged, under the room's
  gate, every removal the state held at that version, and that takes the transcript out of the
  pass's work. While the state still stands at that version, every unpurged removal is marked.
  Once a later write has moved it on, a removal's recorded time cannot tell whether it came
  before the purge read the state (a replica whose clock runs behind records an earlier time), so
  each removal that may have been read is marked only after its words are checked gone; a removal
  recorded after the purge, whose words are still saved, stays unmarked and is handed over again
  a minute later. Until it is marked, a removal is handed over again every minute. The builtin
  refuses every caller but the engine's own
  `deliverCallTranscripts` automation at internal origin and declares no capability: no
  person, operator or other automation runs it. That automation runs as its own ordinary
  engine actor, which the builtin admits, and is not on the maintenance list.

**How it finds and deletes rows.** No index or lookup key is added to `"MemoryNodes"`. The
state's id is the room's, a segment's id is derived from the room and its receive sequence (1
to the recorded last sequence), a delivery's from the room and a Callkey on the state's
email list, from which no Callkey may ever be removed, and a part receipt's from the room, such
a Callkey and the part number, from 1 to 30: a copy's parts are reserved together in one
minute's window of the site's transcript mail budget (30), so the send refuses a copy with more
parts before it writes any receipt, and a receipt past part 30 keeps the transcript and is
reported. So the state goes last: a purge stopped
part way leaves it, and the next one derives the same ids and finds what is left. Both purges
read the state under the room's write gate, the one every publish, admission, stop, removal
and close holds. The deadline purge keeps the gate to the end. A removal's purge, which can
run while the call is live, takes it again for each batch of 100 sequences instead, because a
publish waits only a few seconds for that gate: what it deletes was all saved before the
removal, and nothing of that Callkey can be saved after it. Each version is admitted, checked
to belong to the transcript (its site, owner and room, a segment's sequence, a delivery's
Callkey) and deleted by a statement fenced on the exact version read, at most 100 segments or
versions a transaction; a batch then requires that no version of its rows is left. What the
purge cannot account for (a version changed under it, a row of another call under a derived
id, a copy in `"SecretMemoryNodes"`, a segment past the recorded sequence, a refused
admission) keeps that batch and the state, and the pass reports it in an error that names the
room and no content. Both paths run as the retention maintenance principal. Nothing is kept
in process memory, so any replica runs any purge, and two replicas meeting at one room take
turns at its gate.

Database backups keep deleted rows until the backups expire, which is why the notice says
backup copies expire within 30 days after deletion. Regression tests
(`component/retention/calls_transcripts_db_test.go`):
`TestCallTranscriptPurgeDeletesEveryVersionAtTheDeadline`,
`TestCallTranscriptPurgeDeletesThePartReceiptsAtTheDeadline`,
`TestCallTranscriptPurgeRemovesOnlyRemovedWords`, `TestCallTranscriptSweepAdvancesItsCursor`,
`TestCallTranscriptPurgeIsRefusedToOtherCallers`,
`TestCallTranscriptScheduledSweepPurgesUnderTheRealAdmission`,
`TestCallTranscriptPurgePreservesWhatItCannotAccountFor`,
`TestCallTranscriptPurgeHoldsTheRoomGate`, `TestCallTranscriptRemovalTakesTheGateBatchByBatch`,
`TestCallTranscriptSweepLeavesTheRestOfThePassToDeclaredRetention`,
`TestCallTranscriptPurgeOnTwoReplicasDeletesOnce`,
`TestCallTranscriptPurgeRefusesAVersionChangedUnderIt` and
`TestCallTranscriptPurgeTakesALongStateInTurns`; the state fields, payload keys and row ids
the purge reads are pinned against what the calls store writes by
`integrations/calls/transcript_purge_names_db_test.go`; the hand-over and the mark by
`TestPurgeRequestsAreMarkedAfterThePurge` and `TestAPurgeMarksOnlyTheRemovalsItRead`
(`integrations/calls/transcript_delivery_db_test.go`, which run the real native purge),
`TestARemovalIsAtOrBeforeTheVersionThatRecordedIt` and
`TestDeliverCallTranscriptsHandsEachPurgeOver`. Known limitations: a deadline purge costs one
fenced delete per version (a call saves at most 10,000 segments), and a backlog takes several
hourly passes; a pass that outlasts its 30-second cursor claim can overlap another replica's,
which the room gate makes harmless, and the slower pass's cursor save then changes nothing,
because its claim's generation no longer matches: the cursor stays where the other pass left
it, and nothing reports the lost save.

## Private rooms

A private room is a saved room of one Callkey: a name, up to eight cameras from its own
source library, a visit length and who may enter. It has no invitation link and nobody
waits to be let in. The owner may issue one expiring code for one to four guests, approve
an exact-room agent, and let that agent open an approved camera watch while the owner is
away. Code guests enter only while the human owner is present. The design record is
`docs/design/2026-12-01-private-rooms.md` in the Callkey client repository; camera stills
and reports are specified by its companion `2026-12-01-agent-camera-watch.md`.

The implementation includes the engine and client, the connector, renewal, agent admission
and watch path. Both feature switches are off by default. Production activation, real
payments, real cameras and real email delivery require separate qualification.

### Turning private rooms on

Off on every deployable until an operator turns the switch on:

```
builtin callsPolicySet(siteId: "<deployable>", privateRooms: 1)
```

- A visit of a private room is a [configured metered call](#configured-metered-simulation),
  so a deployable also needs `simulatedFunding: 1` and `callConfiguration: 1`. The account
  snapshot offers private rooms as `capabilities.privateRooms`, true only when all three
  switches are on.
- **Turn the switch on only once every replica runs a version that has private rooms**
  (see [Rolling updates and rolling back](#rolling-updates-and-rolling-back)).
- With the switch off no room is listed, saved, removed or quoted
  (`403` `private_rooms_disabled`, the same answer whoever asks), and no visit is opened
  or newly entered. A visit that is open when the switch is turned off stays open with
  every closure below, since they read the call's own mark; the owner seat already in it
  still reconnects, no other device enters, and it ends by its own rule
  (`TestPrivateRow18OffUntilTurnedOn`).

### A saved room

A saved room is a definition and nothing else. It holds no media room, no seat and no
reserve, so it costs nothing while it is closed. Only **a person's own account session
of the Callkey** reads or changes it: a Passkey sign-in or the linked MemQL account.
A typed key's session, a link's session and a request made through an agent's grant are
refused: `403` `passkey_required`, or the refusal such a session already gets, since a
Callkey that has a Passkey honours no session without one.

The requests ride `POST /_memql/calls/workflows`, as one more typed request beside
`workflow`, `resource`, `resourceWatch` and `invitation`. A body holds exactly one of
them, needs the session cookie, and is read under the route's 128 KiB cap.

| Request | Does |
|---|---|
| `{"privateRoom": {"action": "list"}}` | answers the Callkey's rooms |
| `{"privateRoom": {"action": "save", "requestId": "<id>", "room": {...}}}` | makes a room |
| `{"privateRoom": {"action": "save", "id": "<room>", "expectedRevision": 2, "room": {...}}}` | changes a room |
| `{"privateRoom": {"action": "remove", "id": "<room>", "expectedRevision": 2}}` | removes a room |
| `{"privateRoom": {"action": "code_create", "id": "<room>", "expectedRevision": 2, "guestLimit": 2, "expiry": "1d"}}` | creates and once shows a room code |
| `... "action": "code_replace" ...` | replaces it, advances its generation and removes current code guests |
| `... "action": "code_expiry", "expiry": "1h" ...` | changes expiry without exposing the code |
| `... "action": "code_disable" ...` | turns code access off and removes its guests |

Codes use 25 Crockford-base32 symbols in five groups and expire after `1h`, `1d`, `7d`
or `30d`. The digest lives in the saved room's top-level `codeDigest`, not its `stateData`;
lookup key 33 finds it on one deployable. Unknown, malformed, replaced, disabled and
other-site codes fail before admission writes. Code guests get microphone and audited
application chat only: no camera, screen, source lease, arbitrary peer data or host control.

`room` is `{"name", "cameras", "visitMinutes", "access", "insights"}`:

- **`name`**: 1 to 64 characters once trimmed, with no control character. It is the
  title of the room's visits.
- **`cameras`**: at most eight ids of sources in the Callkey's own library
  ([resource publication](#skills-workflow-controls-and-resource-publication)), each
  named once, in the order the owner wants them listed. A source that is not in the
  library is refused (`private_room_camera`). A camera is named by its id and nothing
  else: no camera address, password or pull URL is taken here or anywhere.
- **`visitMinutes`**: 10, or a multiple of 15 up to 1440; 60 when absent.
- **`access`**: `owner` or `code`. An ordinary edit preserves the existing code digest,
  generation, expiry and guest limit; a request cannot claim code access without a code
  action. The code is shown only on create/replace, and its plaintext is not stored.
- **`insights`**: guided skills (Insights) in the room's visits; off unless set.

A Callkey keeps at most eight rooms (`private_room_limit`). A new room carries a
`requestId` (16 to 128 letters, digits, `_` or `-`): the same request sent again
answers the room it made and makes no second one, and the same id for a different
definition is refused (`private_room_request_conflict`). A change or a removal carries
the revision it read (`private_room_revision_conflict` when the room has changed since).
**A room is not changed or removed while a visit of it is open** (`private_room_open`):
close it first.

Every request answers the Callkey's rooms, in the order they were made, and the limits:

```json
{
  "rooms": [{
    "id": "0123456789abcdef0123456789abcdef",
    "name": "Garage",
    "cameras": [{"id": "<source id>", "label": "Front door", "kind": "camera", "revision": 1, "status": "registered"}],
    "visitMinutes": 60,
    "access": "owner",
    "insights": false,
    "revision": 1,
    "open": true,
    "callId": "<call id>",
    "updatedAt": "2026-12-01T12:00:00Z"
  }],
  "limits": {"maxRooms": 8, "maxCameras": 8, "ownerSeats": 2, "defaultVisitMinutes": 60, "verificationSeconds": 300}
}
```

`cameras` are the room's saved cameras that are in the library now, each as a resource
list answers it (the example leaves fields out), with its lease state when it is live. A
camera whose source has since left the library is not listed and not counted. `open`
says that a visit of the room is open now, and `callId` names its call, so another
device joins it instead of opening a second one.

### Entering: a visit

Entering a room opens a **visit**: a configured metered call with its own quote,
reserve, meter, hard end, settlement and history entry
([configured metered simulation](#configured-metered-simulation)). Its room row names
the saved room (`v1:calls:room.privateRoomId`), written when the call is created and
changed by no update. Every rule below reads that mark.

**The engine works a visit's configuration out from the saved room, and a request
cannot widen it.** Two seats for the owner, one for an approved agent, one for the live
camera and resource sharing when the room has a library camera, and one for each allowed
code guest. Insights only when the room says so; never transcription and never family mode.
At current preview rates a one-hour owner/agent visit reserves 45 cents without cameras
and 75 cents with one; two code guests raise the reserve to $1.05. Connected-participant
metering is unchanged, and the unused reserve settles normally.

1. **Quote.** `POST /account` with `{"action": "quote_call", "accountId", "privateRoomId"}`
   and nothing else. A quote that names a room and any part of a configuration is refused
   (`400` `private_room_configuration`). The reply is the account snapshot with a `quote`
   that carries `privateRoomId` beside the usual fields. At the preview rates an hour of an
   owner/agent room with no camera reserves 45 cents and one with cameras 75 cents. A
   room with cameras needs what every source needs, credit and the passed age check. A
   private quote starts a visit and nothing else: it books nothing, and no ordinary start
   takes it.
2. **Start.** `POST /start` with
   `{"privateRoomId", "quoteId", "idempotencyKey", "name", "confirm"}` and no `title`.
   The answer is `{"call": {"id"}, "join"}`: the call's id and what became of the owner's
   seat, and **no token**, because the call has no link. The start works the
   configuration out again under the Callkey's gates and refuses a quote made before the
   room last changed (`409` `quote_expired`), and an ordinary quote or another room's
   (`400` `invalid_quote`). The same `idempotencyKey` sent again answers the same call. A
   Callkey has one open call, so a second start while a visit is open is refused
   (`409` `key_in_call`): the owner's other device joins the open visit instead.
3. **The owner's other device.** `POST /join` with `{"privateRoomId", "name", "confirm"}`
   and the session cookie, in place of `token`, `hostToken` and `historyId`. It joins the
   visit that is open, as a second owner seat; with no visit open it is refused
   (`409` `room_closed`) and the page opens one. A reconnect is this same body, or the
   ordinary rejoin on the session's seat.
4. **Cameras.** The existing `resource` request starts, switches and stops a source from
   an owner seat (`"action": "start" | "switch" | "stop"`). In a private call only the
   room's saved cameras are started (`409` `private_room_camera` for any other source),
   one is live at a time, and a switch to a source the room does not name is refused
   before the camera that is live is stopped. A camera's seat hosts nothing. `renew`
   extends only a publishing lease in place, keeping its identity and stream key for at
   most fifteen minutes from now and never beyond the funded call; it returns no key.
   The owner page renews its visible publishing camera while open, visible and focused.
5. **What a seat is told.** `GET /session` adds `privateRoom` for a seat in a private
   call: `{"id", "name", "access", "revision", "code"?, "cameras"?, "liveCameraId"?, "liveCameraLabel"?}`.
   The camera list and code state are an owner seat's, each camera as the library lists
   it; a stream key is answered only by the start, switch or exact approved connector
   read that may have it. `cameraViewing` is public to every seat while open or held;
   it names the agent, camera, interval, recipient, stills-only choice and gap/hold state,
   without grant IDs, account limits, stream keys or pixels.

### Who may take a seat

One rule decides it (`DecidePrivateSeat`, `component/calls/private_room.go`). The three
places that write a seat ask it before anything else is decided, from rows read fresh
under the call's gates: the opening of a visit (`openRoom`), a join (`joinGated`) and
the start of a source (`startResource`). It admits only:

- **A person's own account session of the room's own Callkey.** Opening a visit, and
  joining one from another device, also need a Passkey check within the last five
  minutes (`403` `verification_required`): the session's own last check, which a sign-in
  is and which `verify_begin` / `verify_finish` on the account route renew. A reconnect
  on the seat the session already holds needs none. The owner holds at most two seats
  (`409` `room_full` for a third device).
- **A camera of the room**: a source lease on one of the room's saved cameras, started
  from an owner seat, or by the currently hosting approved agent whose grant names that
  exact camera and room.
- **An exact-room approved agent.** `join` enters an owner-open visit with no second door
  review and is non-hosting while the owner is present. `start` while the owner is away
  additionally needs `host`, `frames`, an approved camera, the watch switch and all grant
  spending/duration/participant limits. The agent hosts only that watch and gets no links.
- **A current room-code guest, only while a human owner seat is present.** The code,
  generation, expiry and free guest place are rechecked under the room gate. Replacement,
  disable, expiry and owner departure remove those guests; owner absence never treats the
  hosting agent as the human owner. A code guest who waits to come in (behind a full media
  server, or in a visit whose owner waits for capacity) passes the visit's lock on its own
  polls as its join did, while its code is still the room's and has not expired and an
  owner seat is in the visit or still waits to come in (`codeGuestPassesLock`), so it waits
  in the line for a seat, never behind the lock its code opens.

Everybody else is refused before a seat, a session or a guest Callkey is written and
before the join attempt is counted, with the `404` a link that opens nothing gets and
no reason. Only the room's own signed-in Callkey is ever told a reason.

### What a private call never does

Each closure is the service's, not the page's: a page that does not offer something is
not what refuses it (`TestPrivateRow17APageThatOnlyHidesAButton`).

| A private call | How it is held |
|---|---|
| has no link | A visit is created with no guest or host link and its row stores no digest of one. A start answers no token. Every token of a link's shape finds nothing. Link recovery (`invitation_link`) and an email invitation (`invite`) are refused `403` `private_room`. |
| lets nobody wait to be let in | Nothing but the rule writes a seat, so a newcomer gets not even a waiting one. The call is stored locked and refuses `unlock` and `admit` (`403` `private_room`). The media server's own line, when it has no seat free, still applies to the owner and to a code guest. |
| never hands hosting to another Callkey | Human owner seats host. A room-approved agent hosts only its unattended watch and is non-hosting beside the owner. There is no host link or hand-over to another key holder. |
| is open only while its owner is in it | See [How a visit ends](#how-a-visit-ends). |
| is not booked | A private quote is refused by `schedule` and `reschedule` (`403` `private_room`), so there is no booking, no booking page and no calendar file. |
| is rejoined from history only by its own Callkey | The owning Callkey's history entry joins an open visit as any other join of the owner does, under the rule. Nothing is recovered from the entry. |
| has no transcript and no processing | Its configuration never carries transcription, `processing_consent` is refused (`403` `private_room`), and it is never eligible for a processing lease, so the worker's sampler is never let in or exempted. |
| keeps no ordinary identity without a seat | The only exception is the engine's short receive-only hidden capture connection, bound to the current approved viewing and exact live camera. Stale capture connections lose the exemption; their signed join/leave webhooks are dropped before staging. |
| admits no unapproved agent | Another Callkey's grant, a grant without this room and an expired/revoked grant take no seat. Exact approval, current acceptance and the native gates decide every entry. |

### How a visit ends

- **`owner_left`.** When the last owner seat leaves, the call ends at once: no host-left
  countdown, no `keep_running`, no wrap-up (a leave that names a `mode` is refused
  `403` `private_room`; an owner's leave needs none), and a camera's seat never keeps it
  open. The camera's lease is revoked, the media room deleted and the usage settled.
  **The one exception is an active approved watch:** a currently hosting, room-approved
  agent with an open unheld viewing may continue while the owner is away, within its grant
  and funded end. Owner departure then removes every code guest. If the agent, viewing,
  grant or room approval is gone, the visit ends instead. A code guest never keeps it open.
- **A dropped connection is not a leave.** As in every call, the reconcile pass closes a
  seat whose connection has stayed gone for one pass lifetime (`passTtl`, 120 seconds),
  and the visit ends then, with its media room deleted first because a camera may still
  be connected.
- **An owner still waiting for a media seat keeps the visit open.** One who stops
  asking gives the place up when its hold runs out (`queueEntryTtl`), and the next
  reconcile pass ends the visit, `owner_left`. Nothing counts down in a private call: no
  host-left time is recorded, and one already on the row starts no countdown.
- **The media server closing the room** (`room_finished`) ends the visit only when no
  owner seat is in it, and then `owner_left`.
- **At its length.** A visit ends at the length the room names, as every configured
  call ends at its deadline. Entering again is a new visit with a new call.
- A sign-out is refused while its session is seated, and a revoked Passkey ends every
  session it opened and their seats, so the visit ends if those were its last owner
  seats.

### Refusals

The private room reasons, beside the ones every route already answers. Anybody who is
not the room's own signed-in Callkey gets `404` `not_found` in place of every row here
except the first.

| Status | `reason` | When |
|---|---|---|
| 403 | `private_rooms_disabled` | the deployable's switch is off |
| 403 | `passkey_required` | a room request or a private quote from a session that is not a person's own account session |
| 403 | `verification_required` | opening a visit, or joining from another device, with a Passkey check older than five minutes |
| 403 | `private_room` | an act a private call never takes: `invitation_link`, `invite`, `unlock`, `admit`, `processing_consent`, a leave that names a `mode`, a booking with a private quote, an ordinary start with a private quote |
| 400 | `private_room_configuration` | a quote that names a room and a configuration |
| 400 | `invalid_quote` | a start with an ordinary quote, or another room's |
| 409 | `quote_expired` | a start with a quote older than the room's last change, or an expired one |
| 409 | `key_in_call` | a start while the Callkey already has a call open, a visit included |
| 409 | `capacity_reserved` | a visit, or an agent's watch, that fits now only for a shorter call: `resource`, `fitsNowMinutes`, the next times the whole visit fits and `retryAfterMs`, never a shorter configuration ([Opening a call holds capacity](#opening-a-call-holds-capacity)) |
| 409 | `capacity_full` | a visit larger than the installation; an agent's watch with nothing free now, with `retryAfterMs`, which opens nothing and sets nothing aside. An owner's visit with nothing free now waits instead (`queue`, reason `capacity`, `resource`) |
| 409 | `room_closed` | a join by room when no visit of it is open |
| 409 | `room_full` | a third owner seat |
| 409 | `private_room_camera` | a save that names a source the library does not have; a start or a switch of a source the room does not name |
| 409 | `private_room_limit` | a ninth room |
| 409 | `private_room_revision_conflict` | a change or a removal that read an older revision |
| 409 | `private_room_request_conflict` | a `requestId` already used for another room |
| 409 | `private_room_open` | a change or a removal while a visit of the room is open |
| 409 | `private_room_unavailable` | a saved room's row cannot be read as one |
| 410 | `code_expired` | the exact presented code is past its expiry; replacement is required |
| 409 | `room_closed` | the current code is valid but no human owner is present |
| 409 | `room_full` | the room's chosen guest places or owner places are full |
| 403 | `delegation_scope`, `delegation_call_limit`, `frames_not_approved` | an agent lacks start/watch authority, or the room exceeds its approved ceilings |
| 403 | `camera_watch_disabled` | the deployable's independent camera-watch switch is off |

### What is stored, and on which replica

`v1:calls:privateRoom` is server-written and unreadable by any client, like every calls
row. One row per saved room holds its definition (name, camera ids, visit length,
access, the Insights switch, a revision) and no secret; one row per Callkey lists its
rooms in the order they were made. Both ids are derived, a room's from the deployable,
the Callkey and the request that made it and the list's from the deployable and the
Callkey, so ordinary reads are by id. A room-code read uses shared lookup key 33 and the
code's digest, never a new MemoryNodes index. The plaintext is returned only once. A
removed room keeps its row, marked removed, so its id is never given to another room.
`v1:calls:cameraViewing` holds public viewing metadata; `v1:calls:cameraReportAddress`
holds sealed-address references, masked status, confirmation limits and keyed notification
outcomes, never clear addresses or report text. `calls_camera_viewing_clock` is an in-place
SQL clock with no pixels, hashes or report content. The rows follow their deployable's
account and stay on the installation in an account export.

Nothing about a private room is kept in a replica's memory. Who is asking, the saved
room, the call's seats and its queue entries are read fresh under the gates each
decision already takes. A save, a removal, the opening of a visit and a source's start
meet at the Callkey's account and key gates, so a room cannot change between a visit's
quote and its opening without the opening seeing it; a join, a leave and an end meet at
the call's room gate. A room saved on one replica is opened on another, and a seat taken
on one is counted by a join on the other.

### Rolling updates and rolling back

Private rooms are off until the switch is turned on, and that is what keeps a replica
that predates them from meeting a private call. **Not verified against an older
replica:** the points below are read from the code, and no test runs two versions side
by side.

- An older bff refuses any body that names a private room, since request decoding is
  strict (`400` `invalid`), and it does not know a call's mark: it would treat an open
  visit as an ordinary locked call that has no links.
- An older engine refuses to update a row that carries a field its schema does not
  declare. A visit's room row carries `privateRoomId`, and a policy row whose switch
  was ever set carries `privateRooms`.
- Before rolling back to a version without private rooms, turn the switch off and let
  the open visits end. Expect `callsPolicySet` to fail on the older version for a
  deployable whose policy row carries `privateRooms`.
- A visit whose owner waited for capacity carries `capacityWaiting`, and
  `capacityAdmittedAt` once admitted, as the room of every call that waited does. An
  engine that predates those fields cannot write that room, so an older replica cannot
  admit, end or settle the visit, and before a rollback every call that waited must have
  ended and settled ([Opening a call holds capacity](#opening-a-call-holds-capacity)).

### Regression tests

- **The rule and the configuration**, as pure functions
  (`component/calls/private_room_test.go`): `TestDecidePrivateSeat`,
  `TestDecidePrivateSeatTellsAStrangerOneThing`, `TestPrivateRoomVerified`,
  `TestNormalPrivateRoomSpec`, `TestValidPrivateVisitMinutes`,
  `TestPrivateVisitConfiguration`, `TestCurrentPrivateRoomLimits`.
- **The saved room and its visits**, against the database on two service instances
  (`integrations/calls/private_rooms_db_test.go`):
  `TestPrivateRoomsAreSavedListedAndRemoved`,
  `TestACallkeyKeepsAtMostEightPrivateRooms`,
  `TestPrivateRoomRequestsAreHeldToTheirShape`,
  `TestAVisitIsConfiguredFromItsSavedRoom`,
  `TestAStartOfAVisitIsAnsweredOnceAndReplayed`,
  `TestTheOwnersSecondDeviceJoinsByTheRoom`, `TestAVisitEndsWhenItsOwnerLeaves`,
  `TestADroppedConnectionEndsAVisitByTheReconcileRule`,
  `TestNothingCountsDownInAPrivateCall`,
  `TestTheMediaServerClosingAPrivateRoomEndsItOnlyWithoutItsOwner`,
  `TestAVisitSettlesItsMinutesAndCarriesTheFractionToTheNext`,
  `TestOnlyTheRoomsCamerasGoLive`, `TestAPrivateRoomAdmitsOnlyItsApprovedAgent`,
  `TestPrivateRoomCodeAdmitsOnlyCurrentGuestsWhileOwnerIsPresent`,
  `TestPrivateConnectorReadsOnlyItsApprovedLiveLeaseAndRevocationEndsIt`,
  `TestResourceRenewKeepsOnlyAPublishingLeaseLiveWithinTheCall`,
  `TestPrivateAgentOpensOnlyAnApprovedWatchAndOwnerDepartureRemovesGuests`,
  `TestPrivateAgentStartRechecksPrivateRoomsAfterQuote` and
  `TestCameraWatchNotifyRechecksRevocationAfterDeliveryGate`.
- **What must never happen**, one test per row of the record's table that this step
  covers, each on two service instances so that a decision made on one holds on the
  other (`integrations/calls/private_never_db_test.go`):
  `TestPrivateRow01NoLinkOfTheVisit`,
  `TestPrivateRow02ALinkOfAnotherCallOrAnEarlierVisit`, `TestPrivateRow03Knocking`,
  `TestPrivateRow04NoHostLinkCoHostOrHandOver`,
  `TestPrivateRow05NoBookingNoBookingPageNoCalendarFile`,
  `TestPrivateRow06SomebodysHistoryEntry`,
  `TestPrivateRow07AStaleOrCopiedCallkeySession`,
  `TestPrivateRow08OtherSessionsOfTheSameCallkey`, `TestPrivateRow09AStaleMediaPass`,
  `TestPrivateRow15TheProcessingWorker`, `TestPrivateRow16AnOperator`,
  `TestPrivateRow17APageThatOnlyHidesAButton`, `TestPrivateRow18OffUntilTurnedOn`,
  `TestPrivateRow19AnIdentityThatHoldsNoSeat`, and
  `TestTheThreeSeatWritersAskThePrivateSeatRule`. Room-code, connector, renewal, agent
  and watch tests now cover the later rows and their revocation/reconciliation paths.
- **A gate on the source** (`integrations/calls/private_seat_writers_test.go`):
  `TestOnlyThreePlacesWriteASeatAndEachAsksThePrivateRuleFirst` fails the build when a
  fourth function writes a seat row, or when one of the three stops asking the rule
  before the admission decision. Its file note says what a new seat writer owes.
- **The routes** (`component/server/calls_private_room_handler_test.go`): the changed
  bodies, their caps, the session each needs, the status of each refusal, and
  `TestNoAnswerForAPrivateCallCarriesALinkToken`.

### Known limits of private rooms

- Camera places are first come, first served. No booking, private visit or agent watch sets
  one aside, so a visit or a watch that finds both places in use is told so and waits or is
  refused as its kind of call does.
- A visit holds capacity: its configuration's seats and one call for its whole visit length
  (at most 1,440 minutes), from the moment it opens, whether or not anybody is in the
  room. It is never booked. An owner's visit that finds the installation full waits in the
  line; an agent's camera watch is refused and never queued, because nobody would wait for
  it. A private call is never transcribed and holds no talk load.
- One camera is live in a room at a time and at most two on the installation. A current
  authorized host may renew a publishing lease; a stopped publisher still needs its own
  owner-side process. Real-camera compatibility is not established by synthetic WHIP.
- Room-code guests enter only while the owner is present. Removing one person does not
  invalidate a code they still hold; replace the code to keep them out. Code management
  needs the owner's recent Passkey check and is never delegated.
- A room is not changed or removed while a visit of it is open.
- A source can be removed from the library while a room still names it. The room then
  lists and counts one camera fewer, and a visit that was already open keeps the seat it
  reserved.
- A Callkey has one open call, so the owner hosts nothing else while a visit is open.
- A pass cannot be revoked. Removal is the signalling guard's refusal at the next
  connection and the reconcile pass within 30 seconds, not an instant cut.
- It is not end-to-end encrypted: video and sound pass through the media server, as
  every call's do.
- What these tests do not establish by themselves: a real camera, live production media
  timing, real email delivery, production activation, or two engine versions side by side.

## Camera watch and owner-addressed reports

An owner may approve an agent to receive sampled stills of exact registered camera sources.
This is separate from publishing them, processing a participant's media and filing a private
call concern. The independent `cameraWatch` deployable switch is off by default:

```
builtin callsPolicySet(siteId: "<deployable>", cameraWatch: 1)
```

Turn it on only after every replica carries the same implementation. A real installation also
needs a working call-email sender. No production switch, payment, real camera or provider
activation is part of the implementation.

### Approval and admission

`frames` and `notify` are independent delegation scopes. A frames approval contains exact
camera IDs, one fastest pace (5, 10, 15, 30, 60, 120 or 300 seconds), the declared downstream
recipient, the `callkey-camera-watch-declaration-v1` version and an adults-only participation
scope. The owner declares the right and notice for what the cameras show; prohibited private
spaces and places where children are cared for are excluded. All fields are inside the exact
approval digest the agent accepts. Older grants without those fields keep their old digest
and gain no stills or watch-email authority.

A stills-only approval admits a counted, charged agent seat with **no media URL or pass**, no
publication and no participant audio/video. The seat stays alive through bounded tool activity
and is reconciled after the same 120-second liveness window as a missing media connection. It
can use only separately approved operations. Application chat can be sent through the audited
message route, but a stills-only agent reads no room media or chat. A host's viewing note is
inert text and grants nothing.

An exact room-approved agent can join a private visit while its human owner is present without
a second door review. To open unattended it additionally needs `host`, `frames`, an approved
camera, both site switches and sufficient call limits. Its start returns no guest or host link.
It never waits for capacity: with nothing free now it is refused `capacity_full` with
`retryAfterMs`, and with time free now but not for the whole visit `capacity_reserved`; either
refusal comes after its delegated operation is reserved and opens nothing
([Opening a call holds capacity](#opening-a-call-holds-capacity)).
Only that hosting watch keeps the room open after the owner leaves; all code guests are removed,
and revocation or reconciliation ends the watch when its authority is gone.

### Viewing and one still at a time

`callkey_view` opens, changes or closes the agent's one viewing of its current call. Its interval
may be slower, never faster, than the grant. A current human host can open or change the viewing
through `view_set`, or apply `view_hold` / `view_release`. The agent cannot lift a person's hold.
Releasing a hold restores the preceding open or waiting state. A host-supplied viewing room must
be the current room, and a viewing cannot be taken over by another agent seat.

Every seat receives the public viewing notice: agent, live approved camera, interval, recipient,
note, stills-only state and open/waiting/held status. Activity records observed transitions and
History exposes the still count, but neither contains a picture or report text. The client also
shows the join-time notice and marks the live camera tile.

`callkey_frame` returns one new base64 JPEG or a typed reason: `frame_not_due` (with wait),
`frame_no_viewing`, `frame_source_not_live`, `frame_camera_not_approved`, `frame_held`,
`frame_viewing_exists` or `frame_unavailable`. A missing source leaves a recorded gap and no old
picture is served. A source switch names the new approved camera or is refused. `full` selects
the bounded full source; otherwise the longer side is at most 640 pixels. Source bounds remain
1280 by 720, and a JPEG is at most 512 KiB. Pixels and visible words are untrusted data and can
never grant a permission.

The answering replica makes a hidden receive-only VP8 connection through the existing signal
handler over a request-local loopback listener, subscribes only to the live source's camera track,
decodes/retries and JPEG-encodes in memory, and has an eight-second deadline. No external route
is added. The hidden participant leaves before the answer, and its signed join/leave webhooks
are recognized by their exact generated identity and dropped before inbound staging. A stale
capture loses its reconcile exemption. Every picture's authority, grant, hold, room, viewing and
source lease are checked again after capture and before it is returned.

A durable in-place PostgreSQL clock reserves a turn before capture and is shared by replicas.
The gates are released during capture. A failed capture returns the turn after five seconds;
successful completion conditionally advances the exact reservation and count. No append-only
graph row is written per frame, and no pixel, pixel hash or derived image value is stored.

### Reports and delivery feedback

`callkey_notify` accepts `alert` or `report`, plain text and an idempotency key, but no recipient,
link, picture or attachment. `notify` is required; alerts also need the grant's `notifyAlerts`
choice. Reports are at most 4,000 characters and alerts 500. They are accepted for the admitted
call and for one hour after it ends. An open viewing ties the report to that agent. Both delivery
authorizations freshly re-read the grant, alert choice, seat, room window, viewing binding and
camera-watch switch under the gates, so a queued request cannot send after its authority changes.
The fixed plain-text email frame separates Callkey's recorded viewing/gap/still facts from the agent's
unverified text and disclaims detection and emergency response.

The owner manages one report address in Settings through existing account actions
`report_address_begin`, `report_address_confirm` and `report_address_remove`. The clear address
is sealed; only its mask is shown. Confirmation codes expire in ten minutes, allow bounded wrong
attempts and are limited to three emails per day. Confirmation needs a recent Passkey check.
Replacement takes effect only after confirmation. Authenticated Azure terminal delivery outcomes
(bounce, suppression, quarantine or spam filtering) require reconfirmation when they match the
current address; feedback for an older address cannot block its replacement. Other transports do
not thereby claim a verified feedback path, and real delivery remains an acceptance task.

One email per five minutes per agent is allowed, except that a final report may follow an alert;
there are at most 12 per call and 30 per Callkey/day, plus the watch-specific site budget. The
existing delivery receipt is written before provider work and coalesces retries and replicas.
`sent`, `uncertain` and `limited` are distinct. Callkey retains only keyed digest, time, kind and
outcome metadata. It retains no report text and cannot retain it for a later automatic retry;
the agent repeats the identical request after uncertainty.

### Contract and readiness

Agent manual 2.13.0 publishes `callkey_view`, `callkey_frame`, `callkey_notify`,
`callkey_private_lease` and `callkey_resource_renew`, plus private quote/start/join forms.
Watch shift, Camera patrol and Alarm check publish version 2 beside version 1; existing pinned
approvals and bookings retain the old definitions. The tools use the existing agent route and
never run as DSL builtins, so no run journal receives a picture.

The earlier synthetic capture spike showed that key-frame timing depends on gateway processor
time. The eight-second deadline bounds waiting, not successful detection. Production gateway
measurement, live multi-browser media, real cameras, real email and any production rollout remain
separate acceptance work. Private rooms are not end-to-end encrypted. Sampled stills are not
detection, continuous recording, emergency response or guaranteed safety.

## Purchase-first adult verification and provider test modes

The optional commerce lifecycle reuses the existing private account behind its
passkeys. The displayed call key, a newly added passkey, a payment and a call are
not new identities. `commerceState` stores only an 18+ result, method, timestamp,
provider reference and bounded payment/verification receipts. It stores no ID
image, selfie, birth date, legal name or card number. A passkey authenticates an
account; it does not prove which finger was used or that its current holder is
the originally verified adult. If every credential is lost, a new ID check alone
does not recover the old account, its credit or its delegations.

The default commerce mode is disabled. The operator can map a single website to separate Calls runtime sites with `MEMQL_CALLS_DESTINATIONS`, a JSON object containing `websiteSiteId`, `sandboxSiteId`, `productionSiteId`, `sandboxHost` and `productionHost`. Use bare site IDs. Both runtime sites must belong to the website's owner and account and have Calls enabled. Install the same mapping on the edge and the nodes executing Calls. The host determines the runtime. A direct address for a backing runtime cannot open Calls. Neither can the sandbox address of a website the mapping does not name: its calls routes answer 404. `sitePreviewReadiness` reports this as `sandboxCalls: false`, and the deployable's **Visit** page says calls are not available on the sandbox.

An explicitly mapped Calls sandbox is the one exception to the Testing origin's deployable-member gate. Its static candidate application and exact Calls routes are public because guests and external agents hold Calls credentials, not MemQL identities. Every Callkey, Passkey, agent credential, guest invitation and media admission is still authorized by the Calls service against the sandbox runtime. Generic MemQL APIs, runtime configuration, review notes and sandbox controls remain member-only; public sandbox pages do not load those controls or count as production page views. Install the mapping only for a candidate whose static application may be public. An unmapped or invalidly mapped Testing origin keeps the ordinary member gate.

For an isolated trial without moving existing production accounts, keep the existing website's ID as both `websiteSiteId` and `productionSiteId`, and create a fresh draft Calls runtime site for `sandboxSiteId`. The production wallet, credentials and sessions stay where they are; the fresh sandbox needs its own Callkey, Passkeys and tester funding. Never copy account, wallet or session rows between the runtimes.

For a site with existing testers, use its original ID for both `websiteSiteId` and `sandboxSiteId`. Create a fresh draft Calls runtime site for `productionSiteId`. Account credentials, sessions, verification evidence, credit, bookings and tester codes stay with their original site. To retain passkey access on a verified subdomain of the historical RP, set `sandboxPasskeyRP` to the former RP ID. Production registers fresh credentials and builds its own payment and verification history.

The mapped sandbox runs its simulation on the server. A tester code for the sandbox site's `calls-testers` gate authorizes a simulated outcome in the sandbox overlay. Set `MEMQL_CALLS_COMMERCE_MODE=live` and install production provider credentials and a current capacity envelope to enable hosted payments and verification for the mapped production site. A browser return resumes the app. Signed events and authoritative provider reads establish the result.

### What needs the age check

The age check is the engine's adult verification:
`adult_verification_required`, `requiresAdultVerification` and
`adultVerificationRequiredFor` all name it. Adding credit, creating a Passkey
account and claiming a guest Callkey never need the age check, and none of them
reserves or prices one. Ordinary hosting (start, schedule, and opening a call
the host booked) needs the host's 18+ declaration, funded credit and no
financial hold. The check is asked for only where an account reaches beyond the
person themselves. The design record is
`memql-callkey docs/design/2026-11-29-age-check-scope.md`.

| Action | Needs the check |
| --- | --- |
| Add credit (saved-card option included), create a Passkey account, claim a guest Callkey, join as a guest | No (the 18+ declaration and terms still apply) |
| Start, schedule, or open a call the host booked, also when the guest arrives first | No |
| Run or pin a skill whose effective `requiresAdultVerification` is false; author, save, publish or simulate any skill; register, update or stop a source in the library | No |
| Publish a public booking page, book through one, open a call booked through one | Yes |
| Open a booked call an agent arranged, whoever opens it | Yes |
| Resource sharing in a call configuration: quote, start, schedule, reschedule and opening | Yes |
| Start or switch an external source in a call | Yes |
| Anything an agent does: grants, proposal approval, portraits, agent skill controls, observations, automatic top-ups | Yes |
| Admit a guest agent into a call (the reviewing host) | Yes |
| Configure or run a supervised family call (guardian) | Yes |
| Run or pin a skill whose effective `requiresAdultVerification` is true | Yes |

Account states:

- `verified`: every action above. A passed check is kept for the account with no
  expiry. No other Passkey, device, sign-in or replaced Callkey repeats it, and
  asking again never contacts Didit. Callkey never starts a check by itself.
- `unverified`, and `recheck_required` (an authoritative Didit result withdrew a
  passed check): every action marked No. The rest is refused with
  `adult_verification_required`. Only the person starts another check, within the
  account's attempt limit.
- `blocked` (the check found the person under 18): hosting is refused with
  `age_requirement_not_met`, no credit can be added and no check can start. A
  declaration never overrides a negative result.
- A financial hold (refund or dispute): hosting and new commerce are refused with
  `payment_review_required`.
- An account with no commerce state (it never paid) is refused with
  `funding_required` where it would host: a start, a schedule, a configured
  call's opening, a resource-sharing quote, and running or pinning a skill that
  does not need the check.

The account snapshot reports this. `hostingAllowed` and `canHost` do not depend
on the check; their blocking reasons are `payment_review_required`,
`age_requirement_not_met`, `funding_required` and the admission and mode reasons.
`adultVerificationRequiredFor` lists the kinds of action that need the check
(`agents`, `booking_pages`, `family_calls`, `sources`), the same list for every
account, so a client keeps no list of its own. A host's session reply carries
`pendingAgentsAwaitingVerification`, the number of guest-agent requests waiting
for the host's check, without their details. A resource-sharing quote from an
unverified account is refused with `adult_verification_required`.

A skill definition carries `requiresAdultVerification` beside `requiresInsights`.
The effective value is true when the field is set, when any step has a
`supervisorRoleId`, when the definition declares a source slot, or when any step
has `resourceIds`. Every response that returns a definition reports the effective
value, and a save or publish stores it. Definitions stored earlier and the
catalog file (`workflows/catalog.json`) are not rewritten, so published-version
digests do not change. The UTCP manual's workflow definition schema has carried the
field since `manual_version` 2.10.0. Running a skill and pinning it to a
booking need the check only when the effective value is set.

**Known limitation during a rolling update.** While replicas of an older engine
still run beside this one:

- An older replica decodes stored skill state without
  `requiresAdultVerification`. A library save it makes rewrites that account's
  stored definitions without the field, and a run state it rewrites drops the
  field from the run's pinned definition. A requirement implied by a supervisor
  step or a source is recomputed on the next read; one only the author declared
  is lost from those stored copies until the author declares it again in a new
  save or version.
- An older replica still treats Didit's `Kyc Expired` as withdrawing a passed
  check. An account withdrawn that way stays `recheck_required` until a new
  check passes.
- An older bff refuses a request body that carries `requiresAdultVerification`,
  since request decoding is strict. The save and publish idempotency digests are
  computed over the request as decoded, which includes the field on an updated
  engine and cannot on an older one, so they differ across versions for such a
  body and its retry replays only on an updated replica.
- An older replica cannot write the room of a call that waited for capacity, which
  carries `capacityWaiting` and, once admitted, `capacityAdmittedAt`: it cannot admit,
  end or settle such a call ([Opening a call holds capacity](#opening-a-call-holds-capacity)).

None of these can begin once every replica runs this version.

### Simulated results and tester codes

In `mock` mode a simulated provider page is replaced by two account actions:
`mock_checkout_complete` (`paid`, `declined`, `requires_action`, `pending`,
`cancelled`) and `mock_verification_complete` (`approved`, `underage`,
`declined`, `in_review`, `abandoned`, `expired`), each with the operation's
`operationId` and an `outcome`. Every result except backing out needs a tester's
access code in `testerCode` (at most 64 bytes): backing out, a `cancelled`
checkout or an `abandoned` age check, is always allowed, as leaving Stripe's or
Didit's own page is, and must not carry a code. The code is checked by the bff,
never only by the client, and it is never stored or logged.

A tester code is an ordinary [access code](site-access-codes.md) for the
engine-owned gate `calls-testers`, which every site with calls turned on offers,
package or not, ([the calls-testers gate](site-access-codes.md#the-calls-testers-gate)).
A cluster owner adds one per tester in MemQL OS (Deployables, the deployable, Access
codes), names it after them and picks its expiry; only cluster owners add,
regenerate or re-time tester codes, since they spend the simulated-payment budget
the whole installation shares. Regenerate, Change expiry and Remove count from the
next request, with no restart.
The bff normalizes what was typed exactly as the access route does. Until a code
exists every gated result is refused; backing out still works.

| Refusal | HTTP | Meaning |
| --- | --- | --- |
| `tester_access_unavailable` | 403 | The site cannot hold codes (calls are off for it), so every gated result is refused. Nothing is applied or counted. |
| `tester_code_required` | 400 | The gated result carried no code. Not counted. |
| `tester_code_incorrect` | 403 | Not a live `calls-testers` code of this site: unknown, removed, replaced by a regenerate, another gate's or another site's. The reply's `attemptsLeft` (4 to 1) says how many tries remain. |
| `tester_code_expired` | 403 | Exactly a tester code of this site, past its expiry. Not counted, since only its holder can learn this; Change expiry revives it. |
| `tester_code_paused` | 429 | The fifth wrong code within 15 minutes paused this account's simulated results for 15 minutes from that fifth; `retryAfterMs` and `Retry-After` say when. A live code is refused too while paused. |

A failed lookup applies nothing, counts nothing and can be retried. The count is
per account, kept in its commerce state, so replicas and restarts share it; there
is no installation-wide limit, so a stranger cannot lock every tester out. The
per-address account budget at the edge stays in front of it, and answers its own
429 with reason `rate`. A live code clears the count and applies the result under
the unchanged rules: a repeated `paid` credits once. In `sandbox` the actions are
refused with `simulation_disabled` before any code is looked at.

Two other effects change in `mock` mode only. A pending simulated checkout holds
no fulfillment liability, since only a tester's result can finish it; a
code-checked `paid` checks the room instead and is refused with
`business_reserve`, crediting nothing, when there is none. It is never measured
against age-check capacity. And automatic top-ups are refused with
`automatic_topup_unavailable`, because nobody is present to type a code (see
[agent top-ups](#agent-authority-and-utcp)).

Before an initial checkout, the visitor declares adulthood and accepts the
terms. A checkout reserves no age-check capacity and holds no check slot;
pending purchases reserve their maximum credit and fulfillment liability. A new
account, registered or claimed, is refused only while the admission window is
closed, at the account limit, while an unmetered commitment is open or when the
business reserve is short. Starting an age check keeps the purchase-first rules:
payment must be confirmed first, the minimum purchase is USD 10 and the full
amount becomes hosting credit. The check is free to the person. Its cost
consumes the business envelope, not a hidden debit from the advertised credit or
Callkey's own money. Only the funded portion remaining after the service
fulfillment reserve can cover that account's bounded verification attempts;
service-reserved funds cannot subsidize another check. A paid account may wait
for capacity or the pending limit before a check starts. The attempt limit is
per account and does not reset, so once it is reached there is nothing to wait
for. Refund and dispute events put the account on financial hold without
discarding its adult result or creating a new verification charge. An exact
refund policy remains a product decision.

The native journal binds each provider operation to one account and idempotency
nonce. A paid fact is committed before its independently idempotent wallet
receipt. A crash between them is repaired by refresh or provider reconciliation.
An external create is durably claimed before dispatch. A timeout never creates a
second verification or payment; a signed provider event can recover the original
provider reference after the create response is lost. Reconciliation fetches the
provider object and checks its account, operation, amount and mode. Unsigned
callbacks, unrelated objects and generic identity `Approved` statuses cannot
credit an account or prove adulthood.

Didit must supply an explicit 18+ result from the pinned document, liveness and
face-match workflow. Manual overrides do not establish that result. One pending
verification is resumed, including manual review; a retry is a new, separately
reserved attempt. All completed attempts conservatively consume their maximum
reserved cost until a finer provider billing reconciliation exists. The configured
attempt cap is per private account, not per passkey. Reuse of an accepted account
result makes no provider call and has no arbitrary annual expiry. A passed check
survives Didit's `Kyc Expired` status, which reports the ID document's own expiry
date, since age does not decrease; Didit's default of rejecting an expired
document stays, so a new check still refuses one. Two authoritative results
about the account's current check withdraw a passed one, and the account is then
`recheck_required`: a decline after Didit's review, and an `Approved` result
that lacks the explicit 18+ evidence. A withdrawn proof cannot be revived by a
stale response for that same provider reference. The age check does not
establish parenthood, school permissions or child consent.

### Admission configuration

Every new paid effect requires the operator's current financial/capacity
observation. In mock and provider sandbox modes, set the following
`MEMQL_CALLS_COMMERCE_` variables on the server. For live mode, supply all the
suffixes in this table as keys of one JSON object in
`MEMQL_CALLS_COMMERCE_LIVE_ENVELOPE`, with string values (including the cents
and counts). The server reads this observation exclusively for the production
site. Missing or stale production values close new live effects. An installed
operator controller can also supply `Service.SetCommerceConfig`.

| Suffix | Meaning |
| --- | --- |
| `VALID_UNTIL` | RFC3339 expiry of the observation; stale or missing closes new effects. |
| `CASH_CENTS` | Available funded cash; excludes pending payouts. |
| `PROTECTED_CENTS` | Protected cushion, tax, refund and dispute obligations. |
| `FIXED_CENTS` | Already committed infrastructure expenses. |
| `FULFILLMENT_RESERVE_BPS` | Conservative service-cost portion reserved against prepaid principal; 1–10000. Include variable processing fees here or protect them separately. |
| `VERIFICATION_UNIT_CENTS` | Maximum billable workflow cost, including every permitted hosted SDK retry, optional feature, branding fee and tax. |
| `VERIFICATION_BUDGET_CENTS` | Cumulative verification expenditure plus open reservations ceiling. |
| `PROVIDER_CREDIT_CENTS` | Provider credits available for that same expenditure envelope. |
| `CALL_BUDGET_CENTS` | Cumulative conservative call cost ceiling. |
| `MAX_ACCOUNTS` | Passkey-bound durable account count ceiling, below the query's 1000-row guard. |
| `MAX_PENDING_VERIFICATIONS` | Pending checks. Checkouts hold none. |
| `MAX_VERIFICATION_ATTEMPTS` | Per-account maximum, 1–20. |
| `MAX_OPEN_CALLS` | The capacity ledger's limit on calls at one moment: open calls and booked calls whose time overlaps count alike ([Opening a call holds capacity](#opening-a-call-holds-capacity)). |
| `MAX_PARTICIPANTS` | The capacity ledger's seat limit, when it is below the media servers' seats. |

Tester codes are deliberately outside this envelope: they are access codes
managed in MemQL OS, and refreshing the envelope never touches them.

The server requires all values in mock and sandbox modes. Values are not a
profit forecast or proof of hardware capacity. The global PostgreSQL gate spans
accounts, provider reservations and room admission across replicas. Room creation
rechecks the host check (no financial hold, not blocked, a funded account, the
provider mode), current policy and remaining budget, and asks the capacity ledger for
the open calls, seats and talk load (`MAX_OPEN_CALLS` and `MAX_PARTICIPANTS` are its
limits, never counted again here). It
rechecks the completed age check only for the kinds the
[table](#what-needs-the-age-check) lists: a call booked through a public page or
arranged by an agent, an agent's own start or opening, resource sharing and a
supervised family call.
The room's final durable insert holds its full configured credit; existing funded
rooms retain their reservations when new admission closes. Calls conservatively
consume their full configured quote against the business envelope. The global
account/room journal query ceiling and the 128-operation per-account journal
ceiling fail closed instead of silently undercounting.

Sandbox credentials stay server-side: `MEMQL_CALLS_STRIPE_SECRET_KEY`,
`MEMQL_CALLS_STRIPE_WEBHOOK_SECRET`, `MEMQL_CALLS_DIDIT_API_KEY`,
`MEMQL_CALLS_DIDIT_WEBHOOK_SECRET`, `MEMQL_CALLS_DIDIT_WORKFLOW_ID` and
`MEMQL_CALLS_DIDIT_WORKFLOW_VERSION`. Provider webhook signatures are verified
before resolving any account. Stripe event duplicates cannot duplicate credit;
Didit event duplicates cannot repeat a check. Pending/SCA-required automatic
top-ups retain their funding reservation and require attention rather than
starting another charge. A second automatic top-up is refused while one is
pending, even if the old visible balance still meets the trigger.

`commerce_db_test.go` exercises purchase-first gates, prepaid settlement replay,
replica-safe verification capacity, retries, underage refusal, proof reuse across
passkeys, unknown-create recovery, strict age evidence and interrupted credit
reconciliation against the real database. `age_check_scope_db_test.go`
exercises which actions need the age check: ordinary hosting, credit and
accounts without it; every kind of action that keeps it, refused before a room,
booking, grant or source ingress is written, including after a withdrawal and on
another replica; a passed check surviving `Kyc Expired`; and older checkout
holds left out of capacity. Provider contract tests fake the HTTP
server and test signatures and environment isolation. These do not replace an
end-to-end provider sandbox qualification. Production activation additionally
requires a real settled-cash reconciliation, qualified metering and moderation
capacity observations, confirmed provider retry/cost limits, recovery policy and
legal review. A budget gate cannot guarantee profit or eliminate chargebacks.

### Enable the local mock lifecycle on an existing cluster

The existing `memql-secrets` configuration path carries commerce settings; no
Deployment override or new ConfigMap is required. Register variables in
`scripts/secrets/manifest.yaml` and regenerate its embedded snapshot with
`make env-registry-sync`. Provider API keys and webhook secrets are classified
as secrets. All commerce settings are optional at boot, without automatic
funding defaults; enabling the lifecycle still requires a complete envelope.

From the engine checkout, preview the bounded local fixture, then apply it:

```bash
bash scripts/k3d/calls-mock.sh --cluster=memql --namespace=memql
bash scripts/k3d/calls-mock.sh --cluster=memql --namespace=memql --apply
make dev CLUSTER=memql NAMESPACE=memql
```

The helper requires the matching `k3d-memql` context and an already running
local cluster, pins subsequent requests to that context, and refuses to replace
a sandbox or live mode. Preview is read-only. Apply changes only the 15
`MEMQL_CALLS_COMMERCE_` keys in the existing Secret, with its resource-version
precondition and ArgoCD preservation annotations. It preserves every unrelated
key, refuses a concurrent change, and leaves site policy and pods untouched.
For code updates, the normal `make dev` rebuilds/imports all engine images and
rolls their pods so embedded DSL and the registry agree across the mesh. For a
configuration-only refresh, restart the bff replicas after applying; environment
changes do not reach already running pods.

The fixture sets **simulated**, not real, cents: cash 100000; protected cushion
10000; fixed commitments 10000; verification budget and provider credit 10000
each; maximum workflow attempt cost 100; cumulative call budget 50000; service
reserve 5000 basis points. It caps durable accounts at 200, pending checks at
10, attempts per account at 3, open calls at 5 and committed participant
capacity at 40. The participant ceiling leaves headroom below the
default local media server's 50 seats. These are test limits, not measured
hardware capacity or Didit prices. Existing account, room and provider receipts
remain part of admission; running the helper does not reset them.

The mock observation expires after 30 days (or `--valid-days=1` through `30`).
There is no automatic renewal: after expiry, new effects close until an operator
refreshes the fixture. A real financial observation must not use this artificial
validity window. The site's `simulatedFunding` and `callConfiguration` policies
must already be enabled. The helper does not enlarge or reduce existing site
limits; a configuration above the global or physical capacity is refused.

To apply simulated results locally, add a tester code for the site in the local
MemQL OS (Deployables, the deployable, Access codes, Add, Unlocks
`calls-testers`). The site needs calls turned on; a package is not required. No
restart is needed; until a code exists, the local simulation refuses every gated
result.

On an HTTPS calls site, local checkout and verification controls use the same
origin account endpoint. They need neither external hosted URLs nor provider
credentials. The interface exposes these controls only when the authenticated
server snapshot says `mode: "mock"`; sandbox uses the actual hosted test flow.
The regression `TestCallsMockLocalGuardAndAtomicPreservation` covers preview,
local-context/mode restrictions, finite expiry and concurrent Secret changes.

## Agent authority and UTCP

The same service methods implement human and agent quoting, hosting, scheduling,
joining scheduled calls, call controls, invitations, balance and history. Agents
discover named operations at `GET /_memql/calls/utcp.json` and call the single
`POST /_memql/calls/agent` endpoint. This follows the
[UTCP HTTP call-template contract](https://www.utcp.io/protocols/http): UTCP
describes the narrow HTTPS surface; it does not replace its transport or security.
Read `GET /_memql/calls/agent-policy.json` for the admission policy and application-message catalog. Both discovery documents use the CallKey origin.
`start` and `join` return a short-lived media pass. An agent runtime connects to
the existing LiveKit/WebRTC media service with it; UTCP controls the call but does
not transport its audio/video or supply an AI voice/video participant.

An adult-verified account creates a grant at `POST /_memql/calls/delegation`
after a user-verified passkey assertion within five minutes. `GET` lists its
grants. Creation returns a bearer credential once; only its keyed digest is
stored. Use it as `Authorization: Bearer <credential>` on the agent endpoint,
or bind the manual's `CALLKEY_AGENT_TOKEN` variable in the UTCP client. The
official Python SDK namespaces variables: registering this manual as `callkey`
requires `callkey_CALLKEY_AGENT_TOKEN` and names a tool
`callkey.callkey_balance`. It never becomes a human
session cookie. Changing passkeys, identity evidence, payment methods or grants
requires human account authentication; an agent cannot approve its own authority.

Each grant fixes its terms version, adults-only or supervised-child participation
declaration, optional transcript declaration (`transcriptNotice`, required for a
[transcribed call](#transcribed-calls)), scopes, participant/duration ceilings,
per-call ceiling, UTC calendar month ceiling, lifetime ceiling and expiry (at most
90 days). Prices and limits
use integer USD cents. Unknown outcomes retain the full reserved maximum, even
across a month boundary. Retry effectful operations with the same
`idempotencyKey`; changing the request under that key is refused. Settled usage
releases only the unused reservation proven by the existing immutable meter.
There are bounded journals of 100 grants per account and 1000 operations per
grant; reaching a guard refuses further work rather than dropping receipts.

**Agent bootstrap, guest QR codes and capacity refusals in the manual (version 2.16.0).**
Two changes were each written as 2.15.0, on main and on the capacity branch, and neither was
released, so they reach agents together as 2.16.0, on top of 2.14.0:

- `callkey_bootstrap` and `callkey_bootstrap_status`. An agent with no credential proposes its
  first grant: `callkey_bootstrap` takes no `Authorization`, a self-declared `name`, an
  `idempotencyKey`, the proposal and an optional portrait, and answers the pending proposal
  (reviewable for 30 minutes at its `approvalPath`), a pending credential and `pollAfterMs`.
  That credential answers only `callkey_bootstrap_status` until the verified adult owner
  approves the exact proposal with a passkey, through the same proposal review as any other;
  approval saves the grant under that same credential, and a rejection or an expiry grants
  nothing. A deployable keeps at most 100 such proposals, and the edge counts a bootstrap
  request against the unlock budget rather than the agent budget. Bootstrapping reserves no
  money and opens nothing: the grant it creates quotes, starts, books and joins through the
  same paths as any other grant, so every capacity and allowance decision above applies to it.
- `guestLink` and `guestQrPng`. `callkey_invitation_link` returns the owned call's guest link
  and a 512-pixel PNG QR code of that link alone (base64), drawn by the engine and never sent
  to a third-party encoder; `callkey_schedule` and `callkey_reschedule` add the same two
  fields when the booking has a guest invitation. The QR code is the guest link: a person who
  scans it joins exactly as one who follows the link does, takes a seat under the call's own
  limit, and never gains host authority.
- The capacity refusal fields: `refusal` on `callkey_start`, `callkey_schedule`,
  `callkey_reschedule` and `callkey_join`, and `resource` and `alternatives` on a waiting
  join's `queue` answer ([Booking holds capacity](#booking-holds-capacity)).

The 2.16.0 manual has 91 tools. Regression tests (`component/calls`):
`TestBootstrapManualSeparatesCreationFromPendingCredential`,
`TestManualDescribesCapacityRefusalsOnTheToolsThatCanBeRefused`.

**Signals and catalog categories in the manual (version 2.12.0).** The
application-message protocol gains `kind:"signal"` and `kind:"clear"`
([signals](#signals-and-who-may-lower-them)), and a skill definition gains
`category` and `signals`; both fields are optional, and a definition without
them reads as before. 2.12.0 is these additions on top of 2.11.0's transcripts.

**Call transcripts in the manual (version 2.11.0).** `quote` alone accepts `transcription` beside `insights` (`start` and `schedule` take
the setting from the quote they name), refused
`transcription_requires_insights`, `transcription_unavailable` (site processing off) or
`family_features_unavailable` as for a person. A grant's `transcriptNotice` (at most 64
characters) is the notice version its approving person agreed to; a delegated `start`,
`schedule` or `join` into a [transcribed call](#transcribed-calls) is refused
`transcription_consent_required` without it, spending nothing. The `host` tool names the
`stop_transcription` control (`control` scope; it cannot be undone in the call), and
`callkey_transcript` reads a page (`id` = the session's `transcript.historyId`, optional
`cursor`) under the `transcripts` scope. `processing_consent` has no `transcription`
choice: a transcribed call's speech is covered by the agreement given at join. Transcription
runs only on Callkey's own worker and never through a vendor speech or model service, as a
fallback or otherwise (design decision 6). Regression test (`component/calls`):
`TestManualDescribesTranscripts`.

`read` can inspect account balance/history and quote calls. `transcripts`, approved on
its own, reads the transcript of a call one of the grant's seats was admitted to, after the
transcript closes (the `transcript` action; see
[After the call](#after-the-call-reading-email-and-removal)). `host` starts a call
or joins a booking assigned to that grant. `schedule` creates, reschedules and
cancels its own bookings. `control` manages its current host seat and edits the
history of calls created by that grant. History archiving keeps the human
`archive_preview` then `archive` with `confirmationToken` and `acknowledged`
contract; `restore` reverses it during the existing retention window. Guest links
are available; reusable host bearer links are never returned to agents. Identity
ceremonies remain human-only. The separate `invite` scope can send a bounded,
deduplicated invitation to an owned live call or scheduled booking. It requires
an explicit `invitationRecipients` allowlist or separately approved
`allowAnyRecipient: true`. An older invite grant without either remains readable
and revocable but has no delivery authority. Receipt identity normalizes mailbox
case and whitespace; it does not infer aliases. Local delivery is captured.

`maxCalls: 1` limits a grant to one new usage operation. An optional
`scheduleStart` pins that booking's start (at the scheduler's one-second
precision), forbids immediate hosting and moving it to another time, and requires
the approved maximum duration to end before grant expiry. Without it, scheduling
remains a standing permission within the other caps. Proposal review displays
these actual limits. Participant labels and role names express expected attendees;
they do not authenticate the person who receives or follows a guest link.

Automatic top-ups are a separately approved `topup` mandate against an explicitly
saved payment method. The owner fixes its trigger, charge amount, per-charge,
monthly and lifetime ceilings. An agent cannot select another card or amount,
and buying credit never replenishes its usage allowance. A checkout must save a
method before a grant can enable top-ups. Pending charges prevent another charge;
replacing that saved method requires a new human-approved grant before charging it.
SCA, decline or an uncertain result pauses funding for reconciliation/attention.
While payments are simulated (`mock` mode) automatic top-ups are refused with
`automatic_topup_unavailable` before any mandate is reserved, and a delegated
start does not top up: it proceeds on existing credit and meets the ordinary
funding refusal when that is short.

Reservations and native effects recheck durable authority across replicas. Revoking
a grant prevents new funded effects and attempts to end its active call and cancel
its bookings. A guest link cannot open a revoked grant's scheduled room. Media
cleanup is best effort if the media provider is unavailable, so revocation is not
a promise of instantaneous media disconnection. Scheduled bookings hold grant
allowance. A booking made through a delegated schedule holds installation capacity and,
when configured, its maximum cost, as any booking does
([Booking holds capacity](#booking-holds-capacity)); opening rechecks the allowance and the
wallet, and a booked call is never refused for capacity.

### Static agent portraits

An agent may upload a bounded PNG or JPEG under `portraits_write`, or use an
owner-supplied asset authorized by recent Passkey verification. Native decoding,
pixel/byte limits and re-encoding produce an immutable portrait reference and
digest for exact host review. Arbitrary remote image URLs are not accepted. A
static portrait does not satisfy a live-camera readiness requirement or establish
the subject's identity, age or safety. Reads require current owner, admission or
eligible pending-review authority.

Cleanup starts only after an asset has been continuously unreferenced for 24 hours.
Live approved grants, pending proposals and occupying agent seats preserve their
portraits. Successful reuse resets that grace period. Incomplete reference
inventories preserve assets. Retirement records a durable barrier before storage
work; readers and approvals cannot revive an asset while a provider result is
uncertain. Retries reuse the same storage retirement identity. Re-upload after
retirement receives a fresh asset ID, so an old reference cannot adopt new bytes.

Confirmed retirement makes metadata eligible for physical deletion after another
24 hours. Native retention deletes bounded oldest-first batches under account and
row-admission checks, retaining the final retirement marker until earlier versions
are removed. Storage retirement preserves a zero-byte write fence to reject late
writes. Provider backups, snapshots or soft-deleted historical versions have their
own retention policy; this cleanup does not claim to remove them.

### Skills, workflow controls and resource publication

UTCP exposes the same definition and runtime operations as the human dashboard.
The only added human operation surface is `POST /_memql/calls/workflows`, with
exactly one typed workflow, resource or invitation request. Agent operations stay
on `/agent`; there is no endpoint per skill. Both bounded operation bodies have a
128 KiB cap, reject unknown fields, and recheck authority in the service. Human
delegation approval has a 64 KiB cap for bounded recipient/version/resource lists.
Cookies never authenticate the machine route, and its bearer is stripped from
other routes. Neither the JSON schema nor a UTCP declaration grants authority.

`skills_read`, `skills_write` and `skills_control` separate discovery/reading,
authoring and running. Runs require the actual call's Insights entitlement and
the approved immutable skill version. A run, or pinning the skill to a booking,
also needs the host's passed [age check](#what-needs-the-age-check) when the
skill's effective `requiresAdultVerification` is set (the field, a supervisor
step, a source slot or a step's `resourceIds`); any other skill runs for a host
with only the 18+ declaration. Authoring, saving, publishing and simulating
never need it. A published version never changes: a
built-in improves through a new version beside it, and every earlier version
stays startable for the bookings and approvals that pin it. The graph vocabulary includes readiness,
instruction, turn, discussion, presentation, acknowledgment, condition, handoff,
repeat, parallel, effect and finish. Repeat permits one to eight rounds; parallel
permits two to four disjoint branches with an all-branches join. Unbounded cycles,
nested or overlapping parallel regions and arbitrary effects are rejected. The
only effect node is the explicit `end_turn_mute` action described below.
The connected-node editor and UTCP use the same definition. Preview has no real
side effects.

**The built-in catalog** holds 48 skills on ten shelves: Meetings, Workshops and
decisions, Presentations and events, Interviews and hiring, Learning and coaching,
Reviews and demos, Support and service, Care and check-ins, Security and
monitoring, and Focus and community. A definition's optional `category` is its
shelf: one line of at most 48 characters, the same field for a person's library
and an agent's catalog read. The set is open, so a person or an agent may file a
skill of their own under a label of their own. A category grants nothing and
selects no behavior; nothing in the runtime reads it. Between them the current
versions use every step type and gate a person can author, except the step that
mutes a speaker and continues: that step has no way forward while its speaker
has no microphone published, so the built-ins carry the same act as the option a
facilitator arms on a timed turn.

A definition's optional `signals` names what the people in its call may signal
without speaking, from the closed vocabulary in
[signals](#signals-and-who-may-lower-them). Absent means the raised hand alone,
which is what every version published before signals existed offers; an empty
list offers nothing, the hand included, so the field is kept apart from an absent
one wherever a definition is stored or sent. Every current built-in declares its
own: a meeting offers a hand and a vote, an interview offers no hand, a watch
offers a way to mark the moment, and One-on-one offers nothing.
`TestWorkflowCatalogCurrentVersionsDeclareTheirSignals` holds that between them
the built-ins offer the whole vocabulary, and
`TestWorkflowSignalsKeepAbsentAndEmptyApartThroughJSON` holds the difference
between no list and an empty one.

The camera skills (Camera check, Camera patrol, Watch shift, Alarm check and
Wildlife camera watch) work inside the resource rules below and change none of
them: one source is live in a call at a time, on a lease of at most fifteen
minutes. A skill with several camera slots therefore waits at each camera step
until its owner switches the live source to that camera and resumes, and a long
watch is a repeat of bounded windows, each starting from a live source. An
approved agent in the call receives the room's media as any agent seat does and
looks at it with its own model; the service samples no frames, stores no picture
and sends no report.

`TestWorkflowCatalogEveryDefinitionValidatesByName` names the record and rule of
a bad built-in, `TestWorkflowCatalogCurrentVersionsUseTheWholeVocabulary` holds
the vocabulary claim, and `TestWorkflowCatalogDatabaseFacilitatorAndParticipant`
walks every current version through the persisted runtime until each of its
steps has been reached, taking every decision each way and every approved
alternative once after its waiting period. Published versions, run visits, server clock anchors, revision and
control epoch survive refresh/replica changes. Participant snapshots filter
private content before transport. Human pause/change/cancel creates a hold that
an agent cannot bypass by rereading the latest revision.

Simulation follows the bounded longest valid path rather than summing alternative
branches. Parallel branches retain separate visits, clocks, acknowledgments and
commands. Previous follows ancestor visits; revisiting a repeat stays within its
round. Readiness can declare help, a one-to-3,600-second waiting deadline and a
reviewed alternative edge. The deadline never advances guidance automatically:
an authorized fallback rechecks acknowledgments and authority. Visit history
distinguishes completion, skipping, revisiting and stopping. Extend cannot exceed
remaining funded time; an unsuccessful authorized Change pauses the existing run.
A human Change also places it under a human hold.

Language, materials and typed input/output declarations describe the expected
work without collecting answers, storing call content or fetching material URLs.
Logical resource requirements bind owner-approved revisions to exact active
leases and media identities. Loss or replacement blocks guidance; explicit Resume
rechecks and adopts a separately restarted source. Scheduled bindings recheck at
start. Cohosts can use existing approved references without discovering or
expanding the owner's private resource library.

Presenter ownership and audience microphone/camera/share permissions are native
authority, separate from shared spotlight. Narrowing fences joins, removes old
provider publication authority and verifies absence before reporting applied;
uncertain cleanup stays pending. Temporary speakers receive microphone permission
for at most five minutes. Affected clients reconnect with devices off, and wider
permission never activates a device. Human and delegated-agent controls share the
same current-admission and revision checks; they do not grant resource ownership
or account spending authority.

Optional BYO observations require the subject's explicit consent to the exact
purpose, observer and recipients for one to five minutes on the current admission.
Agents also need the separate `observations` scope. Subject or requester can
withdraw permission. Bounded reports are attributed, ephemeral and visibly
untrusted; only consent metadata persists, and replay never resends report text.
This permission grants no screenshots or additional media access, excludes family
calls, and supplies neither age proof nor sole grounds for a sanction. Managed
resource seats are excluded as described under resource publication below.

Overtime stays advisory. Separate End turn and Mute controls remain available.
The host-only `end_turn_mute` action combines them in one durable operation;
agents need both `skills_control` and `control`, the approved skill version and
room authority. It checks the legal next step, acknowledgments, readiness and
Insights before pinning the current speaker's exact admission and microphone
publications. It advances only after those microphones are confirmed muted and
current authority and readiness still hold. It never unmutes the next speaker.

Retry an unknown response with the identical `runId`, `expectedRevision`,
`expectedEpoch`, `nodeId` (if supplied) and `idempotencyKey`. The `effect` receipt
in the result and run identifies the operation and reports `pending`, `uncertain`,
`completed` or `cancelled`. Retries and reconciliation only check the original
microphones; they never repeat a mute. Unconfirmed intents expire after one minute.
Human overrides, revocation, a changed connection or changed microphones prevent
advancement. Cancellation is not rollback: a mute already dispatched may have
happened. Cancel keeps the call open; pause does not stop usage charges or hard
deadlines.
Required interview video checks the assigned interviewee's actual track, not the
host's camera. A camera track is not identity or age evidence. Supervision
requirements need an occupied, non-agent human host who has passed the age
check; this does not substitute for parental authority or child-use launch
review.

Moderated questions use the same workflow transport with a separate `question`
request (`questions`, `question_submit`, `question_withdraw`, `question_select`,
`question_dismiss`, `question_resolve`), naming the current `roomId`, media
`identity` and current `runId`. `question_submit` requires explicit
`publication: "host_then_room_v1"`: the host can read the question and select it
for the room. Pending text is private to the original author admission and an
eligible host; only the current selection is public to the room.
`question_withdraw` is author-only, from the admission that submitted it. Host
`question_select`, `question_dismiss` and `question_resolve` never change
microphones or advance a turn. One question is selected at a time: it must be
resolved, dismissed or withdrawn before another is selected, and closing it never
selects the next. Selection rechecks the author's own session, seat and agent
authority, so a question whose author left or lost authority cannot be selected
(`questions_author_unavailable`). Questions require an active Insights Skills run
and exclude family calls; reading, withdrawing and closing existing questions
remain available after entitlement loss or when the run ends.

The `questions` read returns at most 20 pending items, an opaque `nextCursor` and
`queueRevision`, the current selection, and native per-item action permissions.
Continue with both returned values; restart the first page on `questions_changed`.
There is no push or event: a client sees a change on its next read. Old-run
pending questions remain available for authorized cleanup. Limits are 500 Unicode
characters, two open questions per admission, ten submissions per owning Callkey
and 100 per room across runs. Changes are rate limited: one submission per owning
Callkey every 10 seconds, one change per Callkey every 400 ms and 60 changes a
minute per room; `questions_rate_limited` changed nothing. Mutations bind the
exact question revision and an idempotency key; host controls also bind the
control epoch. Retry the identical request after an unknown reply. The receipt
describes the original transition; the accompanying queue is current.

Every read and change runs under the room's write gate with fresh reads, so a
question submitted, selected or retried on one bff replica is seen exactly on the
others, and two replicas cannot select two questions at once. Each transition is
stamped no earlier than the one it follows, so a replica whose clock lags still
writes a valid journal. Reads take the room gate as the workflow snapshot does.

Agents need explicit `questions` authority, independently of `message`.
Host queue access also requires `skills_read` and approved originating versions;
moderation additionally requires `skills_control`, `control`, current and original
approved versions, and no human hold. A fresh guest-agent admission still requires
human host review. Question text is private stored content, not model input or
call history. `v1:calls:workflowQuestion` is client-unreadable: no raw read reaches
it, the site's owner and a cluster owner included, and its writes publish no graph
event; only the calls integration and the retention sweep read it. Terminal current
text is cleared; historical versions remain until successful physical cleanup.
The fixed technical expiry is no later than the room deadline plus one hour, and
never more than 25 hours after submission. The hourly retention sweep deletes every
version of an expired question under the room's gate, up to 100 expired questions a
pass; a malformed or unadmitted question is preserved and reported, never partly
deleted. Cleanup may run later or retry on failure; this technical bound is not a
legal retention policy.

Questions regression coverage is `integrations/calls/questions_db_test.go`
(including `TestQuestionsPrivateSelectionTerminalAndExactReplay`,
`TestQuestionsTwoReplicasSelectAtMostOne`,
`TestQuestionsCrossReplicaRetrySelectionAndLaggingClock`,
`TestQuestionsTextReachesNoRawReadAndNoGraphEvent`,
`TestQuestionsSelectionRechecksAuthorSession`,
`TestQuestionsEntitlementLossAllowsOnlyCleanup` and
`TestQuestionsEndedRunAndLostEntitlementStillAllowClosing`),
`component/retention/calls_questions_db_test.go`, `component/calls/questions_test.go`
and `TestCallsConceptsAreServerWrittenAndUnreadable`. A selection announces nothing: no
Activity entry or notification tells participants who are not reading the queue.

Managed resource grants separately require `resources_read`,
`resources_publish`/`resources_control`, exact resource IDs and room authority.
The owner runs the encoder; Callkey receives a WHIP push. **Callkey does not
accept SSH destinations, device passwords, commands, pull URLs or arbitrary
network tunnels.** A rendered terminal is video, not a remote terminal. Screen,
camera and local command selection stay on the owner's device. Neither viewers
nor session instructions can execute device commands through this surface.

Managed resource seats are not consented-observation subjects or recipients.
A resource published by a delegated agent can inherit that agent's approval
metadata, but its ingress seat has no ordinary participant session that can
consent or read observations. Native observation authority excludes exact
managed room/seat/identity leases in one bounded account-journal read; the
publisher's real reviewed-agent seat and legitimate people remain eligible.
This classification is independent of lease expiry and cleanup status and does
not grant or revoke media access. Requests naming the source are refused, and an
older permission containing that source expires without another delivery.
`TestObservationManagedDelegatedResourceIsNotAParty` covers the delegated
creation path, human/agent choices, subject/recipient refusal, ordinary consent
and delivery, and existing-journal refusal.

`start` returns a private revocable ingress key; it never returns operator media
credentials or an ingress-worker JWT. `stop` deletes the ingress definition and
stream-key mapping. Human stop (including a co-host's Stop sharing) creates a
durable hold; only an explicit human restart releases it. Unknown cleanup retains
capacity and refuses replacement. Live media observation, not registration or
lease allocation, establishes `publishing`. One source per room and two active
sources per local installation are allowed; expiry is at most fifteen minutes
and no later than the room allowance. Reconciliation repairs expired/revoked
leases across replicas. Provider outages can delay cleanup.

The current ingress enforces one bounded VP8 video output and mono Opus audio;
both tracks must be authorized because this gateway cannot enforce one-track
isolation. Partial-track permission requests fail closed. Output limits are
1280×720, 15 fps, 1 Mbps video and 64 kbps audio. Resource sharing has an explicit
quote/reservation. Local guidance/resource quotes use
`preview-2026-11-20-guidance-v2`; older calls retain their original rate. These
illustrative local prices are not evidence of production profitability.

Remote ingress URLs require HTTPS. Plain HTTP is accepted only for literal
loopback/localhost development endpoints. The optional local ingress helper
uses port 18080 and is not a public SSH/HTTP proxy. Owner-side clients validate
TLS, refuse credential-forwarding redirects and restrict WHIP cleanup locations
to the expected origin/path. Ordinary native participant/agent JWTs retain the
existing revocation limits; managed ingress-key revocation does not upgrade
those older tokens. Production admission, abuse and media hardening remain
separate from local acceptance.

Regression coverage includes `TestWorkflowTransportRequiresOneTypedOperationAndHumanSession`,
`TestAgentCredentialIsKeptToExactAgentRoute`, `TestDelegationTaskScopeDatabasePinsScheduleAndRecipientBeforeEffects`,
`TestDelegationTaskScopeDatabaseNarrowedHostAuthorityStopsRetainedSession`, and
the resource database/actual-media revocation tests. The reference owner-side
runner joins approved bookings and publishes voice through the native media SDK;
an external agent still supplies conversational reasoning. No server-side model
or remote device command runner is installed by these features.


### Consented processing contracts

Processing is disabled unless the site operator enables `processingEnabled` and
an authorized worker is available. Current sessions expose capabilities, the
seat's consent revision and the speakers. `processing_consent` on the host route,
or `callkey_processing_consent` with separately approved agent `processing`
scope, acts only on that current admission's own two choices: camera and screen
safety checks, and text tone. A host cannot consent for peers; family calls are
excluded.

**Speech is not a consent.** A call's speech is transcribed exactly when the call
is transcribed, under the agreement each seat gave at its join (see
[Transcribed calls](#transcribed-calls)); a call that is not transcribed has no
speech processing at all. A consent body naming `transcription` is refused
`400 invalid`. Text tone reads the transcript, so it can be chosen only in a
transcribed Insights call whose transcript is open (`processing_not_available`
otherwise). In the session, `capabilities.transcription` says the call's speech
is transcribed now (false after a host stop). `speakers` is what the processing
lease processes now, as its last renewal recorded it: one speaker per seat, with
its media identity, consent revision (`"0"` for a seat that never saved a choice),
`transcription` and `insights`, from the live lease's tracks, and from every speech
track that departed the lease less than 30 seconds ago, so a speaker who just left
keeps their last captions. A seat is listed once a lease holds its track, at most
one renewal (10 seconds) after it is admitted, and a status lists at most 100
speakers (the Callkey app's bound), departed ones giving way first. A speaker whose
authority is withdrawn stays listed until the next renewal, and one whose seat left the call
stays listed for the rest of the 30-second departed grace even when its authority is withdrawn
then or afterwards (the host removed its last seat, which counts as a departure, or it used
Remove my words after leaving); nothing of theirs is broadcast meanwhile, because the publish
recheck refuses it. A session poll
works out only its own seat's authority, and only to say that no worker holds a
lease (`reason: "processing_worker_unavailable"`), so a poll costs the same in a
room of three or of a hundred; what is processed is still decided by the lease and
the publish recheck, which read every authority fresh. A seat's speech is
transcribed while it is admitted with an agreement
recorded at its latest join, its Callkey is a recorded reader that has neither
removed its words nor been removed by the host, its sign-in stands, and, for an
agent, its grant stands and carries the transcript declaration (no `processing`
scope is needed for speech).

The cluster-owner-only `callsProcessingRooms`, `callsProcessingLease` and
`callsProcessingPublish` builtins refuse persisted runs. A lease binds exact
identities, publication SIDs, sources and generations. Its sampler token can
receive the whole room, so exact subscription filtering remains the trusted
worker's duty. A room is discovered when one admission in it has something to
process, by the same rules the lease uses. Discovery answers `{limit: 100, rooms,
cursor}`: rooms inside their capacity reservation (a hold that is not an overrun)
first, then the others, by room id; `cursor` is present while more remain and goes back
as `cursor` on the next call.

**Transcription by talk load** (`integrations/calls/processing_capacity.go`). A lease
call from a speech manager carries four arguments, all or none: `managerId`,
`capacityTalkers` (whole talkers it can transcribe at once), `backlogSeconds` and
`oldestLagMs`. A **new** lease with speech is granted while the load the manager already
leases (in other rooms) plus the room's (100 hundredths plus one per seat of a
transcribed call; 0 for a private call, a stopped transcript and a lease with no
microphone) stays within `capacityTalkers`, and the manager's oldest waiting speech is
under 3 minutes old; else `processing_manager_capacity` or `processing_manager_behind`.
A renewal of a lease the manager holds is never refused for either. The decision runs
under the room's gate and the manager's (`calls.manager.<id>`), against load recorded in
`calls_processing_room_leases`, so any replica decides the same. A live lease also
belongs to its manager: another `managerId` is refused `processing_lease_busy` even when
it names the lease. A lease taken with a worker credential is owned by
`worker:<credentialId>:<managerId>` (`TestWorkerLeaseOwnerCarriesTheCredentialAndManager`).

Dropped speech is reported as a `publish` event of kind `incomplete`, `reason`
`catch_up_dropped`, with `start_sample` and `end_sample` on the track's 16 kHz clock
(accepted on `incomplete` with that reason only). It becomes a `paused` transcript gap
as long as the range (anchored at the time it was received), counts against the
manager and records a `transcription_behind` event; for 2 minutes after it a new
transcribed start waits (or is offered the same call without transcription), because
`capacityNow` answers talk-load capacity equal to what is already committed.
Bookings are judged by `capacityOn` and are unaffected. A `transcript` event may carry
`live: false`: it is saved and never pushed as a caption. Tests
(`processing_capacity_db_test.go`): `TestLeaseRefusedPastTheManagersTalkLoad`,
`TestLeaseRefusedWhileTheManagerLagsPastTheBound`,
`TestAdmissionLeaseOnAnotherManagersRoomIsBusy`, `TestAnotherReplicaSeesTheManagersLoad`,
`TestRoomsInsideTheirReservationLeaseFirst`, `TestProcessingRoomsPagesPastOneHundred`,
`TestDroppedRangeBecomesATranscriptGap`, `TestLiveFalseTranscriptIsSavedAndNeverCaptioned`,
`TestBehindWorkerClosesNewTranscribedStarts`, `TestAPrivateCallCarriesNoTalkLoad`.
Not verified: the live candidate walk past 100 open rooms (the paging is tested over
values), and the dropped span's wall-clock placement is the receipt time, not the
track's own.

**The worker's own credential.** A production worker presents a `mql_cwk_` credential
(`Authorization: CallsWorker <token>`), not the operator's. It reaches these three calls on every
deployable whose processing switch is on, in any account, and nothing else; the deployable's
switch is the consent. A client account's deployable is therefore served, while a cluster
owner's own sign-in is still read through the client boundary. Only a person's own session whose
stored role is owner, holding `execute app:deployables/calls`, mints, lists or revokes one;
account switching leaves that stored-role check unchanged. Processing off, or no such deployable,
answers `processing_not_available` (room discovery included, where the owner's path returns an
empty list); a revoked or expired credential answers `processing_worker_credential_revoked` at
its next call. Reference: [calls worker credential](auth/calls-worker-credential.md).

#### Continuous capture: the lease

These rules come from the transcripts design (section 3, "Continuous capture")
and are what the media worker (`tools/media-worker` in the Callkey repository)
relies on.

- **What a lease holds.** Every microphone of an admission with speech
  authority, **muted or not**: keeping a muted microphone leased is what lets a
  speaker who mutes mid-sentence finish, and be heard from the first frame after
  unmuting. A camera or screen of an admission that chose safety checks, while
  it is unmuted.
- **Per-track epochs.** Each track carries its own `epoch`. The lease's
  `revision` is the room's counter and is at least every track's epoch (the
  worker refuses a lease otherwise). An unchanged track keeps its epoch across
  renewals; a new or changed track (another consent revision, a renamed seat, a
  text-tone change) takes the counter's next value; a track that leaves the
  lease and returns always takes a new epoch, never its old one.
- **The rotation rule.** A join, a leave, a mute, the visual limit and a
  text-tone change update the lease in place: the same `lease_id` and sampler
  `media_identity`, unchanged tracks untouched. The lease rotates (a new id and
  sampler, the old sampler disconnected, every track a new epoch) only when it
  expired, the worker asks for a reset, an older server's receipts remain, or an
  admission still in the room lost speech or safety authority one of its tracks
  had: a withdrawn safety choice, a host stop, removed words, a revoked sign-in or
  grant. A departure needs no forced disconnect because the departed publisher's
  media is gone; a withdrawal still disconnects, because that is the guarantee a
  worker loses media it lost authority for. A safety withdrawal on the consent
  route ends the lease at once when that admission holds a leased camera or
  screen; with none leased (muted, unpublished, or dropped for the visual limit)
  the choice is saved and the lease left alone. A text-tone change waits for the
  next renewal, and meanwhile the publish recheck refuses a text-tone result it
  no longer covers.
- **Departed speech.** A speech track a renewal drops because its seat left or
  its publication ended stays publishable, for transcripts only, until
  `ProcessingSpeechGrace` (30 seconds) after that renewal, even if the lease has
  expired since; so does the prior generation of a microphone that changed in
  place under a new epoch (the person saved a processing choice, or the seat was
  renamed). An in-place change never cuts words in flight, while a rotation does:
  the old sampler is disconnected, so words still in flight at that moment are lost. A track
  still in the current lease whose seat has just left or whose publication
  vanished is accepted too, while the lease lives (a lease lives 30 seconds, no
  longer than the grace). The end of a call is a departure for every
  speech track: a transcript for a track of the final lease is accepted for 30
  seconds after the room ends, under the same lease id and owner, lease expiry not
  required. **The 30 seconds count from when the end was written**, not from the
  room's `endedAt`: a firm wrap-up deadline or a spent allowance is recorded as
  `endedAt`, and the reconcile pass reaches it only at its next run, up to 30
  seconds later (more after a failed media deletion), just after deleting the media
  room. The end of a transcribed call with a lease records that moment on the
  processing journal (`EndWrittenAt`), and the grace counts from the later of the
  two. Recording the moment was chosen over deriving it from the final lease's last
  renewal, which needs no write but can come 10 seconds before the deletion and, for
  a spent allowance, before its deadline, since renewals are refused from it on. The
  record is best effort: when the journal cannot be read or written the end is still
  written, and the grace counts from `endedAt`. Known limitation: once an allowance
  runs out, renewals and publishes are refused until the pass writes the end, so a
  transcript the worker drains in those seconds is refused; what it drains after the
  end is written is kept. Cameras, screens and text tone have no grace, and a
  withdrawal refuses departed speech too. When every speaker of a lease departs, the worker's renewal
  is refused `processing_no_consent` while the lease keeps its id and sampler for
  the drain (the sampler stays exempt from reconciliation until the lease expires,
  at most the grace), so a speaker who joins while the lease lives is leased
  under it.
- **The visual limit drops visual tracks only.** The qualified ceiling is ten
  visual publications (camera, shared-screen or agent video), independent of the
  total track budget. Past it every visual track is dropped, never a partial set,
  the session's processing `reason` says `processing_visual_capacity`, and speech
  carries on. The worker's own track budget (`maxTracks`) still refuses the whole
  lease, `processing_capacity`.
- **Publish checks.** A result names the lease id and owner and a `revision` in
  `[1, room counter]`; its `epoch` must be its own track's epoch and at most that
  revision, so a revision older than the counter is accepted for an unchanged
  track. Receipts and the stale check are keyed by the track's own epoch, because
  the worker restarts sample positions at 0 for each new track epoch.
- **Coverage.** The processing journal's `CoveredUntil` advances to the lease's
  expiry on every grant and on every no-track answer (on a no-track answer it is
  rewritten only once it is within 15 seconds of running out, since a worker
  retries an empty room every second); a capacity refusal, which ends the lease,
  brings it back to the moment of the refusal (never forward), so the time a room
  is over capacity counts in full. A grant or no-track answer more than 20 seconds
  past it first notes the transcript's pause (see
  [Transcribed calls](#transcribed-calls), "Missing time is stated").
- **Across nodes.** All of this lives in the processing journal and the
  transcript state rows, read fresh under the room gate by whichever replica
  answers; nothing is kept in memory, so a renewal on one replica and a join and
  a publish on another agree.

Regression tests (`integrations/calls/processing_capture_db_test.go`):
`TestTranscribedLeaseKeepsMutedMicrophones`,
`TestMuteJoinAndLeaveChangeOnlyThatTrack`,
`TestDepartedSpeechIsAcceptedWithinGrace`,
`TestEveryoneLeavingDrainsUnderTheSameLease`,
`TestDrainingSamplerLosesItsExemptionWhenTheLeaseExpires`,
`TestOwnChoiceChangeKeepsSpeechInFlight`, `TestWithdrawalStillRotates`,
`TestLeaseRotatesOnWithdrawalWithOtherTracksRemaining`,
`TestSafetyWithdrawalRotatesOnlyWithALeasedCamera`,
`TestVisualLimitDropsOnlyVisualTracks`, `TestPublishChecksTheTracksOwnEpoch`,
`TestLeaseAndPublishAcrossReplicas`, `TestReturningTrackTakesANewEpoch`,
`TestLeftSpeakerStillLeasedIsAccepted`, `TestSpeechJustBeforeTheEndIsKept`,
`TestSpeechGraceCountsFromWhenTheEndWasWritten`, `TestProcessingRefusesDepartedTextTone`,
`TestInsightsConsentNeedsTranscription`,
`TestProcessingStatusListsTranscribedSpeakers` and
`TestProcessingStatusListsTheLeasesSpeakers`; the rotation predicate alone in
`processing_test.go` (`TestProcessingWithdrawnOnlyForAnAdmissionStillInTheRoom`).
Not verified here: the worker against this engine and a live media server (local
acceptance, design decision 5).

Results are server-attributed. Compact receipts retain publication
position/digests and a saved segment's sequence, not transcript or observation
bodies; a transcribed call's words are saved only as its transcript segments (see
[Transcribed calls](#transcribed-calls)), and every other result is ephemeral. Captions and text-wording
observations may reach current participants; visual scores are neither broadcast
nor automatically enforced. Consent withdrawal stops new processing but cannot
recall downloaded text. Neither contract availability nor a model score proves
continuous safety coverage, a person's age or an authorized hash-feed match.

### Private participant reports

`callsPolicySet` enables metadata reports only with `reportsEnabled: 1` and an
explicit `reportMetadataDays` from 1 to 365. This is configuration, not a legal
retention policy. Human account and admitted-session replies expose `reports`
capabilities. The account route accepts `report_submit`, `report_status`,
`report_list` and `report_appeal` with their closed nested `report` payloads.
The corresponding UTCP tools require separate human-approved `report` scope.
Only a current admitted participant can submit about their own open room and an
optional current peer. Reports contain bounded plain text and call identifiers;
there is no attachment, recording or image intake.

Stable operation IDs coalesce retries. Submissions share rolling daily budgets
of five per Callkey, 100 per room and 1,000 per site. Receipt reads expose only
the submitting human or exact agent grant's cases, with opaque cursor pagination.
They continue until the receipt's immutable expiry even when new submission is
disabled. An ordinary guest can claim the same Callkey with a Passkey and retain
receipt access; otherwise access ends with that session. A supervised child cannot
claim an account, and their guardian does not inherit private report access.

Only a cluster owner outside persisted runs can use `callsReportList`,
`callsReportRead` and `callsReportReview`. Reading allegations or recording a review
first writes private access audit. Review requires the exact revision and a stable
operation ID. One further review request is allowed after the initial outcome;
neither review nor appeal extends expiry. Outcomes `no_action` and
`action_recommended` record recommendations, never automatic sanctions or external
reports. Access stops at expiry; scheduled maintenance atomically purges all case
and audit versions, preserving the complete record if validation or authorization
fails. Evidence preservation, legal holds and external reporting are separate,
unimplemented paths.

### Local supervised family prototype

The optional [supervised family simulation](calls-family-local.md) binds child-specific mock consent to a verified guardian account and the child browser, requires actual guardian media presence, and terminally closes the call on guardian loss or consent revocation. It is disabled by default and available only with an explicit mock-family flag plus a fresh mock-commerce envelope. No real parental-consent provider is connected; this is not enabled for real children or production. Family renewals never recreate a media-room name, and queued provider cleanup preserves its first settlement cutoff.

### Local signalling admission boundary (2026-11-26)

The local media target routes exactly `/rtc`, `/rtc/validate`, `/rtc/v1` and `/rtc/v1/validate` through the BFF native media admission boundary. LiveKit HTTP is private to its Compose network. Caddy owns port 7880: fixed RoomService/Ingress control RPCs keep their signed server authentication, and RTC additionally requires an internal derived guard credential. The credential stays in the 0600 rendered configuration and native transport; it is never a client credential. RTP still goes directly to LiveKit. Run `make frontdoor-paths` and deploy the matching BFF/front-door routes before applying `make media-up`. Existing ingress configuration is retained.

`go test ./component/server -run TestMediaSignal` checks transport fencing with fixture authority. `MEMQL_TEST_MEDIA_SIGNAL_LOCAL=1 go test ./component/server -run TestMediaSignalPinnedLocalProtocols -count=1` explicitly reads only the `k3d-memql` local media Secret, starts a temporary loopback fixture listener, and checks read-only native validation plus pinned provider v0/v1 Join and overlapping-socket Reconnect in disposable rooms. This transport fixture does not qualify native session/delegation revocation; those need native tests and actual-origin acceptance. It grants no persistent bypass.

The cloud-init media template implements the same fixed native admission boundary through a private HTTP router behind its existing TLS SNI route. Its cloud configuration tests and pinned-Caddy validation do **not** establish production issued-token reentry closure. An existing server retains its old files until the explicit drained upgrade above, and each cloud target requires independent acceptance before this guarantee is claimed. Old direct operator-minted RTC fixture tokens also lack native admission proof; tests must not reopen raw HTTP signalling to make them pass.

Validation checks current native authority without opening, replacing or draining a signalling intent; it makes no provider-readiness claim. The connected-validation regression is covered by `MEMQL_TEST_MEDIA_NATIVE_LOCAL=1 MEMQL_REQUIRE_DB=1 go test ./integrations/calls -run TestMediaSignalLiveNative -count=1`, with `MEMQL_DATABASE_DSN` set to a dedicated `callkey_media_guard_*` database on `127.0.0.1:55432`. This isolated native/service/provider fixture checks real credential/session and delegation revocation, provider-refreshed JWT replay, overlapping reconnect and provider cleanup readback. It does not exercise the served user origin or its tester-code journey.

`MEMQL_TEST_MEDIA_PERMISSIONS_LOCAL=1 go test ./integrations/calls -run TestMediaPermissionsPinnedLocalNarrowRestoreAndReentry -count=1` runs a separate bounded two-peer provider fixture: narrowing/removal, denied publication, explicit restoration, audience RTP receipt, stale broad JWT reminting through fixture authority, and fixed-topic server observation destination/origin checks. This uses synthetic media only and does not qualify physical-device UI or native presenter/observation consent by itself.


The fixed native signalling handler also applies a **per-connection** transport envelope: 64 application messages/second (burst 128), 256 KiB/second (burst 1 MiB), one AddTrack/second (burst eight), and four ping/pong controls/second (burst sixteen). Queries are capped at 64 KiB, decoded gzip joins and individual SDP at 128 KiB, and each frame at 1 MiB. Only the reviewed signalling operations pass; client metadata mutation, simulation, provider data tracks and blob operations are refused. Exceeding a budget closes the socket with code 1008 and invokes native cleanup.

Before forwarding publication, the handler reserves at most four logical tracks, one each for microphone, camera, screen video and screen audio. Provider acknowledgments/unpublish responses govern those reservations; a matched provider SDP answer confirming the prior sending section is inactive also allows explicit republish. Caller SDP or SyncState alone cannot erase them. Publisher SDP permits at most two sending audio and two sending video sections, one logical track per section, and three simulcast layers. Receive-only sections remain available (bounded to 256 total SDP sections). On resume, the pinned provider's own participant inventory is buffered and checked before the client socket is released. This is a bounded negotiation guard, **not a durable publication journal across replicas, a per-publisher RTP bitrate policer, or proof of 100-person capacity**. Uncertain pending publication across reconnect remains a provider/native durability constraint. Camera/screen encoder quality settings remain cooperative client limits.

The provider template explicitly sets signal/control-body, metadata, attribute and name-size ceilings. Pinned LiveKit's `num_tracks` and `bytes_per_sec` settings are sampled aggregate node-admission thresholds, not enforcement on an already admitted sender; no claim of hostile RTP protection is based on them. The existing ten-video subscription ceiling and fifty-seat local ceiling remain unchanged. An earlier sixteen-peer SDK setup failure is retained as measured failure evidence; its cause has not been attributed to the subscription ceiling.
