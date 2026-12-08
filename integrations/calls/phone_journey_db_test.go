package calls

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/telephony"
)

type phoneTestWorld struct {
	cw       *callWorld
	key      accountTestKey
	provider *telephony.FakeProvider
}

func newPhoneTestWorld(t *testing.T) *phoneTestWorld {
	t.Helper()
	cw, key, _ := commerceFixture(t, "phone-journey")
	if cw == nil {
		return nil
	}
	commercePurchase(t, cw, key, "phone-initial-credit")
	provider := telephony.NewFakeProvider()
	provider.Now = cw.clock.Now
	cw.svc.phone = PhoneSettings{Provider: provider, Name: "fake", Simulated: true, MediaServerID: BootstrapMediaServerID}
	return &phoneTestWorld{cw: cw, key: key, provider: provider}
}

func (w *phoneTestWorld) do(req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	w.key.result.Account.AccountID = w.key.result.Account.KeyID
	req.AccountID = w.key.result.Account.KeyID
	answer, err := w.cw.svc.Account(context.Background(), w.cw.ref, w.key.result.Session.Token, &callrules.AccountRequest{Action: "phone", Phone: &req})
	return answer.Phone, err
}
func (w *phoneTestWorld) need(req callrules.PhoneRequest) *callrules.PhoneResult {
	w.cw.t.Helper()
	out, err := w.do(req)
	require.NoError(w.cw.t, err)
	require.NotNil(w.cw.t, out)
	return out
}

func TestPhoneCompleteJourney(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	cw := w.cw
	ctx := context.Background()
	search := w.need(callrules.PhoneRequest{Action: "search", CountryCode: "US", Limit: 1})
	require.Len(t, search.Available, 1)
	address := search.Available[0].E164
	ordered := w.need(callrules.PhoneRequest{Action: "order", E164: address, IdempotencyKey: "phone-order-0001"})
	require.NotNil(t, ordered.Number)
	require.Equal(t, "active", ordered.Number.Status)
	number := *ordered.Number
	require.EqualValues(t, 200, number.ChargedCents)
	account, err := cw.svc.Account(ctx, cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 800, *account.Account.BalanceCents)

	recipient := "+15550100200"
	consent := w.need(callrules.PhoneRequest{Action: "consent_set", E164: recipient, ConsentStatus: "opted_in", Reason: "Approved interview candidate"})
	require.Equal(t, "opted_in", consent.Consent.Status)
	sent := w.need(callrules.PhoneRequest{Action: "message_send", NumberID: number.ID, To: recipient, Text: "Your interview is approved", IdempotencyKey: "phone-message-0001"})
	require.NotNil(t, sent.Message)
	require.Equal(t, "queued", sent.Message.Status)
	messageID := sent.Message.ProviderID
	replayed := w.need(callrules.PhoneRequest{Action: "message_send", NumberID: number.ID, To: recipient, Text: "Your interview is approved", IdempotencyKey: "phone-message-0001"})
	require.Equal(t, messageID, replayed.Message.ProviderID)
	_, err = w.provider.FinalizeMessage(messageID, "delivered", 5100)
	require.NoError(t, err)
	refreshed := w.need(callrules.PhoneRequest{Action: "message_send", NumberID: number.ID, To: recipient, Text: "Your interview is approved", IdempotencyKey: "phone-message-0001"})
	require.Equal(t, "delivered", refreshed.Message.Status)
	require.EqualValues(t, 1, refreshed.Message.ChargedCents)

	inbound, err := w.provider.ReceiveMessage(number.ProviderID, recipient, "HELP", nil)
	require.NoError(t, err)
	outcome, err := cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "message.received", Message: &inbound})
	require.NoError(t, err)
	require.Equal(t, "applied", outcome)
	stopped, err := w.provider.ReceiveMessage(number.ProviderID, recipient, "STOP", nil)
	require.NoError(t, err)
	_, err = cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "message.received", Message: &stopped})
	require.NoError(t, err)
	_, err = w.do(callrules.PhoneRequest{Action: "message_send", NumberID: number.ID, To: recipient, Text: "This must not send", IdempotencyKey: "phone-message-stop-01"})
	require.ErrorContains(t, err, "phone_consent_required")
	started, err := w.provider.ReceiveMessage(number.ProviderID, recipient, "START", nil)
	require.NoError(t, err)
	_, err = cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "message.received", Message: &started})
	require.NoError(t, err)

	call := w.need(callrules.PhoneRequest{Action: "call_start", NumberID: number.ID, To: recipient, MaxMinutes: 10, IdempotencyKey: "phone-call-00001"})
	require.NotNil(t, call.Call)
	require.NotNil(t, call.Media)
	require.Equal(t, "dialing", call.Call.Status)
	require.NotEmpty(t, call.Media.Pass)
	grants, _ := verifyPass(t, call.Media.Pass, testMediaConfig().APIKey, testMediaConfig().APISecret)
	require.Equal(t, []string{"microphone"}, grants.Video.CanPublishSources)
	require.False(t, grants.Video.RoomAdmin)
	_, err = w.provider.AnswerCall(call.Call.ProviderID)
	require.NoError(t, err)
	cw.clock.Advance(90 * time.Second)
	w.provider.Now = cw.clock.Now
	ended := w.need(callrules.PhoneRequest{Action: "call_end", CallID: call.Call.ID, IdempotencyKey: "phone-call-end-0001"})
	require.Equal(t, "ended", ended.Call.Status)
	require.EqualValues(t, 4, ended.Call.ChargedCents)
	require.NotEmpty(t, cw.media.deletions())

	incomingCall, err := w.provider.ReceiveCall(number.ProviderID, recipient, "phone-inbound-"+cw.suffix)
	require.NoError(t, err)
	mediaEvent := mediaEvent{Kind: eventParticipantJoined, Room: incomingCall.RoomName, Identity: incomingCall.Identity, SIP: true, At: cw.clock.Now(), Attributes: map[string]string{"sip.callID": incomingCall.ProviderID, "sip.phoneNumber": recipient, "sip.trunkPhoneNumber": number.E164, "sip.callStatus": "ringing"}}
	outcome, handled, err := cw.svc.applyPhoneMediaEvent(ctx, mediaEvent)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, "applied", outcome)
	beforeJoin := w.need(callrules.PhoneRequest{Action: "snapshot"})
	inboundID := ""
	for _, candidate := range beforeJoin.Calls {
		if candidate.Direction == "inbound" && candidate.Status == "ringing" {
			inboundID = candidate.ID
		}
	}
	require.NotEmpty(t, inboundID, "calls: %+v", beforeJoin.Calls)
	joined := w.need(callrules.PhoneRequest{Action: "call_join", CallID: inboundID})
	require.NotNil(t, joined.Media)
	require.Equal(t, "active", joined.Call.Status)
	mediaEvent.Kind = eventParticipantLeft
	mediaEvent.At = cw.clock.Now().Add(time.Second)
	_, handled, err = cw.svc.applyPhoneMediaEvent(ctx, mediaEvent)
	require.NoError(t, err)
	require.True(t, handled)

	portDetails := &callrules.PhonePortDetails{AccountHolder: "Example Person", AuthorizedPerson: "Example Person", AccountNumber: "carrier-account", PIN: "1234", StreetAddress: "1 Main St", Locality: "Town", CountryCode: "US"}
	port := w.need(callrules.PhoneRequest{Action: "port_create", E164: "+15550100300", Details: portDetails, IdempotencyKey: "phone-port-00001"})
	require.NotNil(t, port.Port)
	require.Equal(t, "draft", port.Port.Status)
	submitted := w.need(callrules.PhoneRequest{Action: "port_submit", PortID: port.Port.ID, IdempotencyKey: "phone-port-submit-1"})
	require.Equal(t, "in-process", submitted.Port.Status)
	require.NoError(t, w.provider.CompletePort(port.Port.ProviderID))
	require.NoError(t, cw.svc.reconcilePhone(ctx))
	snapshot := w.need(callrules.PhoneRequest{Action: "snapshot"})
	foundPorted := false
	for _, candidate := range snapshot.Numbers {
		if candidate.E164 == "+15550100300" {
			foundPorted = true
			require.Equal(t, "active", candidate.Status)
		}
	}
	require.True(t, foundPorted)
	serialized, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), "carrier-account")
	require.NotContains(t, string(serialized), `"pin"`)
	for _, row := range cw.rowsOf(phoneRecordConcept) {
		if row["kind"] == "port" {
			require.NotContains(t, row["stateData"], "1234")
			require.NotContains(t, row["stateData"], "carrier-account")
		}
	}

	released := w.need(callrules.PhoneRequest{Action: "release", NumberID: number.ID, IdempotencyKey: "phone-release-0001"})
	require.Equal(t, "released", released.Number.Status)
	_, err = w.do(callrules.PhoneRequest{Action: "call_start", NumberID: number.ID, To: recipient, IdempotencyKey: "phone-released-call-1"})
	require.ErrorContains(t, err, "phone_number_not_active")
}

func TestPhoneRefusesExtraAuthorityAndUncertainDuplicate(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	_, err := w.do(callrules.PhoneRequest{Action: "order", E164: "+15550100000", IdempotencyKey: "phone-extra-field", To: "+15550100200"})
	require.ErrorIs(t, err, callrules.ErrInvalid)
	search := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	w.provider.FailNext("OrderNumber", telephony.Uncertain(context.DeadlineExceeded))
	_, err = w.do(callrules.PhoneRequest{Action: "order", E164: search.Available[0].E164, IdempotencyKey: "phone-uncertain-01"})
	require.Error(t, err)
	require.True(t, telephony.IsUncertain(err))
	_, err = w.do(callrules.PhoneRequest{Action: "order", E164: "+15550100999", IdempotencyKey: "phone-uncertain-01"})
	require.ErrorIs(t, err, callrules.ErrConflict)
	w.cw.clock.Advance(16 * time.Minute)
	w.provider.Now = w.cw.clock.Now
	verified, verifyErr := accountAssert(t, w.cw, w.key, "", "login", "")
	require.NoError(t, verifyErr)
	w.key.result.Session = verified.Session
	reviewed, err := w.do(callrules.PhoneRequest{Action: "order", E164: search.Available[0].E164, IdempotencyKey: "phone-uncertain-01"})
	require.NoError(t, err)
	require.Equal(t, "review_required", reviewed.Number.Status)
}

func TestPhoneAgentNeedsExactScopeAndRecipient(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	cw := w.cw
	commerceVerified(t, cw, w.key)
	grant := delegationTestRequest(cw)
	grant.Scopes = []string{"phone_read", "phone_call", "phone_message"}
	grant.PhoneRecipients = []string{"+15550100200"}
	credential, _ := delegationTestGrant(t, cw, w.key, grant)
	_, err := cw.svc.Agent(context.Background(), cw.ref, credential, callrules.AgentRequest{Action: "phone", Phone: &callrules.PhoneRequest{Action: "snapshot", AccountID: w.key.result.Account.KeyID}})
	require.NoError(t, err)
	_, err = cw.svc.Agent(context.Background(), cw.ref, credential, callrules.AgentRequest{Action: "phone", Phone: &callrules.PhoneRequest{Action: "call_start", AccountID: w.key.result.Account.KeyID, NumberID: "missing", To: "+15550100999", IdempotencyKey: "phone-agent-denied-1"}})
	require.Error(t, err)
	_, err = cw.svc.Agent(context.Background(), cw.ref, credential, callrules.AgentRequest{Action: "phone", Phone: &callrules.PhoneRequest{Action: "order", AccountID: w.key.result.Account.KeyID, E164: "+15550100000", IdempotencyKey: "phone-agent-order-1"}})
	require.Error(t, err)
}

func TestPhoneDelegatedProviderSettlementAndReplay(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	cw := w.cw
	commerceVerified(t, cw, w.key)
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	ordered := w.need(callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-delegate-order"})
	w.need(callrules.PhoneRequest{Action: "consent_set", E164: "+15550100200", ConsentStatus: "opted_in", Reason: "Approved recipient"})
	grant := delegationTestRequest(cw)
	grant.Scopes = []string{"phone_read", "phone_call", "phone_message"}
	grant.PhoneRecipients = []string{"+15550100200"}
	credential, grantID := delegationTestGrant(t, cw, w.key, grant)
	agent := func(req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
		req.AccountID = w.key.result.Account.KeyID
		answer, err := cw.svc.Agent(context.Background(), cw.ref, credential, callrules.AgentRequest{Action: "phone", Phone: &req})
		if answer == nil {
			return nil, err
		}
		result, ok := answer.(*callrules.PhoneResult)
		require.True(t, ok)
		return result, err
	}
	message, err := agent(callrules.PhoneRequest{Action: "message_send", NumberID: ordered.Number.ID, To: "+15550100200", Text: "Approved reminder", IdempotencyKey: "phone-delegate-message"})
	require.NoError(t, err)
	require.Equal(t, "queued", message.Message.Status)
	final, err := w.provider.FinalizeMessage(message.Message.ProviderID, "delivered", 5100)
	require.NoError(t, err)
	outcome, err := cw.svc.applyTelnyxEvent(context.Background(), telephony.Event{Type: "message.finalized", Message: &final})
	require.NoError(t, err)
	require.Equal(t, "applied", outcome)

	call, err := agent(callrules.PhoneRequest{Action: "call_start", NumberID: ordered.Number.ID, To: "+15550100200", MaxMinutes: 10, IdempotencyKey: "phone-delegate-call-01"})
	require.NoError(t, err)
	require.Equal(t, "phone_call", callrules.PhoneActionScope("call_start"))
	_, err = w.provider.AnswerCall(call.Call.ProviderID)
	require.NoError(t, err)
	cw.clock.Advance(90 * time.Second)
	w.provider.Now = cw.clock.Now
	endRequest := callrules.PhoneRequest{Action: "call_end", CallID: call.Call.ID, IdempotencyKey: "phone-delegate-end-01"}
	ended, err := agent(endRequest)
	require.NoError(t, err)
	require.EqualValues(t, 4, ended.Call.ChargedCents)
	_, err = agent(endRequest)
	require.NoError(t, err)
	d, err := cw.svc.store.delegation(context.Background(), cw.ref.OwnerUserID, cw.ref.AccountID, grantID)
	require.NoError(t, err)
	require.NotNil(t, d)
	require.Len(t, d.State.Operations, 2)
	require.Equal(t, "settled", d.State.Operations[0].Status)
	require.EqualValues(t, 1, d.State.Operations[0].Amount)
	require.Equal(t, "settled", d.State.Operations[1].Status)
	require.EqualValues(t, 4, d.State.Operations[1].Amount)
	account, err := cw.svc.Account(context.Background(), cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1795, *account.Account.BalanceCents)
	serialized, err := json.Marshal(message)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), grantID)
}

func TestPhoneRecoversCompletedOrderAndCallWithoutRedial(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	request := callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-recover-order-01"}
	w.provider.FailAfterNext("OrderNumber", telephony.Uncertain(context.DeadlineExceeded))
	_, err := w.do(request)
	require.True(t, telephony.IsUncertain(err))
	ordered, err := w.do(request)
	require.NoError(t, err)
	require.Equal(t, "active", ordered.Number.Status)
	snapshot := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Len(t, snapshot.Numbers, 1)
	w.need(callrules.PhoneRequest{Action: "consent_set", E164: "+15550100200", ConsentStatus: "opted_in", Reason: "Test recipient approved the call"})
	start := callrules.PhoneRequest{Action: "call_start", NumberID: ordered.Number.ID, To: "+15550100200", MaxMinutes: 10, IdempotencyKey: "phone-recover-call-01"}
	w.provider.FailAfterNext("StartCall", telephony.Uncertain(context.DeadlineExceeded))
	_, err = w.do(start)
	require.True(t, telephony.IsUncertain(err))
	recovered, err := w.do(start)
	require.NoError(t, err)
	require.NotEmpty(t, recovered.Call.ProviderID)
	require.NotNil(t, recovered.Media)
	_, err = w.provider.AnswerCall(recovered.Call.ProviderID)
	require.NoError(t, err)
	w.cw.clock.Advance(time.Minute)
	w.provider.Now = w.cw.clock.Now
	ended := w.need(callrules.PhoneRequest{Action: "call_end", CallID: recovered.Call.ID, IdempotencyKey: "phone-recover-end-001"})
	require.EqualValues(t, 2, ended.Call.ChargedCents)
	account, err := w.cw.svc.Account(context.Background(), w.cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 798, *account.Account.BalanceCents)
}

func TestPhoneMonthlyRenewalIsFencedAndRecovers(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	ctx := context.Background()
	renewSession := func() {
		answer, err := accountAssert(t, w.cw, w.key, "", "login", "")
		require.NoError(t, err)
		require.NotNil(t, answer.Session)
		w.key.result.Session = answer.Session
	}
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	number := w.need(callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-renewal-order-01"}).Number
	row, err := w.cw.svc.store.phoneRecordByID(ctx, w.cw.ref.OwnerUserID, w.cw.ref.AccountID, number.ID)
	require.NoError(t, err)
	w.cw.clock.Advance(number.NextChargeAt.Sub(w.cw.clock.Now()) + time.Second)
	w.provider.Now = w.cw.clock.Now
	renewSession()
	require.NoError(t, w.cw.svc.reconcilePhone(ctx))
	after := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.EqualValues(t, 400, after.Numbers[0].ChargedCents)
	require.Equal(t, number.NextChargeAt.AddDate(0, 1, 0), after.Numbers[0].NextChargeAt)
	require.NoError(t, w.cw.svc.reconcilePhone(ctx))
	account, err := w.cw.svc.Account(ctx, w.cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 600, *account.Account.BalanceCents)

	row, err = w.cw.svc.store.phoneRecordByID(ctx, w.cw.ref.OwnerUserID, w.cw.ref.AccountID, number.ID)
	require.NoError(t, err)
	require.NoError(t, w.cw.svc.phoneWalletEntry(ctx, w.cw.ref, row.KeyID, "test-spend", "phone-renewal-spend-01", 600, false))
	w.cw.clock.Advance(after.Numbers[0].NextChargeAt.Sub(w.cw.clock.Now()) + time.Second)
	w.provider.Now = w.cw.clock.Now
	renewSession()
	require.NoError(t, w.cw.svc.reconcilePhone(ctx))
	suspended := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Equal(t, "suspended", suspended.Numbers[0].Status)
	require.EqualValues(t, 400, suspended.Numbers[0].ChargedCents)
	commerce := w.cw.svc.commerce()
	w.cw.svc.commerce = func() CommerceConfig {
		commerce.ValidUntil = w.cw.clock.Now().Add(time.Hour)
		return commerce
	}
	commercePurchase(t, w.cw, w.key, "phone-renewal-funds-01")
	require.NoError(t, w.cw.svc.reconcilePhone(ctx))
	resumed := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Equal(t, "active", resumed.Numbers[0].Status)
	require.EqualValues(t, 600, resumed.Numbers[0].ChargedCents)
	account, err = w.cw.svc.Account(ctx, w.cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 800, *account.Account.BalanceCents)
}

func TestPhoneInboundKeywordAndAutoReplyAreReplaySafe(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	ctx := context.Background()
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	number := w.need(callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-auto-reply-order"}).Number
	incoming, err := w.provider.ReceiveMessage(number.ProviderID, "+15550100200", "HELP", nil)
	require.NoError(t, err)
	for range 2 {
		outcome, err := w.cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "message.received", Message: &incoming})
		require.NoError(t, err)
		require.Equal(t, "applied", outcome)

	}
	snapshot := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Len(t, snapshot.Messages, 2, "number %s; records: %+v", number.ID, w.cw.rowsOf(phoneRecordConcept))
	var replyID string
	for _, message := range snapshot.Messages {
		if message.Direction == "outbound" {
			replyID = message.ProviderID
			require.EqualValues(t, 1, message.ChargedCents)
		}
	}
	require.NotEmpty(t, replyID)
	_, err = w.provider.FinalizeMessage(replyID, "delivered", 5100)
	require.NoError(t, err)
	require.NoError(t, w.cw.svc.reconcilePhone(ctx))
	account, err := w.cw.svc.Account(ctx, w.cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 798, *account.Account.BalanceCents)
}

func TestPhoneConcurrentReplicasCannotReserveTheSameBalance(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	ctx := context.Background()
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	number := w.need(callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-concurrent-order"}).Number
	w.need(callrules.PhoneRequest{Action: "consent_set", E164: "+15550100200", ConsentStatus: "opted_in", Reason: "Test recipient approved the call"})
	row, err := w.cw.svc.store.phoneRecordByID(ctx, w.cw.ref.OwnerUserID, w.cw.ref.AccountID, number.ID)
	require.NoError(t, err)
	require.NoError(t, w.cw.svc.phoneWalletEntry(ctx, w.cw.ref, row.KeyID, "test-spend", "phone-concurrent-spend", 740, false))
	replica := allowanceReplica(t, w.cw)
	replica.phone = w.cw.svc.phone
	type answer struct {
		call *callrules.PhoneCall
		err  error
	}
	answers := make(chan answer, 2)
	for index, service := range []*Service{w.cw.svc, replica} {
		go func(index int, service *Service) {
			request := callrules.PhoneRequest{Action: "call_start", AccountID: w.key.result.Account.KeyID, NumberID: number.ID, To: "+15550100200", IdempotencyKey: "phone-concurrent-call-" + string(rune('a'+index))}
			result, err := service.Account(ctx, w.cw.ref, w.key.result.Session.Token, &callrules.AccountRequest{Action: "phone", Phone: &request})
			if result.Phone == nil {
				answers <- answer{err: err}
				return
			}
			answers <- answer{call: result.Phone.Call, err: err}
		}(index, service)
	}
	var calls []callrules.PhoneCall
	for range 2 {
		answer := <-answers
		if answer.err == nil {
			require.NotNil(t, answer.call)
			calls = append(calls, *answer.call)
		} else {
			require.ErrorContains(t, answer.err, "phone_insufficient_balance")
		}
	}
	require.Len(t, calls, 1)
	_, err = w.provider.AnswerCall(calls[0].ProviderID)
	require.NoError(t, err)
	w.cw.clock.Advance(time.Minute)
	w.provider.Now = w.cw.clock.Now
	ended := w.need(callrules.PhoneRequest{Action: "call_end", CallID: calls[0].ID, IdempotencyKey: "phone-concurrent-end-01"})
	require.EqualValues(t, 2, ended.Call.ChargedCents)
	account, err := w.cw.svc.Account(ctx, w.cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 58, *account.Account.BalanceCents)
	require.EqualValues(t, 58, *account.Account.AvailableCents)
	require.Zero(t, *account.Account.ReservedCents)
}

func TestPhoneNumberOrderCallbackActivatesOnceAndIgnoresLateFailure(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	ctx := context.Background()
	w.provider.PendingOrders = true
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	pending := w.need(callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-order-callback-01"})
	require.Equal(t, "order_pending", pending.Number.Status)
	order, err := w.provider.NumberOrderByReference(ctx, pending.Number.ID)
	require.NoError(t, err)
	w.provider.PendingOrders = false
	order.Status = "success"
	outcome, err := w.cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "number_order.completed", NumberOrder: &order})
	require.NoError(t, err)
	require.Equal(t, "applied", outcome)
	activated := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Equal(t, "active", activated.Numbers[0].Status)
	require.EqualValues(t, 200, activated.Numbers[0].ChargedCents)
	order.Status = "failure"
	outcome, err = w.cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "number_order.failed", NumberOrder: &order})
	require.NoError(t, err)
	require.Equal(t, "applied", outcome)
	unchanged := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Equal(t, "active", unchanged.Numbers[0].Status)
	require.EqualValues(t, 200, unchanged.Numbers[0].ChargedCents)
	unknown := order
	unknown.CustomerReference = "provider-unknown-operation"
	outcome, err = w.cw.svc.applyTelnyxEvent(ctx, telephony.Event{Type: "number_order.completed", NumberOrder: &unknown})
	require.NoError(t, err)
	require.Equal(t, "ignored", outcome)
	account, err := w.cw.svc.Account(ctx, w.cw.ref, w.key.result.Session.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 800, *account.Account.BalanceCents)
}

func TestPhoneRequiresTheAdvertisedNumberCapability(t *testing.T) {
	w := newPhoneTestWorld(t)
	if w == nil {
		return
	}
	ctx := context.Background()
	found := w.need(callrules.PhoneRequest{Action: "search", Limit: 1})
	number := w.need(callrules.PhoneRequest{Action: "order", E164: found.Available[0].E164, IdempotencyKey: "phone-capability-order"}).Number
	w.need(callrules.PhoneRequest{Action: "consent_set", E164: "+15550100200", ConsentStatus: "opted_in", Reason: "Test recipient approved contact"})
	row, err := w.cw.svc.store.phoneRecordByID(ctx, w.cw.ref.OwnerUserID, w.cw.ref.AccountID, number.ID)
	require.NoError(t, err)
	state, err := phoneNumberRowFrom(*row)
	require.NoError(t, err)
	state.Capabilities = []string{"voice"}
	require.NoError(t, w.cw.svc.savePhoneNumberState(ctx, row, state, w.cw.clock.Now(), false))
	_, err = w.do(callrules.PhoneRequest{Action: "message_send", NumberID: number.ID, To: "+15550100200", Text: "Must not send", IdempotencyKey: "phone-capability-sms"})
	require.ErrorContains(t, err, "phone_capability_required")
	state.Capabilities = []string{"sms"}
	require.NoError(t, w.cw.svc.savePhoneNumberState(ctx, row, state, w.cw.clock.Now(), false))
	_, err = w.do(callrules.PhoneRequest{Action: "call_start", NumberID: number.ID, To: "+15550100200", IdempotencyKey: "phone-capability-call"})
	require.ErrorContains(t, err, "phone_capability_required")
	snapshot := w.need(callrules.PhoneRequest{Action: "snapshot"})
	require.Empty(t, snapshot.Messages)
	require.Empty(t, snapshot.Calls)
}

func TestPhoneFamilyChildCannotUseAnAccountSession(t *testing.T) {
	cw, key, start, _ := familyFixture(t, "phone-family")
	if cw == nil {
		return
	}
	_, child := familyInviteClaim(t, cw, key, start)
	cw.svc.phone = PhoneSettings{Provider: telephony.NewFakeProvider(), Name: "fake", Simulated: true}
	_, err := cw.svc.Account(context.Background(), cw.ref, child.Token, &callrules.AccountRequest{Action: "phone", Phone: &callrules.PhoneRequest{Action: "snapshot", AccountID: child.KeyID}})
	require.ErrorContains(t, err, "family_child_account_unavailable")
}
