package refresh

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// A session for a deployable is found by a digest that a build from before
// destinations cannot compute.
//
// The destination of a refresh credential is the text after its dot, and the
// session row is found by a digest of the credential. An older identity
// replica digests the whole string, so it found the row of a deployable's
// session, knew nothing of the suffix, and rotated it into a plain credential
// and a MemQL OS access token: during a roll, or after a rollback, a
// deployable's session became the person's MemQL OS session in one refresh.
// Under a digest of its own the older build finds no session and answers
// "sign in again".
//
// MemQL OS's credentials are digested exactly as before: every session that
// exists today keeps refreshing across the upgrade, in both directions.
func TestADeployablesCredentialIsStoredUnderADigestAnOlderBuildCannotCompute(t *testing.T) {
	older := func(plain string) string {
		sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
		return hex.EncodeToString(sum[:])
	}

	plain, hash, err := NewScopedRefreshToken("")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, ".") || hash != older(plain) || HashRefreshToken(plain) != hash {
		t.Fatalf("a MemQL OS credential %q is stored under %q; an older build computes %q and every existing session depends on that", plain, hash, older(plain))
	}

	const production, sandbox = "site:studio:production", "site:studio:sandbox"
	plain, hash, err = NewScopedRefreshToken(production)
	if err != nil {
		t.Fatal(err)
	}
	random, scope, _ := strings.Cut(plain, ".")
	if scope != production || random == "" {
		t.Fatalf("credential %q does not carry its destination", plain)
	}
	if hash == older(plain) {
		t.Fatal("a deployable's credential is stored under the digest an older build computes: that build would find the session and continue it as a MemQL OS one")
	}
	if HashRefreshToken(plain) != hash || HashRefreshToken(" "+plain+"\n") != hash {
		t.Fatal("the digest a lookup computes is not the digest the credential was stored under")
	}
	// The destination is part of what is digested: the same secret with
	// another destination, or with none, finds nothing.
	for _, other := range []string{random + "." + sandbox, random, random + "."} {
		if HashRefreshToken(other) == hash {
			t.Fatalf("%q finds the session of %q", other, plain)
		}
	}
	// And a deployable's digest is never an older build's digest of anything
	// a caller could present instead.
	if HashRefreshToken(plain) == older(random) || older(plain) == HashRefreshToken(random) {
		t.Fatal("the two digests collide across kinds")
	}
}
