//go:build utcp

package app

import (
	"regexp"
	"strconv"
	"strings"
)

// A proposal can offer its action only if every part of the request fits the
// action's vocabulary and its current capabilities. This is a UX decision.
// Authentication, the worker sandbox and output validation enforce authority.
type meliActionPolicy struct {
	wordSignals map[string]string
	excludes    *regexp.Regexp
	guidance    string
	ready       string
}

type meliActionAssessment struct {
	eligible bool
	reply    string
	signals  []string
}

var meliIntentWords = regexp.MustCompile(`[\pL\pM\pN_]+`)
var meliRequestLanguage = wordSet(`
	a an the i me my mine we us our you your meli this that these those it its them their some something anything
	please kindly can could would will may like want prefer need try give make use using used show put keep change
	switch turn have display arrange present organize visualise visualize see look looks looking feel feels get let lets
	s d ll re t ve should be is are was were been being to for of from on in into at with without by between than
	instead as and or also then just only little bit more less much slightly very way same current currently previous
	again really most rather here so all one two three four five six per each every next totally completely somewhat
	still out do does how about better best easy easier readable read browse scan browsing reading find finding clearly
	clearer similar works well visible visibly together separate separately under over up down top bottom below above
	across side sides beside around within order before after front back don not no content existing data items item
	information options option choices choice labels label names name details detail titles title descriptions description
	values value fields field sections section heading headings buttons button action actions controls control results result
	entries entry record records view views layout layouts design designs presentation appearance arrangement page pages screen ui
	interface time visually comparable favorite default common commonly often frequent frequently focus focused available already
	shown bring return restore previous earlier originally original version please as possible fits enough add remove take
	hide hiding omit leave lose get rid off bare plain unmarked unadorned alongside retain remaining otherwise beneath underneath text caption captions always place
	wanting needs makes making giving go organised arranged structured consistent recognize apart tell distinguish
	pick choose choosing create build generate design render showing displaying easier understand each reading find
	`)

// Page size is a bounded renderer option. Read the entire quantity before
// the vocabulary pass so an out-of-range value cannot become an actionable hint.
var meliPageQuantity = regexp.MustCompile(`(?i)\b([0-9]+)(?: (?:items?|entries|choices?|records?|rows?))? (?:per|on each) page\b`)

// A name from the renderer's authored icon vocabulary is a design hint only
// inside an icon phrase. "Show my device" is still outside layout editing.
const meliChoiceIconName = `(?:device|sun|moon)`
const meliNamedIconList = meliChoiceIconName + `(?:[\s,]+(?:(?:and|or)\s+)?(?:the\s+)?` + meliChoiceIconName + `)*`
const meliChoiceIconWord = `(?:icons?|glyphs?|symbols?)`

var meliNamedIcons = regexp.MustCompile(`(?i)\b(?:` + meliNamedIconList + `\s+` + meliChoiceIconWord +
	`|` + meliChoiceIconWord + `\s+(?:for|of)\s+(?:the\s+)?` + meliNamedIconList + `)\b`)

var meliIconsOnly = regexp.MustCompile(`(?i)\b(?:` + meliChoiceIconWord + `[-\s]+only|(?:only|just)\s+(?:the\s+)?` + meliChoiceIconWord +
	`|` + meliChoiceIconWord + `\s+(?:without|with no|instead of|in place of)\s+(?:the |any )?(?:text|labels?|names?|captions?))\b`)

// Workspace is a bound destination. Recognize its placement without making
// the word a general-purpose noun in instructions about layouts.
var meliWorkspacePlacement = regexp.MustCompile(`(?i)\b(?:keep|show|display|present)\s+(?:the\s+)?workspace(?:\s+settings)?\s+(?:as\s+(?:a\s+)?separate\s+(?:action|section)|in\s+(?:its\s+own|a\s+separate)\s+section)\b`)

var meliNegativePreference = regexp.MustCompile(`(?i)\b(?:without|not|don['’]t|no|avoid|hide|omit|remove|lose|get rid of|instead of|less like)\b`)

var meliCancelIntent = regexp.MustCompile(`(?i)^(?:please )?(?:cancel|stop|never mind|nevermind|(?:do not|don['’]t|never) (?:generate|regenerate|change|make|create))\b`)

func wordSet(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

func (p meliActionPolicy) assess(note string, nouns map[string]bool, supported func(string) bool) meliActionAssessment {
	denied := meliActionAssessment{reply: p.guidance}
	if meliCancelIntent.MatchString(strings.TrimSpace(note)) || (p.excludes != nil && p.excludes.MatchString(note)) || strings.ContainsAny(note, "<>{}=[]\\/:@`") {
		return denied
	}
	seen := map[string]bool{}
	var signals []string
	for _, word := range meliIntentWords.FindAllString(strings.ToLower(note), -1) {
		if signal := p.wordSignals[word]; signal != "" {
			if !supported(signal) {
				return denied
			}
			if !seen[signal] {
				signals = append(signals, signal)
				seen[signal] = true
			}
		} else if !meliRequestLanguage[word] && !nouns[word] {
			return denied
		}
	}
	if len(signals) == 0 {
		return denied
	}
	// A negative or comparative request is still actionable. Its mentioned
	// presentations are ambiguous evidence of a positive preference.
	if meliNegativePreference.MatchString(note) {
		signals = nil
	}
	return meliActionAssessment{eligible: true, reply: p.ready, signals: signals}
}

var meliLayoutPolicy = func() meliActionPolicy {
	p := meliActionPolicy{wordSignals: map[string]string{},
		excludes: regexp.MustCompile(`(?i)\b(?:(?:create|generate|add|remove|change|set|update|delete|open) (?:a |an |the |my |this |new |another |different |all |existing )*(?:account|record|connection|password|value|workspace|booking|event|session|work item)s?|(?:read|write to|connect to|disconnect from) (?:all |the |my |this |current )*(?:workspace|connection)s?|(?:^|[.;]\s*|(?:and|then) )(?:read|open) (?:its |their )(?:records?|data|values?|connections?)|(?:outside|another|different) (?:account|workspace)|what(?:['’]s| is) new)\b`),
		ready:    "I can generate a new layout for this view. Choose Generate layout when you’re ready.",
		guidance: "I can change how this view is arranged. Try asking for a different layout or more space between sections."}
	for signal, words := range map[string]string{
		"variation":  "different differently fresh new alternate alternative alternatives another unique random randomly surprise redesign rearrange rearranged generate generating generated regenerate regeneration redo remake renew vary variation variations shuffle reorganize reimagine simplify simpler simple clean cleaner clear minimalist minimal simplicity streamlined intuitive distinct creative changeup",
		"spacing":    "space spaces spaced spacing roomy room roomier breathing breathe airy airier compact tighter tight dense density loosen looser sparse uncluttered cluttered clutter padding gaps gap wider wide spread spacious separation larger smaller bigger small fit fewer condensed vertical horizontal readability readable scannable scan unclutter readability legible legibility",
		"list":       "list lists rows row stacked stack linear single column",
		"grid":       "grid grids cards card tiles tiled columns sidebyside",
		"segmented":  "segmented segments segment switcher tabs tabbed toggle toggles",
		"grouping":   "grouped grouping categories category categorize categorized regroup groups group sort sorted sorting ordered reorder ordering",
		"metrics":    "metrics metric numbers numeric totals statistics",
		"relations":  "diagram diagrams relationships relationship related linked",
		"status":     "status states phases badges",
		"emphasis":   "prominent prominence emphasize emphasis highlight highlights highlighted highlighting prioritize priority primary secondary leading first last",
		"dividers":   "dividers divider line lines borders border separators separator",
		"selection":  "circle circles check checks checkmark checkmarks checkbox checkboxes radio indicator indicators mark marks selected selectable selection checked unchecked unselected empty",
		"icons":      "icon icons glyph glyphs symbol symbols iconography pictogram pictograms",
		"pagination": "paginate pagination paginated",
	} {
		for _, w := range strings.Fields(words) {
			p.wordSignals[w] = signal
		}
	}
	return p
}()

func assessMeliLayoutIntent(instruction string, c meliLayoutContext) meliActionAssessment {
	if c.Choices {
		instruction = meliWorkspacePlacement.ReplaceAllString(instruction, "keep the action separately grouped")
	}
	instruction = meliNamedIcons.ReplaceAllString(instruction, "icons")
	if meliIconsOnly.MatchString(instruction) && !c.IconOnlySegments {
		return meliActionAssessment{reply: meliLayoutPolicy.guidance}
	}
	nouns := map[string]bool{}
	for _, w := range meliIntentWords.FindAllString(strings.ToLower(c.View), -1) {
		nouns[w] = true
	}
	groupable, numeric, related, status := false, false, c.Relationship != "", false
	for _, f := range c.Fields {
		nouns[strings.ToLower(f.Name)] = true
		groupable = groupable || f.Groupable
		numeric = numeric || f.Type == "integer" || f.Type == "number"
		related = related || f.Type == "object" || f.Type == "array"
		status = status || strings.EqualFold(f.Name, "status") || strings.EqualFold(f.Name, "state") || strings.EqualFold(f.Name, "phase")
	}
	for _, match := range meliPageQuantity.FindAllStringSubmatch(instruction, -1) {
		n, err := strconv.Atoi(match[1])
		if err != nil || n < 1 || n > 24 || !c.Pagination {
			return meliActionAssessment{reply: meliLayoutPolicy.guidance}
		}
	}
	instruction = meliPageQuantity.ReplaceAllString(instruction, "pagination")
	return meliLayoutPolicy.assess(instruction, nouns, func(signal string) bool {
		switch signal {
		case "selection":
			return c.Selectable || c.Segmented
		case "icons":
			return c.ChoiceIcons
		case "segmented":
			return c.Segmented
		case "metrics":
			return numeric && !c.Choices
		case "relations":
			return related
		case "status":
			return status && !c.Choices
		case "pagination":
			return c.Pagination
		case "list", "grid":
			return c.Many || c.Choices
		case "grouping":
			return groupable || c.Choices
		default:
			return true
		}
	})
}

func assessMeliLayoutRequest(instruction string, c meliLayoutContext) (bool, string) {
	result := assessMeliLayoutIntent(instruction, c)
	return result.eligible, result.reply
}

// Pick one grounded example for clarification. Repeated requests and likes
// carry meaning here; a dislike or an unrelated action is never a recommendation.
func meliClarification(c meliLayoutContext, profile []meliUsageCount, fallback string) string {
	for _, observed := range profile {
		if observed.Uses < 2 {
			continue
		}
		signal := observed.Signal
		if signal == "action.like" || signal == "action.default" {
			signal = map[string]string{"summary": "request.grid", "records": "request.list", "segmented": "request.segmented"}[observed.Presentation]
		}
		example := map[string]string{
			"request.list": "Show this as a list.", "request.grid": "Use a grid.",
			"request.segmented": "Use a segmented control.", "request.spacing": "Give the sections more space.",
			"ask.compare": "Show comparable items in a grid.",
		}[signal]
		if example != "" && assessMeliLayoutIntent(example, c).eligible {
			return "I can help change this view’s layout. For example, try “" + example + "”"
		}
	}
	return fallback
}
