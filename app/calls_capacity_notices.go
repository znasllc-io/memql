package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/emailsender"
	"github.com/znasllc-io/memql/integrations/calls"
)

// calls_capacity_notices.go -- hands the calls integration what mails the owner's capacity
// notices (design 2026-11-30-calls-capacity.md, plan task E11; docs/public/operate/calls.md,
// "Capacity notices").
//
// # Why it is wired here
//
// integrations/calls decides what is owed, claims it once across replicas and stages the
// Discord post; component/identity/emailsender holds the one path this repository mails
// through. Neither may import the other, so the integration takes a function and this is where
// a mail sender can be reached (the same meeting point as vendor_key_notices.go).
//
// # Who is mailed
//
// The person the primary account NAMES as its owner and who is an active user holding the owner
// role (MemQLEngine.NamedPrimaryOwner), and nobody else: not "every owner-role user" (a test or
// a long-lived installation can hold several) and not a cluster operator. With none named, or no
// address on that person, the notifier answers calls.ErrNoCapacityNoticeRecipient and the
// integration SETTLES the notice with nothing sent instead of asking again every five minutes.
//
// Regression tests: calls_capacity_notices_wiring_test.go.

// wireCapacityNotices installs the notifier on the REGISTERED calls integration, never on a
// second one: capability dispatch goes through the instance the registry built.
func (a *App) wireCapacityNotices() {
	integration, ok := a.engine.IntegrationByName("calls").(*calls.Integration)
	if !ok {
		if a.Logger != nil {
			a.Logger.Debug("calls capacity notices not wired: the calls plug-in did not materialize")
		}
		return
	}
	integration.SetCapacityNotifier(a.sendCapacityNotice)
}

// sendCapacityNotice mails one notice to the named primary owner. An error other than
// ErrNoCapacityNoticeRecipient means nothing was sent and the notice is tried again later.
func (a *App) sendCapacityNotice(ctx context.Context, n calls.CapacityNotice) error {
	if a == nil || a.engine == nil {
		return fmt.Errorf("calls: no engine on this node, so no capacity notice could be sent")
	}
	ownerID, err := a.engine.NamedPrimaryOwner(ctx)
	if err != nil {
		return fmt.Errorf("calls: read the primary owner for a capacity notice: %w", err)
	}
	if ownerID == "" {
		return calls.ErrNoCapacityNoticeRecipient
	}
	store := &identity.Store{Engine: a.engine, Logger: a.Logger}
	user, err := store.LookupUserById(ctx, ownerID)
	if err != nil {
		return fmt.Errorf("calls: read the primary owner for a capacity notice: %w", err)
	}
	if user == nil || strings.TrimSpace(user.PrimaryEmail) == "" {
		return calls.ErrNoCapacityNoticeRecipient
	}
	var cfg identity.Config
	if row, err := store.ReadClusterSettings(ctx); err == nil && row != nil {
		cfg.BrandName = row.BrandName
	}
	return emailsender.New(a.engine, a.Logger, cfg).SendCapacityNotice(ctx, user.PrimaryEmail, n.Subject, n.Body)
}
