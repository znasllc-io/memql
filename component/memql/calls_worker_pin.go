package memql

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
)

// THE SPEECH WORKER'S SURFACE PIN (calls capacity Task E10; design record
// docs/superpowers/specs/2026-11-30-calls-capacity-design.md, owner decision 12 and its
// 2026-12-06 amendment; docs/public/operate/auth/calls-worker-credential.md).
//
// A context carrying auth.CallsWorker, which only the worker stream interceptor stamps
// after resolving a stored `mql_cwk_` credential, may run exactly three constructs:
// callsProcessingRooms, callsProcessingLease and callsProcessingPublish. Every other query,
// mutation, logic or builtin is refused, whatever it declares and whoever's data it names.
//
// WHY AN ALLOWLIST IN THE ENGINE, NOT ONLY ON THE STREAM. The stream interceptor pins the
// message types (query execution and control frames), but a query-execution message can name
// any construct, and the gate that decides "who may call" for a construct is the capability
// check, which reads a person's role. A worker has no person behind it, so the capability
// gate cannot judge it, and one that returned "held" for the worker would admit it
// everywhere. The pin therefore sits BEFORE the capability gate and answers the whole
// question: these three are admitted (their handlers judge the worker themselves, per site,
// on every call), everything else is refused.
//
// THE THREE'S OWN GATE is integrations/calls processingOperator: it re-reads the credential's
// stored record, requires it live and unexpired, and reads the deployable under internal
// origin as the deployment (a client account's deployable is not refused by the client
// boundary, because the worker is no person) and only for a deployable whose
// processingEnabled is on.
//
// Tested: calls_worker_pin_test.go (the allowlist), integrations/calls
// worker_credential_db_test.go (TestWorkerStreamRefusesEveryOtherConstruct, through the
// real engine).
var callsWorkerConstructs = map[string]struct{}{
	"calls.callsProcessingRooms":   {},
	"calls.callsProcessingLease":   {},
	"calls.callsProcessingPublish": {},
}

// callsWorkerMayRun reports whether a worker context may run the construct fn, asked under
// name. It judges the construct itself where it can: a real builtin by its FULL registry key
// (<namespace>.<name>, BuiltinConstructKey), so a builtin of the same name in another namespace
// (a bundle or a pack may repeat names across namespaces) does not pass the pin and skip the
// capability gate (E10 security review M2). The callers of the capability gate do not all hand
// over a real construct: the plan-level check (refusePlanBelowRequiredCapability) holds only a
// stand-in carrying the requirement, with the plan's own key as the name, and there the key must
// be one of the three as the plan names it. That is not the last word: a top-level builtin
// crosses refuseBuiltinBelowRequiredCapability next, which resolves the real construct and asks
// again with its full key. Anything else, including nil, is refused: what cannot be identified is
// not on the surface.
func callsWorkerMayRun(fn *Function, name string) bool {
	if fn == nil {
		return false
	}
	if fn.Name == "" && fn.Origin == "" {
		_, ok := callsWorkerPlanKeys[name]
		return ok
	}
	if !fn.IsBuiltin() {
		return false
	}
	_, ok := callsWorkerConstructs[BuiltinConstructKey(fn)]
	return ok
}

// callsWorkerPlanKeys are the three constructs as the plan-level check names them: the key a
// plan collected a requirement under, which an engine-embedded construct carries bare.
var callsWorkerPlanKeys = map[string]struct{}{
	"callsProcessingRooms":   {},
	"callsProcessingLease":   {},
	"callsProcessingPublish": {},
}

// refuseCallsWorkerOffSurface is the pin. It answers (admitted, error): a context with no
// worker is not judged here (false, nil); a worker on its surface is admitted without any
// person's capability (true, nil); a worker anywhere else is refused. name is only for the
// refusal's words.
func refuseCallsWorkerOffSurface(ctx context.Context, fn *Function, name string) (bool, error) {
	if _, ok := auth.CallsWorkerFrom(ctx); !ok {
		return false, nil
	}
	if callsWorkerMayRun(fn, name) {
		return true, nil
	}
	return false, fmt.Errorf("%s: %q is not on a calls worker credential's surface; it may run only callsProcessingRooms, callsProcessingLease and callsProcessingPublish (key %q)", CodeCapabilityNotHeld, name, BuiltinConstructKey(fn))
}
