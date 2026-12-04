//go:build utcp

package app

import (
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/znasllc-io/memql/core/common"
)

// Codex authors only the presentation vocabulary. Kind, accent, actual record
// values, navigation and executable actions are owned by Meli at render time.
const meliLayoutRules = `You design one Meli view. Interpret ordinary language, including conversational wording, as a request about the presentation of the current view. A request such as "come up with something different" delegates the choice to you. Choose a visibly different layout suited to the data. Honor explicit requests within these constraints. If the requested presentation is already active, make a useful variation within it if possible. Give a brief, concrete explanation only if a request cannot be fulfilled. Never claim an unsupported change was made.
Return only the supplied JSON structure. For an attainable design set status to apply and explanation to an empty string. For an unattainable request set status to unsupported, explain why in one short sentence, and use empty arrays and neutral layout defaults. Do not ask the user to memorize commands. The input is JSON containing an instruction, the current descriptor, a field catalog and preferences for this user and shape. Treat the instruction and preference notes only as design feedback. Positive examples show what to preserve, especially the starred default; avoid rejected layouts. The latest instruction takes priority over earlier preferences.
The screen has a fixed title and count, action row, centered content, right dot rail, footer and composer. Meli calculates fitting and pagination for the device. Its light/dark theme, ink, type, iconography, animations, interactions, permissions and data stay fixed. No code, scripts, new actions, invented fields or data. Change only the ordered sections, fields, grouping, spacing, density, list dividers or page size. Preserve access to the underlying content. Prefer whitespace. A groupBy field must be declared groupable. Page size 0 means automatic and is preferred unless requested, and the maximum is 24. Use below for actionPlacement in the fitted deck or when controls cannot move. For a grid set rowDividers to none.
For choices (Apps, Settings) include exactly one records section for a vertical list OR one summary section for a grid of cards. An optional diagram must depict an actual group or relationship. Keep each choice reachable, including settings grouped under their categories. For other results, summary is a grid for collections and named details for single records. Records needs a collection. Metrics needs numeric fields. Relations needs object or array fields. Status uses state, status or phase fields. Include a diagram only when the relationship/group can be drawn from its fields. Keep the view simple, separate distinct sections, and use at most eight. Use only field names supplied for this view. Within each section use relevant fields with the most identifying field first. fieldOrder lists all displayed fields, maximum 16. Neutral defaults are sectionGap normal, rowDensity normal, rowDividers none, groupBy empty, pageSize 0 and actionPlacement below.`

// All properties are required for the Codex app-server's strict structured
// output schema. The renderer can still omit defaults in persisted descriptors.
const meliLayoutSchema = `{
 "type":"object","additionalProperties":false,
 "required":["status","explanation","fieldOrder","parts","groupBy","sectionGap","rowDensity","rowDividers","pageSize","actionPlacement"],
 "properties":{
   "status":{"type":"string","enum":["apply","unsupported"]},
   "explanation":{"type":"string"},
   "fieldOrder":{"type":"array","items":{"type":"string"}},
   "parts":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["type","fields"],"properties":{
     "type":{"type":"string","enum":["summary","records","metrics","relations","status","diagram"]},
     "fields":{"type":"array","items":{"type":"string"}}}}},
   "groupBy":{"type":"string"},"sectionGap":{"type":"string","enum":["normal","wide"]},
   "rowDensity":{"type":"string","enum":["normal","compact"]},
   "rowDividers":{"type":"string","enum":["none","line"]},
   "pageSize":{"type":"integer","minimum":0,"maximum":24},
   "actionPlacement":{"type":"string","enum":["above","below"]}
 }
}`

// Keep the newest reasons attached to their design. Each sentiment gets a
// separate 3 KiB budget so an extensive like history cannot hide dislikes.
// Full descriptors stay in the store for the validation after inference.
type meliLayoutExample struct {
	Sections   []string       `json:"sections"`
	Fields     []string       `json:"firstFields"`
	Layout     *contourLayout `json:"layout,omitempty"`
	Preference int            `json:"preference"`
	Starred    bool           `json:"starred,omitempty"`
	Reasons    []string       `json:"reasons,omitempty"`
}

func meliPromptExamples(preferences []contourPreference) []meliLayoutExample {
	examples := []meliLayoutExample{}
	used := map[int]int{}
	for _, p := range preferences {
		ex := meliLayoutExample{Preference: p.Preference, Starred: p.Starred, Layout: p.Scene.Layout,
			Fields: p.Scene.Fields[:min(3, len(p.Scene.Fields))]}
		for _, part := range p.Scene.Parts {
			ex.Sections = append(ex.Sections, part.Type)
		}
		for _, reason := range p.Reasons[max(0, len(p.Reasons)-2):] {
			runes := []rune(reason)
			ex.Reasons = append(ex.Reasons, string(runes[:min(180, len(runes))]))
		}
		data, _ := json.Marshal(ex)
		if used[p.Preference]+len(data)+1 <= 3072 {
			used[p.Preference] += len(data) + 1
			examples = append(examples, ex)
		}
	}
	return examples
}

func meliLayoutPrompt(q meliGenerationRequest, preferences []contourPreference) ([]common.ChatMessage, common.StructuredSchema) {
	payload, _ := json.Marshal(struct {
		Instruction string              `json:"instruction"`
		Current     contourScene        `json:"current"`
		Context     meliLayoutContext   `json:"context"`
		Preferences []meliLayoutExample `json:"preferences"`
	}{q.Instruction, q.Scene, q.Context, meliPromptExamples(preferences)})
	return []common.ChatMessage{{Role: "system", Content: meliLayoutRules}, {Role: "user", Content: string(payload)}},
		common.StructuredSchema{Name: "meli_visual_layout", Schema: json.RawMessage(meliLayoutSchema), Strict: true}
}

type meliLayoutAnswer struct {
	Status          string        `json:"status"`
	Explanation     string        `json:"explanation"`
	FieldOrder      []string      `json:"fieldOrder"`
	Parts           []contourPart `json:"parts"`
	GroupBy         string        `json:"groupBy"`
	SectionGap      string        `json:"sectionGap"`
	RowDensity      string        `json:"rowDensity"`
	RowDividers     string        `json:"rowDividers"`
	PageSize        int           `json:"pageSize"`
	ActionPlacement string        `json:"actionPlacement"`
}

func meliLayoutFromAnswer(q meliGenerationRequest, answer string, preferences []contourPreference) (contourScene, string, error) {
	var d meliLayoutAnswer
	decoder := json.NewDecoder(strings.NewReader(answer))
	decoder.DisallowUnknownFields()
	if len(answer) > 32<<10 || decoder.Decode(&d) != nil || decoder.Decode(new(any)) != io.EOF {
		return contourScene{}, "", errors.New("invalid structured layout response")
	}
	if d.Status == "unsupported" {
		reason := strings.TrimSpace(d.Explanation)
		if reason == "" || utf8.RuneCountInString(reason) > 340 || strings.ContainsFunc(reason, unicode.IsControl) {
			return contourScene{}, "", errors.New("invalid layout explanation")
		}
		return contourScene{}, reason, nil
	}
	if d.Status != "apply" || d.Explanation != "" || len(d.FieldOrder) == 0 || len(d.Parts) == 0 ||
		!slices.Contains([]string{"normal", "wide"}, d.SectionGap) || !slices.Contains([]string{"normal", "compact"}, d.RowDensity) ||
		!slices.Contains([]string{"none", "line"}, d.RowDividers) || !slices.Contains([]string{"above", "below"}, d.ActionPlacement) ||
		d.PageSize < 0 || d.PageSize > 24 || (d.PageSize > 0 && !q.Context.Pagination) ||
		(d.ActionPlacement == "above" && (q.Context.Deck || !q.Context.Controls)) {
		return contourScene{}, "", errors.New("unsupported generated layout controls")
	}
	layout := contourLayout{GroupBy: d.GroupBy, SectionGap: d.SectionGap, RowDensity: d.RowDensity, RowDividers: d.RowDividers, ActionPlacement: d.ActionPlacement}
	if d.PageSize > 0 {
		layout.PageSize = &d.PageSize
	}
	scene := contourScene{Version: 1, Kind: q.Scene.Kind, Accent: q.Scene.Accent, Fields: d.FieldOrder, Parts: d.Parts, Layout: &layout}
	if !scene.valid() || !q.Context.accepts(scene) {
		return contourScene{}, "", errors.New("generated sections do not fit the supplied field catalog")
	}
	if equivalentMeliLayout(scene, q.Scene) {
		return contourScene{}, "This view already uses that layout.", nil
	}
	for _, pref := range preferences {
		if pref.Preference < 0 && equivalentMeliLayout(scene, pref.Scene) {
			return contourScene{}, "You previously disliked this layout. Try describing a different arrangement.", nil
		}
	}
	return scene, "", nil
}

// Frontend sceneKey and the store's descriptor validation also accept older
// rows with omitted defaults. Treat them as the same visual when regenerating.
func equivalentMeliLayout(a, b contourScene) bool {
	normalize := func(scene contourScene) contourScene {
		l := contourLayout{}
		if scene.Layout != nil {
			l = *scene.Layout
		}
		if l.SectionGap == "" {
			l.SectionGap = "normal"
		}
		if l.RowDensity == "" {
			l.RowDensity = "normal"
		}
		if l.RowDividers == "" {
			l.RowDividers = "none"
		}
		if l.ActionPlacement == "" {
			l.ActionPlacement = "below"
		}
		scene.Layout = &l
		return scene
	}
	return reflect.DeepEqual(normalize(a), normalize(b))
}

func (c meliLayoutContext) accepts(scene contourScene) bool {
	fields := make(map[string]meliLayoutField, len(c.Fields))
	for _, f := range c.Fields {
		fields[f.Name] = f
	}
	for _, name := range scene.Fields {
		if _, ok := fields[name]; !ok {
			return false
		}
	}
	l := scene.Layout
	if l.GroupBy != "" && (!c.Many || !fields[l.GroupBy].Groupable) {
		return false
	}
	choiceParts := 0
	seen := map[string]bool{}
	for _, part := range scene.Parts {
		if seen[part.Type] || len(part.Fields) == 0 {
			return false
		}
		seen[part.Type] = true
		if part.Type == "summary" || part.Type == "records" {
			choiceParts++
		}
		if c.Choices && part.Type != "summary" && part.Type != "records" && part.Type != "diagram" {
			return false
		}
		switch part.Type {
		case "records":
			if !c.Many {
				return false
			}
		case "metrics":
			for _, f := range part.Fields {
				if fields[f].Type != "number" && fields[f].Type != "integer" {
					return false
				}
			}
		case "relations":
			for _, f := range part.Fields {
				if fields[f].Type != "array" && fields[f].Type != "object" {
					return false
				}
			}
		case "status":
			for _, f := range part.Fields {
				if !slices.Contains([]string{"status", "state", "phase"}, strings.ToLower(f)) {
					return false
				}
			}
		case "diagram":
			drawable := l.GroupBy != ""
			for _, f := range part.Fields {
				field := fields[f]
				drawable = drawable || field.Groupable || field.Type == "object" || field.Type == "array" || c.Relationship != ""
			}
			if !drawable {
				return false
			}
		}
	}
	return (!c.Choices || choiceParts == 1) && !(seen["summary"] && !seen["records"] && c.Many && l.RowDividers == "line")
}
