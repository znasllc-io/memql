package memql

import (
	"strings"
	"testing"
)

// AN EMPTY CALL IS AN EMPTY OBJECT WHEN THE BUILTIN REQUIRES NOTHING
// (2026-11-29). The OS calls `builtin effectiveCapabilitiesForActor()` through
// the parser, which never asked for an argument; an automation step renders
// the same call without the keyword, which lands here, and the object profile
// refused it -- so Fylo's daily `builtin reviewsSendDueRequests()` failed every
// time it fired ("requires a JSON object argument", 6 ERRORs in the window)
// while the declaration said "Omit to run for every store".
func TestAnObjectBuiltinThatRequiresNothingTakesAnEmptyCall(t *testing.T) {
	e := newParserTestEngine(t)
	for _, q := range []string{
		`effectiveCapabilitiesForActor()`, // @args(profile="object"), empty body
		`databaseStats()`,
		`effectiveCapabilitiesForActor( )`,
	} {
		expr, matched, err := e.tryParseMetaCommand(q)
		if !matched || err != nil || expr == nil {
			t.Errorf("%s: matched=%v err=%v, want an accepted call", q, matched, err)
			continue
		}
		if len(expr.Args) != 0 {
			t.Errorf("%s: args = %v, want none", q, expr.Args)
		}
	}
}

// The contract, not a registry entry: optional fields only, called empty and
// called with one of them.
func TestTheObjectProfileWithOnlyOptionalFields(t *testing.T) {
	contract := &BuiltinArgContract{
		Profile:    BuiltinArgProfileObject,
		Properties: map[string]string{"storeId": "string"},
	}
	args, err := parseMetaCommandArgs("reviewsSendDueRequests", "", contract)
	if err != nil || len(args) != 0 {
		t.Fatalf("empty call: args=%v err=%v, want accepted with no args", args, err)
	}
	args, err = parseMetaCommandArgs("reviewsSendDueRequests", `storeId: "fylo-sandbox"`, contract)
	if err != nil || args["storeId"] != "fylo-sandbox" {
		t.Fatalf("named call: args=%v err=%v", args, err)
	}
}

// THE CONTROL: a builtin that REQUIRES a field still refuses an empty call
// with the profile's own sentence (TestWhatTheObjectProfileMustStillRefuse
// holds the rest of the shapes).
func TestAnObjectBuiltinThatRequiresAFieldStillRefusesAnEmptyCall(t *testing.T) {
	contract := &BuiltinArgContract{
		Profile:    BuiltinArgProfileObject,
		Properties: map[string]string{"inboundRequestId": "string"},
		Required:   []string{"inboundRequestId"},
	}
	_, err := parseMetaCommandArgs("packageNoteUpstreamFromWebhook", "", contract)
	if err == nil || !strings.Contains(err.Error(), "requires a JSON object argument") {
		t.Fatalf("err = %v, want the profile's refusal", err)
	}
}
