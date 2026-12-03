package work

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	permission "github.com/znasllc-io/memql/core/computerpermission"
)

func TestGoalMachineClaims_DB(t *testing.T) {
	a, b := freshActsDBPair(t, openActsDB(t), openActsDB(t))
	ctx := actorCtx(a.owner)
	run := a.openRun(t, nil)
	req := permission.Request{OwnerID: a.owner, AgentID: "agent", RunID: run, MachineID: "mine", Tool: "workerHost", Action: "fs_write", Args: map[string]any{"path": "/project/draft", "content": "approved"}}
	s, verb, description, err := permission.GoalOperation(req, "")
	require.NoError(t, err)
	s.MachineID, s.MachineLabel, s.RegistrationID = req.MachineID, "My laptop", "laptop"
	effect := workstate.GoalPlanEffect{Operation: verb, Description: description, Target: s.Directory, Destructive: s.GoalMutates(), ComputerPermission: s.Map()}
	opaque := req
	opaque.Action = "exec"
	opaque.Args = map[string]any{"cwd": "/project", "cmd": "make test"}
	separate, commandVerb, commandDetail, err := permission.SupplementalOperation(opaque, "exact_command")
	require.NoError(t, err)
	separate.MachineID, separate.MachineLabel, separate.RegistrationID = s.MachineID, s.MachineLabel, s.RegistrationID
	commandEffect := workstate.GoalPlanEffect{Operation: commandVerb, Description: commandDetail, Target: separate.Directory, Destructive: true, ComputerPermission: separate.Map()}
	httpReq := req
	httpReq.Action = "http_fetch"
	httpReq.Args = map[string]any{"url": "https://example.test/"}
	session, sessionVerb, sessionDetail, err := permission.SupplementalOperation(httpReq, "http")
	require.NoError(t, err)
	session.MachineID, session.MachineLabel, session.RegistrationID = s.MachineID, s.MachineLabel, s.RegistrationID
	httpEffect := workstate.GoalPlanEffect{Operation: sessionVerb, Description: sessionDetail, Target: s.MachineID, Destructive: true, ComputerPermission: session.Map()}
	inspect := func(context.Context, string, string, map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
		return "source", []workstate.GoalPlanStep{{Title: "Replace draft", Effects: []workstate.GoalPlanEffect{effect, commandEffect, httpEffect}}}, false, nil
	}
	a.i.SetGoalTemplateInspector(inspect)
	b.i.SetGoalTemplateInspector(inspect)
	_, err = b.i.Find(ctx, req)
	require.ErrorIs(t, err, permission.ErrGoalReviewRequired)
	pending, err := a.i.ReviewGoalEffect(ctx, a.owner, run, effect)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	_, err = b.i.Claim(ctx, pending, req, s.RegistrationID, s.MachineID)
	require.Error(t, err)
	db, err := a.i.gatePool()
	require.NoError(t, err)
	review, err := readGoalPlan(ctx, db, a.owner, run)
	require.NoError(t, err)
	require.NotNil(t, review)
	intent, err := goalproof.NewIntent(a.owner, review.id, review.hash, true)
	require.NoError(t, err)
	proof, err := goalproof.Issue(ctx, db, intent)
	require.NoError(t, err)
	_, err = a.i.handleDecideApproval(ctx, map[string]any{"approvalId": pending, "decision": "approved", "answer": map[string]any{"proof": proof, "acknowledged": true}}, 0)
	require.NoError(t, err)
	placed, err := b.i.GoalMachineAutoPlacement(ctx, req, s.RegistrationID, s.MachineID)
	require.NoError(t, err)
	require.True(t, placed)
	_, err = b.i.GoalMachineAutoPlacement(ctx, req, "other", "another-machine")
	require.ErrorIs(t, err, permission.ErrGoalReviewRequired)
	grant, err := b.i.Find(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, grant)
	_, err = b.i.Claim(ctx, pending, req, "other", s.MachineID)
	require.Error(t, err)
	changed := req
	changed.Args = map[string]any{"path": "/project/draft", "content": "changed"}
	_, err = b.i.Find(ctx, changed)
	require.ErrorIs(t, err, permission.ErrGoalReviewRequired)
	var scopes [2]*permission.Scope
	var errs [2]error
	var group sync.WaitGroup
	for n, replica := range []*Integration{a.i, b.i} {
		group.Add(1)
		go func() {
			defer group.Done()
			scopes[n], errs[n] = replica.Claim(ctx, grant.ID, req, s.RegistrationID, s.MachineID)
		}()
	}
	group.Wait()
	require.NotEqual(t, errs[0] == nil, errs[1] == nil, "exactly one stream holder can dispatch the reviewed change")
	accepted := scopes[0]
	if accepted == nil {
		accepted = scopes[1]
	}
	require.NotNil(t, accepted)
	require.NotEmpty(t, accepted.GoalClaim)
	require.NoError(t, b.i.ReleaseGoalMachineClaim(ctx, a.owner, run, accepted.GoalClaim))
	retried, err := a.i.Claim(ctx, grant.ID, req, s.RegistrationID, s.MachineID)
	require.NoError(t, err)
	require.NotEqual(t, retried.GoalClaim, accepted.GoalClaim)
	require.NoError(t, b.i.ReleaseGoalMachineClaim(ctx, a.owner, run, accepted.GoalClaim))
	_, err = b.i.Claim(ctx, grant.ID, req, s.RegistrationID, s.MachineID)
	require.Error(t, err, "an old refusal cannot clear a newer dispatch")

	// A signed reference to opaque commands or network sessions confers no
	// authority to use them. Only the separate decision on THIS signed plan can.
	_, err = b.i.Find(ctx, opaque)
	require.ErrorIs(t, err, permission.ErrGoalSupplementalRequired)
	exact := separate
	exact.Kind, exact.Directory, exact.AllowedModes = "exact_command", "", []string{"once", "always"}
	record := func(subject map[string]any, answer map[string]any) string {
		id := newRowId(approvalConcept)
		a.write(t, "createWorkApproval", map[string]any{"approvalId": id, "runId": run, "kind": "scopeElevation", "subject": subject, "artifactHash": workstate.ArtifactHash(subject), "requestedAt": rfc(time.Now()), "expiresAt": rfc(time.Now().Add(time.Hour))})
		a.write(t, "decideWorkApproval", map[string]any{"approvalId": id, "decision": "approved", "decidedBy": a.owner, "decidedAt": rfc(time.Now()), "answer": answer})
		return id
	}
	cmdSubject := map[string]any{"agentId": req.AgentID, "computerPermission": exact.Map(), "goalPlanApprovalId": "other-plan"}
	record(cmdSubject, map[string]any{"permissionMode": "always"})
	_, err = b.i.Find(ctx, opaque)
	require.ErrorIs(t, err, permission.ErrGoalSupplementalRequired)
	cmdSubject["goalPlanApprovalId"] = grant.ID
	exactID := record(cmdSubject, map[string]any{"permissionMode": "once"})
	opaqueGrant, err := b.i.Find(ctx, opaque)
	require.NoError(t, err)
	require.True(t, samePermissionID(exactID, opaqueGrant.ID))
	_, err = b.i.Claim(ctx, opaqueGrant.ID, opaque, s.RegistrationID, s.MachineID)
	require.NoError(t, err)
	_, err = b.i.Claim(ctx, opaqueGrant.ID, opaque, s.RegistrationID, s.MachineID)
	require.Error(t, err)
	_, err = b.i.GoalMachineSessionScope(ctx, httpReq, s.RegistrationID, map[string]string{"machineId": s.MachineID, "room": "studio"})
	require.ErrorIs(t, err, permission.ErrGoalSupplementalRequired)
	httpSubject := map[string]any{"agentId": req.AgentID, "goalPlanApprovalId": grant.ID, "registrationId": s.RegistrationID, "requireLabels": map[string]any{"machineId": s.MachineID, "room": "studio"}, "sessionKind": "http", "sessionScope": "observe"}
	httpSubject["agentId"] = "v1:identity:user:" + memql.BareShortId(req.AgentID)
	record(httpSubject, nil)
	_, err = b.i.GoalMachineSessionScope(ctx, httpReq, s.RegistrationID, map[string]string{"machineId": s.MachineID, "room": "studio"})
	require.ErrorIs(t, err, permission.ErrGoalSupplementalRequired)
	httpSubject["agentId"] = req.AgentID
	record(httpSubject, nil)
	sc, err := b.i.GoalMachineSessionScope(ctx, httpReq, s.RegistrationID, map[string]string{"machineId": s.MachineID, "room": "studio"})
	require.NoError(t, err)
	require.Equal(t, "observe", sc)
	_, err = b.i.GoalMachineSessionScope(ctx, httpReq, "different", map[string]string{"machineId": s.MachineID, "room": "studio"})
	require.Error(t, err)
	_, err = b.i.GoalMachineSessionScope(ctx, httpReq, s.RegistrationID, map[string]string{"machineId": s.MachineID, "room": "elsewhere"})
	require.ErrorIs(t, err, permission.ErrGoalSupplementalRequired)
	opaque.Args["cmd"] = "make deploy"
	_, err = b.i.Find(ctx, opaque)
	require.ErrorIs(t, err, permission.ErrGoalReviewRequired)
}
