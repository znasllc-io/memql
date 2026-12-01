package calls

import (
	"context"
	"encoding/json"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

const bookingPageConcept = "v1:calls:bookingPage"

type bookingPageRow struct {
	KeyID    string
	Version  time.Time
	Settings callrules.BookingPageSettings
}

func (s *Store) readBookingPage(ctx context.Context, site callrules.SiteRef, id string) (*bookingPageRow, error) {
	call, err := langparser.RenderCall("callsBookingPageById", map[string]any{"id": id})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), site.OwnerUserID, site.AccountID, "the booking page", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := rows[0]
	if memql.BareShortId(rowString(row, "siteId")) != site.SiteID {
		return nil, nil
	}
	p := &bookingPageRow{KeyID: memql.BareShortId(rowString(row, "keyId")), Version: rowTime(row, "createdAt")}
	if json.Unmarshal([]byte(rowString(row, "settingsData")), &p.Settings) != nil || p.Settings.PageID != id || p.Settings.Revision < 1 || p.KeyID == "" {
		return nil, accountRefusal("booking_page_unavailable")
	}
	return p, nil
}

func (s *Store) writeBookingPage(ctx context.Context, site callrules.SiteRef, p bookingPageRow, now time.Time) error {
	raw, err := json.Marshal(p.Settings)
	if err != nil || len(raw) > 32768 {
		return callrules.ErrInvalid
	}
	id := p.Settings.PageID
	call, err := langparser.RenderCall("saveCallsBookingPage", map[string]any{"pageId": id, "siteId": site.SiteID, "keyId": p.KeyID, "versionTime": versionStamp(memql.VersionTimeAfter(p.Version, now)), "settingsData": string(raw)})
	fence := absent(bookingPageConcept, id)
	if !p.Version.IsZero() {
		fence = at(bookingPageConcept, id, p.Version)
	}
	return s.writeAs(auth.ContextWithInternalOrigin(ctx), site.OwnerUserID, site.AccountID, fence, "the booking page", call, err)
}
