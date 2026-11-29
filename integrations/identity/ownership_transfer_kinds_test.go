package identity

import (
	"testing"

	"github.com/znasllc-io/memql/component/memql"
)

// NOTHING STAMPED AT BIRTH PASSES TO AN ACCOUNT'S OWNER. When a client account
// removes a person, the things they built there pass to the account's owner
// (component/memql/account_row_pass.go). That pass names the two
// stampedAtBirth kinds it skips rather than reading this map, because
// component/memql cannot import this package; this test holds the two
// together, so a kind added here is never handed on there.
func TestNothingStampedAtBirthPassesToAnAccountsOwner(t *testing.T) {
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	if !memql.PassesToAccountOwner("v1:platform:site") {
		t.Fatal("a site does not pass to the account's owner, so this parity is not being measured")
	}
	for concept, reason := range stampedAtBirth {
		if memql.PassesToAccountOwner(concept) {
			t.Errorf("%s passes to an account's owner when its owner is removed, but its owner stays where "+
				"it was stamped: %s. Exclude it in component/memql/account_row_pass.go", concept, reason)
		}
	}
}
