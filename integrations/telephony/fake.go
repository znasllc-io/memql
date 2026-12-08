package telephony

import (
	"context"
	"encoding/json"
	"fmt"
	coreid "github.com/znasllc-io/memql/core/id"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// FakeProvider is a deterministic, stateful provider used by native and end-to-end tests.
var fakeInstanceSequence atomic.Uint64

type FakeProvider struct {
	mu            sync.Mutex
	namespace     string
	Now           func() time.Time
	sequence      int
	numbers       map[string]Number
	orders        map[string]NumberOrder
	messages      map[string]Message
	calls         map[string]Call
	ports         map[string]PortOrder
	portDetails   map[string]PortDetails
	portability   map[string]Portability
	replays       map[string]string
	operationIDs  map[string]string
	failures      map[string]error
	afterFailures map[string]error
	PendingOrders bool
}

func NewFakeProvider() *FakeProvider {
	return &FakeProvider{
		Now: time.Now, numbers: map[string]Number{}, orders: map[string]NumberOrder{},
		messages: map[string]Message{}, calls: map[string]Call{}, ports: map[string]PortOrder{},
		portDetails: map[string]PortDetails{}, portability: map[string]Portability{},
		replays: map[string]string{}, operationIDs: map[string]string{}, failures: map[string]error{}, afterFailures: map[string]error{},
		namespace: fmt.Sprintf("%016x%08x", uint64(time.Now().UnixNano()), fakeInstanceSequence.Add(1)),
	}
}

func (f *FakeProvider) now() time.Time {
	if f.Now == nil {
		return time.Now().UTC()
	}
	return f.Now().UTC()
}
func (f *FakeProvider) next(prefix string) string {
	f.sequence++
	return fmt.Sprintf("%s-%s-%04d", prefix, f.namespace, f.sequence)
}
func digest(value any) string {
	data, _ := json.Marshal(value)
	return string(coreid.NewUntracked().FromBytes(data))
}
func (f *FakeProvider) replay(kind, key string, value any) (bool, error) {
	if key == "" {
		return false, nil
	}
	operation := kind + ":" + key
	if prior, ok := f.operationIDs[operation]; ok {
		if prior != digest(value) {
			return false, fmt.Errorf("%w: idempotency key was used for another request", ErrConflict)
		}
		return true, nil
	}
	f.operationIDs[operation] = digest(value)
	return false, nil
}
func (f *FakeProvider) fail(operation string) error {
	if err := f.failures[operation]; err != nil {
		delete(f.failures, operation)
		return err
	}
	return nil
}

func (f *FakeProvider) FailAfterNext(operation string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.afterFailures[operation] = err
}

func (f *FakeProvider) failAfter(operation string) error {
	if err := f.afterFailures[operation]; err != nil {
		delete(f.afterFailures, operation)
		return err
	}
	return nil
}

// FailNext injects one provider error. Use Uncertain(errors.New(...)) for a lost response.
func (f *FakeProvider) FailNext(operation string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[operation] = err
}

func (f *FakeProvider) SearchNumbers(ctx context.Context, q NumberQuery) ([]Number, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("SearchNumbers"); err != nil {
		return nil, err
	}
	if q.CountryCode == "" {
		q.CountryCode = "US"
	}
	if !ValidCountryCode(q.CountryCode) || !ValidNumberType(q.Type) {
		return nil, ErrInvalid
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	out := []Number{}
	fingerprint := coreid.NewUntracked().FromString(f.namespace)
	seed, _ := strconv.ParseUint(string(fingerprint[:8]), 16, 32)
	for index := 0; index < limit; index++ {
		serial := (int(seed) + index) % 1_000_000_000
		number := fmt.Sprintf("+1555%09d", serial)
		if len(q.AreaCode) == 3 {
			number = fmt.Sprintf("+1%s%07d", q.AreaCode, serial%10_000_000)
		}
		if q.Contains != "" && !strings.Contains(number, q.Contains) {
			continue
		}
		kind := q.Type
		if kind == "" {
			kind = "local"
		}
		out = append(out, Number{ProviderID: "available:" + number, E164: number, Type: kind, CountryCode: q.CountryCode, Region: "Test inventory", Status: "available", MonthlyCostMicros: 1_000_000, Capabilities: []string{"voice", "sms", "mms"}})
	}
	return out, nil
}

func (f *FakeProvider) OrderNumber(ctx context.Context, n Number, key string) (NumberOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("OrderNumber"); err != nil {
		return NumberOrder{}, err
	}
	replayed, err := f.replay("order", key, n.E164)
	if err != nil {
		return NumberOrder{}, err
	}
	for _, order := range f.orders {
		if order.Number.E164 == n.E164 {
			if replayed || key == "" {
				return order, nil
			}
			return NumberOrder{}, fmt.Errorf("%w: number already ordered", ErrConflict)
		}
	}
	id := f.next("order")
	n.ProviderID = f.next("number")
	n.OrderID = id
	n.Status = "pending"
	status := "success"
	if f.PendingOrders {
		status = "pending"
	}
	order := NumberOrder{ID: id, Status: status, RequirementsStatus: "approved", CustomerReference: key, Number: n}
	f.orders[id] = order
	f.numbers[n.ProviderID] = n
	return order, f.failAfter("OrderNumber")
}

func (f *FakeProvider) NumberOrder(ctx context.Context, id string) (NumberOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("NumberOrder"); err != nil {
		return NumberOrder{}, err
	}
	order, ok := f.orders[id]
	if !ok {
		return NumberOrder{}, ErrNotFound
	}
	if f.PendingOrders {
		order.Status = "pending"
	}
	return order, nil
}

func (f *FakeProvider) NumberOrderByReference(ctx context.Context, reference string) (NumberOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, order := range f.orders {
		if reference != "" && order.CustomerReference == reference {
			return order, nil
		}
	}
	return NumberOrder{}, ErrNotFound
}

func (f *FakeProvider) ConfigureNumber(ctx context.Context, n Number) (Number, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ConfigureNumber"); err != nil {
		return Number{}, err
	}
	if _, ok := f.numbers[n.ProviderID]; !ok {
		return Number{}, ErrNotFound
	}
	n.Status = "active"
	f.numbers[n.ProviderID] = n
	return n, nil
}

func (f *FakeProvider) NumberByAddress(ctx context.Context, address string) (Number, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, number := range f.numbers {
		if number.E164 == address && number.Status != "released" {
			return number, nil
		}
	}
	return Number{}, ErrNotFound
}

func (f *FakeProvider) ReleaseNumber(ctx context.Context, n Number) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("ReleaseNumber"); err != nil {
		return err
	}
	if _, ok := f.numbers[n.ProviderID]; !ok {
		return ErrNotFound
	}
	n.Status = "released"
	f.numbers[n.ProviderID] = n
	return nil
}

func (f *FakeProvider) CheckPortability(ctx context.Context, e164 string) (Portability, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("CheckPortability"); err != nil {
		return Portability{}, err
	}
	if !ValidE164(e164) {
		return Portability{}, ErrInvalid
	}
	if answer, ok := f.portability[e164]; ok {
		return answer, nil
	}
	return Portability{E164: e164, Portable: true, FastPortable: true, MessagingCapable: true}, nil
}

func (f *FakeProvider) SetPortability(answer Portability) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.portability[answer.E164] = answer
}

func (f *FakeProvider) CreatePortOrder(ctx context.Context, in PortInput) (PortOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("CreatePortOrder"); err != nil {
		return PortOrder{}, err
	}
	replayed, err := f.replay("port-create", in.IdempotencyKey, in)
	if err != nil {
		return PortOrder{}, err
	}
	for _, order := range f.ports {
		if order.E164 == in.E164 && replayed {
			return order, nil
		}
	}
	order := PortOrder{ProviderID: f.next("port"), CustomerReference: in.CustomerRef, E164: in.E164, Status: "draft", UpdatedAt: f.now()}
	f.ports[order.ProviderID] = order
	f.portDetails[order.ProviderID] = in.Details
	return order, nil
}

func (f *FakeProvider) UpdatePortOrder(ctx context.Context, id string, details PortDetails) (PortOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("UpdatePortOrder"); err != nil {
		return PortOrder{}, err
	}
	order, ok := f.ports[id]
	if !ok {
		return PortOrder{}, ErrNotFound
	}
	if order.Status != "draft" && order.Status != "exception" {
		return PortOrder{}, ErrConflict
	}
	f.portDetails[id] = details
	order.UpdatedAt = f.now()
	f.ports[id] = order
	return order, nil
}

func (f *FakeProvider) SubmitPortOrder(ctx context.Context, id string) (PortOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("SubmitPortOrder"); err != nil {
		return PortOrder{}, err
	}
	order, ok := f.ports[id]
	if !ok {
		return PortOrder{}, ErrNotFound
	}
	d := f.portDetails[id]
	if d.AccountHolder == "" || d.AuthorizedPerson == "" || d.AccountNumber == "" || d.StreetAddress == "" || d.Locality == "" || d.CountryCode == "" {
		return PortOrder{}, fmt.Errorf("%w: porting details are incomplete", ErrConflict)
	}
	order.Status = "in-process"
	order.RequirementsMet = true
	order.MessagingStatus = "pending"
	order.UpdatedAt = f.now()
	f.ports[id] = order
	return order, nil
}

func (f *FakeProvider) PortOrder(ctx context.Context, id string) (PortOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("PortOrder"); err != nil {
		return PortOrder{}, err
	}
	order, ok := f.ports[id]
	if !ok {
		return PortOrder{}, ErrNotFound
	}
	return order, nil
}

func (f *FakeProvider) PortOrderByReference(ctx context.Context, reference string) (PortOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, order := range f.ports {
		if reference != "" && order.CustomerReference == reference {
			return order, nil
		}
	}
	return PortOrder{}, ErrNotFound
}

func (f *FakeProvider) CompletePort(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	order, ok := f.ports[id]
	if !ok {
		return ErrNotFound
	}
	order.Status = "ported"
	order.MessagingStatus = "ported"
	order.UpdatedAt = f.now()
	f.ports[id] = order
	numberID := f.next("number")
	f.numbers[numberID] = Number{ProviderID: numberID, E164: order.E164, Type: "local", CountryCode: "US", Status: "success", MonthlyCostMicros: 1_000_000, Capabilities: []string{"voice", "sms", "mms"}}
	return nil
}

func (f *FakeProvider) SendMessage(ctx context.Context, in MessageInput) (Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ValidateMessageInput(in); err != nil {
		return Message{}, err
	}
	if err := f.fail("SendMessage"); err != nil {
		return Message{}, err
	}
	replayed, err := f.replay("message", in.IdempotencyKey, in)
	if err != nil {
		return Message{}, err
	}
	if replayed {
		if id := f.replays["message:"+in.IdempotencyKey]; id != "" {
			return f.messages[id], nil
		}
		return Message{}, fmt.Errorf("%w: replayed message is missing", ErrConflict)
	}
	parts := EstimateMessageParts(in.Text)
	kind := "SMS"
	if len(in.MediaURLs) > 0 {
		kind = "MMS"
		parts = 1
	}
	message := Message{ProviderID: f.next("message"), NumberID: in.NumberID, Direction: "outbound", From: in.From, To: in.To, Kind: kind, Text: in.Text, MediaURLs: append([]string{}, in.MediaURLs...), Status: "queued", Parts: parts, CostMicros: int64(parts) * 5100, CostKnown: true, ReceivedAt: f.now()}
	f.messages[message.ProviderID] = message
	f.replays["message:"+in.IdempotencyKey] = message.ProviderID
	return message, f.failAfter("SendMessage")
}

func (f *FakeProvider) Message(ctx context.Context, id string) (Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("Message"); err != nil {
		return Message{}, err
	}
	message, ok := f.messages[id]
	if !ok {
		return Message{}, ErrNotFound
	}
	return message, nil
}

func (f *FakeProvider) FinalizeMessage(id, status string, costMicros int64) (Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	message, ok := f.messages[id]
	if !ok {
		return Message{}, ErrNotFound
	}
	message.Status = status
	message.CostMicros = costMicros
	message.CostKnown = true
	message.FinalizedAt = f.now()
	f.messages[id] = message
	return message, nil
}

func (f *FakeProvider) ReceiveMessage(numberID, from, text string, mediaURLs []string) (Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	number, ok := f.numbers[numberID]
	if !ok || number.Status != "active" {
		return Message{}, ErrNotFound
	}
	kind := "SMS"
	if len(mediaURLs) > 0 {
		kind = "MMS"
	}
	message := Message{ProviderID: f.next("message"), NumberID: numberID, Direction: "inbound", From: from, To: number.E164, Kind: kind, Text: text, MediaURLs: append([]string{}, mediaURLs...), Status: "received", Parts: max(1, EstimateMessageParts(text)), CostKnown: false, ReceivedAt: f.now()}
	f.messages[message.ProviderID] = message
	return message, nil
}

func (f *FakeProvider) StartCall(ctx context.Context, in CallInput) (Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("StartCall"); err != nil {
		return Call{}, err
	}
	replayed, err := f.replay("call", in.OperationID, in)
	if err != nil {
		return Call{}, err
	}
	if replayed {
		for _, call := range f.calls {
			if call.RoomName == in.RoomName {
				return call, nil
			}
		}
	}
	call := Call{ProviderID: f.next("call"), NumberID: in.NumberID, Direction: "outbound", From: in.From, To: in.To, RoomName: in.RoomName, Identity: "sip-" + in.OperationID, Status: "dialing"}
	f.calls[call.ProviderID] = call
	return call, f.failAfter("StartCall")
}

func (f *FakeProvider) EndCall(ctx context.Context, call Call) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("EndCall"); err != nil {
		return err
	}
	current, ok := f.calls[call.ProviderID]
	if !ok {
		return ErrNotFound
	}
	if current.Status == "ended" {
		return nil
	}
	current.Status = "ended"
	current.EndedAt = f.now()
	if current.AnsweredAt.IsZero() {
		current.AnsweredAt = current.EndedAt
	}
	seconds := max(0, int(current.EndedAt.Sub(current.AnsweredAt).Seconds()))
	current.CostMicros = int64((seconds+59)/60) * 7000
	current.CostKnown = true
	f.calls[call.ProviderID] = current
	return nil
}

func (f *FakeProvider) Call(ctx context.Context, call Call) (Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("Call"); err != nil {
		return Call{}, err
	}
	current, ok := f.calls[call.ProviderID]
	if !ok && call.RoomName != "" {
		for _, candidate := range f.calls {
			if candidate.RoomName != call.RoomName {
				continue
			}
			if ok {
				return Call{}, ErrConflict
			}
			current, ok = candidate, true
		}
	}
	if !ok {
		return Call{}, ErrNotFound
	}
	return current, nil
}

func (f *FakeProvider) AnswerCall(id string) (Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call, ok := f.calls[id]
	if !ok {
		return Call{}, ErrNotFound
	}
	call.Status = "active"
	call.AnsweredAt = f.now()
	f.calls[id] = call
	return call, nil
}

func (f *FakeProvider) ReceiveCall(numberID, from, roomName string) (Call, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	number, ok := f.numbers[numberID]
	if !ok || number.Status != "active" {
		return Call{}, ErrNotFound
	}
	call := Call{ProviderID: f.next("call"), NumberID: numberID, Direction: "inbound", From: from, To: number.E164, RoomName: roomName, Identity: "sip-" + f.next("inbound"), Status: "ringing", AnsweredAt: f.now()}
	f.calls[call.ProviderID] = call
	return call, nil
}
