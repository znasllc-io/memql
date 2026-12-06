package work

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const workNoun = "(?:piece of work|work item|task|goal|work)"

var (
	requestLead     = regexp.MustCompile("(?i)^(?:(?:hey|hi)[, ]+|please[, ]+|(?:can|could|would) you (?:please )?|i (?:need|want) you to |i(?:'d| would) like (?:you )?to )+")
	workNameLead    = regexp.MustCompile("(?i)^(?:(?:create|start|open|make|schedule|add) (?:a |an |the )?(?:new )?" + workNoun + " (?:named|called|titled) |(?:name|call|title) (?:this |the )?" + workNoun + " )")
	workRequestLead = regexp.MustCompile("(?i)^(?:create|start|open|schedule) (?:a |an |the )?(?:new )?" + workNoun + " to ")
	// A long request often follows its subject with a method, a condition or a second action.
	titleQualifier = regexp.MustCompile("(?i), | (?:and then|and report|and return|and list|and show|and summarize|and include|using|including|because|so that|in order to|without|with|for|from|on|in|that|which|where) ")
	titleBoundary  = regexp.MustCompile("[;\n。！？]|[.!?](?:[[:space:]]|$)")
)

// DisplayTitle keeps a person's later rename and an explicit intake name ahead
// of a classifier's title. Before inference or after a compile failure, the
// opening action supplies a bounded label. The statement remains the record.
func DisplayTitle(statement, revised, classified string) string {
	if title := strings.TrimSpace(revised); title != "" {
		return title
	}
	request := requestLead.ReplaceAllString(strings.TrimSpace(statement), "")
	if start := workNameLead.FindString(request); start != "" {
		name := strings.TrimSpace(request[len(start):])
		for _, quotes := range []string{`""`, "''", "“”", "‘’"} {
			pair := []rune(quotes)
			if rest, quoted := strings.CutPrefix(name, string(pair[0])); quoted {
				if quotedName, _, closed := strings.Cut(rest, string(pair[1])); closed {
					if title := compactTitle(quotedName, 80); title != "" {
						return title
					}
				}
				break
			}
		}
		if title := compactTitle(firstTitleClause(name), 80); title != "" {
			return title
		}
	}
	if title := strings.TrimSpace(classified); title != "" {
		// The classifier can echo the opening of a long prompt. Its wire field is
		// capped at 80 runes, including when the cap falls inside a word.
		prefix := strings.TrimRight(title, ".… ")
		full := strings.Join(strings.Fields(statement), " ")
		copied := prefix != "" && strings.HasPrefix(strings.ToLower(full), strings.ToLower(prefix)) &&
			(len([]rune(title)) >= 64 || title == full || prefix != title)
		if !copied {
			return compactTitle(title, 80)
		}
	}
	title := firstTitleClause(workRequestLead.ReplaceAllString(request, ""))
	if utf8.RuneCountInString(title) > 64 {
		for _, boundary := range titleQualifier.FindAllStringIndex(title, -1) {
			action := strings.TrimSpace(title[:boundary[0]])
			if len(strings.Fields(action)) >= 3 && utf8.RuneCountInString(action) <= 64 {
				title = action
				break
			}
		}
	}
	title = compactTitle(title, 64)
	if title == "" {
		return "Work"
	}
	first, width := utf8.DecodeRuneInString(title)
	return string(unicode.ToUpper(first)) + title[width:]
}

func firstTitleClause(text string) string {
	if end := titleBoundary.FindStringIndex(text); end != nil {
		text = text[:end[0]]
	}
	return strings.TrimSpace(text)
}

func compactTitle(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	cut := limit
	for i := cut; i >= cut/2; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	label := strings.TrimRight(string(runes[:cut]), " ,:;-")
	// A hard budget can otherwise leave a heading ending in "and the".
	words := strings.Fields(label)
	for len(words) > 1 && strings.Contains(" a an the and or to in of for on from with at by that which using ", " "+strings.ToLower(words[len(words)-1])+" ") {
		words = words[:len(words)-1]
	}
	return strings.Join(words, " ")
}
