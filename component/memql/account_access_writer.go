package memql

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/provenance"
	"github.com/znasllc-io/memql/core/common"
)

// accountAccessEngineActor is the createdBy of a row the engine writes through
// accountAccessWriter with no acting person.
const accountAccessEngineActor = "system:account-access"

// accountAccessWriter is the closed transaction writer of account access.
// It is a type rather than two closures inside changeAccountAccess so that a
// writer other than the builtin (the client approval boundary pass, which has
// no acting person) appends through exactly the same path: the same lock-held
// transaction, the same accountAuthorityMutationKey and the same
// clientApprovedBy rule. A second writer with its own copy of these rules is
// the drift this type exists to prevent.
type accountAccessWriter struct {
	e       *MemQLEngine
	tx      bun.Tx
	s       *accountAccessState
	actor   string // bare user id recorded as the writer; "" for the engine
	written []memorynodes.Node
}

// newAccountAccessWriter returns the context every append must use (it carries
// accountAuthorityMutationKey and the provenance) and the writer. The key is
// what the store reads as "account access management wrote this"; a context
// without it is held to the lifecycle writers' rules.
func (e *MemQLEngine) newAccountAccessWriter(ctx context.Context, tx bun.Tx, s *accountAccessState, actor string, change accountAuthorityMutation, via string) (context.Context, *accountAccessWriter) {
	ctx = context.WithValue(ctx, accountAuthorityMutationKey{}, change)
	origin := provenance.FromContext(ctx)
	if origin.IsZero() {
		origin = provenance.Direct(via)
	}
	ctx = provenance.ContextWithProvenance(ctx, origin.WithVia(via))
	return ctx, &accountAccessWriter{e: e, tx: tx, s: s, actor: actor, written: []memorynodes.Node{}}
}

func (w *accountAccessWriter) appendRow(ctx context.Context, concept, id string, payload map[string]any) error {
	// This is a closed transaction writer. It cannot re-enter executeWrite
	// on another connection without losing atomic ownership transfer and
	// batch rollback. Operations compose these payloads after current
	// account authority checks; no caller can choose a concept or raw payload.
	switch concept {
	case conceptAccount, conceptIdentityUser, conceptIdentityGroup, conceptIdentityGroupMembership, "v1:identity:invitation":
	case conceptIdentityAuditEvent:
		// The audit row of an operation that records itself in its own
		// transaction (the change of a client account's owner,
		// account_owner_change.go; the placement of a person in no account,
		// account_placement.go), so the act and its record commit together
		// or not at all, which a write through createAuditEvent on another
		// connection could not promise. The engine composes that payload too.
	default:
		return errors.New("account_access_concept_refused")
	}
	meta, err := w.e.concepts.Get(concept)
	if err != nil {
		return err
	}
	prior, _, err := authorityRow(ctx, w.tx, concept, id)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if !now.After(prior.CreatedAt) {
		now = prior.CreatedAt.Add(time.Microsecond)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var normalized map[string]any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return err
	}
	// The row's createdBy is never empty (memorynodes refuses a write with no
	// actor), so an engine write (w.actor "", the creator's place) is recorded
	// as accountAccessEngineActor. Only createdBy: addedBy, removedBy and
	// clientApprovedBy keep w.actor, where empty means "no person did this".
	createdBy := w.actor
	if createdBy == "" {
		createdBy = accountAccessEngineActor
	}
	params := memorynodes.CreateParams{Actor: createdBy, ID: BareShortId(id), Payload: normalized, Clock: func() time.Time { return now }}
	if w.e.metadataCollector != nil {
		params.Metadata = w.e.metadataCollector.Collect(ctx)
	}
	node, err := meta.Create(ctx, &bunStore{db: w.tx}, params)
	if err != nil {
		return err
	}
	w.written = append(w.written, node)
	row := memorynodes.MemoryNode{ID: node.ID, Concept: node.Concept, CreatedAt: node.CreatedAt, Payload: node.Payload}
	s := w.s
	switch concept {
	case conceptAccount:
		s.account = row
	case conceptIdentityUser:
		s.users[BareShortId(id)] = row
	case conceptIdentityGroupMembership:
		s.members[BareShortId(id)] = row
	case conceptIdentityGroup:
		s.groups[BareShortId(id)] = row
	case "v1:identity:invitation":
		s.invitations[BareShortId(id)] = row
	}
	return nil
}

// writeMember appends one membership version. origin is written as given.
//
// On the account's own group of a client account it also decides
// clientApprovedBy, the evidence that places a primary person in that account
// (client approval design, "Being in a client account"):
//   - a removal deletes it: a removed membership approves nothing, and a later
//     re-add has to be approved again by whoever re-adds;
//   - "added" records the writer only when the writer is someone else, in the
//     account, at Admin or above and strictly above the role given -- judged
//     by inAccount, the role the ACCOUNT gave them. Since Task B4 account
//     access management lets only such a manager change a client account's
//     people, so its members changes are approvals. One write still reaches
//     here as "added" without one: the primary owner's replacement of the
//     owner from outside the account (applyOwnerChange, the new owner's
//     Developer row), which is authority over the account, not its consent.
//     Such a write over a row the account already counted keeps that row's
//     approval and counted origin when it does not raise the role, and
//     otherwise leaves the row uncounted (see keeps below);
//   - any other origin deletes it, because transfer, boundary and creator
//     place by their origin and need no approver. So does invitation, the
//     place an accepted invitation that names a role in the account writes
//     as its inviter (account_invitation_accept.go): its invitee is a client's
//     own person, whom any active row places, and the inviter's authority was
//     judged where the invitation was issued and again where it is placed
//     (issuerMayPlace), not recorded here as the account's approval.
//
// The primary account is outside this rule: primary staff are in it by their
// cluster role.
func (w *accountAccessWriter) writeMember(ctx context.Context, groupID, userID string, next auth.AccountRole, remove bool, apps any, origin string) error {
	s := w.s
	accountID := BareShortId(s.account.ID)
	memberID := groupID + "-" + userID
	p := accountRowPayload(s.members[memberID])
	if p == nil {
		p = map[string]any{}
	}
	p["groupId"], p["userId"], p["accountId"] = conceptIdentityGroup+":"+groupID, conceptIdentityUser+":"+userID, conceptAccount+":"+accountID
	p["ownerUserId"], p["origin"], p["status"], p["addedBy"] = "", origin, "active", w.actor
	if remove {
		p["status"], p["removedAt"], p["removedBy"] = "removed", time.Now().UTC().Format(time.RFC3339Nano), w.actor
	} else {
		delete(p, "removedAt")
		delete(p, "removedBy")
	}
	if groupID == "acct-"+accountID && next != "" {
		p["organizationRole"] = string(next)
	}
	if apps != nil {
		p["allowedApps"] = apps
	}
	if groupID == "acct-"+accountID && accountID != "self" {
		stored := accountRowPayload(s.members[memberID])
		approves := !remove && origin == "added" && w.actor != "" && w.actor != BareShortId(userID) &&
			auth.MayManageAccountMember(s.inAccount(w.actor), "", next)
		// keeps: a write the writer cannot approve, over a row the account had
		// already counted, that does not raise the role. An approval is the
		// account's decision and lasts until somebody removes the person, so a
		// write from outside it (the primary owner's replacement of the owner)
		// must not end it -- and must not widen it either, which is why a
		// raised role falls through to deletion. A write that passes no new
		// role arrives here with the stored role and qualifies.
		// TestAnOutsideEditKeepsThePreviousOwnersPlace drives this directly.
		keeps := !remove && !approves && origin == "added" &&
			stringFromAny(stored["status"]) == "active" &&
			membershipPlaces(stored, userID, true) &&
			auth.AccountRoleRank(next) <= auth.AccountRoleRank(membershipAccountRole(stored))
		switch {
		case approves:
			p["clientApprovedBy"] = w.actor
		case keeps:
			if approver, present := stored["clientApprovedBy"]; present {
				p["clientApprovedBy"] = approver
			} else {
				delete(p, "clientApprovedBy")
			}
			switch storedOrigin := stringFromAny(stored["origin"]); storedOrigin {
			case membershipOriginTransfer, membershipOriginBoundary, membershipOriginCreator:
				p["origin"] = storedOrigin
			}
		default:
			delete(p, "clientApprovedBy")
		}
	}
	return w.appendRow(ctx, conceptIdentityGroupMembership, memberID, p)
}

// announceAccountAccessWrites runs after the transaction commits: cache
// invalidation, NotifyWrite and the graph events for every written node. It
// must not run before the commit: a reader woken by the eviction or the event
// (on this node, or on a sibling through the broadcast) would re-read and
// cache rows the transaction had not yet made visible.
func (e *MemQLEngine) announceAccountAccessWrites(ctx context.Context, actor string, written []memorynodes.Node) {
	for _, node := range written {
		e.InvalidateCacheForConcept(node.Concept)
		common.NotifyWrite(ctx, node.Concept, node.ID)
		if !e.withholdGraphWriteEvent(node.Concept) {
			var payload map[string]any
			_ = json.Unmarshal(node.Payload, &payload)
			envelope := map[string]any{"id": node.ID, "nodeId": node.ID, "concept": node.Concept, "actor": actor, "nodeType": node.Type, "payload": payload, "createdAt": eventVersionTime(node.CreatedAt), "firstVersion": false}
			for key, value := range payload {
				if _, reserved := envelope[key]; !reserved {
					envelope[key] = value
				}
			}
			e.publishGraphWriteEvent(ctx, events.BuildTopicWithConcept(events.TopicGraphNodeCreated, node.Concept), events.KindNodeCreated, envelope, actor)
		}
	}
}
