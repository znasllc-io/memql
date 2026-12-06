//go:build agent

package worker

import (
	"context"
	"testing"
	"time"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	workerservice "github.com/znasllc-io/memql/component/worker"
	permission "github.com/znasllc-io/memql/core/computerpermission"
)

type signedAdmissionAuthority struct{ permissionTestAuthority }

func (*signedAdmissionAuthority) GoalMachinePlanID(context.Context, string, string) (string, error) {
	return "current-review", nil
}
func (*signedAdmissionAuthority) GoalMachineSessionScope(context.Context, permission.Request, string, map[string]string) (string, error) {
	return "", permission.ErrGoalSupplementalRequired
}

type admissionPreferences struct {
	*fakeStore
	disabled bool
}

func (s *admissionPreferences) UserPreferences(context.Context, string) (Preferences, error) {
	return Preferences{KillSwitchEngaged: s.disabled}, nil
}

func TestGoalMachineAdmissionChecksLiveReceiver(t *testing.T) {
	h := newHop(t, func(context.Context, *memqlv1.ToolDispatch, func(*memqlv1.ToolStream)) (*memqlv1.ToolResult, error) {
		t.Fatal("admission must not dispatch")
		return nil, nil
	}, func(c *Candidate) { c.MachineId = "machine" })
	w := h.registry.WorkerById("laptop")
	w.Labels = map[string]string{"machineId": "machine"}
	s := &admissionPreferences{fakeStore: h.store}
	a := &signedAdmissionAuthority{}
	req := h.request()
	req.computerPermission = &permission.Grant{ID: "current-review"}
	check := func(capability string) error {
		return checkGoalMachineAdmission(authorityCtx(t, h.owner), a, s, req, w, capability)
	}
	const cap = workerservice.CapabilityHeadless
	if err := check(cap); err != nil {
		t.Fatal(err)
	}
	if err := checkGoalMachineAdmission(authorityCtx(t, h.owner), nil, &EngineStore{}, req, w, cap); err == nil {
		t.Fatal("missing work authority admitted")
	}
	s.disabled = true
	if err := check(cap); err == nil {
		t.Fatal("disabled computer use admitted")
	}
	s.disabled = false
	h.store.machines[0].RevokedAt = at(1)
	if err := check(cap); err == nil {
		t.Fatal("revoked registration admitted")
	}
	h.store.machines[0].RevokedAt = time.Time{}
	if err := check("other-capability"); err == nil {
		t.Fatal("wrong capability admitted")
	}
	w.Labels["machineId"] = "different"
	if err := check(cap); err == nil {
		t.Fatal("different device admitted")
	}
	w.Labels["machineId"] = "machine"
	req.computerPermission = nil
	if err := check(cap); err == nil {
		t.Fatal("missing independent session admitted")
	}
	req.RunId = ""
	if err := check(cap); err == nil {
		t.Fatal("missing run admitted")
	}
}
