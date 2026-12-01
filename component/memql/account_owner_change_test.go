package memql

import "testing"

// The preview of an owner change reaches the accounts integration's handler
// (integrations/accounts/owner_change_preview.go), and declares no capability:
// whom it answers is the engine's rule over the rows (PreviewAccountOwnerChange),
// the change's own, never a part a role can be given. Read from the embedded
// tree, so a renamed executor or an added annotation fails here.
func TestTheOwnerChangePreviewBuiltinLeavesWhoToTheRows(t *testing.T) {
	e := treeBuiltinEngine(t)
	fn, err := e.functions.Get("accountOwnerChangePreview")
	if err != nil || fn == nil {
		t.Fatalf("accountOwnerChangePreview is not in the loaded tree: %v", err)
	}
	if fn.Executor != "integration.accounts.ownerChangePreview" {
		t.Fatalf("accountOwnerChangePreview runs %q, want integration.accounts.ownerChangePreview", fn.Executor)
	}
	if fn.RequiresCapability.declared() {
		t.Fatalf("accountOwnerChangePreview declares %s; who may preview an owner change is the rows' to say, as for the change", fn.RequiresCapability)
	}
}
