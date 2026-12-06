package identity

import (
	"errors"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
)

// person_session.go -- which tokens are a person's OWN signed-in session.
//
// # Why the identity node has to ask
//
// The identity node verifies the tokens it is shown itself
// (JWTIssuer.VerifyAccessToken), and a signature check reads nothing about a
// token's class: every class this issuer mints verifies the same way. Several
// of its routes act for the person a token names, and some of them turn the
// token into something that outlives it -- a personal access token, a
// passkey, a session for another device, a single sign-on code, a pairing code
// for a worker token, the browser's memql_admin cookie. Admitting any other
// class there turns a pinned, short-lived machine credential into a person's
// standing one: an app session's subject is the person who owns the machine,
// a badge grant's is the operator who tapped, and both verify.
//
// The other nodes never had this hole. Their verifier pins each class to its
// surfaces (component/grpc, component/identity/verifier), and their standing
// check covers a person's session only (verifier.CarriesSession). On the
// identity node the same check used to answer "stands" for every other class,
// "whether such a class may use a given route is that route's own decision",
// and most routes never made that decision. Found 2026-12-06: an app session
// token minted a personal access token on POST /me/tokens, approved a device,
// and minted a pairing code.
//
// # The decision
//
// A token is a person's own session when its class is empty or "user" and its
// subject is not a role-test persona. Everything else is refused: node,
// service_account, app_session, badge, role_test, and any class this file
// does not name. That is fail-closed on purpose: a class added later is not a
// person's session until somebody writes it here.
//
// An empty class is a person's because every token minted for a person omits
// the claim (IssueAccessToken writes none for ClassUser, and no caller passes
// another class to it) while every other mint writes its own. It is not
// trusted on its own: the routes that admit a person's session then hold it
// to the rows (verifier.SessionStanding, through the web and http packages'
// session checks): the session its `sid` names exists and is not revoked, its
// person is active, and the token is not older than that person's last change
// of role. A token with no `sid` names no session and is refused there.
//
// A role-test persona never holds a session of its own: IssueAccessToken
// refuses to mint for one, and a role test is reached only through an
// mql_test_ token, which is not a JWT. The subject check is the same one the
// per-node verifier makes, kept here so the two cannot disagree.
//
// # Who asks
//
// The four page verifiers in component/identity/web (through SessionStanding),
// every bearer route in component/identity/http (sessionStands, and the three
// routes that answer a class refusal with a code of their own), the admin gate
// and its establish and sign-out handlers (component/identity/admin), and the
// JWT path of pat.Verifier. Regression tests: person_session_class_test.go in
// each of those packages.

// ErrNotAPersonsSession is the refusal of a verified token that is not a
// person's own session. verifier.StandingRefused counts it as a refusal, so
// a route answers it the way it answers a revoked session -- never as a check
// that could not be made, and never by going ahead.
var ErrNotAPersonsSession = errors.New("not a person's own session")

// IsPersonsOwnSession reports whether these verified claims are a person's own
// signed-in session (see the decision above). A nil claims is not.
func (c *AccessTokenClaims) IsPersonsOwnSession() bool {
	if c == nil {
		return false
	}
	switch strings.TrimSpace(c.Class) {
	case "", ClassUser:
		return !auth.IsRoleTestUser(c.Subject)
	default:
		return false
	}
}
