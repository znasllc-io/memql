// Package callkeylinks stores the cross-RP authorization shared by identity
// and calls. Deleting a grant invalidates its derived sessions. Creating it
// again always produces a different link ID, including for the same user.
package callkeylinks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/gatecontext"
	"github.com/znasllc-io/memql/core/id"
)

type PlatformLink struct {
	ID          string `json:"id"`
	UserID      string `json:"-"`
	SiteID      string `json:"siteId"`
	SiteOwnerID string `json:"-"`
	Origin      string `json:"origin"`
	KeyID       string `json:"accountId"`
	KeyLabel    string `json:"keyLabel"`
}
type PlatformLinks struct{ DB *sql.DB }

var ErrConflict = errors.New("callkey link belongs to a different platform account")
var errUnavailable = errors.New("callkey authorization store unavailable")

func subject(userID string) string { return strings.TrimPrefix(userID, "v1:identity:user:") }
func OwnerGate(userID string) string {
	sum := sha256.Sum256([]byte(subject(userID)))
	return "calls/native-calendar-owner/" + hex.EncodeToString(sum[:])
}

const cols = "link_id,user_id,site_id,site_owner_id,origin,key_id,key_label"

func scan(row interface{ Scan(...any) error }) (*PlatformLink, error) {
	var l PlatformLink
	err := row.Scan(&l.ID, &l.UserID, &l.SiteID, &l.SiteOwnerID, &l.Origin, &l.KeyID, &l.KeyLabel)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

func (s PlatformLinks) Lookup(ctx context.Context, siteID, siteOwner, keyID string) (*PlatformLink, error) {
	if s.DB == nil {
		return nil, errUnavailable
	}
	return scan(s.DB.QueryRowContext(ctx, "SELECT "+cols+" FROM identity_callkey_links WHERE site_id=$1 AND site_owner_id=$2 AND key_id=$3", siteID, siteOwner, keyID))
}

// Create is called while holding the platform user's and Callkey's gates. The
// unique constraint also prevents distinct OS actors racing to take one key.
func (s PlatformLinks) Create(ctx context.Context, l PlatformLink) (*PlatformLink, error) {
	if s.DB == nil {
		return nil, errUnavailable
	}
	l.UserID = subject(l.UserID)
	if l.UserID == "" || l.SiteID == "" || l.SiteOwnerID == "" || l.KeyID == "" || l.Origin == "" {
		return nil, ErrConflict
	}
	l.ID = id.NewShortId()
	_, err := s.DB.ExecContext(ctx, "INSERT INTO identity_callkey_links ("+cols+") VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (site_id,site_owner_id,key_id) DO NOTHING", l.ID, l.UserID, l.SiteID, l.SiteOwnerID, l.Origin, l.KeyID, l.KeyLabel)
	if err != nil {
		return nil, err
	}
	actual, err := s.Lookup(ctx, l.SiteID, l.SiteOwnerID, l.KeyID)
	if err == nil && (actual == nil || actual.UserID != l.UserID || actual.Origin != l.Origin) {
		return nil, ErrConflict
	}
	return actual, err
}

func (s PlatformLinks) List(ctx context.Context, userID string) ([]PlatformLink, error) {
	if s.DB == nil {
		return nil, errUnavailable
	}
	rows, err := s.DB.QueryContext(ctx, "SELECT "+cols+" FROM identity_callkey_links WHERE user_id=$1 ORDER BY origin,key_label,key_id", subject(userID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := []PlatformLink{}
	for rows.Next() {
		l, err := scan(rows)
		if err != nil {
			return nil, err
		}
		links = append(links, *l)
	}
	return links, rows.Err()
}

func (s PlatformLinks) ByID(ctx context.Context, siteOwner, linkID string) (*PlatformLink, error) {
	if s.DB == nil {
		return nil, errUnavailable
	}
	return scan(s.DB.QueryRowContext(ctx, "SELECT "+cols+" FROM identity_callkey_links WHERE site_owner_id=$1 AND link_id=$2", siteOwner, linkID))
}

func (s PlatformLinks) Unlink(ctx context.Context, userID, linkID string) error {
	if s.DB == nil {
		return errUnavailable
	}
	// Borrow this transaction for the advisory gates so even a small direct
	// connection pool can commit the removal without waiting for a second slot.
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var keyID string
	err = tx.QueryRowContext(ctx, "SELECT key_id FROM identity_callkey_links WHERE user_id=$1 AND link_id=$2", subject(userID), linkID).Scan(&keyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	keys := []string{OwnerGate(userID), "calls.key." + keyID}
	sort.Strings(keys)
	release, err := memql.AcquireWriteGates(gatecontext.WithTransaction(ctx, s.DB, tx), s.DB, keys...)
	if err != nil {
		return err
	}
	defer release()
	_, err = tx.ExecContext(ctx, "DELETE FROM identity_callkey_links WHERE user_id=$1 AND link_id=$2", subject(userID), linkID)
	if err != nil {
		return err
	}
	return tx.Commit()
}
