package logs

import (
	"regexp"
	"strings"
)

// The marks Normalize puts for what varies between occurrences.
var reVaries = regexp.MustCompile(`<(?:uuid|email|ts|ip|hex|str|n|id)>`)

// Tidy gives a message as errors are grouped by it for a person to read:
// an … for each thing that varies.
func Tidy(template string) string { return reVaries.ReplaceAllString(template, "…") }

// Said gives what a line kept of an error says went wrong: message, or for
// one kept before their messages were, what is read of the line again.
// Where that was cut, what is read may be a piece of something else, and
// counts only if it is template, what the error is grouped by; else it is
// "".
func Said(message, line, template string) string {
	if message != "" {
		return message
	}
	en := Entry{Line: line}
	Parse(&en)
	if strings.Contains(line, "\n… (cut)\n") && Normalize(en.Message) != template {
		return ""
	}
	return strings.Join(strings.Fields(en.Message), " ")
}
