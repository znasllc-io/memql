package memql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/znasllc-io/memql/component/auth"
)

var ErrMeliSuggestionAccess = errors.New("suggestions require personal Ask access")
var ErrMeliSuggestionUnknown = errors.New("unknown suggestion")

type MeliSuggestion struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Prompt       string     `json:"prompt"`
	Reason       string     `json:"reason"`
	Source       string     `json:"source"`
	SuggestedFor *time.Time `json:"suggestedFor,omitempty"`
}
type MeliSuggestionPage struct {
	Enabled     bool             `json:"enabled"`
	NextCheckAt time.Time        `json:"nextCheckAt"`
	Suggestions []MeliSuggestion `json:"suggestions"`
}

// A cached suggestion carries the evidence versions it was derived from. A
// transferred, erased or edited source immediately stops authorizing old text.
type meliEvidence struct{ Kind, ID, Version string }
type meliCandidate struct {
	MeliSuggestion
	Evidence  []meliEvidence
	ExpiresAt *time.Time
}
type meliConversation struct {
	ref   meliEvidence
	title string
	turns []AskTurn
}

var deferredIntent = regexp.MustCompile(`(?i)\b(?:remind me to|next (?:week|month|time) (?:we (?:should|need to)|i (?:want|need) to|let(?:'s| us))|(?:tomorrow|later)(?:,)? (?:we (?:should|need to)|i (?:want|need) to|let(?:'s| us))|(?:follow up (?:later|tomorrow|next week) (?:on|with))|(?:we should|i need to) (?:revisit|follow up on))\s+(.+)`)

func suggestionVersion(v any) string {
	switch stamp := v.(type) {
	case time.Time:
		return stamp.UTC().Format(time.RFC3339Nano)
	case string:
		if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return t.UTC().Format(time.RFC3339Nano)
		}
		return stamp
	}
	return ""
}

func suggestionID(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}
func matchTopics(title, prompt string) bool {
	split := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }) {
			if len([]rune(w)) < 4 || strings.Contains(" meeting planning preparation review follow discuss team with this that about tomorrow next week would should there have want ", " "+w+" ") {
				continue
			}
			out[w] = true
		}
		return out
	}
	words := split(prompt)
	for k := range split(title) {
		if words[k] {
			return true
		}
	}
	return false
}

func buildMeliCandidates(owner string, now time.Time, chats []meliConversation, events []map[string]any) []meliCandidate {
	result := []meliCandidate{}
	// A personal calendar item alone does not justify turning every appointment
	// into work. Require preparation language or a related recent discussion.
	sort.SliceStable(events, func(i, j int) bool { return stringArg(events[i], "startsAt") < stringArg(events[j], "startsAt") })
	for _, event := range events {
		title := strings.TrimSpace(stringArg(event, "title"))
		start, err := time.Parse(time.RFC3339Nano, stringArg(event, "startsAt"))
		if err != nil || !start.After(now) || title == "" || stringArg(event, "workId") != "" {
			continue
		}
		id, version := stringArg(event, "id"), suggestionVersion(event["createdAt"])
		if id == "" || version == "" || strings.HasPrefix(BareShortId(id), "meli-followup-") {
			continue
		}
		label := boundedMemoryText(title, 120)
		c := meliCandidate{
			MeliSuggestion: MeliSuggestion{
				ID:     suggestionID(owner, "calendar", stringArg(event, "occurrenceId"), label),
				Title:  "Prepare for " + label,
				Prompt: "Help me prepare for my calendar event “" + label + "”.",
				Reason: "Upcoming on your calendar.",
				Source: "calendar",
			},
			Evidence:  []meliEvidence{{"calendar", id, version}},
			ExpiresAt: &start,
		}
		prepare := start.Add(-30 * time.Minute)
		if prepare.Before(now) {
			prepare = now
		}
		c.SuggestedFor = &prepare
		for _, chat := range chats {
			related := matchTopics(title, chat.title)
			if !related {
				for _, turn := range chat.turns {
					if matchTopics(title, boundedMemoryText(turn.Prompt, 300)) {
						related = true
						break
					}
				}
			}
			if related {
				c.Source = "both"
				c.Reason = "Related to your recent session “" + boundedMemoryText(chat.title, 80) + "”."
				c.Prompt = "Prepare for my calendar event “" + label + "” using the relevant work from my session “" + boundedMemoryText(chat.title, 100) + "”."
				c.Evidence = append(c.Evidence, chat.ref)
				break
			}
		}
		if c.Source == "both" || preparationEvent.MatchString(title) {
			result = append(result, c)
		}
		if len(result) >= 6 {
			break
		}
	}
	for _, chat := range chats {
		for i := len(chat.turns) - 1; i >= 0; i-- {
			t := chat.turns[i]
			if t.ID == "" || t.StartedAt.Before(now.Add(-14*24*time.Hour)) || t.StartedAt.After(now) {
				continue
			}
			prompt := boundedMemoryText(strings.Join(strings.Fields(t.Prompt), " "), 800)
			if strings.Contains(strings.ToLower(prompt), "don't remind") || strings.Contains(strings.ToLower(prompt), "do not remind") {
				continue
			}
			m := deferredIntent.FindStringSubmatch(prompt)
			if len(m) != 2 {
				continue
			}
			task := strings.TrimSpace(strings.TrimRight(m[1], ".!?"))
			if len(task) < 4 {
				continue
			}
			task = boundedMemoryText(task, 240)
			result = append(result, meliCandidate{
				MeliSuggestion: MeliSuggestion{
					ID:     suggestionID(owner, "conversation", chat.ref.ID, t.ID, task),
					Title:  boundedMemoryText(task, 100),
					Prompt: task,
					Source: "conversation",
					Reason: "You mentioned following up in “" + boundedMemoryText(chat.title, 80) + "”.",
				},
				Evidence: []meliEvidence{chat.ref},
			})
			break
		}
		if len(result) >= 12 {
			break
		}
	}
	return result
}

var preparationEvent = regexp.MustCompile(`(?i)\b(?:review|planning|demo|handoff|interview|presentation|retrospective)\b`)

func (e *MemQLEngine) meliSuggestionOwner(ctx context.Context) (string, error) {
	if !e.PersonalAppCapable(ctx, "ask") || e.stagedConceptWithheld(e.stagedScopeFor(ctx), "v1:os:askConversation") {
		return "", ErrMeliSuggestionAccess
	}
	actor, ok := auth.AccessFromContext(ctx)
	if !ok || actor.UserId == "" {
		return "", ErrMeliSuggestionAccess
	}
	return BareShortId(actor.UserId), nil
}
func (e *MemQLEngine) suggestionEvidence(ctx context.Context, owner string, now time.Time, calendar bool) ([]meliCandidate, error) {
	rows, err := e.memoryCall(ContextWithFreshRead(ctx), "query", "os.askMemoryConversations", nil)
	if err != nil {
		return nil, err
	}
	chats := []meliConversation{}
	for _, row := range rows {
		id, stamp := stringArg(row, "id"), suggestionVersion(row["createdAt"])
		if id == "" || stamp == "" {
			continue
		}
		doc, _ := row["transcript"].(map[string]any)
		turns, _ := doc["turns"].([]any)
		if len(turns) > 8 {
			turns = turns[len(turns)-8:]
		}
		chat := meliConversation{ref: meliEvidence{"conversation", id, stamp}, title: stringArg(row, "title")}
		for _, raw := range turns {
			t, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, stringArg(t, "startedAt"))
			if err != nil || at.Before(now.Add(-14*24*time.Hour)) {
				continue
			}
			chat.turns = append(chat.turns, AskTurn{ID: stringArg(t, "id"), Prompt: stringArg(t, "prompt"), StartedAt: at})
		}
		if len(chat.turns) > 0 {
			chats = append(chats, chat)
		}
	}
	var events []map[string]any
	if calendar {
		page, err := e.calendarOccurrencesBuiltin(ctx, map[string]any{"windowStart": now.Format(time.RFC3339Nano), "windowEnd": now.Add(7 * 24 * time.Hour).Format(time.RFC3339Nano)}, 0)
		if err != nil {
			return nil, err
		}
		if len(page) > 0 {
			var d struct {
				Occurrences []map[string]any `json:"occurrences"`
			}
			if err = json.Unmarshal(page[0].Payload, &d); err != nil {
				return nil, err
			}
			events = d.Occurrences
		}
	}
	return buildMeliCandidates(owner, now, chats, events), nil
}

func (e *MemQLEngine) suggestionStillVisible(ctx context.Context, ref meliEvidence, calendar bool) (bool, error) {
	var query, arg string
	switch ref.Kind {
	case "calendar":
		if !calendar {
			return false, nil
		}
		query, arg = "calendar.calendarEventById", "eventId"
	case "conversation":
		query, arg = "os.askConversationById", "conversationId"
	default:
		return false, nil
	}
	rows, err := e.memoryCall(ContextWithFreshRead(ctx), "query", query, map[string]any{arg: ref.ID})
	return len(rows) == 1 && suggestionVersion(rows[0]["createdAt"]) == ref.Version, err
}

func (e *MemQLEngine) ReadMeliSuggestions(ctx context.Context, scope string) (MeliSuggestionPage, error) {
	const idle = 30 * time.Minute
	now := time.Now().UTC()
	out := MeliSuggestionPage{NextCheckAt: now.Add(idle), Suggestions: []MeliSuggestion{}}
	owner, err := e.meliSuggestionOwner(ctx)
	if err != nil {
		return out, err
	}
	calendar := e.OrganizationCapable(ctx, "", auth.VerbRead, "app:calendar") && !e.stagedConceptWithheld(e.stagedScopeFor(ctx), "v1:calendar:calendarEvent")
	db := e.database().DB
	_, err = db.ExecContext(ctx, `INSERT INTO memql_meli_suggestion_state (owner_id,scope) VALUES($1,$2) ON CONFLICT DO NOTHING`, owner, scope)
	if err != nil {
		return out, err
	}
	// A short lease coalesces simultaneous visits across devices and replicas.
	// No database connection or transaction stays open while reading evidence.
	var ticket int64
	err = db.QueryRowContext(ctx, `UPDATE memql_meli_suggestion_state SET next_check=now()+interval '45 seconds',generation=generation+1,calendar_access=$3
     WHERE owner_id=$1 AND scope=$2 AND enabled AND (next_check<=now() OR calendar_access<>$3) RETURNING generation`, owner, scope, calendar).Scan(&ticket)
	refreshed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if refreshed {
		candidates, err := e.suggestionEvidence(ctx, owner, now, calendar)
		if err != nil {
			return out, err
		}
		raw, err := json.Marshal(candidates)
		if err != nil {
			return out, err
		}
		res, err := db.ExecContext(ctx, `UPDATE memql_meli_suggestion_state SET pending=$4,next_check=$5 WHERE owner_id=$1 AND scope=$2 AND generation=$3 AND enabled`, owner, scope, ticket, string(raw), now.Add(idle))
		if err != nil {
			return out, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return out, err
		}
		refreshed = n == 1
	}
	var raw json.RawMessage
	// Exclude dismissed and used candidates by their indexed owner-scoped key,
	// regardless of which device generated the pending list.
	err = db.QueryRowContext(ctx, `SELECT s.enabled,s.next_check,COALESCE((SELECT jsonb_agg(x.c ORDER BY x.i) FROM jsonb_array_elements(s.pending) WITH ORDINALITY AS x(c,i)
 WHERE NOT EXISTS(SELECT 1 FROM memql_meli_suggestion_decisions d WHERE d.owner_id=s.owner_id AND d.scope=s.scope AND d.suggestion_id=x.c->>'id')), '[]'::jsonb)
 FROM memql_meli_suggestion_state s WHERE owner_id=$1 AND scope=$2`, owner, scope).Scan(&out.Enabled, &out.NextCheckAt, &raw)
	if err != nil {
		return out, err
	}
	if !out.Enabled {
		out.NextCheckAt = now.Add(idle)
		return out, nil
	}
	var candidates []meliCandidate
	if err = json.Unmarshal(raw, &candidates); err != nil {
		return out, err
	}
	verified := map[meliEvidence]bool{}
	for _, c := range candidates {
		if c.Source != "conversation" && !calendar {
			continue
		}
		if c.ExpiresAt != nil && !c.ExpiresAt.After(now) {
			continue
		}
		visible := true
		if !refreshed {
			for _, ref := range c.Evidence {
				v, ok := verified[ref]
				if !ok {
					v, err = e.suggestionStillVisible(ctx, ref, calendar)
					if err != nil {
						return out, err
					}
					verified[ref] = v
				}
				if !v {
					visible = false
					break
				}
			}
		}
		if visible {
			out.Suggestions = append(out.Suggestions, c.MeliSuggestion)
			if len(out.Suggestions) == 3 {
				break
			}
		}
	}
	return out, nil
}

func (e *MemQLEngine) SetMeliSuggestionsEnabled(ctx context.Context, scope string, enabled bool) error {
	owner, err := e.meliSuggestionOwner(ctx)
	if err != nil {
		return err
	}
	_, err = e.database().DB.ExecContext(ctx, `INSERT INTO memql_meli_suggestion_state(owner_id,scope,enabled) VALUES($1,$2,$3) ON CONFLICT(owner_id,scope) DO UPDATE
 SET enabled=excluded.enabled,pending='[]',generation=memql_meli_suggestion_state.generation+1,next_check=now() WHERE memql_meli_suggestion_state.enabled<>excluded.enabled`, owner, scope, enabled)
	return err
}

func (e *MemQLEngine) ResolveMeliSuggestion(ctx context.Context, scope, id, disposition string) error {
	owner, err := e.meliSuggestionOwner(ctx)
	if err != nil {
		return err
	}
	if disposition != "dismissed" && disposition != "used" {
		return ErrMeliSuggestionUnknown
	}
	db := e.database().DB
	var ok bool
	err = db.QueryRowContext(ctx, `WITH decided AS (
 INSERT INTO memql_meli_suggestion_decisions(owner_id,scope,suggestion_id,disposition)
 SELECT s.owner_id,s.scope,$3,$4 FROM memql_meli_suggestion_state s WHERE owner_id=$1 AND scope=$2 AND EXISTS(SELECT 1 FROM jsonb_array_elements(s.pending) x WHERE x->>'id'=$3)
 ON CONFLICT (owner_id,scope,suggestion_id) DO UPDATE SET disposition=memql_meli_suggestion_decisions.disposition RETURNING 1)
 SELECT EXISTS(SELECT 1 FROM decided) OR EXISTS(SELECT 1 FROM memql_meli_suggestion_decisions WHERE owner_id=$1 AND scope=$2 AND suggestion_id=$3)`, owner, scope, id, disposition).Scan(&ok)
	if err == nil && !ok {
		return ErrMeliSuggestionUnknown
	}
	return err
}
