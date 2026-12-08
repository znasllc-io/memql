package telephony

import (
	"context"
	"errors"
	"fmt"
	coreid "github.com/znasllc-io/memql/core/id"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/twitchtv/twirp"
	"google.golang.org/protobuf/types/known/durationpb"
)

type SIPConfig struct {
	APIURL                  string
	APIKey                  string
	APISecret               string
	OutboundAddress         string
	OutboundAuthUsername    string
	OutboundAuthPassword    string
	InboundAllowedAddresses []string
	InboundAuthUsername     string
	InboundAuthPassword     string
	MaxCallDuration         time.Duration
}

type sipAPI interface {
	CreateSIPParticipant(context.Context, *livekit.CreateSIPParticipantRequest) (*livekit.SIPParticipantInfo, error)
	ListSIPInboundTrunk(context.Context, *livekit.ListSIPInboundTrunkRequest) (*livekit.ListSIPInboundTrunkResponse, error)
	CreateSIPInboundTrunk(context.Context, *livekit.CreateSIPInboundTrunkRequest) (*livekit.SIPInboundTrunkInfo, error)
	ListSIPOutboundTrunk(context.Context, *livekit.ListSIPOutboundTrunkRequest) (*livekit.ListSIPOutboundTrunkResponse, error)
	CreateSIPOutboundTrunk(context.Context, *livekit.CreateSIPOutboundTrunkRequest) (*livekit.SIPOutboundTrunkInfo, error)
	ListSIPDispatchRule(context.Context, *livekit.ListSIPDispatchRuleRequest) (*livekit.ListSIPDispatchRuleResponse, error)
	CreateSIPDispatchRule(context.Context, *livekit.CreateSIPDispatchRuleRequest) (*livekit.SIPDispatchRuleInfo, error)
	DeleteSIPDispatchRule(context.Context, *livekit.DeleteSIPDispatchRuleRequest) (*livekit.SIPDispatchRuleInfo, error)
	DeleteSIPTrunk(context.Context, *livekit.DeleteSIPTrunkRequest) (*livekit.SIPTrunkInfo, error)
}

type sipRooms interface {
	GetParticipant(context.Context, *livekit.RoomParticipantIdentity) (*livekit.ParticipantInfo, error)
	RemoveParticipant(context.Context, *livekit.RoomParticipantIdentity) (*livekit.RemoveParticipantResponse, error)
}

type LiveKitSIP struct {
	sip   sipAPI
	rooms sipRooms
	cfg   SIPConfig
}

func NewLiveKitSIP(cfg SIPConfig) (*LiveKitSIP, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.APIURL))
	if err != nil || u.Host == "" || !map[string]bool{"http": true, "https": true, "ws": true, "wss": true}[u.Scheme] || u.User != nil {
		return nil, fmt.Errorf("%w: LiveKit control URL is invalid", ErrInvalid)
	}
	if cfg.APIKey == "" || len(cfg.APISecret) < 32 {
		return nil, fmt.Errorf("%w: LiveKit API credentials are incomplete", ErrUnavailable)
	}
	if cfg.OutboundAddress == "" || strings.Contains(cfg.OutboundAddress, "://") || strings.HasPrefix(strings.ToLower(cfg.OutboundAddress), "sip:") || strings.HasPrefix(strings.ToLower(cfg.OutboundAddress), "sips:") || strings.ContainsAny(cfg.OutboundAddress, "/?#") {
		return nil, fmt.Errorf("%w: outbound SIP address must be a host name", ErrInvalid)
	}
	if (cfg.OutboundAuthUsername == "") != (cfg.OutboundAuthPassword == "") {
		return nil, fmt.Errorf("%w: outbound SIP username and password must be supplied together", ErrInvalid)
	}
	if (cfg.InboundAuthUsername == "") != (cfg.InboundAuthPassword == "") {
		return nil, fmt.Errorf("%w: inbound SIP username and password must be supplied together", ErrInvalid)
	}
	if len(cfg.InboundAllowedAddresses) == 0 && cfg.InboundAuthUsername == "" {
		return nil, fmt.Errorf("%w: inbound SIP needs source addresses or authentication", ErrInvalid)
	}
	for _, address := range cfg.InboundAllowedAddresses {
		if _, err := netip.ParseAddr(address); err != nil {
			if _, prefixErr := netip.ParsePrefix(address); prefixErr != nil {
				return nil, fmt.Errorf("%w: invalid inbound SIP source address", ErrInvalid)
			}
		}
	}
	if cfg.MaxCallDuration <= 0 {
		cfg.MaxCallDuration = 30 * time.Minute
	}
	if cfg.MaxCallDuration > 2*time.Hour {
		return nil, fmt.Errorf("%w: maximum call duration exceeds two hours", ErrInvalid)
	}
	control := cfg.APIURL
	if strings.HasPrefix(control, "wss://") {
		control = "https://" + strings.TrimPrefix(control, "wss://")
	} else if strings.HasPrefix(control, "ws://") {
		control = "http://" + strings.TrimPrefix(control, "ws://")
	}
	return &LiveKitSIP{sip: lksdk.NewSIPClient(control, cfg.APIKey, cfg.APISecret), rooms: lksdk.NewRoomServiceClient(control, cfg.APIKey, cfg.APISecret), cfg: cfg}, nil
}

func (s *LiveKitSIP) outboundTrunk(ctx context.Context) (string, error) {
	const name = "callkey-phone-outbound"
	list, err := s.sip.ListSIPOutboundTrunk(ctx, &livekit.ListSIPOutboundTrunkRequest{})
	if err != nil {
		return "", err
	}
	for _, trunk := range list.GetItems() {
		if trunk.GetName() == name {
			return trunk.GetSipTrunkId(), nil
		}
	}
	created, err := s.sip.CreateSIPOutboundTrunk(ctx, &livekit.CreateSIPOutboundTrunkRequest{Trunk: &livekit.SIPOutboundTrunkInfo{
		Name: name, Address: s.cfg.OutboundAddress, AuthUsername: s.cfg.OutboundAuthUsername, AuthPassword: s.cfg.OutboundAuthPassword,
	}})
	if err != nil {
		return "", err
	}
	return created.GetSipTrunkId(), nil
}

func (s *LiveKitSIP) StartCall(ctx context.Context, in CallInput) (Call, error) {
	if !ValidE164(in.From) || !ValidE164(in.To) || strings.TrimSpace(in.RoomName) == "" || !ValidOperationID(in.OperationID) {
		return Call{}, ErrInvalid
	}
	trunk, err := s.outboundTrunk(ctx)
	if err != nil {
		return Call{}, Uncertain(err)
	}
	duration := in.MaxDuration
	if duration <= 0 {
		duration = s.cfg.MaxCallDuration
	}
	if duration > s.cfg.MaxCallDuration {
		return Call{}, ErrInvalid
	}
	identity := "phone-" + in.OperationID
	participant, err := s.sip.CreateSIPParticipant(ctx, &livekit.CreateSIPParticipantRequest{
		SipTrunkId: trunk, SipCallTo: in.To, SipNumber: in.From, RoomName: in.RoomName,
		ParticipantIdentity: identity, ParticipantName: "Phone",
		ParticipantAttributes: map[string]string{"callkey.operation": in.OperationID, "telephony.direction": "outbound"},
		MaxCallDuration:       durationpb.New(duration), WaitUntilAnswered: false,
	})
	if err != nil {
		return Call{}, Uncertain(err)
	}
	return Call{ProviderID: participant.GetSipCallId(), NumberID: in.NumberID, Direction: "outbound", From: in.From, To: in.To, RoomName: in.RoomName, Identity: participant.GetParticipantIdentity(), Status: "dialing"}, nil
}

func (s *LiveKitSIP) EndCall(ctx context.Context, call Call) error {
	if call.RoomName == "" || call.Identity == "" {
		return ErrInvalid
	}
	_, err := s.rooms.RemoveParticipant(ctx, &livekit.RoomParticipantIdentity{Room: call.RoomName, Identity: call.Identity})
	if isTwirpNotFound(err) {
		return nil
	}
	if err != nil {
		return Uncertain(err)
	}
	return nil
}

func (s *LiveKitSIP) Call(ctx context.Context, call Call) (Call, error) {
	if call.RoomName == "" {
		return Call{}, ErrInvalid
	}
	if call.Identity == "" {
		operation := strings.TrimPrefix(call.RoomName, "phone-")
		if operation == call.RoomName || !ValidOperationID(operation) {
			return Call{}, ErrInvalid
		}
		call.Identity = call.RoomName
	}
	participant, err := s.rooms.GetParticipant(ctx, &livekit.RoomParticipantIdentity{Room: call.RoomName, Identity: call.Identity})
	if isTwirpNotFound(err) {
		return Call{}, ErrNotFound
	}
	if err != nil {
		return Call{}, err
	}
	out := call
	if out.ProviderID == "" {
		out.ProviderID = participant.GetAttributes()["sip.callIDFull"]
		if out.ProviderID == "" {
			out.ProviderID = participant.GetAttributes()["sip.callID"]
		}
	}
	out.Status = participant.GetAttributes()["sip.callStatus"]
	if out.Status == "" {
		out.Status = "active"
	}
	out.From = participant.GetAttributes()["sip.trunkPhoneNumber"]
	out.To = participant.GetAttributes()["sip.phoneNumber"]
	if participant.GetJoinedAtMs() > 0 {
		out.AnsweredAt = time.UnixMilli(participant.GetJoinedAtMs()).UTC()
	} else if participant.GetJoinedAt() > 0 {
		out.AnsweredAt = time.Unix(participant.GetJoinedAt(), 0).UTC()
	}
	return out, nil
}

func phoneResourceName(prefix, id string) string {
	digest := coreid.NewUntracked().FromString(id)
	return fmt.Sprintf("%s-%s", prefix, digest[:16])
}

func (s *LiveKitSIP) inboundTrunk(ctx context.Context, n Number) (string, string, error) {
	name := phoneResourceName("callkey-phone-inbound", n.ProviderID)
	list, err := s.sip.ListSIPInboundTrunk(ctx, &livekit.ListSIPInboundTrunkRequest{})
	if err != nil {
		return "", "", err
	}
	for _, trunk := range list.GetItems() {
		if trunk.GetName() == name {
			return trunk.GetSipTrunkId(), name, nil
		}
	}
	created, err := s.sip.CreateSIPInboundTrunk(ctx, &livekit.CreateSIPInboundTrunkRequest{Trunk: &livekit.SIPInboundTrunkInfo{
		Name: name, Numbers: []string{n.E164}, AllowedAddresses: append([]string{}, s.cfg.InboundAllowedAddresses...),
		AuthUsername: s.cfg.InboundAuthUsername, AuthPassword: s.cfg.InboundAuthPassword,
		MaxCallDuration: durationpb.New(s.cfg.MaxCallDuration),
	}})
	if err != nil {
		return "", "", err
	}
	return created.GetSipTrunkId(), name, nil
}

func (s *LiveKitSIP) ConfigureNumber(ctx context.Context, n Number) error {
	if n.ProviderID == "" || !ValidE164(n.E164) {
		return ErrInvalid
	}
	trunk, name, err := s.inboundTrunk(ctx, n)
	if err != nil {
		return err
	}
	rules, err := s.sip.ListSIPDispatchRule(ctx, &livekit.ListSIPDispatchRuleRequest{})
	if err != nil {
		return err
	}
	for _, rule := range rules.GetItems() {
		if rule.GetName() == name {
			return nil
		}
	}
	_, err = s.sip.CreateSIPDispatchRule(ctx, &livekit.CreateSIPDispatchRuleRequest{DispatchRule: &livekit.SIPDispatchRuleInfo{
		Name: name, TrunkIds: []string{trunk}, Numbers: []string{n.E164},
		Attributes: map[string]string{"callkey.number": n.ProviderID},
		Rule:       &livekit.SIPDispatchRule{Rule: &livekit.SIPDispatchRule_DispatchRuleIndividual{DispatchRuleIndividual: &livekit.SIPDispatchRuleIndividual{RoomPrefix: name + "-"}}},
	}})
	return err
}

func (s *LiveKitSIP) ReleaseNumber(ctx context.Context, n Number) error {
	name := phoneResourceName("callkey-phone-inbound", n.ProviderID)
	rules, err := s.sip.ListSIPDispatchRule(ctx, &livekit.ListSIPDispatchRuleRequest{})
	if err != nil {
		return err
	}
	for _, rule := range rules.GetItems() {
		if rule.GetName() == name {
			if _, err := s.sip.DeleteSIPDispatchRule(ctx, &livekit.DeleteSIPDispatchRuleRequest{SipDispatchRuleId: rule.GetSipDispatchRuleId()}); err != nil && !isTwirpNotFound(err) {
				return err
			}
		}
	}
	trunks, err := s.sip.ListSIPInboundTrunk(ctx, &livekit.ListSIPInboundTrunkRequest{})
	if err != nil {
		return err
	}
	for _, trunk := range trunks.GetItems() {
		if trunk.GetName() == name {
			if _, err := s.sip.DeleteSIPTrunk(ctx, &livekit.DeleteSIPTrunkRequest{SipTrunkId: trunk.GetSipTrunkId()}); err != nil && !isTwirpNotFound(err) {
				return err
			}
		}
	}
	return nil
}

func isTwirpNotFound(err error) bool {
	var twerr twirp.Error
	return errors.As(err, &twerr) && twerr.Code() == twirp.NotFound
}
