package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

type AccessRequestRow struct{ ID, Email, Name, Status string }

func (s *Store) ReadAccessRequest(ctx context.Context, id string) (*AccessRequestRow, error) {
	rows, err := s.executeAndExtractInternal(memqlengine.ContextWithFreshRead(ctx), fmt.Sprintf(`query accessRequestById(requestId: %s)`, langparser.QuoteString(id)))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	g := newFieldGetter(rows[0])
	return &AccessRequestRow{ID: rows[0].Id, Email: g.str("email"), Name: g.str("name"), Status: g.str("status")}, nil
}

// ONE PENDING ACCESS REQUEST PER ADDRESS (client approval design, step 4;
// Task FX1, E2's concern 3). Since step 4 a person whom nothing places waits in
// the access-request queue, and every attempt to sign in files a request, as
// the waitlist form did. Notices to the reviewers were throttled; rows were
// not, so a person trying again, or a script trying for them, grew the queue
// by one row per attempt. FileAccessRequest keeps one pending request per
// address instead:
//
//   - an attempt while a request of that address is pending files nothing: the
//     pending request stands as it is, with the name, context and origin of
//     the attempt that filed it, and the caller answers as it did for that
//     one. The address is compared trimmed and in any letter case, as an
//     invitation's is;
//   - a request that was decided (approved, rejected) or expired is history and
//     never reused: an attempt after it files a new pending request, which the
//     reviewers see. A refusal was about that request at that time, and an
//     approval delivered an invitation the person can still accept; neither
//     closes the door for good, and neither did before;
//   - the read and the write happen under an advisory lock keyed by the
//     address, on the direct connection every replica shares, so two attempts
//     at once on two replicas file one row. The read skips this node's result
//     cache (the request may have been filed or decided on another replica a
//     moment ago).
//
// THE LOCK DEGRADES, as the magic-link gate does: with no direct connection
// wired, or a lock that cannot be taken, the attempt reads and files unlocked,
// and two attempts at the same instant may file two rows, which is the
// behaviour before this rule. Refusing a person's request because a lock query
// failed would be the worse outcome. A read that FAILS refuses, and files
// nothing: an unreadable queue is no evidence the address is not waiting.
//
// Regression tests: access_request_file_db_test.go;
// magiclink/access_request_dedup_test.go.

// accessRequestAddressLockClass namespaces the advisory lock of one address's
// pending request: the two-key space, apart from the magic-link gate
// (magicLinkGateLockClass) and the review gate (0x41524551). 0x41524144 spells
// "ARAD".
const accessRequestAddressLockClass int32 = 0x41524144

// FileAccessRequest files a pending access request for email under requestId,
// unless one of that address is already pending, and answers the id of the
// request the address waits on and whether this call wrote it (the rule above).
func (s *Store) FileAccessRequest(
	ctx context.Context,
	requestId, email, name, additionalContext string,
	riskScore int, riskSignals, sourceIP, userAgent string,
) (string, bool, error) {
	var waiting string
	var filed bool
	err := s.withAccessRequestAddressGate(ctx, email, func(ctx context.Context) error {
		pending, err := s.pendingAccessRequestFor(ctx, email)
		if err != nil {
			return fmt.Errorf("identity.store: reading whether this address is already waiting: %w", err)
		}
		if pending != "" {
			waiting = pending
			return nil
		}
		if err := s.CreateAccessRequest(ctx, requestId, email, name, additionalContext, riskScore, riskSignals, sourceIP, userAgent); err != nil {
			return err
		}
		waiting, filed = requestId, true
		return nil
	})
	return waiting, filed, err
}

// pendingAccessRequestFor is the id of a pending access request of email,
// compared trimmed and in any letter case, or "" for none. The query answers
// pending requests only, narrowed by a case-blind substring of the address in
// the database (pendingAccessRequestsForEmail); the address is matched exactly
// here.
func (s *Store) pendingAccessRequestFor(ctx context.Context, email string) (string, error) {
	email = strings.TrimSpace(email)
	rows, err := s.executeAndExtractInternal(memqlengine.ContextWithFreshRead(ctx),
		fmt.Sprintf(`query pendingAccessRequestsForEmail(email: %s)`, langparser.QuoteString(email)))
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		g := newFieldGetter(row)
		if strings.EqualFold(g.str("email"), email) {
			return firstNonEmpty(g.str("id"), row.GetId()), nil
		}
	}
	return "", nil
}

// withAccessRequestAddressGate runs fn holding the advisory lock of email's
// pending request (the rule above). The lock is a transaction's, on the direct
// connection, released when fn has returned: the request fn files is written
// through the engine and committed by then, so the next holder reads it.
func (s *Store) withAccessRequestAddressGate(ctx context.Context, email string, fn func(context.Context) error) error {
	if s == nil || s.DirectDB == nil {
		return fn(ctx)
	}
	db := s.DirectDB()
	if db == nil {
		return fn(ctx)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		s.warn("identity.store: access-request address gate unavailable; filing unlocked", "error", err.Error())
		return fn(ctx)
	}
	defer func() { _ = tx.Rollback() }()
	lockCtx, cancel := context.WithTimeout(ctx, magicLinkGateTimeout)
	defer cancel()
	key := magicLinkGateKey(strings.ToLower(strings.TrimSpace(email)))
	if _, err := tx.ExecContext(lockCtx, "SELECT pg_advisory_xact_lock($1, $2)", accessRequestAddressLockClass, key); err != nil {
		s.warn("identity.store: access-request address gate not acquired; filing unlocked", "error", err.Error())
		return fn(ctx)
	}
	return fn(ctx)
}

// Notification throttling is shared by every identity replica. A failed send
// releases its claim; it never erases the access request awaiting review.
func (s *Store) NotifyAccessRequests(ctx context.Context, cfg Config, send func(context.Context, string) error) error {
	if s == nil || s.DirectDB == nil || s.DirectDB() == nil {
		return errors.New("access-request notification storage is unavailable")
	}
	recipients := cfg.AccessRequestNotifyEmails
	if len(recipients) == 0 {
		for _, role := range []string{"owner", "admin"} {
			rows, err := s.executeAndExtract(auth.ContextWithInternalOrigin(ctx), fmt.Sprintf(`query activeUsers(role: %s)`, langparser.QuoteString(role)))
			if err != nil {
				return err
			}
			for _, row := range rows {
				if address := newFieldGetter(row).str("primaryEmail"); address != "" {
					recipients = append(recipients, address)
				}
			}
		}
	}
	db := s.DirectDB()
	throttle := cfg.AccessRequestNotifyThrottle
	if throttle <= 0 {
		throttle = DefaultAccessRequestNotifyThrottleMinutes * time.Minute
	}
	var failures []error
	for _, recipient := range recipients {
		recipient = strings.ToLower(strings.TrimSpace(recipient))
		claimed := time.Now().UTC()
		result, err := db.ExecContext(ctx, `INSERT INTO memql_access_request_notices (recipient, claimed_at) VALUES ($1, $2)
ON CONFLICT (recipient) DO UPDATE SET claimed_at = EXCLUDED.claimed_at WHERE memql_access_request_notices.claimed_at <= $3`, recipient, claimed, claimed.Add(-throttle))
		if err != nil {
			failures = append(failures, err)
			continue
		}
		count, err := result.RowsAffected()
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if count == 0 {
			continue
		}
		if err := send(ctx, recipient); err != nil {
			_, _ = db.ExecContext(ctx, `DELETE FROM memql_access_request_notices WHERE recipient = $1 AND claimed_at = $2`, recipient, claimed)
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Reviews serialize across replicas and refuse without shared coordination.
func (s *Store) WithAccessRequestGate(ctx context.Context, id string, run func(context.Context) error) error {
	if s == nil || s.DirectDB == nil || s.DirectDB() == nil {
		return errors.New("access-request coordination is unavailable")
	}
	tx, err := s.DirectDB().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := tx.ExecContext(lockCtx, "SELECT pg_advisory_xact_lock($1, $2)", int32(0x41524551), magicLinkGateKey(memqlengine.BareShortId(id))); err != nil {
		return err
	}
	return run(memqlengine.ContextWithFreshRead(ctx))
}
