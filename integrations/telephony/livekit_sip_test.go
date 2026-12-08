package telephony

import (
	"context"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/twitchtv/twirp"
)

type fakeSIP struct {
	inbound  map[string]*livekit.SIPInboundTrunkInfo
	outbound map[string]*livekit.SIPOutboundTrunkInfo
	rules    map[string]*livekit.SIPDispatchRuleInfo
	calls    []*livekit.CreateSIPParticipantRequest
	sequence int
}

func newFakeSIP() *fakeSIP {
	return &fakeSIP{inbound: map[string]*livekit.SIPInboundTrunkInfo{}, outbound: map[string]*livekit.SIPOutboundTrunkInfo{}, rules: map[string]*livekit.SIPDispatchRuleInfo{}}
}
func (f *fakeSIP) CreateSIPParticipant(ctx context.Context, in *livekit.CreateSIPParticipantRequest) (*livekit.SIPParticipantInfo, error) {
	f.calls = append(f.calls, in)
	f.sequence++
	return &livekit.SIPParticipantInfo{SipCallId: "sip-call-1", ParticipantIdentity: in.ParticipantIdentity, RoomName: in.RoomName}, nil
}
func (f *fakeSIP) ListSIPInboundTrunk(context.Context, *livekit.ListSIPInboundTrunkRequest) (*livekit.ListSIPInboundTrunkResponse, error) {
	out := &livekit.ListSIPInboundTrunkResponse{}
	for _, trunk := range f.inbound {
		out.Items = append(out.Items, trunk)
	}
	return out, nil
}
func (f *fakeSIP) CreateSIPInboundTrunk(ctx context.Context, in *livekit.CreateSIPInboundTrunkRequest) (*livekit.SIPInboundTrunkInfo, error) {
	f.sequence++
	trunk := in.Trunk
	trunk.SipTrunkId = "inbound-1"
	f.inbound[trunk.SipTrunkId] = trunk
	return trunk, nil
}
func (f *fakeSIP) ListSIPOutboundTrunk(context.Context, *livekit.ListSIPOutboundTrunkRequest) (*livekit.ListSIPOutboundTrunkResponse, error) {
	out := &livekit.ListSIPOutboundTrunkResponse{}
	for _, trunk := range f.outbound {
		out.Items = append(out.Items, trunk)
	}
	return out, nil
}
func (f *fakeSIP) CreateSIPOutboundTrunk(ctx context.Context, in *livekit.CreateSIPOutboundTrunkRequest) (*livekit.SIPOutboundTrunkInfo, error) {
	trunk := in.Trunk
	trunk.SipTrunkId = "outbound-1"
	f.outbound[trunk.SipTrunkId] = trunk
	return trunk, nil
}
func (f *fakeSIP) ListSIPDispatchRule(context.Context, *livekit.ListSIPDispatchRuleRequest) (*livekit.ListSIPDispatchRuleResponse, error) {
	out := &livekit.ListSIPDispatchRuleResponse{}
	for _, rule := range f.rules {
		out.Items = append(out.Items, rule)
	}
	return out, nil
}
func (f *fakeSIP) CreateSIPDispatchRule(ctx context.Context, in *livekit.CreateSIPDispatchRuleRequest) (*livekit.SIPDispatchRuleInfo, error) {
	rule := in.DispatchRule
	rule.SipDispatchRuleId = "rule-1"
	f.rules[rule.SipDispatchRuleId] = rule
	return rule, nil
}
func (f *fakeSIP) DeleteSIPDispatchRule(ctx context.Context, in *livekit.DeleteSIPDispatchRuleRequest) (*livekit.SIPDispatchRuleInfo, error) {
	delete(f.rules, in.SipDispatchRuleId)
	return &livekit.SIPDispatchRuleInfo{}, nil
}
func (f *fakeSIP) DeleteSIPTrunk(ctx context.Context, in *livekit.DeleteSIPTrunkRequest) (*livekit.SIPTrunkInfo, error) {
	delete(f.inbound, in.SipTrunkId)
	delete(f.outbound, in.SipTrunkId)
	return &livekit.SIPTrunkInfo{}, nil
}

type fakeSIPRooms struct {
	participants map[string]*livekit.ParticipantInfo
}

func (f *fakeSIPRooms) GetParticipant(ctx context.Context, id *livekit.RoomParticipantIdentity) (*livekit.ParticipantInfo, error) {
	participant := f.participants[id.Room+"/"+id.Identity]
	if participant == nil {
		return nil, twirp.NewError(twirp.NotFound, "missing")
	}
	return participant, nil
}
func (f *fakeSIPRooms) RemoveParticipant(ctx context.Context, id *livekit.RoomParticipantIdentity) (*livekit.RemoveParticipantResponse, error) {
	delete(f.participants, id.Room+"/"+id.Identity)
	return &livekit.RemoveParticipantResponse{}, nil
}

func sipFixture() (*LiveKitSIP, *fakeSIP, *fakeSIPRooms) {
	sip := newFakeSIP()
	rooms := &fakeSIPRooms{participants: map[string]*livekit.ParticipantInfo{}}
	return &LiveKitSIP{sip: sip, rooms: rooms, cfg: SIPConfig{OutboundAddress: "sip.example.com", OutboundAuthUsername: "user", OutboundAuthPassword: "pass", InboundAllowedAddresses: []string{"192.0.2.1/32"}, MaxCallDuration: 30 * time.Minute}}, sip, rooms
}

func TestLiveKitSIPCallLifecycle(t *testing.T) {
	backend, sip, rooms := sipFixture()
	input := CallInput{NumberID: "number-1", From: "+15550100100", To: "+15550100200", RoomName: "phone-call-1", OperationID: "call-1", MaxDuration: 10 * time.Minute}
	call, err := backend.StartCall(context.Background(), input)
	if err != nil || call.ProviderID != "sip-call-1" || call.Identity != "phone-call-1" {
		t.Fatalf("start = %+v, %v", call, err)
	}
	if len(sip.outbound) != 1 || len(sip.calls) != 1 || sip.calls[0].SipNumber != input.From || sip.calls[0].MaxCallDuration.AsDuration() != 10*time.Minute {
		t.Fatalf("outbound state = %+v, call = %+v", sip.outbound, sip.calls)
	}
	rooms.participants["phone-call-1/phone-call-1"] = &livekit.ParticipantInfo{JoinedAtMs: 1_796_000_000_000, Attributes: map[string]string{"sip.callStatus": "active", "sip.trunkPhoneNumber": input.From, "sip.phoneNumber": input.To}}
	read, err := backend.Call(context.Background(), call)
	if err != nil || read.Status != "active" || read.AnsweredAt.IsZero() {
		t.Fatalf("read = %+v, %v", read, err)
	}
	if err := backend.EndCall(context.Background(), call); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Call(context.Background(), call); err != ErrNotFound {
		t.Fatalf("removed call = %v", err)
	}
	if err := backend.EndCall(context.Background(), call); err != nil {
		t.Fatalf("idempotent end = %v", err)
	}
}

func TestLiveKitSIPNumberConfigurationAndRelease(t *testing.T) {
	backend, sip, _ := sipFixture()
	number := Number{ProviderID: "number-1", E164: "+15550100100"}
	if err := backend.ConfigureNumber(context.Background(), number); err != nil {
		t.Fatal(err)
	}
	if err := backend.ConfigureNumber(context.Background(), number); err != nil {
		t.Fatal(err)
	}
	if len(sip.inbound) != 1 || len(sip.rules) != 1 {
		t.Fatalf("configuration duplicated: %d trunks, %d rules", len(sip.inbound), len(sip.rules))
	}
	for _, trunk := range sip.inbound {
		if len(trunk.AllowedAddresses) != 1 || trunk.AllowedAddresses[0] != "192.0.2.1/32" || len(trunk.Numbers) != 1 || trunk.Numbers[0] != number.E164 {
			t.Fatalf("inbound trunk = %+v", trunk)
		}
	}
	if err := backend.ReleaseNumber(context.Background(), number); err != nil {
		t.Fatal(err)
	}
	if len(sip.inbound) != 0 || len(sip.rules) != 0 {
		t.Fatal("release left inbound resources")
	}
}

func TestLiveKitSIPConfigValidation(t *testing.T) {
	valid := SIPConfig{APIURL: "https://media.example.com", APIKey: "key", APISecret: "12345678901234567890123456789012", OutboundAddress: "sip.example.com", InboundAllowedAddresses: []string{"192.0.2.1/32"}}
	if _, err := NewLiveKitSIP(valid); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*SIPConfig){
		"URL":                  func(c *SIPConfig) { c.APIURL = "https://user:pass@media.example.com" },
		"secret":               func(c *SIPConfig) { c.APISecret = "short" },
		"outbound":             func(c *SIPConfig) { c.OutboundAddress = "sip:sip.example.com" },
		"unrestricted inbound": func(c *SIPConfig) { c.InboundAllowedAddresses = nil },
		"partial auth":         func(c *SIPConfig) { c.OutboundAuthUsername = "user" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			change(&cfg)
			if _, err := NewLiveKitSIP(cfg); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestLiveKitSIPRecoversOriginalParticipantAfterUncertainStart(t *testing.T) {
	backend, sip, rooms := sipFixture()
	input := CallInput{NumberID: "number-1", From: "+15550100100", To: "+15550100200", RoomName: "phone-call-recovery", OperationID: "call-recovery", MaxDuration: 10 * time.Minute}
	started, err := backend.StartCall(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	rooms.participants[input.RoomName+"/"+started.Identity] = &livekit.ParticipantInfo{JoinedAtMs: 1_796_000_000_000, Attributes: map[string]string{"sip.callStatus": "active", "sip.callIDFull": "provider-call-recovered", "sip.trunkPhoneNumber": input.From, "sip.phoneNumber": input.To}}
	recovered, err := backend.Call(context.Background(), Call{RoomName: input.RoomName})
	if err != nil || recovered.Identity != started.Identity || recovered.ProviderID != "provider-call-recovered" || recovered.Status != "active" {
		t.Fatalf("recovered = %+v, %v", recovered, err)
	}
	if len(sip.calls) != 1 {
		t.Fatalf("recovery redialed: %d calls", len(sip.calls))
	}
}
