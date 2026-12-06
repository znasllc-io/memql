package memql

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/id"
)

// AppSelection is one app on one owned machine. Selection never changes an
// active session; every new turn receives its complete input contract.
type AppSelection struct{ AppId, RegistrationId string }

type AppSelector interface {
	SelectApp(context.Context, AppCallRequest, bool, []string) (AppSelection, error)
}

type AppRoutingPolicy struct {
	Mode                                        string
	UsageWeight, SpeedWeight, ReliabilityWeight int
	Revision                                    string
}

func AppRoutingPolicyFrom(value any) AppRoutingPolicy {
	p := AppRoutingPolicy{Mode: "auto", UsageWeight: 50, SpeedWeight: 50, ReliabilityWeight: 50}
	row, ok := value.(map[string]any)
	if !ok {
		return p
	}
	if mode := mapString(row, "mode"); mode != "" {
		p.Mode = strings.TrimSpace(mode)
	}
	p.Revision = mapString(row, "revision")
	for key, dst := range map[string]*int{"usageWeight": &p.UsageWeight, "speedWeight": &p.SpeedWeight, "reliabilityWeight": &p.ReliabilityWeight} {
		if n, ok := row[key].(float64); ok {
			*dst = int(n)
		}
		if n, ok := row[key].(int); ok {
			*dst = n
		}
	}
	return p
}

func (p AppRoutingPolicy) allows(app string) bool {
	return p.Mode == "auto" || p.Mode == "roundRobin" || p.Mode == app
}

// AppQuotaRefused means the app refused a turn on its usage limit before any
// work: no model served it, it produced no result and no recorded or dropped
// action. Other failures may have caused effects and are never safe to replay
// in another app. See integrations/agent/worker appPreWorkRefusal for the proof.
type AppQuotaRefused struct{ Reason string }

func (e *AppQuotaRefused) Error() string { return e.Reason }
func (e *AppQuotaRefused) Code() string  { return AppQuotaRefusalCode }
func (e *AppQuotaRefused) Unwrap() error { return ErrAppUnavailable }

// AppAuthRefused means the app refused a turn because its login is missing or
// expired, under the same pre-work proof as AppQuotaRefused.
//
// IT IS A SEPARATE ANSWER FROM A USAGE LIMIT because the remedy and the scope
// differ. A limit belongs to the account and passes with time; a login belongs
// to one machine and stays broken until somebody signs in there.
type AppAuthRefused struct{ Reason string }

func (e *AppAuthRefused) Error() string { return e.Reason }
func (e *AppAuthRefused) Code() string  { return AppAuthRefusalCode }
func (e *AppAuthRefused) Unwrap() error { return ErrAppUnavailable }

// The stable tags these refusals cross the app-call hop under.
const (
	AppQuotaRefusalCode = "app_quota_refused"
	AppAuthRefusalCode  = "app_auth_refused"
)

func IsAppQuotaRefusal(message string) bool {
	message = strings.ToLower(message)
	for _, phrase := range []string{"hit your weekly limit", "hit your limit", "usage limit", "insufficient_quota", "credit balance is too low", "out of credits", "rate_limit", "rate limit exceeded"} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// IsAppAuthRefusal reports whether a failed session's own words say its login
// is missing or expired.
//
// The phrases are what Claude Code 2.1.304 and codex-cli 0.162.1 printed for an
// expired login and an empty home (measured 2026-10-29, pinned by
// TestIsAppAuthRefusalNamesTheMeasuredSentences). Neither app gives a code that
// reaches this seam, only its sentence, so an unfamiliar sentence reads as an
// ordinary failure: no failover, and no block. A word like "credential" or
// "auth" alone is deliberately not a phrase, because MemQL's own UTCP back-channel
// credential fails in those words and no sign-in fixes that.
func IsAppAuthRefusal(message string) bool {
	message = strings.ToLower(message)
	for _, phrase := range []string{"failed to authenticate", "oauth session expired", "not logged in", "run /login", "401 unauthorized", "unauthorized (401)", "could not be refreshed", "sign in again", "signing in again", "authentication required"} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// appExclusionSeparator joins an app and a registration in an exclusion that
// names one machine's app, where a bare id names the app on every machine.
const appExclusionSeparator = "@"

// AppSelectionExcluded reports whether an exclusion list rules out this app on
// this machine, for the rest of one call.
func AppSelectionExcluded(excluded []string, app, registration string) bool {
	for _, entry := range excluded {
		if entry == app || entry == app+appExclusionSeparator+registration {
			return true
		}
	}
	return false
}

// appRefusalExclusion says what a failed selection rules out for the rest of
// the call, and ok=false when the failure may not move at all.
//
// The two pre-work refusals rule out different things because they are about
// different things. A usage limit is the ACCOUNT'S, and the machines of one
// owner are normally signed into one account, so trying each would spend a
// session on each to hear the same refusal: the app is out. A login is ONE
// MACHINE'S, so the same app on another machine may well answer, and that is
// the common case of a fleet where one laptop's login lapsed.
//
// A stop partway through a step (app_takeover.go) rules out the same things for the
// same reasons, and carries its record to the next app.
//
// Everything else is refused here: the session may have caused effects, and
// running it again would repeat them.
func appRefusalExclusion(err error, selected AppSelection) (string, bool) {
	var quota *AppQuotaRefused
	if errors.As(err, &quota) {
		return selected.AppId, true
	}
	var signedOut *AppAuthRefused
	if errors.As(err, &signedOut) {
		return selected.AppId + appExclusionSeparator + selected.RegistrationId, true
	}
	var stopped *AppStoppedMidWork
	if errors.As(err, &stopped) {
		if stopped.Kind == AppStopSignedOut {
			return selected.AppId + appExclusionSeparator + selected.RegistrationId, true
		}
		return selected.AppId, true
	}
	return "", false
}

type appSignal struct {
	tokens, duration   float64
	samples, successes int
	usageSamples       int
}

func appSignals(rows []map[string]any, now time.Time) map[string]appSignal {
	out := map[string]appSignal{}
	for _, row := range rows {
		key := mapString(row, "app")
		s := out[key]
		end, _ := time.Parse(time.RFC3339Nano, mapString(row, "endedAt"))
		start, _ := time.Parse(time.RFC3339Nano, mapString(row, "startedAt"))
		if end.IsZero() || now.Sub(end) > 2*time.Hour {
			continue
		}
		usage, _ := row["usage"].(map[string]any)
		number := func(k string) float64 { v, _ := usage[k].(float64); return v }
		if usage["known"] == true {
			s.tokens += number("inputTokens") + number("outputTokens")
			s.usageSamples++
		}
		if mapString(row, "status") == "ended" || mapString(row, "status") == "failed" {
			s.samples++
			if mapString(row, "status") == "ended" {
				s.successes++
			}
			if !start.IsZero() && end.After(start) {
				s.duration += float64(end.Sub(start).Milliseconds())
			}
		}
		out[key] = s
	}
	return out
}

// appRegistrationAllowsApps is the row-level half of "this machine may run an
// app": the registration is not revoked and its owner has not switched apps
// off for it. Routing (CheckMachineAppRouting, SelectAppForCall) and desktop
// access both call it, so the two cannot disagree about which machines are in;
// each then adds its own per-app tests (AppRoutingPolicy.allows, and
// airoute.AppRuns or airoute.AppIsSetUp).
func appRegistrationAllowsApps(row map[string]any) bool {
	features, _ := row["ownerFeatures"].(map[string]any)
	return mapString(row, "revokedAt") == "" && features["apps"] != false
}

func (e *MemQLEngine) CheckMachineAppRouting(ctx context.Context, registration, app string) error {
	row, err := e.modelSetupRow(ContextWithFreshRead(ctx), registration)
	if err != nil {
		return err
	}
	if !appRegistrationAllowsApps(row) || !AppRoutingPolicyFrom(row["appRouting"]).allows(app) {
		return fmt.Errorf("this machine's app settings do not allow %s", app)
	}
	if appMeasuredNotReady(row, app) {
		return fmt.Errorf("%s on this machine is not ready", app)
	}
	return nil
}

// appMeasuredNotReady reads what the machine last measured about an app off its
// registration row: any word but "ready". No word at all is not a refusal, because
// that is what a Cockpit predating the checks sends, and refusing it would take every
// current machine out of routing (worker.AppInfo.Runnable has the rule and its end).
//
// THE ROW IS THE ONE ANSWER ACROSS REPLICAS. Selection runs on a replica that may
// hold no stream for this machine, and the doors it was handed may be a beat older
// than this read, so it asks here rather than trusting them. Regression test:
// TestAppSelectionDBReadsReadinessOffTheRow.
func appMeasuredNotReady(row map[string]any, app string) bool {
	switch mapString(appRowEntry(row, app), "readiness") {
	case "", "ready":
		return false
	}
	return true
}

// appMeasures reports whether this machine measures this app at all. A refusal on
// one that does waits for its next check rather than for the clock (appBlockedUntil).
func appMeasures(row map[string]any, app string) bool {
	return mapString(appRowEntry(row, app), "readiness") != ""
}

// appMeasuredReadyAt is when the machine last measured the app working, zero when
// it has not said. A refusal older than this is over: buying a reset or signing in
// writes no session row, and this is what ends the block without anybody pressing
// anything. Regression test: TestAppRefusalDBClearsOnANewerMeasurement.
func appMeasuredReadyAt(row map[string]any, app string) time.Time {
	entry := appRowEntry(row, app)
	if mapString(entry, "readiness") != "ready" {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339, mapString(entry, "readinessCheckedAt"))
	return at
}

func appRowEntry(row map[string]any, app string) map[string]any {
	entries, _ := row["apps"].([]any)
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		if mapString(entry, "id") == app {
			return entry
		}
	}
	return nil
}

func (e *MemQLEngine) FilterAppDoors(ctx context.Context, doors []AppDoor) ([]AppDoor, error) {
	res, err := e.Execute(ContextWithFreshRead(ctx), "query appRoutingEvidence()")
	if err != nil {
		return nil, err
	}
	recent := MaterializeRows(res)
	filtered := make([]AppDoor, 0, len(doors))
	for _, door := range doors {
		kept := AppDoor{AppId: door.AppId}
		for _, machine := range door.Machines {
			if err := e.CheckMachineAppRouting(ctx, machine.RegistrationId, door.AppId); err != nil {
				continue
			}
			row, err := e.modelSetupRow(ContextWithFreshRead(ctx), machine.RegistrationId)
			if err != nil {
				return nil, err
			}
			if appMeasuredNotReady(row, door.AppId) {
				continue
			}
			until, err := e.appBlockedUntil(ctx, machine.RegistrationId, door.AppId, recent, appMeasures(row, door.AppId), appMeasuredReadyAt(row, door.AppId))
			if err != nil {
				return nil, err
			}
			if !time.Now().Before(until) {
				kept.Machines = append(kept.Machines, machine)
			}
		}
		filtered = append(filtered, kept)
	}
	return filtered, nil
}

func appScore(p AppRoutingPolicy, s appSignal, maxTokens, fastest float64) float64 {
	usage, speed, reliability := .5, .5, .5
	if s.usageSamples > 0 && maxTokens > 0 {
		usage = 1 - s.tokens/maxTokens
	}
	if s.samples > 0 {
		reliability = float64(s.successes) / float64(s.samples)
		if s.duration > 0 && fastest > 0 {
			speed = fastest / (s.duration / float64(s.samples))
		}
	}
	return float64(p.UsageWeight)*usage + float64(p.SpeedWeight)*speed + float64(p.ReliabilityWeight)*reliability
}

// SelectAppForCall uses persisted owner settings and observations. The row
// version fence reserves the next round-robin choice across replicas without
// holding a database lock while an app runs.
func (e *MemQLEngine) SelectAppForCall(ctx context.Context, req AppCallRequest, localOnly bool, excluded []string, doors []AppDoor) (AppSelection, error) {
	if auth.ActsForNoPerson(ctx, req.ActingUserId) || !sameUserId(actingUserFromContext(ctx), req.ActingUserId) {
		return AppSelection{}, fmt.Errorf("app selection requires its owner's authority")
	}
	for attempt := 0; attempt < 8; attempt++ {
		read := ContextWithFreshRead(ctx)
		res, err := e.Execute(read, "query appRoutingEvidence()")
		if err != nil {
			return AppSelection{}, err
		}
		recent := MaterializeRows(res)
		signals := appSignals(recent, time.Now())
		maxTokens, fastest := 0.0, math.Inf(1)
		for _, s := range signals {
			maxTokens = math.Max(maxTokens, s.tokens)
			if s.samples > 0 && s.duration > 0 {
				fastest = math.Min(fastest, s.duration/float64(s.samples))
			}
		}
		type candidate struct {
			AppSelection
			score    float64
			last     bool
			revision string
			declares bool
		}
		var candidates []candidate
		for _, door := range doors {
			if (req.AppId != "*" && req.AppId != door.AppId) || !req.AllowsAppTurn(door.AppId) {
				continue
			}
			for _, machine := range door.Machines {
				if AppSelectionExcluded(excluded, door.AppId, machine.RegistrationId) {
					continue
				}
				if !machine.Online || (!machine.LocalStream && (localOnly || !machine.Forwardable)) || (req.Schema != nil && !machine.StructuredResult) {
					continue
				}
				row, err := e.modelSetupRow(read, machine.RegistrationId)
				if err != nil {
					return AppSelection{}, err
				}
				if !appRegistrationAllowsApps(row) || appMeasuredNotReady(row, door.AppId) {
					continue
				}
				settings, _ := row["appRouting"].(map[string]any)
				until, err := e.appBlockedUntil(read, machine.RegistrationId, door.AppId, recent, appMeasures(row, door.AppId), appMeasuredReadyAt(row, door.AppId))
				if err != nil {
					return AppSelection{}, err
				}
				if time.Now().Before(until) {
					continue
				}
				p := AppRoutingPolicyFrom(settings)
				if !p.allows(door.AppId) {
					continue
				}
				state, _ := row["appSelection"].(map[string]any)
				score := 0.0
				if p.Mode == "auto" {
					score = appScore(p, signals[door.AppId], maxTokens, fastest)
				}
				candidates = append(candidates, candidate{AppSelection{door.AppId, machine.RegistrationId}, score, mapString(state, "lastApp") == door.AppId, p.Revision, machine.InferenceOnly})
			}
		}
		if len(candidates) == 0 {
			return AppSelection{}, &AppUnavailable{AppId: req.AppId, LastError: "no enabled app matches this machine's strategy and current availability"}
		}
		// The machine holding a step's work comes first when anything there can take
		// it over (app_takeover.go). Its directory is not on any other machine.
		if prefer := strings.TrimSpace(req.PreferRegistrationId); prefer != "" {
			var there []candidate
			for _, c := range candidates {
				if c.RegistrationId == prefer {
					there = append(there, c)
				}
			}
			if len(there) > 0 {
				candidates = there
			}
		}
		// A CALL ACTING IN A DEPLOYABLE is served only as a turn run without
		// tools, on a machine whose Cockpit says it runs the app that way
		// (AppDoorForDeployableWork). The agent's gate refuses any other
		// machine by name, and nothing after this choice tries a second
		// machine for that refusal: the route's next source is tried. So the
		// machines whose registration says so come first here. Evidence: the
		// persisted descriptor, as the caller read it into the doors
		// (AppMachine.InferenceOnly). When none says so the choice stands and
		// the gate answers with its own sentence; selection adds no refusal
		// of its own. A call in MemQL OS is not ordered by it. Decision map:
		// "What a call acting in a deployable does not do". Regression:
		// TestAppSelectionDBGivesADeployablesToolFreeTurnAMachineThatDeclaresIt.
		if _, declared := AppDoorForDeployableWork(ctx, req.ToolFree()); declared {
			var able []candidate
			for _, c := range candidates {
				if c.declares {
					able = append(able, c)
				}
			}
			if len(able) > 0 {
				candidates = able
			}
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			if a.score != b.score {
				return a.score > b.score
			}
			if a.last != b.last {
				return !a.last
			}
			if a.RegistrationId != b.RegistrationId {
				return a.RegistrationId < b.RegistrationId
			}
			return a.AppId < b.AppId
		})
		chosen := candidates[0].AppSelection
		// Fence first, then recheck the cursor we ranked. A concurrent selector
		// or setting change makes us rank fresh evidence again.
		fenced, err := e.fenceWriteTarget(ctx, WorkerRegistrationConcept, chosen.RegistrationId)
		if err != nil {
			return AppSelection{}, err
		}
		fresh, err := e.modelSetupRow(ContextWithFreshRead(fenced), chosen.RegistrationId)
		if err != nil {
			return AppSelection{}, err
		}
		state, _ := fresh["appSelection"].(map[string]any)
		if (mapString(state, "lastApp") == chosen.AppId) != candidates[0].last {
			continue
		}
		p := AppRoutingPolicyFrom(fresh["appRouting"])
		if p.Revision != candidates[0].revision || !p.allows(chosen.AppId) {
			continue
		}
		call, _ := parser.RenderCall("recordWorkerAppSelection", map[string]any{"registrationId": chosen.RegistrationId, "app": chosen.AppId})
		_, err = e.Execute(auth.ContextWithInternalOrigin(fenced), call)
		if errors.Is(err, ErrRowVersionChanged) {
			continue
		}
		if err != nil {
			return AppSelection{}, err
		}
		return chosen, nil
	}
	return AppSelection{}, ErrRowVersionChanged
}

func (e *MemQLEngine) evaluateFleetSetAppRouting(ctx context.Context, args map[string]any) ([]memorynodes.MemoryNode, error) {
	registration := stringArg(args, "registrationId")
	if _, err := e.modelSetupRow(ctx, registration); err != nil {
		return nil, err
	}
	ctx, err := e.fenceWriteTarget(ctx, WorkerRegistrationConcept, registration)
	if err != nil {
		return nil, err
	}
	row, err := e.modelSetupRow(ContextWithFreshRead(ctx), registration)
	if err != nil {
		return nil, err
	}
	if mapString(row, "revokedAt") != "" {
		return nil, fmt.Errorf("pair this machine again before changing its apps")
	}
	if AppRoutingPolicyFrom(row["appRouting"]).Revision != stringArg(args, "revision") {
		return nil, fmt.Errorf("app settings changed; reload before saving")
	}
	p := AppRoutingPolicyFrom(args)
	if p.Mode != "auto" && p.Mode != "roundRobin" && !airoute.IsRunnableApp(p.Mode) {
		return nil, fmt.Errorf("choose Auto, Round robin or one supported app")
	}
	for _, n := range []int{p.UsageWeight, p.SpeedWeight, p.ReliabilityWeight} {
		if n < 0 || n > 100 {
			return nil, fmt.Errorf("app balance weights must be between 0 and 100")
		}
	}
	if p.UsageWeight+p.SpeedWeight+p.ReliabilityWeight == 0 {
		return nil, fmt.Errorf("at least one Auto balance weight must be positive")
	}
	revision := id.NewShortId()
	settings := map[string]any{"mode": p.Mode, "usageWeight": p.UsageWeight, "speedWeight": p.SpeedWeight, "reliabilityWeight": p.ReliabilityWeight, "revision": revision}
	call, _ := parser.RenderCall("setWorkerAppRouting", map[string]any{"registrationId": registration, "settings": settings})
	if _, err = e.Execute(auth.ContextWithInternalOrigin(ctx), call); err != nil {
		return nil, err
	}
	return singleVirtualRow("v1:worker:appRoutingResult", registration, settings)
}
