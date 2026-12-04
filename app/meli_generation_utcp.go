//go:build utcp

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/common"
)

type meliLayoutField struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Groupable bool   `json:"groupable"`
}

type meliLayoutContext struct {
	View             string            `json:"view"`
	Choices          bool              `json:"choices"`
	Segmented        bool              `json:"segmented,omitempty"`
	Selectable       bool              `json:"selectable,omitempty"`
	ChoiceIcons      bool              `json:"choiceIcons,omitempty"`
	IconOnlySegments bool              `json:"iconOnlySegments,omitempty"`
	Many             bool              `json:"many"`
	Deck             bool              `json:"deck"`
	Pagination       bool              `json:"pagination"`
	Controls         bool              `json:"controls"`
	Fields           []meliLayoutField `json:"fields"`
	Relationship     string            `json:"relationship,omitempty"`
}

type meliGenerationRequest struct {
	Directory   *meliLayoutStop `json:"directory,omitempty"`
	WorkGoalID  string          `json:"workGoalId,omitempty"`
	Confirmed   bool            `json:"confirmed,omitempty"`
	usage       []meliUsageCount
	initial     bool
	RequestID   string            `json:"requestId"`
	Provider    string            `json:"provider"`
	Instruction string            `json:"instruction"`
	Scene       contourScene      `json:"scene"`
	Context     meliLayoutContext `json:"context"`
}

const defaultMeliLayoutInstruction = "Give this view a fresh, different layout that fits the same content."

func effectiveMeliInstruction(s string) string {
	if strings.TrimSpace(s) == "" {
		return defaultMeliLayoutInstruction
	}
	return s
}

func validMeliInstruction(s string) bool {
	return utf8.RuneCountInString(s) <= 1000 && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r'
	})
}

// The approval click is a dispatch precondition. Keep the receipt identity
// compatible with saved requests, including older clients' empty instruction.
func (q meliGenerationRequest) digest() string {
	q.Confirmed = false
	if q.Instruction == defaultMeliLayoutInstruction && !q.initial {
		q.Instruction = ""
	}
	data, _ := json.Marshal(q)
	return contourDigest(data)
}

func (q meliGenerationRequest) valid() bool {
	return meliDeliveryKey.MatchString(q.RequestID) && airoute.IsRunnableApp(q.Provider) && validMeliInstruction(q.Instruction) && q.Context.describes(q.Scene)
}

func (c meliLayoutContext) describes(scene contourScene) bool {
	if len(c.View) > 256 || strings.ContainsFunc(c.View, unicode.IsControl) || len(c.Fields) == 0 || len(c.Fields) > 64 || !scene.valid() {
		return false
	}
	if ((c.Selectable || c.ChoiceIcons) && !c.Choices) || (c.Segmented && (!c.Choices || !c.Many)) ||
		(c.IconOnlySegments && (!c.Segmented || !c.ChoiceIcons)) {
		return false
	}
	if c.Relationship != "" && !validContourFields([]string{c.Relationship}) {
		return false
	}
	seen := make(map[string]bool, len(c.Fields))
	for _, f := range c.Fields {
		if seen[f.Name] || !validContourFields([]string{f.Name}) || !slices.Contains([]string{"string", "number", "integer", "boolean", "array", "object", "unknown", "null"}, f.Type) {
			return false
		}
		seen[f.Name] = true
	}
	for _, name := range scene.Fields {
		if !seen[name] {
			return false
		}
	}
	return true
}

type meliLayoutRecovery struct {
	Kind       string `json:"kind"`
	RetryAt    string `json:"retryAt,omitempty"`
	ServerTime string `json:"serverTime,omitempty"`
}

type meliLayoutProblem struct {
	Message  string             `json:"message"`
	Code     string             `json:"code,omitempty"`
	Recovery meliLayoutRecovery `json:"recovery"`
}

func writeMeliLayoutProblem(w http.ResponseWriter, status int, problem meliLayoutProblem) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem)
}

func meliGenerationProblem(w http.ResponseWriter, status int, message string) {
	kind := "none"
	switch status {
	case http.StatusGone:
		kind = "newAttempt"
	case http.StatusUnprocessableEntity:
		kind = "revise"
	}
	writeMeliLayoutProblem(w, status, meliLayoutProblem{Message: message, Recovery: meliLayoutRecovery{Kind: kind}})
}

func meliGenerationWait(w http.ResponseWriter, status int, code, message string, retryAt, now time.Time) {
	seconds := max(0, int(math.Ceil(retryAt.Sub(now).Seconds())))
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeMeliLayoutProblem(w, status, meliLayoutProblem{Code: code, Message: message, Recovery: meliLayoutRecovery{
		Kind: "retryAfter", RetryAt: retryAt.UTC().Format(time.RFC3339Nano), ServerTime: now.UTC().Format(time.RFC3339Nano),
	}})
}

type meliGeneratedLayout struct {
	Scene contourScene `json:"scene"`
	Reply string       `json:"reply,omitempty"`
}

func (a *App) meliClaimProblem(w http.ResponseWriter, r *http.Request, err error, reset time.Time) {
	switch {
	case errors.Is(err, errMeliStopCanceled):
		meliGenerationProblem(w, http.StatusConflict, "This layout request was canceled.")
	case errors.Is(err, errMeliStopConflict):
		meliGenerationProblem(w, 409, "This layout stop belongs to a different request.")
	case errors.Is(err, errContourDailyLimit):
		meliGenerationWait(w, http.StatusTooManyRequests, "daily_layout_limit", "You’ve reached your daily layout generation limit. You can continue using your saved layouts.", reset, time.Now())
	case errors.Is(err, errContourGenerationPending):
		now := time.Now()
		meliGenerationWait(w, http.StatusConflict, "layout_pending", "This layout request is already running.", now.Add(2*time.Second), now)
	case errors.Is(err, errContourGenerationFailed):
		meliGenerationProblem(w, 410, "The previous layout request did not finish. Try again to start a new one.")
	case errors.Is(err, errContourGenerationConflict):
		meliGenerationProblem(w, 400, "This request ID was already used for a different layout request.")
	default:
		a.meliUnavailable(w, r, "Meli couldn’t read your layout request.", err)
	}
}

func (q meliGenerationRequest) layoutRoute(owner string, minContext int) airoute.ResolveRequest {
	// The caller selects a Fleet app, never an arbitrary provider or model.
	// Pin the standard-speed K3.1 Pro model even if the machine's fast
	// profile changes. Existing Codex requests retain their original route.
	source := "app:" + q.Provider
	if q.Provider == airoute.AppKimiCode {
		source += ":k3.1-pro"
	}
	return airoute.ResolveRequest{RequestId: q.RequestID, UserId: owner, PinnedBy: owner, ExplicitProvider: source,
		NoPaidProviders: true, Level: airoute.LevelFast, Effort: "low", Modality: airoute.ModalityStructured,
		Needs: airoute.Needs{Structured: true, MinContextTokens: minContext}, PromptName: "meliSceneRegeneration"}
}

func (a *App) regenerateMeliScene(w http.ResponseWriter, r *http.Request) {
	a.generateMeliScene(w, r, false)
}

func (a *App) initializeMeliScene(w http.ResponseWriter, r *http.Request) {
	a.generateMeliScene(w, r, true)
}

func (a *App) generateMeliScene(w http.ResponseWriter, r *http.Request, first bool) {
	owner, scope, shape, ok := contourIdentity(w, r)
	if !ok {
		return
	}
	claims, _ := verifier.VerifiedFromContext(r.Context())
	ac, ok := auth.AccessFromContext(r.Context())
	if !ok {
		ac = auth.FallbackFromClaims(claims.ClaimsMap)
	}
	if ac == nil || ac.UserId != owner {
		meliGenerationProblem(w, 403, "Sign in to regenerate this view.")
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		meliGenerationProblem(w, 415, "Send a JSON layout request.")
		return
	}
	var q meliGenerationRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&q) != nil || decoder.Decode(new(any)) != io.EOF {
		meliGenerationProblem(w, 400, "Invalid layout request.")
		return
	}
	q.Provider = strings.TrimSpace(q.Provider)
	if q.Provider == "" {
		q.Provider = airoute.AppKimiCode
	}
	if !q.valid() {
		meliGenerationProblem(w, 400, "Invalid layout request.")
		return
	}
	if !first && !q.Confirmed {
		meliGenerationProblem(w, http.StatusBadRequest, "Confirm Generate layout to start this request.")
		return
	}
	if !first {
		q.Instruction = effectiveMeliInstruction(q.Instruction)
		if eligible, reason := assessMeliLayoutRequest(q.Instruction, q.Context); !eligible {
			meliGenerationProblem(w, http.StatusUnprocessableEntity, reason)
			return
		}
	}
	if stop := q.Directory; stop != nil {
		if first || !stop.valid() {
			meliGenerationProblem(w, http.StatusBadRequest, "Invalid directory layout stop.")
			return
		}
		if err := a.validateMeliWorkScene(r, stop.Goal, stop.Surface); err != nil {
			meliGenerationProblem(w, http.StatusForbidden, "This directory session is unavailable.")
			return
		}
	}
	q.initial = first
	if (first && (q.Instruction != "" || q.Confirmed || q.WorkGoalID == "" || len(q.WorkGoalID) > 512 || !q.Context.Choices || !slices.Contains([]string{"Settings", "Apps", "Available apps"}, q.Context.View))) || (!first && q.WorkGoalID != "") {
		meliGenerationProblem(w, 400, "Invalid work layout request.")
		return
	}
	if first {
		surface := "apps"
		if q.Context.View == "Settings" {
			surface = "settings"
		}
		if err := a.validateMeliWorkScene(r, q.WorkGoalID, surface); err != nil {
			meliGenerationProblem(w, http.StatusForbidden, "This work view is unavailable.")
			return
		}
	}
	digest := q.digest()
	store := a.BunDB()
	if store == nil {
		a.meliUnavailable(w, r, "The layout store is unavailable.", nil)
		return
	}
	ctx := auth.ContextWithAccess(r.Context(), ac)
	reply := func(layout *meliGeneratedLayout) {
		if first {
			a.writeContourSceneState(w, r, store.DB, owner, scope, shape, q.WorkGoalID)
		} else {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(layout)
		}
	}
	if first {
		scene, err := availableMeliDefault(ctx, store.DB, owner, scope, shape)
		if err != nil {
			a.meliUnavailable(w, r, "Could not read the default layout.", err)
			return
		}
		if scene != nil {
			reply(&meliGeneratedLayout{Scene: *scene})
			return
		}
	}
	// The UTCP node forwards the inference to the agent holding the owner's
	// worker. Carry the caller admitted by contourIdentity over that hop,
	// with the same role and call account. No worker credential is minted.
	authority, err := auth.ForwardedAuthorityForUser(ac, claims.Class, "", claims.ExpiresAt, time.Now())
	if err != nil {
		meliGenerationProblem(w, 403, "Unable to resolve access to your Fleet.")
		return
	}
	ctx = auth.ContextWithForwardedAuthority(ctx, authority.WithCallAccount(ctx))
	if q.Directory != nil {
		scene, err := lookupMeliLayoutStop(ctx, store.DB, owner, scope, shape, digest, *q.Directory, q.Scene, q.Instruction)
		if errors.Is(err, errMeliStopConflict) || errors.Is(err, errMeliStopCanceled) {
			a.meliClaimProblem(w, r, err, time.Time{})
			return
		}
		if err != nil {
			a.meliUnavailable(w, r, "Could not read the saved layout revision.", err)
			return
		}
		if scene != nil {
			reply(scene)
			return
		}
	}
	cached, err := lookupContourGeneration(ctx, store.DB, owner, scope, shape, q.RequestID, digest)
	if err != nil {
		a.meliClaimProblem(w, r, err, time.Time{})
		return
	}
	if cached != nil {
		reply(cached)
		return
	}
	preferences, err := readContourPreferences(ctx, store.DB, owner, scope, shape)
	if err != nil {
		a.meliUnavailable(w, r, "Meli couldn’t read your layout preferences.", err)
		return
	}
	recent, err := readRecentContourScenes(ctx, store.DB, owner, scope, shape)
	if err != nil {
		a.meliUnavailable(w, r, "Meli couldn’t read your recent layouts.", err)
		return
	}
	q.usage = meliUsageProfile(ctx, store.DB, owner, scope, shape)
	messages, schema := meliLayoutPrompt(q, preferences, recent)
	contextSize := airoute.EstimateMinContextTokens(messages[0].Content+messages[1].Content+string(schema.Schema), 1200)
	provider, _, err := memql.ResolveAITyped[common.ChatStructuredProvider](ctx, a.engine, q.layoutRoute(owner, contextSize))
	if err != nil || provider == nil {
		a.meliUnavailable(w, r, "The requested app is unavailable on your Fleet.", err)
		return
	}
	cached, reset, err := claimMeliLayout(ctx, store.DB, owner, scope, shape, q.RequestID, digest, first, q.Directory)
	if err != nil {
		a.meliClaimProblem(w, r, err, reset)
		return
	}
	if cached != nil {
		reply(cached)
		return
	}
	var finished bool
	defer func() {
		if !finished {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
			defer cancel()
			if e := failContourGeneration(cleanup, store.DB, owner, scope, shape, q.RequestID, digest); e != nil && a.Logger != nil {
				a.Logger.WarnContext(cleanup, "could not finish Meli layout claim", "requestId", q.RequestID, "error", e)
			}
		}
	}()
	callOwner := ctx
	if first {
		callOwner = context.WithoutCancel(ctx)
	}
	callCtx, cancel := context.WithTimeout(callOwner, 100*time.Second)
	defer cancel()
	answer, err := provider.CallChatStructured(callCtx, messages, schema)
	if err != nil {
		a.meliUnavailable(w, r, "The Fleet app couldn’t complete this layout request.", err)
		return
	}
	layout, explanation, err := meliLayoutFromAnswer(q, answer, preferences)
	if err != nil {
		server.WriteSafeError(w, r, a.Logger, 502, "meli_layout_invalid", "The Fleet app returned a layout Meli couldn’t display. You can try again.", err)
		return
	}
	if explanation != "" {
		meliGenerationProblem(w, 422, explanation)
		return
	}
	// The inference was paid for and validated. Commit its result even when
	// the browser disconnected so a retry can retrieve the same revision.
	commit, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelCommit()
	err = finishMeliLayout(commit, store.DB, owner, scope, shape, q.RequestID, digest, q.Scene, layout, q.WorkGoalID, q.Directory)
	if errors.Is(err, errContourRejected) {
		meliGenerationProblem(w, 422, "That layout was previously disliked. Try another arrangement.")
		return
	}
	if err != nil {
		a.meliUnavailable(w, r, "Meli couldn’t save the generated layout.", err)
		return
	}
	finished = true
	if first {
		r = r.WithContext(commit)
	}
	reply(&layout)
}
