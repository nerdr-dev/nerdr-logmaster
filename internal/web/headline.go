package web

import (
	"html/template"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// maxHeadline is how many letters of a message are a headline; the whole
// of it stands as the pattern on the same page.
const maxHeadline = 140

var (
	// Where the message ends and a stack trace, or more lines, begin. The
	// message was made one line, so a break is written \n or not at all.
	reAfterHead = regexp.MustCompile(`(?:\\r)?\\n(?:\\t|\\n|\s|at |File |Caused by|$)|\r?\n|\s+at [\w$.<>/]+\(|\s+Traceback \(most recent call last\)|\s+goroutine (?:\d+|<n>) \[|\s+Caused by: `)
	// The package of an exception, which takes the room of what it says.
	rePackage = regexp.MustCompile(`\b(?:[a-z_][\w$]*\.){2,}([A-Z][\w$]*(?:Exception|Error|Throwable))\b`)
	reCode    = regexp.MustCompile("`[^`]+`") // set apart in a headline
	// The marks logs.Normalize puts for what varies between occurrences.
	reVaries = regexp.MustCompile(`<(?:uuid|email|ts|ip|hex|str|n|id)>`)
)

// headline gives the heading of an error's page: the title triage gave,
// or with none what the message begins with. The text is a log's, or an
// agent's who read one: it gets into the page through esc and paint only.
// What of mark, if given, is in it is marked.
func headline(title, message string, mark ...*highlight) template.HTML {
	var h *highlight
	if len(mark) > 0 {
		h = mark[0]
	}
	text := strings.TrimSpace(title)
	if text == "" {
		text = headOf(message)
	}
	var b strings.Builder
	at := 0
	for _, m := range reCode.FindAllStringIndex(text, -1) {
		h.write(&b, text[at:m[0]])
		b.WriteString("<code>")
		h.write(&b, strings.Trim(text[m[0]:m[1]], "`"))
		b.WriteString("</code>")
		at = m[1]
	}
	h.write(&b, text[at:])
	return template.HTML(b.String())
}

// tidy gives a message as errors are grouped by it for a person to read:
// an … for each thing that varies.
func tidy(template string) string { return reVaries.ReplaceAllString(template, "…") }

// says is what an error says, with the names and numbers it had the last
// time: the message of the latest of its samples. One kept before their
// messages were is read again; where it was cut, what is read may be a
// piece of something else, and counts only if it is what the error is
// grouped by. With none of them, it is that, with its marks made tidy.
func says(template string, samples []store.Sample) string {
	for _, x := range samples {
		if x.Message != "" {
			return x.Message
		}
		en := logs.Entry{Line: x.Text}
		logs.Parse(&en)
		message := strings.Join(strings.Fields(en.Message), " ")
		if message != "" && (!strings.Contains(x.Text, "\n… (cut)\n") || logs.Normalize(en.Message) == template) {
			return message
		}
	}
	return tidy(template)
}

// messages gives what each of incs says.
func messages(incs []store.Incident, samples map[int64][]store.Sample) map[int64]string {
	out := make(map[int64]string, len(incs))
	for _, inc := range incs {
		out[inc.ID] = says(inc.Template, samples[inc.ID])
	}
	return out
}

// samplesOf gives the samples of each of incs.
func (s *Server) samplesOf(incs []store.Incident) map[int64][]store.Sample {
	ids := make([]int64, len(incs))
	for i, inc := range incs {
		ids[i] = inc.ID
	}
	return s.Store.SamplesOf(ids)
}

// pattern gives the message as it stands below a headline in a list, or
// nothing when the headline says all of it.
func pattern(title, message string, h *highlight) template.HTML {
	if title == "" && headOf(message) == bareMessage(message) {
		return ""
	}
	var b strings.Builder
	h.write(&b, message)
	return template.HTML(b.String())
}

// reHeadLevel is a level that is no word of the sentence: "ERROR x",
// "[warn] x" and "error: x", but not "Error while reading x".
var reHeadLevel = regexp.MustCompile(`^(?:(?:FATAL|PANIC|CRITICAL|ERROR|SEVERE|WARNING|WARN)[:\s]+|(?i:[\[(](?:fatal|critical|error|severe|warning|warn)[\])]:?\s*|(?:fatal|error|warning|warn):\s+))`)

// bareMessage is message without the time and level it begins with.
func bareMessage(message string) string {
	message = strings.TrimSpace(strings.ToValidUTF8(message, ""))
	text := strings.TrimSpace(reHeadLevel.ReplaceAllString(reShownTime.ReplaceAllString(message, ""), ""))
	if text == "" {
		return message
	}
	return text
}

// headOf is the first line of message, without its time and level, cut
// between two words when it is long.
func headOf(message string) string {
	text := bareMessage(message)
	if at := reAfterHead.FindStringIndex(text); at != nil && at[0] > 0 {
		text = strings.TrimSpace(text[:at[0]])
	}
	text = rePackage.ReplaceAllString(text, "$1")
	if utf8.RuneCountInString(text) <= maxHeadline {
		return text
	}
	short := string([]rune(text)[:maxHeadline])
	if at := strings.LastIndexByte(short, ' '); at > len(short)/2 {
		short = short[:at]
	}
	return strings.TrimRight(short, " ,;:.-(") + "…"
}
