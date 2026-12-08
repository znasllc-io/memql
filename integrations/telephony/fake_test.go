package telephony

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFakeProviderCompleteLifecycle(t *testing.T) {
	provider := NewFakeProvider()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	provider.Now = func() time.Time { return now }
	ctx := context.Background()
	found, err := provider.SearchNumbers(ctx, NumberQuery{Limit: 1})
	if err != nil || len(found) != 1 {
		t.Fatalf("search = %+v, %v", found, err)
	}
	order, err := provider.OrderNumber(ctx, found[0], "order-1")
	if err != nil || order.Status != "success" {
		t.Fatalf("order = %+v, %v", order, err)
	}
	replayedOrder, err := provider.OrderNumber(ctx, found[0], "order-1")
	if err != nil || replayedOrder.ID != order.ID {
		t.Fatalf("order replay = %+v, %v", replayedOrder, err)
	}
	if _, err := provider.OrderNumber(ctx, Number{E164: "+15550199999"}, "order-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed order replay = %v", err)
	}
	number, err := provider.ConfigureNumber(ctx, order.Number)
	if err != nil || number.Status != "active" {
		t.Fatalf("configure = %+v, %v", number, err)
	}
	input := MessageInput{NumberID: number.ProviderID, From: number.E164, To: "+15550100200", Text: "Interview approved", IdempotencyKey: "message-1"}
	message, err := provider.SendMessage(ctx, input)
	if err != nil || message.Parts != 1 || !message.CostKnown {
		t.Fatalf("send = %+v, %v", message, err)
	}
	replayed, err := provider.SendMessage(ctx, input)
	if err != nil || replayed.ProviderID != message.ProviderID {
		t.Fatalf("message replay = %+v, %v", replayed, err)
	}
	if _, err := provider.FinalizeMessage(message.ProviderID, "delivered", 5100); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SendMessage(ctx, input); err != nil || message.ProviderID != replayed.ProviderID {
		t.Fatalf("finalized replay created another message: %v", err)
	}
	inbound, err := provider.ReceiveMessage(number.ProviderID, "+15550100200", "STOP", nil)
	if err != nil || inbound.Direction != "inbound" || inbound.Status != "received" {
		t.Fatalf("inbound message = %+v, %v", inbound, err)
	}
	call, err := provider.StartCall(ctx, CallInput{NumberID: number.ProviderID, From: number.E164, To: "+15550100200", RoomName: "phone-call-1", OperationID: "call-1"})
	if err != nil || call.Status != "dialing" {
		t.Fatalf("start = %+v, %v", call, err)
	}
	now = now.Add(time.Minute)
	if _, err := provider.AnswerCall(call.ProviderID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(90 * time.Second)
	if err := provider.EndCall(ctx, call); err != nil {
		t.Fatal(err)
	}
	ended, err := provider.Call(ctx, call)
	if err != nil || ended.Status != "ended" || ended.CostMicros != 14_000 {
		t.Fatalf("ended = %+v, %v", ended, err)
	}
	incoming, err := provider.ReceiveCall(number.ProviderID, "+15550100200", "phone-inbound-1")
	if err != nil || incoming.Direction != "inbound" || incoming.Status != "ringing" {
		t.Fatalf("inbound call = %+v, %v", incoming, err)
	}
	port, err := provider.CreatePortOrder(ctx, PortInput{E164: "+15550100200", CustomerRef: "port-1", IdempotencyKey: "port-1"})
	if err != nil || port.Status != "draft" {
		t.Fatalf("port = %+v, %v", port, err)
	}
	details := PortDetails{AccountHolder: "Example", AuthorizedPerson: "Example", AccountNumber: "account", StreetAddress: "1 Main", Locality: "Town", CountryCode: "US"}
	if _, err := provider.SubmitPortOrder(ctx, port.ProviderID); !errors.Is(err, ErrConflict) {
		t.Fatalf("incomplete port submitted: %v", err)
	}
	if _, err := provider.UpdatePortOrder(ctx, port.ProviderID, details); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.SubmitPortOrder(ctx, port.ProviderID); err != nil {
		t.Fatal(err)
	}
	if err := provider.CompletePort(port.ProviderID); err != nil {
		t.Fatal(err)
	}
	if err := provider.ReleaseNumber(ctx, number); err != nil {
		t.Fatal(err)
	}
}

func TestFakeProviderFailureInjection(t *testing.T) {
	provider := NewFakeProvider()
	provider.FailNext("SendMessage", Uncertain(errors.New("lost response")))
	_, err := provider.SendMessage(context.Background(), MessageInput{From: "+15550100100", To: "+15550100200", Text: "hello", IdempotencyKey: "message-1"})
	if !IsUncertain(err) {
		t.Fatalf("failure = %v", err)
	}
	if _, err := provider.SendMessage(context.Background(), MessageInput{From: "+15550100100", To: "+15550100200", Text: "hello", IdempotencyKey: "message-1"}); err != nil {
		t.Fatal(err)
	}
}

func TestFakeProviderInstancesDoNotShareProviderResourceIDs(t *testing.T) {
	input := MessageInput{From: "+15550100100", To: "+15550100200", Text: "hello", IdempotencyKey: "message-unique-1"}
	first, err := NewFakeProvider().SendMessage(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewFakeProvider().SendMessage(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if first.ProviderID == second.ProviderID {
		t.Fatal("independent fake providers shared a provider resource ID")
	}
}
