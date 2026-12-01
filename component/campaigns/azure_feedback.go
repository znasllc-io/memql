package campaigns

import (
	"context"
	"fmt"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/email"
)

// ApplyAzureDelivery is the native receiver seam, never a public capability.
// The integration has authenticated and correlated the provider report while
// holding its original send receipt. These are mandatory provenance writes;
// no follow-on send, journey, or subscription workflow is started here.
func (w *Worker) ApplyAzureDelivery(ctx context.Context, report email.AzureDeliveryReport) error {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return fmt.Errorf("provider feedback requires internal origin")
	}
	if err := report.Verify(ctx); err != nil {
		return err
	}
	digest := EmailDigest(report.Email)
	if digest == "" || report.OperationID == "" || report.AccountID == "" {
		return fmt.Errorf("provider feedback identity is missing")
	}
	write := func(effect func(context.Context) error) error {
		if err := report.Verify(ctx); err != nil {
			return err
		}
		return detachedWrite(ctx, func(commit context.Context) error { return effect(w.systemActorContext(commit)) })
	}
	system := w.systemActorContext(memql.ContextWithFreshRead(ctx))
	var delivery map[string]any
	var err error
	if report.DeliveryID != "" {
		delivery, err = w.newsletterRow(system, "providerDeliveryById", "deliveryId", report.DeliveryID)
		if err != nil {
			return err
		}
		if delivery == nil {
			// The mailbox is known from the authenticated, correlated report
			// even though its ledger row is not. A permanent failure must be
			// suppressed now: Event Grid stops retrying, and a bounce that waits
			// for a row that never arrives would never be suppressed. The report
			// itself stays retryable so the ledger still catches up.
			if report.Status == "bounced" || report.Status == "suppressed" {
				if err := write(func(commit context.Context) error {
					return w.store.RecordSuppression(commit, digest, "hard_bounce", EmailDomain(report.Email), "", "Azure reported a permanent delivery failure.")
				}); err != nil {
					return err
				}
			}
			return fmt.Errorf("the original campaign delivery is not recorded yet")
		}
		if campaignID := bare(str(delivery, "campaignId")); campaignID != "" {
			if err := report.VerifyGate(ctx, providerLedgerLock(campaignID)); err != nil {
				return err
			}
		}
		if !sameOrganization(str(delivery, "accountId"), report.AccountID) || EmailDigest(str(delivery, "email")) != digest {
			return fmt.Errorf("the provider receipt does not match the campaign delivery")
		}
		if bare(str(delivery, "ownerUserId")) == "" {
			return fmt.Errorf("the original campaign delivery has no owner")
		}
	}
	hard := report.Status == "bounced" || report.Status == "suppressed"
	if hard {
		// The id is the mailbox digest, so the stored list remains private and
		// idempotent. Provider prose is never copied into the shared suppression.
		if err := write(func(commit context.Context) error {
			return w.store.RecordSuppression(commit, digest, "hard_bounce", EmailDomain(report.Email), str(delivery, "campaignId"), "Azure reported a permanent delivery failure.")
		}); err != nil {
			return err
		}
		if delivery != nil {
			eventID := sha256Hex("azure-bounce\x00" + report.OperationID)
			prior, err := w.newsletterRow(system, "providerConsentById", "eventId", eventID)
			if err != nil {
				return err
			}
			if prior == nil {
				values := map[string]any{"eventId": eventID, "emailDigest": digest, "accountId": report.AccountID, "recipientId": str(delivery, "recipientId"), "campaignId": str(delivery, "campaignId"), "occurredAt": report.OccurredAt.UTC().Format(time.RFC3339Nano)}
				if str(delivery, "rowConcept") != "" {
					// A row lane or order message went to a person with no recipient
					// row: its recipient id was minted for that one send and names no
					// audience membership, which is all this field is for. The digest
					// is the subscriber identity; the audit names no membership.
					values["recipientId"] = ""
				}
				if err := write(func(commit context.Context) error {
					// UNATTENDED WORK FOR THE DELIVERY'S ACCOUNT (client
					// approval, Tasks B4 and B9). Nobody is acting here; the
					// server records what the provider said happened to one of
					// the account's rows, and a sender who has since become a
					// Viewer of the account, been removed from it or been
					// deactivated must still get the outcome of what they sent
					// when they could. So the delivery's owner is borrowed
					// through the package's one borrow, marked for
					// report.AccountID (ownerActorContext). That account was
					// checked against the delivery's own account above
					// (sameOrganization), so the mark names the row's account,
					// the server's own word.
					ownerID := bare(str(delivery, "ownerUserId"))
					owner := w.ownerActorContext(commit, ownerID, report.AccountID)
					// This ONE mandatory historical audit then retains the
					// receiver's operator authority, for the SAME person, with
					// attribution borrowed from its fresh, authenticated
					// delivery: the borrowed person may no longer have sending
					// authority, and a Viewer's or a deactivated person's own
					// role would refuse the audit whatever the mark says. The
					// mark holds, because it belongs to the person borrowed and
					// that person is still the actor. It is not Synthetic: that
					// would erase the owner stamp on the newly inserted audit.
					// TestAProviderBounceIsRecordedWhenTheSenderLostTheirPlace.
					claims := map[string]any{"sub": ownerID, "role": "owner"}
					owner = auth.ContextWithClaims(owner, claims)
					owner = auth.ContextWithToken(owner, auth.BuildTokenInfo(claims))
					owner = auth.ContextWithAccess(owner, &auth.AccessContext{UserId: ownerID, Role: auth.RoleOwner})
					return w.newsletterWrite(owner, "recordProviderBounce", values)
				}); err != nil {
					return err
				}
				w.reputation.observe(w.nowUTC(), report.Email, "hard_bounce")
			}
		}
	}
	if delivery == nil {
		return nil
	} // Operational mail retains the provider receipt.
	if str(delivery, "providerStatus") == report.Status && templateTime(delivery["providerAt"]).Equal(report.OccurredAt) {
		return nil
	}
	values := map[string]any{"deliveryId": report.DeliveryID, "providerStatus": report.Status, "providerAt": report.OccurredAt.UTC().Format(time.RFC3339Nano), "versionTime": memql.VersionTimeAfter(templateTime(delivery["createdAt"]), w.nowUTC()).Format(time.RFC3339Nano)}
	if templateTime(delivery["sentAt"]).IsZero() {
		// A delivered report proves the message went, even for a row recorded
		// failed because its submission response was lost.
		if !report.AcceptedAt.IsZero() {
			values["sentAt"] = report.AcceptedAt.UTC().Format(time.RFC3339Nano)
		} else if report.Status == "delivered" && !report.OccurredAt.IsZero() {
			values["sentAt"] = report.OccurredAt.UTC().Format(time.RFC3339Nano)
		}
	}
	if str(delivery, "status") != "sent" && str(delivery, "campaignId") != "" {
		values["providerCountersPending"] = true
	}
	return write(func(commit context.Context) error { return w.newsletterWrite(commit, "recordProviderDelivery", values) })
}

// AzureDeliveryGateKey selects the immutable campaign ledger identity before
// the integration takes receipt + ledger in one transaction. Apply rechecks
// attribution and the exact held key after the receipt has been reread.
func (w *Worker) AzureDeliveryGateKey(ctx context.Context, deliveryID string) (string, error) {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return "", fmt.Errorf("provider coordination requires internal origin")
	}
	row, err := w.newsletterRow(w.systemActorContext(memql.ContextWithFreshRead(ctx)), "providerDeliveryById", "deliveryId", deliveryID)
	if err != nil {
		return "", err
	}
	if row == nil {
		// No ledger row yet means no campaign gate to take. Apply still has
		// to run so a permanent failure is suppressed before it answers that
		// the row is not recorded yet.
		return "", nil
	}
	if campaignID := bare(str(row, "campaignId")); campaignID != "" {
		return providerLedgerLock(campaignID), nil
	}
	return "", nil
}
