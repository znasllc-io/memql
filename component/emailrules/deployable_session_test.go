package emailrules

// AN EMAIL RULE IS MANAGED FROM MEMQL OS (component/memql work_stored_jobs.go).
//
// A rule is a stored job: armed once, it fires later as its author on a
// context that names no Work destination, which is MemQL OS, and its row is
// read again each time it fires. So a call acting in a deployable neither arms
// one nor turns one off. The engine refuses the arming and the retirement
// themselves; these two entry points ask first, so a refused call reads
// nothing, writes no version of the rule's bundle and leaves the rule's row
// saying what it said.

import (
	"context"
	"errors"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// ownerActingIn is the rule's owner acting in a Work destination ("" is MemQL
// OS).
func ownerActingIn(destination string) context.Context {
	return auth.ContextWithAccessAsGiven(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:owner1", Role: auth.RoleOwner, WorkScope: destination,
	})
}

func armedRuleRow() map[string]any {
	armed := ruleRow()
	armed["status"] = "active"
	armed["bundleId"] = "v1:authoring:bundle:emrab12cd34v1"
	return armed
}

func TestACallActingInADeployableNeitherArmsNorRetiresARule(t *testing.T) {
	const owner, rule = "v1:identity:user:owner1", "v1:campaigns:emailRule:ab12cd34"
	acts := map[string]func(*Activator, context.Context) error{
		"arm":    func(a *Activator, ctx context.Context) error { _, err := a.Activate(ctx, owner, rule); return err },
		"retire": func(a *Activator, ctx context.Context) error { _, err := a.Retire(ctx, owner, rule); return err },
	}
	for _, destination := range []string{"site:canvas:production", "site:canvas:sandbox"} {
		for name, act := range acts {
			t.Run(destination+"/"+name, func(t *testing.T) {
				reached := ""
				e := &fakeEngine{rule: armedRuleRow(),
					activate: func(string, string) error { reached = "activation"; return nil },
					retire:   func(string, string) error { reached = "retirement"; return nil },
				}
				err := act(NewActivator(e, deps()), ownerActingIn(destination))
				if !errors.Is(err, memql.ErrStoredJobInMemQLOS) {
					t.Fatalf("err = %v, want the refusal that says where a stored job is managed", err)
				}
				if len(e.calls) != 0 {
					t.Errorf("a refused call read or wrote: %v", e.calls)
				}
				if reached != "" {
					t.Errorf("a refused call reached the engine's %s", reached)
				}
			})
		}
	}
}

// The same person in MemQL OS arms and retires, as before: the helper's actor
// is not what refuses.
func TestTheSamePersonInMemQLOSStillArmsAndRetiresARule(t *testing.T) {
	const owner, rule = "v1:identity:user:owner1", "v1:campaigns:emailRule:ab12cd34"
	armed, err := NewActivator(&fakeEngine{rule: ruleRow()}, deps()).Activate(ownerActingIn(""), owner, rule)
	if err != nil || armed.Status != "active" {
		t.Fatalf("Activate in MemQL OS: status %q, err %v", armed.Status, err)
	}
	retired, err := NewActivator(&fakeEngine{rule: armedRuleRow()}, deps()).Retire(ownerActingIn(""), owner, rule)
	if err != nil || retired.Status != "paused" {
		t.Fatalf("Retire in MemQL OS: status %q, err %v", retired.Status, err)
	}
}

// WHO MAY ARM IS ANSWERED BEFORE WHERE THEY ASK: a caller who may not arm a
// rule anywhere is told that, not sent to MemQL OS to be refused there.
func TestWhoMayArmIsAnsweredBeforeWhereTheyAsk(t *testing.T) {
	writer := auth.ContextWithAccessAsGiven(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:owner1", Role: auth.RoleWriter, WorkScope: "site:canvas:production",
	})
	e := &fakeEngine{rule: ruleRow()}
	_, err := NewActivator(e, deps()).Activate(writer, "v1:identity:user:owner1", "v1:campaigns:emailRule:ab12cd34")
	if err == nil || errors.Is(err, memql.ErrStoredJobInMemQLOS) {
		t.Fatalf("err = %v, want the refusal that says who may arm a rule", err)
	}
	if len(e.calls) != 0 {
		t.Errorf("a refused call read or wrote: %v", e.calls)
	}
}
