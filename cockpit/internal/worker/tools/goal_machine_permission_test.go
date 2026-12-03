//go:build darwin || linux

package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/znasllc-io/memql/cockpit/internal/worker/consent"
	permission "github.com/znasllc-io/memql/core/computerpermission"
)

func TestReviewedWriteChecksLocalConsentAndCannotRewriteLinkedFiles(t *testing.T) {
	root := realPermissionDirectory(t)
	victim := filepath.Join(root, "other")
	p := filepath.Join(root, "reviewed")
	if err := os.WriteFile(victim, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	args := map[string]any{"path": p, "content": "new"}
	envelope := permissionDispatch(t, permission.GoalWrite, p, "fs_write", args)
	denying := NewDispatcher(quietLogger(), DefaultPolicy(), &fakeGate{decision: consent.Decision{Allowed: false}})
	if _, fail := denying.Dispatch(ctx, envelope); fail == nil || fail.GetErrorCode() != "consent_required" {
		t.Fatalf("local refusal ignored: %v", fail)
	}
	d := NewDispatcher(quietLogger(), DefaultPolicy(), &fakeGate{decision: consent.Decision{Allowed: true}})
	if err := os.Symlink(victim, p); err != nil {
		t.Fatal(err)
	}
	if _, fail := d.Dispatch(ctx, envelope); fail == nil {
		t.Fatal("followed symlink")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(victim, p); err != nil {
		t.Fatal(err)
	}
	if _, fail := d.Dispatch(ctx, envelope); fail != nil {
		t.Fatal(fail)
	}
	for f, want := range map[string]string{p: "new", victim: "private"} {
		got, err := os.ReadFile(f)
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", f, got, err)
		}
	}
}

func TestReviewedDeletionStaysInTheOpenedParent(t *testing.T) {
	root := realPermissionDirectory(t)
	p := filepath.Join(root, "obsolete.txt")
	if err := os.WriteFile(p, []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"cmd": "/bin/rm -- ./obsolete.txt", "cwd": root}
	ctx := context.Background()
	d := NewDispatcher(quietLogger(), DefaultPolicy(), &fakeGate{decision: consent.Decision{Allowed: true}})
	for _, target := range []string{root, filepath.Join(root, "other.txt")} {
		if _, fail := d.Dispatch(ctx, permissionDispatch(t, permission.GoalRemove, target, "exec", args)); fail == nil {
			t.Fatal("altered deletion target accepted")
		}
	}
	if _, fail := d.Dispatch(ctx, permissionDispatch(t, permission.GoalRemove, p, "exec", args)); fail == nil || fail.GetErrorCode() != "denied_by_policy" {
		t.Fatal("signed goal bypassed the machine owner's shell policy")
	}
	d.policy.shell.Allow = append(d.policy.shell.Allow, "/bin/rm")
	ok, fail := d.Dispatch(ctx, permissionDispatch(t, permission.GoalRemove, p, "exec", args))
	if fail != nil || ok == nil || ok.GetExitCode() != 0 {
		t.Fatalf("reviewed deletion failed: %v %v", ok, fail)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatal("file still present", err)
	}
}
