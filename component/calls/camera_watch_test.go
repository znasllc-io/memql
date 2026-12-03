package calls

import (
	"strings"
	"testing"
	"time"
)

func watchGrant(now time.Time) DelegationRequest {
	return DelegationRequest{Action: "create", Label: "Scout", Purpose: "Watch the approved front camera.", ConductVersion: AgentConductVersion, Terms: AgentTermsVersion, Participation: "adults_only", Scopes: []string{"join", "frames", "notify"}, ResourceIDs: []string{"camera-front"}, FramePaceSeconds: 30, FrameRecipient: "My agent on Anthropic's API", FrameDeclaration: CameraWatchDeclarationVersion, MaxCallCents: 1000, PeriodLimitCents: 1000, LifetimeLimitCents: 1000, MaxParticipants: 8, MaxDurationMinutes: 60, ExpiresAt: now.Add(time.Hour)}
}

func TestCameraWatchApprovalIsExplicitAndAdditive(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	grant := watchGrant(now)
	if !ValidDelegationApproval(grant, now) {
		t.Fatal("the complete watch approval was refused")
	}
	old := grant
	old.Scopes = []string{"join"}
	old.ResourceIDs, old.FramePaceSeconds, old.FrameRecipient, old.FrameDeclaration = nil, 0, "", ""
	if !ValidDelegationApproval(old, now) {
		t.Fatal("an old grant without watch fields stopped being readable")
	}
	for name, change := range map[string]func(*DelegationRequest){
		"no camera":             func(r *DelegationRequest) { r.ResourceIDs = nil },
		"too fast":              func(r *DelegationRequest) { r.FramePaceSeconds = 1 },
		"unsupported pace":      func(r *DelegationRequest) { r.FramePaceSeconds = 45 },
		"no recipient":          func(r *DelegationRequest) { r.FrameRecipient = "" },
		"untrimmed recipient":   func(r *DelegationRequest) { r.FrameRecipient = " agent " },
		"no declaration":        func(r *DelegationRequest) { r.FrameDeclaration = "" },
		"wrong declaration":     func(r *DelegationRequest) { r.FrameDeclaration = "next-version" },
		"children":              func(r *DelegationRequest) { r.Participation = "children_present"; r.AuthorityAccepted = true },
		"stills without frames": func(r *DelegationRequest) { r.Scopes = []string{"join"}; r.StillsOnly = true },
		"alerts without notify": func(r *DelegationRequest) { r.Scopes = []string{"join", "frames"}; r.NotifyAlerts = true },
	} {
		t.Run(name, func(t *testing.T) {
			changed := grant
			change(&changed)
			if ValidDelegationApproval(changed, now) {
				t.Fatal("an incomplete or broader watch approval was accepted")
			}
		})
	}
	for _, pace := range CameraWatchPaces {
		grant.FramePaceSeconds = pace
		if !ValidDelegationApproval(grant, now) {
			t.Errorf("approved pace %d was refused", pace)
		}
	}
}

func TestCameraWatchRequestsAreClosedAndBounded(t *testing.T) {
	if !ValidCameraViewRequest(CameraViewRequest{Action: "open", RoomID: "call", IntervalSeconds: 5, Note: "Watch the gate"}) || !ValidCameraViewRequest(CameraViewRequest{Action: "close", RoomID: "call"}) {
		t.Fatal("valid view actions were refused")
	}
	for _, request := range []CameraViewRequest{{Action: "open", RoomID: "call", IntervalSeconds: 4}, {Action: "open", RoomID: "call", IntervalSeconds: 5, Note: strings.Repeat("n", 1001)}, {Action: "delete", RoomID: "call"}, {Action: "close", RoomID: "call", Note: "not part of close"}} {
		if ValidCameraViewRequest(request) {
			t.Errorf("invalid viewing was accepted: %+v", request)
		}
	}
	for _, kind := range []string{"alert", "report"} {
		if !ValidCameraNotifyRequest(CameraNotifyRequest{RoomID: "call", Kind: kind, Text: "A bounded finding", IdempotencyKey: "notify-operation-0001"}) {
			t.Errorf("a valid %s was refused", kind)
		}
	}
	for _, request := range []CameraNotifyRequest{{RoomID: "call", Kind: "report", Text: "https://example.test", IdempotencyKey: "notify-operation-0001"}, {RoomID: "call", Kind: "alert", Text: strings.Repeat("a", 501), IdempotencyKey: "notify-operation-0001"}, {RoomID: "call", Kind: "report", Text: strings.Repeat("a", 4001), IdempotencyKey: "notify-operation-0001"}, {RoomID: "call", Kind: "other", Text: "text", IdempotencyKey: "notify-operation-0001"}} {
		if ValidCameraNotifyRequest(request) {
			t.Errorf("invalid notification was accepted: %+v", request)
		}
	}
}
