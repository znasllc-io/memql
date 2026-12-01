package calls

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// transcript_consent_db_test.go -- Task E3 of the call transcripts build (design record
// 2026-11-29-transcripts.md, sections 2, 7 and 10, and decision 3): every join into a
// transcribed call carries the transcript agreement and is refused before anything is
// written without it; the seat records the version its join carried; an agent carries the
// declaration its human-approved grant holds; and the Callkey of every admitted seat is
// recorded as a reader of the transcript under the room gate, on whichever replica admits.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure.

const transcriptNoticeVersion = "2026-11-30"

// agreed is the confirmation of a person who ticked the transcript agreement.
var agreed = callrules.Confirmation{Adult: true, NoMinors: true, Terms: confirmed.Terms, Transcript: transcriptNoticeVersion}

// transcribedFixture is a commerce world whose host key is verified and whose site has
// processing on, so it can quote a transcribed call. The commerce envelope lasts long
// enough for a booking an hour out to open.
func transcribedFixture(t *testing.T, name string) (*callWorld, accountTestKey) {
	t.Helper()
	cw, k, c := commerceFixture(t, name)
	if cw == nil {
		return nil, k
	}
	c.ValidUntil = cw.clock.Now().Add(4 * time.Hour)
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	t.Cleanup(func() {
		for _, site := range cw.sites {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?)", bun.In([]string{transcriptStateConcept, agentAdmissionConcept})).
				Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
		}
	})
	return cw, k
}

// transcribedQuoteID quotes an Insights call of six people for thirty minutes, transcribed
// or not.
func transcribedQuoteID(t *testing.T, cw *callWorld, k accountTestKey, transcription bool) string {
	t.Helper()
	out := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 6, DurationMinutes: 30, Insights: true, Transcription: transcription})
	require.Equal(t, transcription, out.Quote.Transcription)
	return out.Quote.QuoteID
}

// transcribedCall is a transcribed call its host started with the agreement, and the
// host's session as it now stands, seated in it.
func transcribedCall(t *testing.T, cw *callWorld, k accountTestKey, nonce string) (callrules.Session, callrules.StartResult) {
	t.Helper()
	ctx := context.Background()
	started, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{QuoteID: transcribedQuoteID(t, cw, k, true), IdempotencyKey: nonce, Name: "Host", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, started.Join.Outcome, "the host was not admitted: %+v", started.Join)
	host, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
	require.NoError(t, err)
	return host, started
}

// joinWrites counts every stored version of the rows a join or an opening writes on this
// test's site: sessions, keys, seats, queue entries, rooms, bookings and transcript states.
// A refusal before the first write leaves it unchanged, a new version of the room (its
// join count) included.
func joinWrites(t *testing.T, cw *callWorld) int {
	t.Helper()
	return stateWhere(t, cw.db, `concept IN (?) AND payload->>'siteId' = ?`,
		bun.In([]string{sessionConcept, keyConcept, seatConcept, queueEntryConcept, roomConcept, scheduledCallConcept, transcriptStateConcept}), siteConcept+":"+cw.site).Versions
}

// seatNotice is the transcript notice version a seat recorded at its latest join.
func seatNotice(cw *callWorld, seatID string) string {
	return rowString(cw.row(seatConcept, seatID), "transcriptNotice")
}

// approvedGuestAgent is a guest agent's join request into a call after its host approved
// the agent's review request: the request the agent sends to take its seat.
func approvedGuestAgent(t *testing.T, cw *callWorld, host callrules.Session, token string, room callrules.StartResult, nonce string) callrules.AgentRequest {
	t.Helper()
	ctx := context.Background()
	pending := requestGuestAgent(t, cw, token, room, nonce)
	view, err := cw.svc.SessionCall(ctx, host)
	require.NoError(t, err)
	digest := ""
	for _, p := range view.PendingAgents {
		if p.RequestID == pending.RequestID {
			digest = p.ReviewDigest
		}
	}
	require.NotEmpty(t, digest, "the host was not shown the agent's request")
	require.NoError(t, cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: "agent_approve", RequestID: pending.RequestID, ReviewDigest: digest}))
	return callrules.AgentRequest{Action: "guest_join", GuestToken: room.Call.GuestToken, CallID: pending.CallID, RequestID: pending.RequestID, IdempotencyKey: nonce + "-join", Acceptance: acceptedAgent(t, cw, token)}
}

// guestAgentGrant is an approved grant for another account's agent to join calls as a
// guest, carrying the transcript declaration when notice is not empty.
func guestAgentGrant(t *testing.T, cw *callWorld, owner accountTestKey, notice string) (string, string) {
	t.Helper()
	grant := delegationTestRequest(cw)
	grant.Scopes = []string{"read", "join"}
	grant.Purpose = "Participate as an assistant in the approved discussion"
	grant.TranscriptNotice = notice
	return delegationTestGrant(t, cw, owner, grant)
}

// TestTranscribedJoinRequiresAgreement: design section 2, "Everyone, every join". A join
// into a transcribed call that does not carry the agreement is refused
// transcription_consent_required before any session, key, seat, queue entry, room or
// booking row is written (a new room version, the join count, included) and before a
// media room is placed; resubmitted with it, the join goes through and the seat records
// the version it carried. The guest's link join, the host's start and rejoin, a history
// join and a booking guest's first join alike.
func TestTranscribedJoinRequiresAgreement(t *testing.T) {
	t.Run("host start", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agree-start")
		if cw == nil {
			return
		}
		ctx := context.Background()
		body := callrules.StartBody{QuoteID: transcribedQuoteID(t, cw, k, true), IdempotencyKey: "transcript-agree-start-0001", Name: "Host", Confirm: confirmed}
		before, placed := joinWrites(t, cw), len(cw.media.rooms())
		_, err := cw.svc.Start(ctx, *k.result.Session, body)
		requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Equal(t, before, joinWrites(t, cw), "a refused start writes nothing")
		require.Len(t, cw.media.rooms(), placed, "a refused start places no media room")
		// The client resubmits the same start, with the agreement.
		body.Confirm = agreed
		started, err := cw.svc.Start(ctx, *k.result.Session, body)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, started.Join.Outcome)
		host, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
		require.NoError(t, err)
		require.Equal(t, transcriptNoticeVersion, seatNotice(cw, host.SeatID))
	})

	t.Run("guest link join", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agree-guest")
		if cw == nil {
			return
		}
		ctx := context.Background()
		_, started := transcribedCall(t, cw, k, "transcript-agree-guest-0001")
		before := joinWrites(t, cw)
		res, out, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Guest", Confirm: confirmed})
		requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Empty(t, out.Token, "a refused first join hands out no session")
		require.Equal(t, before, joinWrites(t, cw), "a refused join writes nothing, the room's join count included")
		res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Guest", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Equal(t, transcriptNoticeVersion, seatNotice(cw, guest.SeatID))
	})

	t.Run("host rejoin", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agree-rejoin")
		if cw == nil {
			return
		}
		ctx := context.Background()
		host, _ := transcribedCall(t, cw, k, "transcript-agree-rejoin-0001")
		before := joinWrites(t, cw)
		res, _, err := cw.svc.Join(ctx, cw.ref, &host, callrules.JoinBody{Name: "Host", Confirm: confirmed})
		requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Equal(t, before, joinWrites(t, cw), "a refused rejoin writes nothing")
		res, back, err := cw.svc.Join(ctx, cw.ref, &host, callrules.JoinBody{Name: "Host", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Equal(t, host.SeatID, back.SeatID)
		require.Equal(t, transcriptNoticeVersion, seatNotice(cw, host.SeatID))
	})

	t.Run("history join", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agree-history")
		if cw == nil {
			return
		}
		ctx := context.Background()
		host, _ := transcribedCall(t, cw, k, "transcript-agree-history-0001")
		page := completeHistory(t, cw, host)
		require.Len(t, page.Calls, 1)
		// A fresh passkey sign-in returns to the call from History.
		signed, err := accountAssert(t, cw, k, "", "login", "")
		require.NoError(t, err)
		fresh := *signed.Session
		before := joinWrites(t, cw)
		res, _, err := cw.svc.Join(ctx, cw.ref, &fresh, callrules.JoinBody{HistoryID: page.Calls[0].ID, Name: "Returned", Confirm: confirmed})
		requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Equal(t, before, joinWrites(t, cw), "a refused history join writes nothing, the recovered seat included")
		res, back, err := cw.svc.Join(ctx, cw.ref, &fresh, callrules.JoinBody{HistoryID: page.Calls[0].ID, Name: "Returned", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Equal(t, host.SeatID, back.SeatID)
		require.Equal(t, transcriptNoticeVersion, seatNotice(cw, host.SeatID))
	})

	t.Run("booking guest first join", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agree-booking")
		if cw == nil {
			return
		}
		ctx := context.Background()
		booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(time.Hour), Minutes: 30, Title: "Transcribed", QuoteID: transcribedQuoteID(t, cw, k, true), IdempotencyKey: "transcript-agree-book-0001"})
		require.NoError(t, err)
		cw.advanceTo(booked.Start)
		before, placed := joinWrites(t, cw), len(cw.media.rooms())
		res, out, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: booked.GuestToken, Name: "Booked guest", Confirm: confirmed})
		requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Empty(t, out.Token)
		require.Equal(t, before, joinWrites(t, cw), "a refused first join opens no room and writes nothing")
		require.Len(t, cw.media.rooms(), placed, "a refused first join places no media room")
		res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: booked.GuestToken, Name: "Booked guest", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeWait, res.Outcome, "a booked call opens locked, its guest waiting for the host")
		require.Equal(t, transcriptNoticeVersion, seatNotice(cw, guest.SeatID))
	})
}

// TestTranscribedRejoinAsksAgain: the version a seat recorded at an earlier join is not an
// agreement to this one. A rejoin on the seat it holds, and a return after leaving, are
// refused without the agreement, writing nothing.
func TestTranscribedRejoinAsksAgain(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-rejoin")
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, started := transcribedCall(t, cw, k, "transcript-rejoin-0001")
	link := started.Call.GuestToken
	_, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: link, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, transcriptNoticeVersion, seatNotice(cw, guest.SeatID))

	before := joinWrites(t, cw)
	res, _, err := cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Name: "Guest", Confirm: confirmed})
	requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
	require.Equal(t, before, joinWrites(t, cw), "a refused rejoin writes nothing")

	require.NoError(t, cw.svc.Leave(ctx, guest))
	before = joinWrites(t, cw)
	res, _, err = cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Token: link, Name: "Guest", Confirm: confirmed})
	requireRefused(t, res, err, callrules.ErrInvalid, "transcription_consent_required")
	require.Equal(t, before, joinWrites(t, cw), "a refused return writes nothing")
	res, back, err := cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Token: link, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.Equal(t, guest.SeatID, back.SeatID, "a return takes the same seat")
	require.Equal(t, transcriptNoticeVersion, seatNotice(cw, guest.SeatID))
}

// TestUntranscribedCallAsksNothing: a call that is not transcribed -- an Insights call
// without transcription, or a legacy call with no configuration -- asks for no agreement,
// writes no transcript state, and records no notice version even when a page sends one
// (the seat's transcriptNotice is empty when the call was not transcribed at that join).
func TestUntranscribedCallAsksNothing(t *testing.T) {
	t.Run("insights call", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-none")
		if cw == nil {
			return
		}
		ctx := context.Background()
		started, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{QuoteID: transcribedQuoteID(t, cw, k, false), IdempotencyKey: "transcript-none-0001", Name: "Host", Confirm: confirmed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, started.Join.Outcome)
		res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Guest", Confirm: confirmed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Empty(t, seatNotice(cw, guest.SeatID))
		res, eager, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Eager", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Empty(t, seatNotice(cw, eager.SeatID), "an agreement to a call that is not transcribed is not recorded")
		require.Nil(t, mustTranscriptState(t, cw, started.Call.ID), "an untranscribed call has no transcript state")
	})

	t.Run("legacy call", func(t *testing.T) {
		cw := newCallWorld(t, "transcript-none-legacy", 20)
		if cw == nil {
			return
		}
		_, started := cw.started("Host")
		res, guest, err := cw.join(started.Call.GuestToken, "Guest")
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Empty(t, seatNotice(cw, guest.SeatID))
		require.Nil(t, mustTranscriptState(t, cw, started.Call.ID))
	})
}

// TestStoppedTranscriptionAsksNothing: design section 1, "Later joiners see no agreement
// step". Once the transcript is stopped nobody is transcribed, so a later join -- a new
// guest, the host's rejoin -- carries no agreement, records none, and does not restart
// transcription. A seat admitted after the stop is still in the call, so its Callkey is a
// reader.
func TestStoppedTranscriptionAsksNothing(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-stopped")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-stopped-0001")
	st := mustTranscriptState(t, cw, started.Call.ID)
	require.NotNil(t, st)
	st.Status, st.StoppedAt = "stopped", cw.clock.Now()
	st.recomputeDue(nil)
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))

	res, later, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Later", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.Empty(t, seatNotice(cw, later.SeatID), "a join after the stop agreed to nothing")
	res, _, err = cw.svc.Join(ctx, cw.ref, &host, callrules.JoinBody{Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.Empty(t, seatNotice(cw, host.SeatID), "the host's rejoin after the stop records that it agreed to nothing")
	after := mustTranscriptState(t, cw, started.Call.ID)
	require.Equal(t, "stopped", after.Status, "a rejoin does not restart transcription")
	require.Contains(t, after.Readers, later.KeyID, "a seat admitted after the stop is in the call, so its Callkey reads the transcript")
}

// TestDelegatedAgentNeedsTheDeclaration: design section 2, "Agents". A delegated start,
// schedule or join into a transcribed call, and a guest agent's join into one, is refused
// transcription_consent_required unless the human-approved grant carries the transcript
// declaration (DelegationRequest.TranscriptNotice); nothing is reserved, booked, seated or
// spent for a refusal. A grant with it is admitted, and the agent's seat records the
// version. The declaration is the approving person's: approving a proposal without it
// leaves the grant without it, whatever the proposal named.
func TestDelegatedAgentNeedsTheDeclaration(t *testing.T) {
	t.Run("start schedule and join", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agent-host")
		if cw == nil {
			return
		}
		cleanupDelegationTestRows(t, cw)
		ctx := context.Background()
		quote := func(credential string) string {
			t.Helper()
			quoted, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, credential, callrules.AgentRequest{Action: "quote", ParticipantLimit: 2, DurationMinutes: 60, Insights: true, Transcription: true})
			require.NoError(t, err)
			return quoted.(*callrules.CallQuote).QuoteID
		}

		bare, bareID := delegationTestGrant(t, cw, k, delegationTestRequest(cw))
		// The agent's first request opens its delegation session; quoting is that request.
		startQuote, bookQuote := quote(bare), quote(bare)
		before, placed := joinWrites(t, cw), len(cw.media.rooms())
		_, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, bare, callrules.AgentRequest{Action: "start", IdempotencyKey: "transcript-agent-start-0001", QuoteID: startQuote, Name: "Assistant"})
		requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")
		_, err = delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, bare, callrules.AgentRequest{Action: "schedule", IdempotencyKey: "transcript-agent-book-0001", QuoteID: bookQuote, Title: "Agent session", Start: cw.clock.Now().Add(time.Hour)})
		requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Equal(t, before, joinWrites(t, cw), "a refused delegated start or schedule writes nothing")
		require.Len(t, cw.media.rooms(), placed, "a refused delegated start places no media room")
		row, err := cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", bareID)
		require.NoError(t, err)
		require.Empty(t, row.State.Operations, "nothing was reserved for a refused start or schedule")
		require.Empty(t, row.State.Acceptances, "the refusal precedes the agent's acceptance record")

		withNotice := delegationTestRequest(cw)
		withNotice.TranscriptNotice = transcriptNoticeVersion
		agent, agentID := delegationTestGrant(t, cw, k, withNotice)
		booked, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "schedule", IdempotencyKey: "transcript-agent-book-0002", QuoteID: quote(agent), Title: "Agent session", Start: cw.clock.Now().Add(time.Hour)})
		require.NoError(t, err)
		booking := booked.(callrules.ScheduledCall)
		started, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "start", IdempotencyKey: "transcript-agent-start-0002", QuoteID: quote(agent), Name: "Assistant"})
		require.NoError(t, err)
		call := started.(callrules.StartResult)
		require.Equal(t, callrules.OutcomeAdmit, call.Join.Outcome)
		seats := cw.seatsIn(call.Call.ID)
		require.Len(t, seats, 1)
		for _, seat := range seats {
			require.Equal(t, string(callrules.KindAgent), rowString(seat, "kind"))
			require.Equal(t, transcriptNoticeVersion, rowString(seat, "transcriptNotice"))
		}
		state := mustTranscriptState(t, cw, call.Call.ID)
		require.NotNil(t, state)
		require.Equal(t, []string{k.result.Session.KeyID}, state.Readers, "the agent's seat makes the Callkey that delegated it a reader (decision 3)")
		require.Equal(t, []string{agentID}, state.AgentGrants)
		_, err = delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "host", Control: callrules.HostEnd})
		require.NoError(t, err)

		// The person approves a proposal that names the declaration without ticking the
		// agreement: the grant no longer carries it, so the agent cannot join the
		// transcribed booking it made earlier.
		proposal := callrules.AgentProposalRequest{Label: "Changed purpose", Grant: withNotice}
		proposal.Grant.Purpose = "Lead a separately reviewed conversation"
		raw, err := cw.svc.Agent(ctx, cw.ref, agent, callrules.AgentRequest{Action: "proposal", IdempotencyKey: "transcript-agent-prop-0001", Proposal: &proposal})
		require.NoError(t, err)
		p := raw.(callrules.AgentProposal)
		_, err = cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_reject", ProposalID: p.ID, ReviewDigest: p.ReviewDigest, TranscriptNotice: transcriptNoticeVersion})
		require.ErrorIs(t, err, callrules.ErrInvalid, "only an approval carries the agreement")
		_, err = cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: p.ID, ReviewDigest: p.ReviewDigest})
		require.NoError(t, err)
		row, err = cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", agentID)
		require.NoError(t, err)
		require.Empty(t, row.State.Request.TranscriptNotice, "the approving person did not agree")
		cw.advanceTo(booking.Start)
		_, err = delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "join", CallID: booking.ID, Name: "Assistant", IdempotencyKey: "transcript-agent-join-0001"})
		requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")

		// Approved again, this time with the agreement: the agent opens its booking.
		_, err = accountAssert(t, cw, k, k.result.Session.Token, "verify", "")
		require.NoError(t, err)
		proposal.Grant.Purpose = "Lead the reviewed conversation once more"
		raw, err = cw.svc.Agent(ctx, cw.ref, agent, callrules.AgentRequest{Action: "proposal", IdempotencyKey: "transcript-agent-prop-0002", Proposal: &proposal})
		require.NoError(t, err)
		p = raw.(callrules.AgentProposal)
		_, err = cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: p.ID, ReviewDigest: p.ReviewDigest, TranscriptNotice: transcriptNoticeVersion})
		require.NoError(t, err)
		joined, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "join", CallID: booking.ID, Name: "Assistant", IdempotencyKey: "transcript-agent-join-0002"})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, joined.(callrules.JoinResult).Outcome)
		opened, err := cw.svc.store.bookingByID(memql.ContextWithFreshRead(ctx), cw.owner, "", booking.ID)
		require.NoError(t, err)
		require.NotEmpty(t, opened.RoomID)
		for _, seat := range cw.seatsIn(opened.RoomID) {
			require.Equal(t, transcriptNoticeVersion, rowString(seat, "transcriptNotice"))
		}
	})

	t.Run("guest agent", func(t *testing.T) {
		cw, host := transcribedFixture(t, "transcript-agent-guest")
		if cw == nil {
			return
		}
		cleanupDelegationTestRows(t, cw)
		ctx := context.Background()
		owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
		commerceVerified(t, cw, owner)
		bare, _ := guestAgentGrant(t, cw, owner, "")
		agent, _ := guestAgentGrant(t, cw, owner, transcriptNoticeVersion)
		lapsed, _ := guestAgentGrant(t, cw, owner, transcriptNoticeVersion)
		hostSess, room := transcribedCall(t, cw, host, "transcript-agent-guest-0001")

		// A grant without the declaration is refused at its review request (agentRequestJoin),
		// so the host is never asked to review an agent whose join would be refused: no
		// request is recorded and the host has nothing pending.
		_, err := cw.svc.Agent(ctx, cw.ref, bare, callrules.AgentRequest{Action: "request_join", GuestToken: room.Call.GuestToken, Name: "Approved assistant", IdempotencyKey: "transcript-guest-bare-0001"})
		requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")
		j, err := cw.svc.store.agentAdmissions(memql.ContextWithFreshRead(ctx), cw.owner, "", room.Call.ID)
		require.NoError(t, err)
		require.Nil(t, j, "a refused review request records nothing")
		view, err := cw.svc.SessionCall(ctx, hostSess)
		require.NoError(t, err)
		require.Empty(t, view.PendingAgents, "the host has nothing to review")

		// A grant that loses the declaration after its host approved the review (its person
		// approved a proposal without the agreement) is refused at its join, under the room
		// gate and before its one-shot attempt is recorded: no seat, no count, the review not
		// spent.
		join := approvedGuestAgent(t, cw, hostSess, lapsed, room, "transcript-guest-lapse-0001")
		proposal := callrules.AgentProposalRequest{Label: "Changed purpose", Grant: delegationTestRequest(cw)}
		proposal.Grant.Scopes, proposal.Grant.TranscriptNotice = []string{"read", "join"}, transcriptNoticeVersion
		proposal.Grant.Purpose = "Participate in a separately reviewed discussion"
		raw, err := cw.svc.Agent(ctx, cw.ref, lapsed, callrules.AgentRequest{Action: "proposal", IdempotencyKey: "transcript-guest-lapse-prop-01", Proposal: &proposal})
		require.NoError(t, err)
		p := raw.(callrules.AgentProposal)
		_, err = accountAssert(t, cw, owner, owner.result.Session.Token, "verify", "")
		require.NoError(t, err)
		_, err = cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: p.ID, ReviewDigest: p.ReviewDigest})
		require.NoError(t, err)
		join.Acceptance = acceptedAgent(t, cw, lapsed)
		seats, versions := len(cw.seatsIn(room.Call.ID)), cw.versions(roomConcept, room.Call.ID)
		_, err = cw.svc.Agent(ctx, cw.ref, lapsed, join)
		requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")
		require.Len(t, cw.seatsIn(room.Call.ID), seats, "a refused guest agent takes no seat")
		require.Equal(t, versions, cw.versions(roomConcept, room.Call.ID), "a refused guest agent is not counted against the room")
		j, err = cw.svc.store.agentAdmissions(memql.ContextWithFreshRead(ctx), cw.owner, "", room.Call.ID)
		require.NoError(t, err)
		require.Equal(t, "approved", j.find(join.RequestID).Status, "the refusal spent no host review")

		join = approvedGuestAgent(t, cw, hostSess, agent, room, "transcript-guest-note-0001")
		raw, err = cw.svc.Agent(ctx, cw.ref, agent, join)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, raw.(callrules.JoinResult).Outcome)
		found := 0
		for _, seat := range cw.seatsIn(room.Call.ID) {
			if rowString(seat, "kind") == string(callrules.KindAgent) {
				found++
				require.Equal(t, transcriptNoticeVersion, rowString(seat, "transcriptNotice"))
			}
		}
		require.Equal(t, 1, found)
	})
}

// TestBookingOfAnAgentWithoutTheDeclarationRefusesItsOpeners: the final engine review's E3
// row. A transcribed call an agent booked opens only while the agent's grant carries the
// transcript declaration. When an approval since has removed it, a person opening the booking
// is refused agent_transcript_declaration_missing, because the grant lacks the agreement and
// not the person: a guest who agreed is not sent back to the notice, and the refusal comes
// before a media room is placed, so no attempt places one, and before anything is written.
// The agent's own opening is refused transcription_consent_required, its own declaration
// missing. Approved again with the agreement, the booking opens for the guest.
func TestBookingOfAnAgentWithoutTheDeclarationRefusesItsOpeners(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-agent-booking-open")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	grant := delegationTestRequest(cw)
	grant.TranscriptNotice = transcriptNoticeVersion
	agent, agentID := delegationTestGrant(t, cw, k, grant)
	quoted, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "quote", ParticipantLimit: 2, DurationMinutes: 60, Insights: true, Transcription: true})
	require.NoError(t, err)
	booked, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "schedule", IdempotencyKey: "transcript-agent-open-book-01", QuoteID: quoted.(*callrules.CallQuote).QuoteID, Title: "Agent session", Start: cw.clock.Now().Add(time.Hour)})
	require.NoError(t, err)
	booking := booked.(callrules.ScheduledCall)

	// The person approves a proposal without ticking the agreement: the grant loses it.
	approve := func(agreement string, nonce string) {
		t.Helper()
		proposal := callrules.AgentProposalRequest{Label: "Changed purpose", Grant: grant}
		proposal.Grant.Purpose = "Lead the reviewed conversation " + nonce
		raw, err := cw.svc.Agent(ctx, cw.ref, agent, callrules.AgentRequest{Action: "proposal", IdempotencyKey: "transcript-agent-open-" + nonce, Proposal: &proposal})
		require.NoError(t, err)
		p := raw.(callrules.AgentProposal)
		_, err = accountAssert(t, cw, k, k.result.Session.Token, "verify", "")
		require.NoError(t, err)
		_, err = cw.svc.Delegation(ctx, cw.ref, k.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: p.ID, ReviewDigest: p.ReviewDigest, TranscriptNotice: agreement})
		require.NoError(t, err)
		row, err := cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", agentID)
		require.NoError(t, err)
		require.Equal(t, agreement, row.State.Request.TranscriptNotice)
	}
	approve("", "prop-0001")
	cw.advanceTo(booking.Start)

	before, placed := joinWrites(t, cw), len(cw.media.rooms())
	for attempt := range 2 {
		res, out, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: booking.GuestToken, Name: "Booked guest", Confirm: agreed})
		requireRefused(t, res, err, callrules.ErrConflict, "agent_transcript_declaration_missing")
		require.Empty(t, out.Token, "attempt %d", attempt)
		require.Equal(t, before, joinWrites(t, cw), "attempt %d: a refused opening writes nothing", attempt)
		require.Len(t, cw.media.rooms(), placed, "attempt %d: a refused opening places no media room", attempt)
	}
	_, err = delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "join", CallID: booking.ID, Name: "Assistant", IdempotencyKey: "transcript-agent-open-join-01"})
	requireReason(t, err, callrules.ErrInvalid, "transcription_consent_required")
	require.Len(t, cw.media.rooms(), placed, "the agent's own refused opening places no media room")

	approve(transcriptNoticeVersion, "prop-0002")
	res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: booking.GuestToken, Name: "Booked guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeWait, res.Outcome, "approved with the agreement, the booking opens, its guest waiting for the host")
	require.Equal(t, transcriptNoticeVersion, seatNotice(cw, guest.SeatID))
}

// TestReadersAreRecordedAtAdmission: design section 7 and decision 3. The Callkey of every
// seat admitted to a transcribed call becomes a reader, the host's at the call's opening
// included; a seat that only waits in the lobby does not until it is admitted; an admitted
// agent adds the Callkey that delegated it and its grant; a second admission of a Callkey
// already recorded writes nothing; and a reader written on one replica is what another
// replica reads, fresh.
func TestReadersAreRecordedAtAdmission(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-readers")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-readers-0001")
	roomID, link := started.Call.ID, started.Call.GuestToken
	state := mustTranscriptState(t, cw, roomID)
	require.NotNil(t, state, "the host's admission at the opening wrote the transcript state")
	require.Equal(t, "open", state.Status)
	require.Equal(t, []string{host.KeyID}, state.Readers)
	require.Empty(t, state.AgentGrants)
	room, err := cw.svc.store.roomByID(ctx, cw.owner, "", roomID)
	require.NoError(t, err)
	require.True(t, state.OpenedAt.Equal(room.OpenedAt), "the state opens when the room opened: %v, %v", state.OpenedAt, room.OpenedAt)

	// A guest admitted on another replica, which holds none of this one's state; this
	// replica reads the reader it wrote.
	replica := allowanceReplica(t, cw)
	replica.commerce = cw.svc.commerce
	res, guest, err := replica.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: link, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	state = mustTranscriptState(t, cw, roomID)
	require.Equal(t, []string{host.KeyID, guest.KeyID}, state.Readers)

	// A second admission of a recorded Callkey writes nothing: a rejoin on the seat it
	// holds, and a leave and a new admission.
	version := state.Version
	res, _, err = cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.NoError(t, replica.Leave(ctx, guest))
	res, _, err = cw.svc.Join(ctx, cw.ref, &guest, callrules.JoinBody{Token: link, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
	require.True(t, mustTranscriptState(t, cw, roomID).Version.Equal(version), "an admission of a recorded reader wrote the state again")

	// Two guests admitted at the same moment, one on each replica: the room gate puts the
	// two reader writes one after the other, so neither is lost.
	var wg sync.WaitGroup
	both := make([]callrules.Session, 2)
	errs := make([]error, 2)
	for i, svc := range []*Service{cw.svc, replica} {
		wg.Add(1)
		go func(i int, svc *Service) {
			defer wg.Done()
			_, both[i], errs[i] = svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: link, Name: fmt.Sprintf("At once %d", i), Confirm: agreed})
		}(i, svc)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	state = mustTranscriptState(t, cw, roomID)
	require.Equal(t, []string{host.KeyID, guest.KeyID}, state.Readers[:2])
	require.ElementsMatch(t, []string{both[0].KeyID, both[1].KeyID}, state.Readers[2:])

	// An admitted guest agent: the Callkey that delegated it, and its grant.
	owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, owner)
	token, grantID := guestAgentGrant(t, cw, owner, transcriptNoticeVersion)
	raw, err := cw.svc.Agent(ctx, cw.ref, token, approvedGuestAgent(t, cw, host, token, started, "transcript-readers-agent-01"))
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, raw.(callrules.JoinResult).Outcome)
	state = mustTranscriptState(t, cw, roomID)
	require.Len(t, state.Readers, 5)
	require.Equal(t, owner.result.Session.KeyID, state.Readers[4], "the agent's seat records the Callkey that delegated it (decision 3)")
	require.Equal(t, []string{grantID}, state.AgentGrants)

	// A guest who only waits in the lobby is no reader, nor is one a host let past the
	// lock until its own poll admits it -- here, on the other replica.
	require.NoError(t, cw.act(host, callrules.HostLock, ""))
	res, waiter, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: link, Name: "Waiter", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeWait, res.Outcome)
	require.NotContains(t, mustTranscriptState(t, cw, roomID).Readers, waiter.KeyID, "a lobby-only seat is not a reader")
	require.NoError(t, cw.act(host, callrules.HostAdmit, waiter.SeatID))
	require.NotContains(t, mustTranscriptState(t, cw, roomID).Readers, waiter.KeyID)
	in, err := replica.Queue(ctx, waiter)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, in.Outcome)
	require.Contains(t, mustTranscriptState(t, cw, roomID).Readers, waiter.KeyID)
}

// TestTranscriptReaderBoundRefusesBeforeWriting: the reader bound (TranscriptReaderLimit).
// A join whose Callkey would be one reader too many is refused transcript_reader_limit
// before anything is written, rather than admitted with no transcript; a Callkey already
// recorded is still let back in.
func TestTranscriptReaderBoundRefusesBeforeWriting(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-reader-bound")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-reader-bound-0001")
	st := mustTranscriptState(t, cw, started.Call.ID)
	require.NotNil(t, st)
	for i := len(st.Readers); i < callrules.TranscriptReaderLimit; i++ {
		st.Readers = append(st.Readers, fmt.Sprintf("bound-reader-%04d", i))
	}
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))
	before := joinWrites(t, cw)
	res, _, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "One too many", Confirm: agreed})
	requireRefused(t, res, err, callrules.ErrConflict, "transcript_reader_limit")
	require.Equal(t, before, joinWrites(t, cw), "a join past the bound writes nothing")
	res, _, err = cw.svc.Join(ctx, cw.ref, &host, callrules.JoinBody{Name: "Host", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome, "a recorded reader is let back in at the bound")
}

// TestTranscriptReaderBoundLeavesAWaiterWaiting: the reader bound on the poll path (final
// engine review M2). A guest waits behind the call's lock while the transcript fills to its
// reader bound, and the host lets them in: their own poll, which is their admission, is refused
// transcript_reader_limit before anything is written, so the seat stays waiting rather than
// being stored admitted with no pass, and every poll answers the same. Once the transcript has
// room for its Callkey the same seat's poll admits it.
func TestTranscriptReaderBoundLeavesAWaiterWaiting(t *testing.T) {
	cw, k := transcribedFixture(t, "transcript-reader-bound-wait")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := transcribedCall(t, cw, k, "transcript-reader-bound-wait-0001")
	room := started.Call.ID
	require.NoError(t, cw.act(host, callrules.HostLock, ""))
	res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Waiter", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeWait, res.Outcome, "the locked call holds the guest in the lobby")
	st := mustTranscriptState(t, cw, room)
	full := append([]string(nil), st.Readers...)
	for i := len(full); i < callrules.TranscriptReaderLimit; i++ {
		full = append(full, fmt.Sprintf("bound-reader-%04d", i))
	}
	st.Readers = full
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))
	require.NoError(t, cw.act(host, callrules.HostAdmit, guest.SeatID))

	replica := allowanceReplica(t, cw)
	replica.commerce = cw.svc.commerce
	before := joinWrites(t, cw)
	for _, poll := range []struct {
		name string
		svc  *Service
	}{{"the first poll", cw.svc}, {"a later poll, on another replica", replica}} {
		name, svc := poll.name, poll.svc
		_, err = svc.Queue(ctx, guest)
		requireReason(t, err, callrules.ErrConflict, "transcript_reader_limit")
		seat, serr := cw.svc.store.seatByID(memql.ContextWithFreshRead(ctx), cw.owner, "", guest.SeatID)
		require.NoError(t, serr)
		require.Equal(t, seatWaiting, seat.Status, "%s: the seat stays waiting", name)
		require.True(t, seat.JoinedAt.IsZero(), "%s: no admission was written", name)
		require.Equal(t, before, joinWrites(t, cw), "%s: a poll past the bound writes nothing", name)
		require.NotContains(t, mustTranscriptState(t, cw, room).Readers, guest.KeyID, name)
	}

	// The transcript has room for one more Callkey: the waiter's next poll admits it and
	// records it as a reader.
	st = mustTranscriptState(t, cw, room)
	st.Readers = st.Readers[:callrules.TranscriptReaderLimit-1]
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))
	in, err := cw.svc.Queue(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, in.Outcome)
	require.Contains(t, mustTranscriptState(t, cw, room).Readers, guest.KeyID)
}
