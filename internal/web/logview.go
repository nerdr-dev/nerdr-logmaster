package web

import (
	"bytes"
	"encoding/json"
	"html"
	"html/template"
	"regexp"
	"strings"
)

// How a log sample is shown on an error's page: a line of the log is a
// line there, a JSON line is set out field by field, with the line breaks
// that stand as \n in its strings made real, and what matters in a stack
// trace has a colour. All of the text is a log's, which anyone may have
// written: it gets into the page through esc and paint only.

func esc(b *strings.Builder, s string) { b.WriteString(html.EscapeString(s)) }

func paint(b *strings.Builder, class, s string) {
	if s == "" {
		return
	}
	b.WriteString(`<span class="` + class + `">`)
	esc(b, s)
	b.WriteString(`</span>`)
}

// logView gives a sample as it is shown.
func logView(text string) template.HTML {
	var b strings.Builder
	if fields, ok := jsonFields(text); ok {
		writeFields(&b, fields, "", 0)
	} else {
		writeLines(&b, realBreaks(text), "")
	}
	return template.HTML(strings.TrimRight(b.String(), "\n"))
}

// reshaped says whether logView shows more than the colours of text: the
// line as it was logged is then to be had as well.
func reshaped(text string) bool {
	_, ok := jsonFields(text)
	return ok || realBreaks(text) != text
}

type field struct {
	name  string
	value json.RawMessage
}

// jsonFields reads text as one JSON object, its fields in their order.
func jsonFields(text string) ([]field, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "{") || !json.Valid([]byte(text)) {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.Token()
	var out []field
	for dec.More() {
		t, err := dec.Token()
		name, ok := t.(string)
		var v json.RawMessage
		if err != nil || !ok || dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, field{name, v})
	}
	return out, len(out) > 0
}

const maxNested = 5

func writeFields(b *strings.Builder, fields []field, indent string, depth int) {
	for _, f := range fields {
		b.WriteString(indent)
		paint(b, "l-key", strings.Join(strings.Fields(f.name), " ")+":")
		var s string
		if json.Unmarshal(f.value, &s) == nil && string(f.value) != "null" {
			s = realBreaks(strings.TrimRight(s, "\r\n"))
			switch {
			case strings.Contains(s, "\n"):
				b.WriteString("\n")
				writeLines(b, s, indent+"  ")
			default:
				b.WriteString(" ")
				writeLine(b, s)
				b.WriteString("\n")
			}
			continue
		}
		if inner, ok := jsonFields(string(f.value)); ok && depth < maxNested {
			b.WriteString("\n")
			writeFields(b, inner, indent+"  ", depth+1)
			continue
		}
		var flat bytes.Buffer
		json.Compact(&flat, f.value)
		b.WriteString(" ")
		paint(b, "l-num", flat.String())
		b.WriteString("\n")
	}
}

var (
	// A stack trace with its line breaks written as \n: in a field of a
	// line that is not JSON, or is JSON cut short.
	reFlatStack = regexp.MustCompile(`\\n(?:\\t|\s)*(?:at |File \\?"|Caused by: |goroutine \d)`)
	breaks      = strings.NewReplacer(`\r\n`, "\n", `\n`, "\n", `\t`, "\t", `\"`, `"`)
)

func realBreaks(text string) string {
	if !reFlatStack.MatchString(text) {
		return text
	}
	return breaks.Replace(text)
}

func writeLines(b *strings.Builder, text, indent string) {
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		b.WriteString(indent)
		writeLine(b, line)
		b.WriteString("\n")
	}
}

var (
	reShownTime  = regexp.MustCompile(`^\[?\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}[.,\d]*(?:Z|[+-]\d{2}:?\d{2})?\]?\s*`)
	reShownLevel = regexp.MustCompile(`(?i)^[\[(]?(fatal|panic|critical|error|severe|warning|warn|info|debug|trace)[\])]?(?:\s+|:\s|$)`)
	reThrown     = regexp.MustCompile(`^(\s*)((?:Caused by: |Suppressed: )?)((?:[\w$]+[./])*[\w$]*(?:Exception|Error|Throwable)|panic|fatal error)(:.*)?$`)
	reStackLine  = regexp.MustCompile(`^\s*(?:at |File "|\S+\.go:\d+)`)
	rePlace      = regexp.MustCompile(`File "[^"]+", line \d+|[^\s()"]+\.[A-Za-z]+:\d+(?::\d+)?`)
	reLeftOut    = regexp.MustCompile(`^\s*(?:\.\.\. \d+ (?:more|common frames omitted)|… \(cut\))\s*$`)
	// Frames of a library, a framework or the language itself.
	reLibrary = regexp.MustCompile(`node_modules/|\(?node:|(?:site|dist)-packages/|/usr/(?:local/)?lib/|/usr/local/go/|/go/pkg/mod/|java\.base/|` +
		`^\s*at (?:java|javax|jakarta|jdk|sun|com\.sun|kotlin|scala|reactor|io\.netty|org\.(?:springframework|apache|hibernate|eclipse|junit)|System|Microsoft)\.`)
)

func writeLine(b *strings.Builder, line string) {
	switch {
	case reLeftOut.MatchString(line):
		paint(b, "l-lib", line)
		return
	case reStackLine.MatchString(line):
		at := rePlace.FindStringIndex(line)
		if at == nil || reLibrary.MatchString(line) {
			paint(b, "l-lib", line)
			return
		}
		esc(b, line[:at[0]])
		paint(b, "l-place", line[at[0]:at[1]])
		esc(b, line[at[1]:])
		return
	}
	if t := reShownTime.FindString(line); t != "" {
		paint(b, "l-lib", t)
		line = line[len(t):]
	}
	// A word that says how bad it is, not the first of a sentence of it.
	if m := reShownLevel.FindStringSubmatch(line); m != nil && !strings.HasPrefix(strings.ToLower(line), "panic:") {
		class := "l-key"
		switch strings.ToLower(m[1]) {
		case "fatal", "panic", "critical", "error", "severe":
			class = "l-bad"
		case "warning", "warn":
			class = "l-warn"
		}
		paint(b, class, m[0])
		line = line[len(m[0]):]
	}
	if m := reThrown.FindStringSubmatch(line); m != nil {
		b.WriteString(m[1])
		paint(b, "l-warn", m[2])
		paint(b, "l-bad", m[3])
		esc(b, m[4])
		return
	}
	esc(b, line)
}
