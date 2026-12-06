package web

import (
	"context"
	"regexp"
	"strings"

	"google.golang.org/protobuf/types/known/structpb"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// standing_fixture_test.go -- a signed-in fixture is a person with a session.
//
// The pages under test ask whether the session behind a token still stands
// (SessionStanding): the session's row is read by the token's `sid`, and the
// person's by its `sub`. A fixture that signs in with a token naming no
// session, on a server with no store, is describing something identity never
// mints, and the pages now turn it away rather than wave it through.
//
// So the fixtures that are about something else say what they assume, in two
// words each: their token carries fixtureSession, and their engine is wrapped
// in standsFor. The tests that are about the check itself build their own
// rows (session_standing_test.go).

// fixtureSession is the session id a fixture's sign-in token carries when the
// test has no reason to name one.
const fixtureSession = "fixture-session"

var standingArgRe = regexp.MustCompile(`\((?:sessionId|userId): "((?:[^"\\]|\\.)*)"\)`)

// standsFor wraps a fixture's engine so that whoever the fixture signs in as
// has a live session and is an active person. Everything else goes to the
// fixture's own engine untouched; inner may be nil for a fixture that models
// no rows at all.
//
//   - authSessionByIdSystem answers a live, unrevoked row for the id asked.
//   - userByIdSystem goes to the fixture's engine first, because several
//     fixtures model the person's row and their tests read it. A row that
//     comes back is marked active when the fixture left the field out (the
//     real read returns active people only, so a row from it always is), and
//     a fixture that models no person gets a minimal active one.
func standsFor(inner identity.EngineExecutor) identity.EngineExecutor {
	return standingFixtureEngine{inner: inner}
}

type standingFixtureEngine struct{ inner identity.EngineExecutor }

func (e standingFixtureEngine) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	asked := ""
	if m := standingArgRe.FindStringSubmatch(q); m != nil {
		asked = m[1]
	}
	switch {
	case strings.HasPrefix(q, "query authSessionByIdSystem("):
		return oneNode("v1:identity:authSession:"+strings.TrimPrefix(asked, "v1:identity:authSession:"), map[string]*structpb.Value{})
	case strings.HasPrefix(q, "query userByIdSystem("):
		if e.inner != nil {
			res, err := e.inner.Execute(ctx, q)
			if err != nil {
				return res, err
			}
			if res != nil && res.Bundle != nil && len(res.Bundle.Nodes) > 0 {
				for _, node := range res.Bundle.Nodes {
					if node.GetPayload() == nil {
						node.Payload = &structpb.Struct{Fields: map[string]*structpb.Value{}}
					}
					if _, stated := node.Payload.Fields["active"]; !stated {
						node.Payload.Fields["active"] = structpb.NewBoolValue(true)
					}
				}
				return res, nil
			}
		}
		return oneNode(asked, map[string]*structpb.Value{"active": structpb.NewBoolValue(true)})
	}
	if e.inner == nil {
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}, nil
	}
	return e.inner.Execute(ctx, q)
}

func oneNode(id string, fields map[string]*structpb.Value) (*memqlengine.ExecuteResult, error) {
	fields["id"] = structpb.NewStringValue(id)
	return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{
		Nodes: []*memqlv1.MemoryNode{{Id: id, Payload: &structpb.Struct{Fields: fields}}},
	}}, nil
}

// standingStore is a store for a fixture that models no rows of its own.
func standingStore() *identity.Store {
	return &identity.Store{Engine: standsFor(nil)}
}
