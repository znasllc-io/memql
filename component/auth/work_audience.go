package auth

import (
	"errors"
	"strings"
)

// WorkAudience is the audience of a session for a deployable, derived from
// the installation's own so that the issuer and every verifier agree on it
// from the one value each already holds.
//
// WHY A DEPLOYABLE SESSION HAS AN AUDIENCE OF ITS OWN. Its token used to be
// an ordinary access token with one more claim, `work_scope`. Whatever had
// not been taught the claim took the token for the person's MemQL OS session:
// an engine from before destinations existed (a replica rolled back, or not
// yet rolled forward), identity's own bearer routes, an endpoint that built
// its actor from the subject and the role. Each of those crossed the line the
// claim draws, and none of them failed. Under an audience of its own the same
// readers refuse the token: an unaware reader validates the installation's
// audience and nothing else.
//
// What a reader that DOES know the audience must still do is in
// SessionDestination: the audience and the claim say the same thing, or the
// token is refused.
//
// IT LIVES IN THIS PACKAGE because both sides import it and neither can
// import the other: the verifier reads identity's personal-access-token
// package, which reads identity.
// Tests (component/identity/verifier):
// TestADeployableSessionIsItsOwnKindOfToken,
// TestATokenWhoseAudienceAndDestinationDisagreeIsRefused.
func WorkAudience(audience string) string { return audience + ":work" }

// ErrSessionDestination is a token whose audience and Work destination
// disagree, or that names no audience this installation mints.
var ErrSessionDestination = errors.New("token audience and Work destination disagree")

// SessionDestination decides which session a signature-verified token is,
// from its audiences and its `work_scope` claim: the empty destination for
// MemQL OS, the claim for a deployable.
//
// EXACTLY ONE of the two audiences, AND IT MUST MATCH THE CLAIM. A
// destination under the installation's audience is what an unaware reader
// takes for MemQL OS, so it is refused here and never minted. The deployable
// audience with no destination names nowhere. Both audiences together would
// pass an unaware reader and a taught one alike.
//
// One function, because the issuer verifies its own tokens with its own key
// (JWTIssuer.VerifyAccessToken, VerifyWorkAccessToken) and every other node
// through the published keys (Verifier.VerifyBearer); two copies of this rule
// would be two answers.
func SessionDestination(audiences []string, installation, workScope string) (string, error) {
	var plain, work bool
	for _, audience := range audiences {
		plain = plain || audience == installation
		work = work || audience == WorkAudience(installation)
	}
	switch {
	case plain && !work && workScope == "":
		return "", nil
	case work && !plain && workScope != "" && workScope == strings.TrimSpace(workScope):
		return workScope, nil
	}
	return "", ErrSessionDestination
}

// ClaimedWorkScope is the Work destination a sign-in's claims name, or "" for
// MemQL OS and for claims that name none.
//
// It reads; it does not verify. The claims on a request's context came from
// the verifier, which has already held the claim to the token's audience
// (SessionDestination), and claims that server code wrote for a borrowed
// person or a system actor carry no destination.
func ClaimedWorkScope(claims map[string]any) string {
	return stringClaim(claims, "work_scope")
}
