package memql

// STANDING WORK IS SET UP FROM MEMQL OS (work_stored_jobs.go), against stored
// rows. Postgres-gated like its neighbours.
//
// A responsibility is a standing or recurring directive. The planner's sweep
// fires it later as its owner, on a context that names no destination, so the
// goals it opens are kept in MemQL OS. Written from a deployable's page it
// would start work somewhere the person did not set it up and cannot see from
// there, so a call acting in a deployable writes none: not a new one, and not
// a change to one made in MemQL OS, which would switch MemQL OS work on from
// outside it.
//
// An email rule is the other kind whose row is the job: armed, it fires as its
// author in MemQL OS and reads its row again each time, so a change to the row
// is a change to what the armed rule does.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/id"
)

func TestStandingWorkIsSetUpFromMemQLOSOnly(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	person := askTestActor()
	actor, _ := auth.AccessFromContext(person)
	in := func(destination string) context.Context {
		there := *actor
		there.WorkScope = destination
		return auth.ContextWithAccessAsGiven(person, &there)
	}
	call := func(ctx context.Context, kind, name string, args map[string]any) ([]map[string]any, error) {
		t.Helper()
		rendered, err := parser.RenderCall(name, args)
		require.NoError(t, err)
		res, err := e.Execute(ctx, kind+" "+rendered)
		if err != nil {
			return nil, err
		}
		return MaterializeRows(res), nil
	}
	stored := func(responsibilityID string) map[string]any {
		t.Helper()
		rows, err := call(in(""), "query", "responsibilityById", map[string]any{"responsibilityId": responsibilityID})
		require.NoError(t, err)
		if len(rows) == 0 {
			return nil
		}
		return rows[0]
	}
	deployables := []string{"site:canvas:production", "site:canvas:sandbox"}
	fresh := id.NewShortId()

	// From a deployable nothing is created.
	for i, destination := range deployables {
		refusedID := fmt.Sprintf("standing-%s-refused-%d", fresh, i)
		_, err := call(in(destination), "mutation", "createResponsibility", map[string]any{
			"responsibilityId": refusedID, "statement": "Send the weekly report", "trigger": "recurring", "schedule": "0 9 * * 1",
		})
		require.ErrorContains(t, err, ErrStoredJobInMemQLOS.Error(), destination)
		require.Nil(t, stored(refusedID), "a refused create must store nothing")
	}

	// In MemQL OS it is created, as before.
	osID := "standing-" + fresh + "-os"
	_, err := call(in(""), "mutation", "createResponsibility", map[string]any{
		"responsibilityId": osID, "statement": "Send the weekly report", "trigger": "recurring", "schedule": "0 9 * * 1",
	})
	require.NoError(t, err)
	require.Equal(t, "draft", stored(osID)["status"])

	// From a deployable the MemQL OS row is neither changed nor switched on.
	for _, destination := range deployables {
		_, err = call(in(destination), "mutation", "updateResponsibility", map[string]any{"responsibilityId": osID, "statement": "Send it daily"})
		require.ErrorContains(t, err, ErrStoredJobInMemQLOS.Error(), destination)
		_, err = call(in(destination), "mutation", "setResponsibilityStatus", map[string]any{"responsibilityId": osID, "status": "active"})
		require.ErrorContains(t, err, ErrStoredJobInMemQLOS.Error(), destination)
	}
	unchanged := stored(osID)
	require.Equal(t, "Send the weekly report", unchanged["statement"])
	require.Equal(t, "draft", unchanged["status"])

	// THE REFUSAL READS NOTHING. It is decided by the kind and by where the
	// caller acts, so it is given before the stored row is looked at: no
	// statement of a refused write names the row. The same write from MemQL OS
	// is what shows the log is listening.
	logStatements(e.database())
	namingTheRow := func(ctx context.Context, status string) (int, error) {
		t.Helper()
		log := &statementLog{}
		_, callErr := call(context.WithValue(ctx, statementLogKey{}, log), "mutation", "setResponsibilityStatus",
			map[string]any{"responsibilityId": osID, "status": status})
		log.mu.Lock()
		defer log.mu.Unlock()
		naming := 0
		for _, statement := range log.statements {
			if strings.Contains(statement, osID) {
				naming++
			}
		}
		return naming, callErr
	}
	for _, destination := range deployables {
		naming, refusal := namingTheRow(in(destination), "paused")
		require.ErrorContains(t, refusal, ErrStoredJobInMemQLOS.Error(), destination)
		require.Zero(t, naming, "a refused write read the stored row (%s)", destination)
	}

	// In MemQL OS the person changes it, and the cluster's own write for the
	// owner (the sweep recording an evaluation, on a context that names no
	// destination) is what it always was.
	naming, err := namingTheRow(in(""), "active")
	require.NoError(t, err)
	require.NotZero(t, naming, "the statement log saw no statement naming the row for a write that was made")
	_, err = call(auth.ContextWithUserActor(context.Background(), actor.UserId), "mutation", "recordResponsibilityEvaluation",
		map[string]any{"responsibilityId": osID, "lastResult": "sent"})
	require.NoError(t, err)
	after := stored(osID)
	require.Equal(t, "active", after["status"])
	require.Equal(t, "sent", after["lastResult"])
}

// AN EMAIL RULE'S ROW IS READ EACH TIME THE RULE FIRES: who it mails, from which
// template, at whose address. A rule may fire on any kind of row, a goal
// among them, and it fires as its author in MemQL OS. So its row is written
// from MemQL OS only: a call acting in a deployable that could change one
// would choose what an armed rule reads out of MemQL OS work and where it is
// sent.
func TestAnEmailRuleIsWrittenFromMemQLOSOnly(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	e.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	// A rule is an organization's row and names a template of the same
	// organization. The person is an owner, whose rows default to the primary
	// account, so the form below names none.
	fresh := id.NewShortId()
	operator := "rule-owner-" + fresh
	seedPrincipal(t, e, operator, auth.RoleOwner)
	require.NoError(t, seedOrganizationAccount(t, e, "self", map[string]any{"name": "self", "status": "active", "domainStatus": "unverified"}))
	person := rankActorCtx(operator, auth.RoleOwner)
	actor, _ := auth.AccessFromContext(person)
	template := "rule-template-" + fresh
	_, err := e.Execute(auth.ContextWithInternalOrigin(person), fmt.Sprintf(
		`mutation createTemplate(templateId: %s, accountId: "self", name: "Rule", subject: "Subject", textBody: "Hello", versionTime: "2029-01-01T00:00:00Z")`,
		parser.QuoteString(template)))
	require.NoError(t, err)
	in := func(destination string) context.Context {
		there := *actor
		there.WorkScope = destination
		return auth.ContextWithAccessAsGiven(person, &there)
	}
	call := func(ctx context.Context, name string, args map[string]any) ([]map[string]any, error) {
		t.Helper()
		kind := "mutation"
		if name == "emailRuleById" {
			kind = "query"
		}
		rendered, err := parser.RenderCall(name, args)
		require.NoError(t, err)
		res, err := e.Execute(ctx, kind+" "+rendered)
		if err != nil {
			return nil, err
		}
		return MaterializeRows(res), nil
	}
	stored := func(ruleID string) map[string]any {
		t.Helper()
		rows, err := call(in(""), "emailRuleById", map[string]any{"emailRuleId": ruleID})
		require.NoError(t, err)
		if len(rows) == 0 {
			return nil
		}
		return rows[0]
	}
	form := func(ruleID, name, recipients string) map[string]any {
		return map[string]any{
			"emailRuleId": ruleID, "name": name, "triggerConcept": "v1:work:goal", "eventKind": "created",
			"templateId": template, "recipientMode": recipients,
		}
	}
	deployables := []string{"site:canvas:production", "site:canvas:sandbox"}

	// From a deployable no rule is written.
	for i, destination := range deployables {
		refusedID := fmt.Sprintf("rule-%s-refused-%d", fresh, i)
		_, err := call(in(destination), "createEmailRule", form(refusedID, "Tell me about new goals", "cluster_roles"))
		require.ErrorContains(t, err, ErrStoredJobInMemQLOS.Error(), destination)
		require.Nil(t, stored(refusedID), "a refused create must store nothing")
	}

	// In MemQL OS it is, as before.
	osID := "rule-" + fresh + "-os"
	_, err = call(in(""), "createEmailRule", form(osID, "Tell me about new goals", "cluster_roles"))
	require.NoError(t, err)
	require.Equal(t, "cluster_roles", stored(osID)["recipientMode"])

	// From a deployable the MemQL OS rule's form is not changed and the rule is
	// not switched.
	for _, destination := range deployables {
		_, err = call(in(destination), "updateEmailRule", form(osID, "Tell somebody else", "row_address"))
		require.ErrorContains(t, err, ErrStoredJobInMemQLOS.Error(), destination)
		_, err = call(in(destination), "setEmailRuleStatus", map[string]any{"emailRuleId": osID, "status": "paused"})
		require.ErrorContains(t, err, ErrStoredJobInMemQLOS.Error(), destination)
	}
	unchanged := stored(osID)
	require.Equal(t, "Tell me about new goals", unchanged["name"])
	require.Equal(t, "cluster_roles", unchanged["recipientMode"])
	require.Equal(t, "draft", unchanged["status"])

	// In MemQL OS the person edits it, and the rule's own firing (its author's
	// context, which names no destination, writing under internal origin)
	// still records itself.
	_, err = call(in(""), "updateEmailRule", form(osID, "Tell me about every new goal", "cluster_roles"))
	require.NoError(t, err)
	firing := auth.ContextWithInternalOrigin(auth.ContextWithUserActor(context.Background(), actor.UserId))
	_, err = call(firing, "recordEmailRuleFiring", map[string]any{"emailRuleId": osID, "firedCount": 1})
	require.NoError(t, err)
	after := stored(osID)
	require.Equal(t, "Tell me about every new goal", after["name"])
	require.EqualValues(t, 1, after["firedCount"])
}
