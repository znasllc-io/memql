package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// capacity_notices.go -- the owner's capacity notices by email and Discord (design
// 2026-11-30-calls-capacity.md, plan task E11; docs/public/operate/calls.md, "Capacity notices").
//
//	integration.calls.capacityReport  what the notices decide from   (dsl builtin callsCapacityReport)
//	integration.calls.capacityNotify  claim, send and record one      (dsl builtin callsCapacityNotify)
//
// # Who decides what
//
// Go reads and sends; the DSL decides. callsCapacityReport answers the numbers (peak and date
// now, within the near term and beyond it; capacity; event counts since each notice kind was
// last sent; the speech worker's reports; credentials about to expire; the look-ahead) and how
// long ago each kind of notice last went. The thresholds (80%, 90%, 100%, weekly), the cadences
// (daily, hourly), the two-minute unavailable rule and every word of every notice live in
// dsl/calls/logic.memql, composed by the two automations in dsl/calls/automations.memql. No
// prompt and no model: the notices are string composition (the no-vendor gates hold).
//
// # A refused envelope is data (final review I3a)
//
// When the default destination's commerce envelope is stale or invalid, capacityOn refuses and
// every new opening is refused too: the very moment the owner most needs a notice. The report
// therefore does not fail on it. It answers envelope.refused (the reason), leaves the capacity
// sections (dimensions, look-ahead) empty because the seats alone would word limits under an
// envelope that is not in force, and still builds the transcription and credential sections,
// which have nothing to do with money. The DSL sends a daily envelope_refused notice. A store
// failure is still an error: nothing can be said from a ledger that cannot be read.
//
// # One capacity, named
//
// The report is the installation-wide pool under the envelope of the installation's default
// commerce destination (Ruling 32, as callsCapacity). The report names it ("destination") and
// every notice repeats the name, so a reader never takes a limit of the default destination for
// the production destination's.
//
// # Sending once, across replicas (callsCapacityNotify)
//
// The two automations are placed on one bff by a cluster lease, but a lease can change hands
// mid-pass. What makes a notice one notice is the kind's own gate, calls.capacity.notice.<kind>:
// under it the pass reads the kind's last send and its last claim, refuses when a send of the
// kind landed in the last noticeDedupe (4 minutes: the shortest cadence the DSL has is hourly, so
// no legitimate notice is suppressed) or when another attempt claimed it in the last
// noticeRetryAfter and has not recorded a send since, and otherwise writes its own claim and
// RESERVES a place in the day's mail (a log row the cap's count reads). It then RELEASES the gates
// (the kind's and the shared noticeEmailCapGate) and sends outside every gate, bounded by
// noticeSendTimeout: a gate held across a hung mail would fail every other kind with a busy gate
// and hold one of the process's callsGateShare slots, slowing call admission. A send that fails or
// times out releases its reservation, so the cap counts mails sent; the claim stays and the kind is
// tried again by the first pass after noticeRetryAfter (30 minutes): the five-minute pass runs
// every five minutes, so within about 35, and the monthly report's automation fires every 30
// minutes and decides itself whether the month's report is still due, so a failed send or a
// missed fire is made up by a later one and is still one send (final review I3b). The outcome is written under context.WithoutCancel with its own
// bound (noticeOutcomeTimeout), so a cancelled caller still gives the place back. A process that
// dies mid-send leaves a pending reservation; one older than abandonedAfter counts as a failed send
// (out of the cap, its claim no longer holds the kind), so the notice is sent again. Two ways an
// owner hears twice, chosen over possibly never: that, and a send that went while its record failed.
//
// # Email cap, Discord, settling
//
// At most noticeEmailsPerDay (4) emails go in any 24 hours besides the monthly report; a notice
// past the cap still goes to Discord and is recorded, so its cadence runs on. The Discord post is
// a v1:platform:outboundRequest staged with stageOutboundRequestToSecret naming the globalSecret
// CALLS_NOTIFY_DISCORD (never the URL, which is a credential), idempotent on a request id derived
// from the kind and the claim time; with no such secret nothing is staged. The mention is the
// globalVariable CALLS_NOTIFY_DISCORD_MENTION, put first in the post when the notice asks for it.
// With no primary owner to mail (the notifier answers ErrNoCapacityNoticeRecipient) the notice is
// SETTLED: recorded as sent with no email, so the pass does not ask about it every five minutes.
//
// # What "transcription unavailable" means here (known approximation)
//
// A room hold with a talk load is a transcribed, admitted, non-private call (a private call's
// talk load is 0). Such a call open for two minutes with no live row in
// calls_processing_room_leases is "unavailable". A transcribed call that nobody speaks in has the
// same hold, so a silent call can read as unserved; the cost is one hourly notice, and the exact
// per-seat speech test (handleProcessingRooms) is far dearer than a notice pass should be.
//
// Regression tests: capacity_notices_db_test.go.

// CapacityNotice is one notice handed to the mail notifier.
type CapacityNotice struct {
	Kind, Subject, Body string
	// Mention asks that the owner be called out (Discord only; mail ignores it).
	Mention bool
}

// CapacityNotifier mails one notice to the installation's named primary owner. An error leaves
// the notice owed (tried again after noticeRetryAfter), except ErrNoCapacityNoticeRecipient,
// which settles it with nothing sent.
type CapacityNotifier func(ctx context.Context, n CapacityNotice) error

// ErrNoCapacityNoticeRecipient is the notifier's answer when no person can be mailed: the
// primary account names no active owner, or the owner has no address.
var ErrNoCapacityNoticeRecipient = errors.New("calls: no primary owner to mail the capacity notice to")

const (
	noticeDedupe        = 4 * time.Minute
	noticeRetryAfter    = 30 * time.Minute
	noticeEmailsPerDay  = 4
	noticeMonthlyKind   = "monthly_report"
	noticeEnvelopeKind  = "envelope_refused"
	noticeDiscordSecret = "CALLS_NOTIFY_DISCORD"
	noticeMentionVar    = "CALLS_NOTIFY_DISCORD_MENTION"
	// noticeAutomation and noticeMonthlyAutomation are the only callers.
	noticeAutomation        = "notifyCallsCapacity"
	noticeMonthlyAutomation = "reportCallsCapacityMonthly"
	discordContentLimit     = 1900
	credentialWarnDays      = 7
	lookAheadWeeks          = 8
	reportHorizonDays       = 90
	workerReportWindow      = 2 * time.Minute
)

// noticeKindShape holds kinds to the ones the report can name.
var noticeKindShape = regexp.MustCompile(`^(hot|over|atcap):(seats|calls|talk_load)$|^transcription_(behind|unavailable)$|^credential:[A-Za-z0-9_-]{1,64}$|^monthly_report$|^envelope_refused$`)

// notifierHolder is the installed notifier, atomic so app/ installing it and a pass do not race.
type notifierHolder struct {
	atomic.Pointer[CapacityNotifier]
}

// SetCapacityNotifier installs what mails a notice. Nil removes it: a pass then sends and
// records nothing, so the notices are still owed when a node that can send runs it.
func (i *Integration) SetCapacityNotifier(n CapacityNotifier) {
	if i == nil {
		return
	}
	if n == nil {
		i.noticeSend.Store(nil)
		return
	}
	i.noticeSend.Store(&n)
}

func (i *Integration) capacityNotifier() CapacityNotifier {
	if held := i.noticeSend.Load(); held != nil {
		return *held
	}
	return nil
}

// ---------------------------------------------------------------------------
// the store
// ---------------------------------------------------------------------------

// noticeLast is the last send of one kind.
type noticeLast struct {
	At    time.Time
	Level int
}

// lastNotices is the last send of every kind.
func (s *Store) lastNotices(ctx context.Context, now time.Time) (map[string]noticeLast, error) {
	db, err := s.ledger()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT ON (kind) kind, at, level FROM calls_capacity_notice_log
		 WHERE NOT (pending AND at < ?) ORDER BY kind, at DESC, id DESC`, now.Add(-abandonedAfter()).UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]noticeLast{}
	for rows.Next() {
		var kind string
		var l noticeLast
		if err := rows.Scan(&kind, &l.At, &l.Level); err != nil {
			return nil, err
		}
		l.At = l.At.UTC()
		out[kind] = l
	}
	return out, rows.Err()
}

// noticeClaimedAt is when a kind was last claimed, zero for never.
func (s *Store) noticeClaimedAt(ctx context.Context, kind string) (time.Time, error) {
	db, err := s.ledger()
	if err != nil {
		return time.Time{}, err
	}
	var at time.Time
	err = db.QueryRowContext(ctx, `SELECT claimed_at FROM calls_capacity_notice_claims WHERE kind = ?`, kind).Scan(&at)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	return at.UTC(), nil
}

func (s *Store) claimNotice(ctx context.Context, kind string, at time.Time) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO calls_capacity_notice_claims (kind, claimed_at) VALUES (?, ?)
		 ON CONFLICT (kind) DO UPDATE SET claimed_at = EXCLUDED.claimed_at`, kind, at.UTC())
	return err
}

// abandonedAfter is how old a reservation with no recorded outcome must be to count as a failed
// send: the send bound plus a minute of slack for the settle. The one rule for a process that
// died mid-send: the notice is sent again (an owner may hear twice, never not at all), and the
// dead send's place no longer counts toward the day's cap.
func abandonedAfter() time.Duration { return noticeSendTimeout + time.Minute }

// reserveNotice writes the notice's place in the log BEFORE the mail goes, as an emailed row
// marked pending, so the day's count (which reads this table) already includes it while the mail
// is in flight and two kinds cannot both read 3. The caller settles it (settleNotice) or gives
// it back (releaseNotice). A pending row older than abandonedAfter is read as a failed send.
func (s *Store) reserveNotice(ctx context.Context, kind string, level int, emailed bool, at time.Time) (int64, error) {
	db, err := s.ledger()
	if err != nil {
		return 0, err
	}
	var id int64
	err = db.QueryRowContext(ctx,
		`INSERT INTO calls_capacity_notice_log (at, kind, level, emailed, discord, pending) VALUES (?, ?, ?, ?, FALSE, ?) RETURNING id`,
		at.UTC(), kind, level, emailed, emailed).Scan(&id)
	return id, err
}

// settleNotice records the outcome on a reserved row.
func (s *Store) settleNotice(ctx context.Context, id int64, emailed, discord bool) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE calls_capacity_notice_log SET emailed = ?, discord = ?, pending = FALSE WHERE id = ?`, emailed, discord, id)
	return err
}

// releaseNotice gives a reserved place back: the mail did not go, so the cap counts mails sent.
func (s *Store) releaseNotice(ctx context.Context, id int64) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM calls_capacity_notice_log WHERE id = ?`, id)
	return err
}

// reapAbandoned deletes the kind's reservations that never recorded an outcome and are older
// than abandonedAfter, and says whether any was at or after the kind's last claim: that claim
// died with its send, so it must not hold the kind for the retry window.
func (s *Store) reapAbandoned(ctx context.Context, kind string, claimed, now time.Time) (bool, error) {
	db, err := s.ledger()
	if err != nil {
		return false, err
	}
	rows, err := db.QueryContext(ctx,
		`DELETE FROM calls_capacity_notice_log WHERE kind = ? AND pending AND at < ? RETURNING at`, kind, now.Add(-abandonedAfter()).UTC())
	if err != nil {
		return false, err
	}
	defer rows.Close()
	covered := false
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			return false, err
		}
		if !claimed.IsZero() && !at.UTC().Before(claimed) {
			covered = true
		}
	}
	return covered, rows.Err()
}

// noticeEmailsSince counts the emails sent at or after since, the monthly report excluded, and
// the places reserved for sends still in flight (an abandoned reservation is not one).
func (s *Store) noticeEmailsSince(ctx context.Context, since, now time.Time) (int, error) {
	db, err := s.ledger()
	if err != nil {
		return 0, err
	}
	var n int
	err = db.QueryRowContext(ctx,
		`SELECT count(*) FROM calls_capacity_notice_log WHERE emailed AND kind <> ? AND at >= ? AND NOT (pending AND at < ?)`,
		noticeMonthlyKind, since.UTC(), now.Add(-abandonedAfter()).UTC()).Scan(&n)
	return n, err
}

// liveLeasedRooms is the rooms a speech manager holds a live lease on at now.
//
// NO INDEX ON expires_at (Ruling 44). The (manager_id, expires_at) index cannot serve a filter on
// expires_at alone, so this reads the whole table. That is cheap because the table is kept small:
// deleteRoomLeasesExpiredBefore (capacity_reconcile.go) removes a row a day after its lease
// expired, leaving about a day of transcribed rooms. An index would be one more thing every lease
// write maintains for a read that runs every five minutes over a trimmed table.
func (s *Store) liveLeasedRooms(ctx context.Context, now time.Time) (map[string]bool, error) {
	db, err := s.ledger()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT room_id FROM calls_processing_room_leases WHERE expires_at > ?`, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return nil, err
		}
		out[r] = true
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// the report
// ---------------------------------------------------------------------------

// percentOf is load as a whole percent of capacity. A capacity of zero is a real zero for seats
// and talk load: any load is then over it (reported as 1000), none is 0.
// hotDayFactor separates the level from the day number in a hot notice's recorded level.
const hotDayFactor = 1000

// dayKey is a day's number since 1970, the key the hot notice records beside its level. A
// zero day (no load found) is 0 and never matches a recorded day.
func dayKey(day time.Time) int {
	if day.IsZero() {
		return 0
	}
	return int(day.Unix() / 86400)
}

func percentOf(load, capacity int) int {
	if capacity <= 0 {
		if load > 0 {
			return 1000
		}
		return 0
	}
	return load * 100 / capacity
}

func loadOf(l callrules.Load, d callrules.Dimension) int {
	switch d {
	case callrules.DimSeats:
		return l.Seats
	case callrules.DimCalls:
		return l.Calls
	}
	return l.TalkLoad
}

func capacityOfDim(c callrules.Capacity, d callrules.Dimension) int {
	switch d {
	case callrules.DimSeats:
		return c.Seats
	case callrules.DimCalls:
		return c.Calls
	}
	return c.TalkLoad
}

// dimText words a load of one dimension for a notice (talk load is hundredths of a talker).
func dimText(d callrules.Dimension, v int) string {
	switch d {
	case callrules.DimSeats:
		return strconv.Itoa(v) + " seats"
	case callrules.DimCalls:
		return strconv.Itoa(v) + " open calls"
	}
	return fmt.Sprintf("%.2f talkers", float64(v)/100)
}

func dimLabel(d callrules.Dimension) string {
	switch d {
	case callrules.DimSeats:
		return "seats"
	case callrules.DimCalls:
		return "open calls"
	}
	return "transcription talk load"
}

// ageSeconds is how long ago at was, -1 for never.
func ageSeconds(at, now time.Time) int {
	if at.IsZero() {
		return -1
	}
	return int(now.Sub(at).Seconds())
}

type peakAt struct {
	load int
	day  time.Time
}

// capacityReport is everything the notices decide from, at now (see the file note). Every
// duration the DSL compares is a whole number of seconds so the DSL reads no clock.
func (s *Service) capacityReport(ctx context.Context, now time.Time) (map[string]any, error) {
	fresh := memql.ContextWithFreshRead(ctx)
	// AN ADMISSION REFUSAL IS DATA, A STORE FAILURE IS AN ERROR (final review I3a). An envelope
	// that is stale or invalid refuses every new opening, which is exactly when the owner needs
	// telling, and it has nothing to do with an expiring speech worker credential or a worker that
	// is down. So the refusal does not fail the report: the capacity sections (dimensions, the
	// look-ahead) are left empty, because the seats alone would word limits under an envelope that
	// is not in force, and the envelope, transcription and credential sections are still built.
	capacity, refused, err := s.capacityOrRefusal(fresh, "")
	if err != nil {
		return nil, err
	}
	// The near-term window is the DEFAULT destination's, which is what this report is under
	// (Ruling 32; a site's own capacityNearTermDays needs a site, and the report has none), and
	// the report names it in days so no body claims a window it did not use (final review M5).
	near := callrules.DefaultPolicy().CapacityNearTerm
	last, err := s.store.lastNotices(ctx, now)
	if err != nil {
		return nil, err
	}
	dimOut, look := []map[string]any{}, []map[string]any{}
	if refused == "" {
		dimOut, look, err = s.capacityDimensionsReport(ctx, now, capacity, near, last)
		if err != nil {
			return nil, err
		}
	}
	trans, err := s.transcriptionReport(ctx, now, last)
	if err != nil {
		return nil, err
	}
	creds, err := s.credentialsReport(ctx, now, last)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"destination": defaultDestination, "now": now.Format(time.RFC3339), "nearTermDays": int(near / (24 * time.Hour)),
		"dimensions": dimOut, "transcription": trans, "credentials": creds, "lookAhead": look,
		"envelope": map[string]any{"refused": refused, "lastAgeSeconds": ageSeconds(last[noticeEnvelopeKind].At, now)},
		"monthly":  map[string]any{"ageSeconds": ageSeconds(last[noticeMonthlyKind].At, now), "periodSeconds": int(now.Sub(monthlyPeriodStart(now)).Seconds())},
	}, nil
}

// capacityDimensionsReport is the capacity sections of the report: every dimension's load now,
// its peaks in the near term and beyond, the events since its last at-capacity notice and the
// last send of each kind, and the look-ahead of the busiest day of each of the next eight weeks.
func (s *Service) capacityDimensionsReport(ctx context.Context, now time.Time, capacity callrules.Capacity, near time.Duration, last map[string]noticeLast) ([]map[string]any, []map[string]any, error) {
	end := now.Add(reportHorizonDays * 24 * time.Hour)
	rows, err := s.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: now, End: end})
	if err != nil {
		return nil, nil, err
	}
	holds := holdsExcept(rows, "")

	dims := []callrules.Dimension{callrules.DimSeats, callrules.DimCalls, callrules.DimTalkLoad}
	nowLoad := callrules.PeakLoad(holds, callrules.Interval{Start: now, End: now.Add(time.Second)})
	nearPeak, farPeak := map[callrules.Dimension]peakAt{}, map[callrules.Dimension]peakAt{}
	type weekDay struct {
		percent int
		dim     callrules.Dimension
		day     time.Time
		load    callrules.Load
	}
	weeks := make([]weekDay, lookAheadWeeks)
	today := now.Truncate(24 * time.Hour)
	for d := 0; d < reportHorizonDays; d++ {
		day := today.Add(time.Duration(d) * 24 * time.Hour)
		start := day
		if start.Before(now) {
			start = now
		}
		peak := callrules.PeakLoad(holds, callrules.Interval{Start: start, End: day.Add(24 * time.Hour)})
		into := farPeak
		if callrules.InNearTerm(now, start, near) {
			into = nearPeak
		}
		for _, dim := range dims {
			if v := loadOf(peak, dim); v > into[dim].load || into[dim].day.IsZero() {
				into[dim] = peakAt{load: v, day: day}
			}
		}
		if w := d / 7; w < lookAheadWeeks {
			for _, dim := range dims {
				if capacityOfDim(capacity, dim) <= 0 && dim == callrules.DimCalls {
					continue
				}
				if p := percentOf(loadOf(peak, dim), capacityOfDim(capacity, dim)); weeks[w].day.IsZero() || p > weeks[w].percent {
					weeks[w] = weekDay{percent: p, dim: dim, day: day, load: peak}
				}
			}
		}
	}

	dimOut := make([]map[string]any, 0, len(dims))
	for _, dim := range dims {
		limited := dim != callrules.DimCalls || capacity.Calls > 0
		cp := capacityOfDim(capacity, dim)
		n, f := nearPeak[dim], farPeak[dim]
		ahead := n
		if f.load > n.load {
			ahead = f
		}
		pct := func(v int) int {
			if !limited {
				return 0
			}
			return percentOf(v, cp)
		}
		since := time.Time{}
		if l, ok := last["atcap:"+string(dim)]; ok {
			since = l.At
		}
		if since.IsZero() {
			since = now.Add(-24 * time.Hour)
		}
		// Strictly after the last notice: an event stamped in the instant a notice went was
		// counted by it (capacityEventCounts is at-or-after).
		counts, err := s.store.capacityEventCounts(ctx, since.Add(time.Microsecond))
		if err != nil {
			return nil, nil, err
		}
		key := string(dim)
		hot, over, atcap := last["hot:"+key], last["over:"+key], last["atcap:"+key]
		dimOut = append(dimOut, map[string]any{
			"dimension": key, "label": dimLabel(dim), "limited": limited,
			"capacity": cp, "capacityText": dimText(dim, cp),
			"now":   map[string]any{"load": loadOf(nowLoad, dim), "percent": pct(loadOf(nowLoad, dim)), "text": dimText(dim, loadOf(nowLoad, dim))},
			"near":  map[string]any{"load": n.load, "percent": pct(n.load), "day": n.day.Format("2006-01-02"), "text": dimText(dim, n.load)},
			"far":   map[string]any{"load": f.load, "percent": pct(f.load), "day": f.day.Format("2006-01-02"), "text": dimText(dim, f.load)},
			"ahead": map[string]any{"load": ahead.load, "percent": pct(ahead.load), "day": ahead.day.Format("2006-01-02"), "dayKey": dayKey(ahead.day), "text": dimText(dim, ahead.load)},
			// Events since this dimension's last at-capacity notice (24 hours when none).
			"events": map[string]any{
				// refused is the bookings refused; startsRefused the instant starts turned away
				// (capacity_full, capacity_reserved), each counted once per opening attempt.
				"refused":       counts[eventBookingRefused+":"+key],
				"startsRefused": counts[eventStartRefused+":"+key],
				"waited":        counts["start_waited:"+key],
				"overrun":       counts["overrun:"+key],
				"sinceAge":      ageSeconds(since, now),
			},
			"last": map[string]any{
				// The hot notice records level + hotDayFactor * the busiest day's number (logic.memql),
				// so a second day crossing the same level is told again (final review M1).
				"hot":   map[string]any{"ageSeconds": ageSeconds(hot.At, now), "level": hot.Level % hotDayFactor, "dayKey": hot.Level / hotDayFactor},
				"over":  map[string]any{"ageSeconds": ageSeconds(over.At, now)},
				"atcap": map[string]any{"ageSeconds": ageSeconds(atcap.At, now)},
			},
		})
	}

	look := make([]map[string]any, 0, lookAheadWeeks)
	for w, wd := range weeks {
		if wd.day.IsZero() {
			continue
		}
		look = append(look, map[string]any{
			"week": w + 1, "day": wd.day.Format("2006-01-02"), "dimension": string(wd.dim), "label": dimLabel(wd.dim),
			"percent": wd.percent, "text": dimText(wd.dim, loadOf(wd.load, wd.dim)),
		})
	}
	return dimOut, look, nil
}

// monthlyPeriodStart is the 15:00 UTC on the 20th that opened the month's report window: this
// month's when it has passed, last month's otherwise. The DSL reads the seconds since it
// (report.monthly.periodSeconds) beside the age of the last monthly send, so the report is due
// from that moment until it has been sent once, whichever fire of the automation gets it there.
func monthlyPeriodStart(now time.Time) time.Time {
	t := time.Date(now.UTC().Year(), now.UTC().Month(), 20, 15, 0, 0, 0, time.UTC)
	if now.Before(t) {
		t = t.AddDate(0, -1, 0)
	}
	return t
}

// uncoveredAfter is how long a transcribed call may be open with no live lease before it is
// called unavailable.
const uncoveredAfter = 2 * time.Minute

// behindDimension is the dimension noteDroppedRange records a dropped-speech event under
// (capacityEventCounts keys an event "kind:dimension"), so the report reads the same key.
const behindDimension = "talk_load"

// noticeOutcomeTimeout bounds writing a send's outcome, which runs even when the caller's
// context was cancelled mid-send.
const noticeOutcomeTimeout = 5 * time.Second

// noticeSendTimeout bounds one mail send; a var so a test can shorten it.
var noticeSendTimeout = 30 * time.Second

// noticeEmailCapGate is the one gate every kind takes beside its own, so the 4-a-day mail cap
// is counted and spent under one lock across kinds and replicas.
const noticeEmailCapGate = "calls.capacity.notice.emailcap"

func (s *Service) transcriptionReport(ctx context.Context, now time.Time, last map[string]noticeLast) (map[string]any, error) {
	reports, err := s.store.workerReports(ctx, now.Add(-workerReportWindow))
	if err != nil {
		return nil, err
	}
	workers := make([]map[string]any, 0, len(reports))
	maxLag, maxBacklog, reported := 0, 0, 0
	for _, r := range reports {
		reported += r.Capacity
		lag := int(r.OldestLag.Seconds())
		maxLag, maxBacklog = max(maxLag, lag), max(maxBacklog, r.BacklogSeconds)
		workers = append(workers, map[string]any{
			"managerId": r.ManagerID, "credentialId": r.CredentialID, "capacity": r.Capacity, "leased": r.Leased,
			"backlogSeconds": r.BacklogSeconds, "oldestLagSeconds": lag, "dropped": r.Dropped, "ageSeconds": ageSeconds(r.At, now),
		})
	}
	since := now.Add(-24 * time.Hour)
	if l, ok := last["transcription_behind"]; ok {
		since = l.At
	}
	counts, err := s.store.capacityEventCounts(ctx, since)
	if err != nil {
		return nil, err
	}
	holds, err := s.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: now, End: now.Add(time.Second)})
	if err != nil {
		return nil, err
	}
	leased, err := s.store.liveLeasedRooms(ctx, now)
	if err != nil {
		return nil, err
	}
	needing, uncovered, oldest := 0, 0, 0
	for _, h := range holds {
		if h.Kind != "room" || h.Load.TalkLoad == 0 {
			continue
		}
		needing++
		if leased[h.SourceID] {
			continue
		}
		if age := int(now.Sub(h.CreatedAt).Seconds()); age >= int(uncoveredAfter.Seconds()) {
			uncovered++
			oldest = max(oldest, age)
		}
	}
	return map[string]any{
		"configured": s.talkLoad > 0, "talkLoad": s.talkLoad, "reportedCapacity": reported, "rooms": needing, "uncoveredRooms": uncovered, "oldestUncoveredSeconds": oldest,
		"behindEvents": counts[eventTranscriptionBehind+":"+behindDimension], "maxLagSeconds": maxLag, "maxBacklogSeconds": maxBacklog, "workers": workers,
		"last": map[string]any{
			"behind":      map[string]any{"ageSeconds": ageSeconds(last["transcription_behind"].At, now)},
			"unavailable": map[string]any{"ageSeconds": ageSeconds(last["transcription_unavailable"].At, now)},
		},
	}, nil
}

// credentialsReport is the worker credentials that stand and end within credentialWarnDays.
func (s *Service) credentialsReport(ctx context.Context, now time.Time, last map[string]noticeLast) ([]map[string]any, error) {
	rows, err := s.store.workerCredentials(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].ExpiresAt.Before(rows[b].ExpiresAt) })
	out := []map[string]any{}
	for _, c := range rows {
		if !c.standing(now) || c.ExpiresAt.After(now.Add(credentialWarnDays*24*time.Hour)) {
			continue
		}
		out = append(out, map[string]any{
			"id": c.ID, "label": c.Label, "expiresAt": c.ExpiresAt.Format(time.RFC3339), "secondsLeft": int(c.ExpiresAt.Sub(now).Seconds()),
			"daysLeft": int(c.ExpiresAt.Sub(now).Hours() / 24), "kind": "credential:" + c.ID,
			"lastAgeSeconds": ageSeconds(last["credential:"+c.ID].At, now),
		})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// the two builtins
// ---------------------------------------------------------------------------

// noticeCaller admits the two notice automations at internal origin, and, for a read only,
// a cluster owner outside a run.
func noticeCaller(ctx context.Context, allowOwner bool) (automation string, err error) {
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil && auth.OriginFromContext(ctx).IsInternal() {
		for _, name := range []string{noticeAutomation, noticeMonthlyAutomation} {
			if auth.IsEngineAutomationActor(ac, name) {
				return name, nil
			}
		}
	}
	if allowOwner {
		return "", refuseNotClusterOwner(ctx, "The capacity report")
	}
	return "", refuse("Capacity notices are sent by the cluster's own notice automations. Nobody sends one by hand.")
}

func (i *Integration) handleCapacityReport(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if _, err := noticeCaller(ctx, true); err != nil {
		return nil, err
	}
	report, err := i.service.capacityReport(ctx, i.now())
	if err != nil {
		return nil, i.failed("capacityReport", "", err)
	}
	return i.node("capacityReport", report)
}

// handleCapacityNotify is callsCapacityNotify (see the file note).
func (i *Integration) handleCapacityNotify(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	automation, err := noticeCaller(ctx, false)
	if err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(asString(args["kind"]))
	subject, body := strings.TrimSpace(asString(args["subject"])), strings.TrimSpace(asString(args["body"]))
	if !noticeKindShape.MatchString(kind) || subject == "" || body == "" || len(subject) > 200 || len(body) > 20000 {
		return nil, refuse("A capacity notice names one of its kinds, a subject of up to 200 characters and a body of up to 20000.")
	}
	if (kind == noticeMonthlyKind) != (automation == noticeMonthlyAutomation) {
		return nil, refuse("The monthly report is sent by its own automation, and that automation sends nothing else.")
	}
	mention, _ := args["mention"].(bool)
	level := 0
	if v, ok := args["level"]; ok && v != nil {
		if n, ok := wholeNumber(v); ok {
			level = n
		}
	}
	notify := i.capacityNotifier()
	if notify == nil {
		return i.node("capacityNotify", map[string]any{"sent": false, "reason": "no_notifier"})
	}
	s := i.service
	now := i.now()
	ledger := memql.ContextWithFreshRead(ctx)

	// Under the kind's gate AND the shared cap gate (one call, sorted, so two kinds never
	// deadlock): judge, claim, count the day's mail and RESERVE this notice's place in it. The
	// gates are released before any network send: a hung mail server must never hold a gate,
	// which would make every other notice fail ErrWriteGateBusy and take one of the process's
	// calls write-gate slots (callsGateShare), slowing call admission. The reservation is what
	// keeps the cap exact without the gate: the next kind counts it.
	release, err := s.gates(ctx, "calls.capacity.notice."+kind, noticeEmailCapGate)
	if err != nil {
		return nil, i.failed("capacityNotify", kind, err)
	}
	var (
		reason    string
		claimedAt time.Time
		reserved  int64
		capped    bool
	)
	func() {
		defer release()
		// A send that died with its process left a pending reservation: read it as failed, free
		// its place, and do not let its claim hold the kind (it is sent again on this pass).
		claimedBefore, e := s.store.noticeClaimedAt(ledger, kind)
		if e != nil {
			err = e
			return
		}
		abandoned, e := s.store.reapAbandoned(ledger, kind, claimedBefore, now)
		if e != nil {
			err = e
			return
		}
		lasts, e := s.store.lastNotices(ledger, now)
		if e != nil {
			err = e
			return
		}
		if l, ok := lasts[kind]; ok && now.Sub(l.At) < noticeDedupe {
			reason = "recent"
			return
		}
		claimed, e := s.store.noticeClaimedAt(ledger, kind)
		if e != nil {
			err = e
			return
		}
		if !abandoned && !claimed.IsZero() && now.Sub(claimed) < noticeRetryAfter && lasts[kind].At.Before(claimed) {
			reason = "claimed"
			return
		}
		sentToday, e := s.store.noticeEmailsSince(ledger, now.Add(-24*time.Hour), now)
		if e != nil {
			err = e
			return
		}
		capped = kind != noticeMonthlyKind && sentToday >= noticeEmailsPerDay
		if e := s.store.claimNotice(ledger, kind, now); e != nil {
			err = e
			return
		}
		claimedAt = now
		reserved, err = s.store.reserveNotice(ledger, kind, level, !capped, now)
	}()
	if err != nil {
		return nil, i.failed("capacityNotify", kind, err)
	}
	if reason != "" {
		return i.node("capacityNotify", map[string]any{"sent": false, "reason": reason})
	}

	// Outside every gate: the mail, bounded, then Discord (a database write), then the outcome.
	// The outcome is written under a context that survives the caller's cancellation (a
	// shutdown mid-send, a lost lease) with its own short bound: a release that failed would
	// leave a pending place with no mail, and the kind would wait its full cadence.
	outcomeContext := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.WithoutCancel(ledger), noticeOutcomeTimeout)
	}
	emailed := !capped
	if !capped {
		sendCtx, cancel := context.WithTimeout(ctx, noticeSendTimeout)
		e := notify(sendCtx, CapacityNotice{Kind: kind, Subject: subject, Body: body, Mention: mention})
		cancel()
		switch {
		case e == nil:
		case errors.Is(e, ErrNoCapacityNoticeRecipient):
			// Settled: nobody to mail, so record it and stop asking.
			emailed = false
		default:
			// Gives the place back, so the cap counts mails sent; the claim stays and the kind
			// is tried again after noticeRetryAfter. Known limit: a failed mail also skips this
			// window's Discord post. Posting on failure would repeat the post at every retry
			// (each claim has its own request id), and a Discord-only record would stop the
			// mail retry.
			i.logger.Warn("calls: a capacity notice could not be mailed; it is tried again later", "component", pluginName, "kind", kind, "reason", failureReason(e))
			octx, stop := outcomeContext()
			re := s.store.releaseNotice(octx, reserved)
			stop()
			if re != nil {
				return nil, i.failed("capacityNotify", kind, re)
			}
			return i.node("capacityNotify", map[string]any{"sent": false, "reason": "send_failed"})
		}
	}
	discord := i.stageDiscord(ctx, kind, subject, body, mention, claimedAt)
	octx, stop := outcomeContext()
	defer stop()
	if err := s.store.settleNotice(octx, reserved, emailed, discord); err != nil {
		return nil, i.failed("capacityNotify", kind, err)
	}
	return i.node("capacityNotify", map[string]any{"sent": true, "emailed": emailed, "discord": discord, "emailCapped": capped})
}

// stageDiscord stages the Discord post when the webhook secret exists, and says whether it did.
// The row names the secret and never the URL; its id is derived from the kind and the claim time
// so a re-stage within one claim is the same row. A failure is logged and answers false: the
// email already went, and a second email for a Discord failure was judged worse than a missed
// post.
func (i *Integration) stageDiscord(ctx context.Context, kind, subject, body string, mention bool, claimed time.Time) bool {
	s := i.store
	if s == nil || s.secrets == nil {
		return false
	}
	cluster, err := asCluster(ctx)
	if err != nil {
		return false
	}
	if _, err := s.resolveSecret(cluster, noticeDiscordSecret); err != nil {
		return false
	}
	text := "**" + subject + "**\n" + body
	if mention && i.resolveVariable != nil {
		if m, err := i.resolveVariable(cluster, noticeMentionVar); err == nil && strings.TrimSpace(m) != "" {
			text = strings.TrimSpace(m) + " " + text
		}
	}
	text = cutAtRune(text, discordContentLimit)
	// HTML escaping off: a Discord mention is <@&id>, and \u003c would be correct JSON but
	// unreadable in the staged row.
	var encoded strings.Builder
	enc := json.NewEncoder(&encoded)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]string{"content": text}); err != nil {
		return false
	}
	payload := strings.TrimSpace(encoded.String())
	call, err := langparser.RenderCall("stageOutboundRequestToSecret", map[string]any{
		"requestId": "capnotice-" + noticeRequestSuffix(kind, claimed), "targetSecret": noticeDiscordSecret,
		"subject": subject, "body": payload, "requestedBy": "calls-capacity-notices",
	})
	if err != nil {
		return false
	}
	if err := s.write(auth.ContextWithInternalOrigin(cluster), "the capacity notice's Discord post", call, nil); err != nil {
		i.logger.Warn("calls: a capacity notice's Discord post could not be staged", "component", pluginName, "kind", kind, "reason", failureReason(err))
		return false
	}
	return true
}

// noticeRequestSuffix derives the Discord row's id from the kind and the claim time.
func noticeRequestSuffix(kind string, claimed time.Time) string {
	return string(id.New().FromString(kind + "|" + claimed.UTC().Format(time.RFC3339Nano)))
}

// cutAtRune cuts text to at most limit bytes without splitting a UTF-8 rune: a cut inside one
// would leave a partial sequence the JSON encoder turns into U+FFFD (final review M7).
func cutAtRune(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}
