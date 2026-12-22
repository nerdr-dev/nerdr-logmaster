// Package logs turns raw log lines into entries that can be grouped: it
// folds multi-line stack traces, finds the level, removes secrets and
// computes a fingerprint that stays the same when only IDs, numbers and
// other variable parts of a message differ.
package logs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Entry is one log event. Line is the raw text as the source gave it;
// the other fields are filled in by Parse.
type Entry struct {
	Time    time.Time
	Line    string
	Stream  string // identifies the stream the line came from, for folding
	Service string
	Repo    string // the repository the stream's labels name, when the source has a label for it
	Level   string // "", debug, info, warn, error, fatal

	Message string // first line, or the message field of a JSON line
	Cause   string // what a JSON line's error field says, when its message is another text
	Stack   string // the rest: stack trace or continuation lines
}

var levelRank = map[string]int{"debug": 1, "info": 2, "warn": 3, "error": 4, "fatal": 5}

// Worse says whether level a is worse than b; an unknown level is worse
// than none.
func Worse(a, b string) bool { return levelRank[a] > levelRank[b] }

// AtLeast says whether level is min or worse. An unknown level never is.
func AtLeast(level, min string) bool {
	l, ok := levelRank[level]
	return ok && l >= levelRank[min]
}

// CanonLevel maps the many spellings of a level to one of ours, or "".
func CanonLevel(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "trace", "debug", "dbg":
		return "debug"
	case "info", "information", "notice":
		return "info"
	case "warn", "warning":
		return "warn"
	case "error", "err", "severe":
		return "error"
	case "fatal", "panic", "critical", "crit", "emerg", "alert":
		return "fatal"
	}
	return ""
}

var (
	reLevelKV     = regexp.MustCompile(`(?i)\blevel["']?\s*[=:]\s*["']?([a-z]+)`)
	reLevelWord   = regexp.MustCompile(`\b(FATAL|PANIC|CRITICAL|ERROR|SEVERE|WARNING|WARN|INFO|DEBUG|TRACE)\b`)
	reLevelPrefix = regexp.MustCompile(`^\[?(FATAL|PANIC|CRITICAL|ERROR|SEVERE|WARNING|WARN|INFO|DEBUG|TRACE)\]?:?\s+`)
	reErrorMark   = regexp.MustCompile(`Traceback \(most recent call last\)|^panic:|^fatal error:|\b[A-Za-z_.]*(Exception|Error):`)
)

func textLevel(line string) string {
	head := line
	if len(head) > 160 {
		head = head[:160]
	}
	if m := reLevelKV.FindStringSubmatch(head); m != nil {
		if l := CanonLevel(m[1]); l != "" {
			return l
		}
	}
	if m := reLevelWord.FindString(head); m != "" {
		return CanonLevel(m)
	}
	if strings.HasPrefix(line, "panic:") || strings.HasPrefix(line, "fatal error:") {
		return "fatal"
	}
	if reErrorMark.MatchString(line) {
		return "error"
	}
	return ""
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if v != "" {
				return v
			}
		case map[string]any:
			if s := firstString(v, "message", "msg", "stack", "type"); s != "" {
				return s
			}
		}
	}
	return ""
}

// Parse fills in Level, Message and Stack from Line. A level the source
// already gave is kept.
func Parse(e *Entry) {
	line := strings.TrimRight(e.Line, "\r\n")
	if strings.HasPrefix(strings.TrimSpace(line), "{") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			if e.Level == "" {
				e.Level = CanonLevel(firstString(m, "level", "severity", "lvl", "levelname", "log.level"))
			}
			// A structured logger's message is often the same for every
			// error ("request failed"), with what went wrong in a field of
			// its own: both are what the error is.
			e.Message = firstString(m, "msg", "message")
			if what := firstString(m, "error", "err"); what != "" {
				if e.Message != "" {
					e.Cause, _, _ = strings.Cut(what, "\n")
				}
				// A message that says the error already is not made to say it twice.
				if !strings.Contains(e.Message, what) {
					if e.Message != "" {
						e.Message += ": "
					}
					e.Message += what
				}
			}
			if e.Message == "" {
				e.Message = firstString(m, "log", "event")
			}
			e.Stack = firstString(m, "stack", "stacktrace", "stack_trace", "exception", "exc_info", "traceback")
			if e.Message == "" {
				e.Message = line
			}
			if i := strings.IndexByte(e.Message, '\n'); i >= 0 && e.Stack == "" {
				e.Message, e.Stack = e.Message[:i], e.Message[i+1:]
			}
			if e.Level == "" {
				e.Level = textLevel(e.Message + "\n" + e.Stack)
			}
			return
		}
	}
	e.Message, e.Stack, _ = strings.Cut(line, "\n")
	if e.Level == "" {
		e.Level = textLevel(line)
	}
	// The time and the level are not part of what went wrong.
	e.Message = reLevelPrefix.ReplaceAllString(reTSPrefix.ReplaceAllString(e.Message, ""), "")
	// A Python traceback has its message last, not first.
	if strings.HasPrefix(e.Message, "Traceback (most recent call last)") && e.Stack != "" {
		lines := strings.Split(strings.TrimRight(e.Stack, "\n"), "\n")
		e.Message = lines[len(lines)-1]
		e.Stack = strings.Join(lines[:len(lines)-1], "\n")
	}
}

var (
	reTSPrefix = regexp.MustCompile(`^\[?\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}[.,\d]*(Z|[+-]\d{2}:?\d{2})?\]?\s*`)
	reUUID     = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reEmail    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	reTS       = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}[.,\d]*(Z|[+-]\d{2}:?\d{2})?`)
	reIP       = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b`)
	reHex      = regexp.MustCompile(`\b(0x[0-9a-fA-F]+|[0-9a-fA-F]{12,})\b`)
	reQuoted   = regexp.MustCompile(`"[^"\n]{0,200}"|'[^'\n]{0,200}'`)
	reToken    = regexp.MustCompile(`[A-Za-z0-9_]*\d[A-Za-z0-9_]*`)
	reUnit     = regexp.MustCompile(`^\d+[A-Za-z]{1,3}$`)
	reSpace    = regexp.MustCompile(`\s+`)
)

func digits(s string) (n int, only bool) {
	only = true
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		} else {
			only = false
		}
	}
	return
}

// Normalize replaces the parts of a message that vary between occurrences
// of the same error with placeholders: IDs, numbers, timestamps, addresses
// and quoted values.
func Normalize(s string) string {
	s = reTSPrefix.ReplaceAllString(s, "")
	s = reUUID.ReplaceAllString(s, "<uuid>")
	s = reEmail.ReplaceAllString(s, "<email>")
	s = reTS.ReplaceAllString(s, "<ts>")
	s = reIP.ReplaceAllString(s, "<ip>")
	s = reHex.ReplaceAllString(s, "<hex>")
	s = reQuoted.ReplaceAllString(s, "<str>")
	s = reToken.ReplaceAllStringFunc(s, func(t string) string {
		n, only := digits(t)
		switch {
		case only:
			return "<n>"
		case reUnit.MatchString(t): // 3000ms, 12s, 4kb
			return "<n>" + strings.TrimLeft(t, "0123456789")
		case n >= 3: // user_48121, req7f3a91: an ID; utf8, http2, sha256 are kept
			return "<id>"
		}
		return t
	})
	s = strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// rePyFrame is a frame of a Python traceback: File "path", line N, in name.
var rePyFrame = regexp.MustCompile(`^\s*File "([^"]*)", line \d+(?:, in (.*))?`)

var reFrame = regexp.MustCompile(`^\s+at |^\s*File ".*", line|\.go:\d+|^\s+\S+\.\S+\(|^\s+in `)

// frames gives the first max stack lines that look like frames, normalized
// so that line numbers and addresses do not matter.
func frames(stack string, max int) []string {
	var out []string
	for _, l := range strings.Split(stack, "\n") {
		if strings.TrimSpace(l) == "" || !reFrame.MatchString(l) {
			continue
		}
		if m := rePyFrame.FindStringSubmatch(l); m != nil {
			// The file is what tells one frame from another: Normalize
			// would make every quoted path the same. Only the line goes.
			out = append(out, "File "+m[1]+" in "+strings.TrimSpace(m[2]))
		} else {
			out = append(out, Normalize(l))
		}
		if len(out) == max {
			break
		}
	}
	return out
}

// Fingerprint groups occurrences of the same error. With a stack trace it
// is the kind of error and the top frames, so the message text hardly
// counts; without one it is the normalized message. template is what a
// person is shown for the group.
func Fingerprint(e *Entry) (fp, template string) {
	template = Normalize(e.Message)
	key := template
	if fr := frames(e.Stack, 5); len(fr) >= 2 {
		kind, _, _ := strings.Cut(template, ":")
		key = kind + "\x00" + strings.Join(fr, "\x00")
	}
	// What a structured line's error field says counts by itself, stack
	// or none: its message is often the same for every error logged from
	// one place, and a long one is cut before it comes to the cause.
	if e.Cause != "" {
		key += "\x00cause\x00" + Normalize(e.Cause)
	}
	sum := sha256.Sum256([]byte(e.Service + "\x00" + key))
	return hex.EncodeToString(sum[:8]), template
}

// secretName is a name whose value is a secret.
const secretName = `(?:[a-z0-9]+[_-])*(?:pass(?:word|wd)?|pwd|secret|token|api[_-]?key|access[_-]?key|client[_-]?secret|private[_-]?key|session[_-]?id|cookie)`

// reEscapedSecret is a secret's name and the opening of its value when
// the value's quote is escaped, as it is inside a quoted field: \"...\".
var reEscapedSecret = regexp.MustCompile(`(?i)\b` + secretName + `(?:\\*["'])?` + escapedSpace + `[:=]` + escapedSpace + `(\\+)(["'])`)

// escapedSpace is the space around the sign between name and value in a
// quoted field, where a line break or a tab is written out: \n, \t.
const escapedSpace = `(?:\s|\\+[ntrfv])*`

// redactEscaped redacts the secrets whose value opens with an escaped
// quote. With depth backslashes before that quote, each backslash the
// value itself has before a quote stands as depth+1 here: the value ends
// at the same quote behind depth backslashes and an even number of the
// value's own, which is a value that ends in backslashes, where an odd
// number is a quote inside it. With no such end on the line (a line cut
// short), or with a quote of either kind behind fewer backslashes first
// (the field around the value, whichever quote it has, ended before the
// value did; or the value has an apostrophe, which is not told from
// that), it goes to the end of the line.
func redactEscaped(s string) string {
	var b strings.Builder
	for {
		m := reEscapedSecret.FindStringSubmatchIndex(s)
		if m == nil {
			b.WriteString(s)
			return b.String()
		}
		depth, quote := m[3]-m[2], s[m[4]]
		b.WriteString(s[:m[2]])
		b.WriteString("<redacted>")
		end, run := -1, 0
	scan:
		for i := m[1]; i < len(s) && s[i] != '\n'; i++ {
			switch {
			case s[i] == '\\':
				run++
				continue
			case (s[i] == '"' || s[i] == '\'') && run < depth:
				break scan
			case s[i] == quote && (run-depth)%(2*(depth+1)) == 0:
				end = i + 1
				break scan
			}
			run = 0
		}
		if end < 0 {
			if end = strings.IndexByte(s[m[1]:], '\n'); end < 0 {
				return b.String()
			}
			end += m[1]
		}
		s = s[end:]
	}
}

var redactions = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`), "<redacted-key>"},
	{regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?)(bearer|basic)\s+[^\s"',]+`), "${1}${2} <redacted>"},
	{regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/=-]{16,}`), "${1} <redacted>"},
	// A quoted value goes whole, spaces and all, and one whose quote
	// never ends (a line cut short) to the end of the line. A value whose
	// quote is escaped has gone in redactEscaped. The name may have words
	// before it: access_token, refresh_token, db-password.
	{regexp.MustCompile(`(?i)\b(` + secretName + `)((?:\\*["'])?\s*[:=]\s*)("(?:[^"\\\n]|\\.)*"|'(?:[^'\\\n]|\\.)*'|"[^\n]*|'[^\n]*|[^\s"',;&]+)`), "${1}${2}<redacted>"},
	{regexp.MustCompile(`\beyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{4,}`), "<redacted-jwt>"},
	{regexp.MustCompile(`\b(AKIA|ASIA)[0-9A-Z]{16}\b`), "<redacted-key>"},
	{regexp.MustCompile(`\b(sk|pk|rk)[-_][A-Za-z0-9_-]{20,}`), "<redacted-key>"},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}`), "<redacted-key>"},
	{regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`), "://<redacted>@"},
	{reEmail, "<email>"},
}

// reSecretKey is a JSON key whose value is a secret whatever it looks like.
var reSecretKey = regexp.MustCompile(`(?i)pass(word|wd)?|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|session[_-]?id|cookie|authorization|credential`)

// redactJSON removes secrets from a decoded JSON value: the whole value
// of a key that names a secret, and what looks like one in any string.
func redactJSON(v any) any {
	switch v := v.(type) {
	case map[string]any:
		// A field's name can be an address or a token as well as its
		// value can: the name as it was decides whether the value goes,
		// and is then cleaned itself.
		out := make(map[string]any, len(v))
		// Names made the same are numbered on from the last number given,
		// not from the start for each: a line of thousands of addresses
		// as names would else take minutes, with all sources waiting.
		last := map[string]int{}
		for k, x := range v {
			if reSecretKey.MatchString(k) {
				x = "<redacted>"
			} else {
				x = redactJSON(x)
			}
			base := redactText(k)
			name := base
			for { // two names made the same
				if _, taken := out[name]; !taken {
					break
				}
				last[base] = max(last[base], 1) + 1
				name = base + "#" + strconv.Itoa(last[base])
			}
			out[name] = x
		}
		return out
	case []any:
		for i, x := range v {
			v[i] = redactJSON(x)
		}
	case string:
		return redactText(v)
	}
	return v
}

// Redact removes what looks like secrets and e-mail addresses. It runs
// before anything is stored or sent to a model. A line that is a JSON
// object is taken as one, and is JSON after: a secret there can hold
// spaces and commas, and be a number.
func Redact(s string) string {
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") {
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		var m map[string]any
		if dec.Decode(&m) == nil && !dec.More() {
			var b strings.Builder
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			if enc.Encode(redactJSON(m)) == nil {
				return strings.TrimSpace(b.String())
			}
		}
	}
	return redactText(s)
}

func redactText(s string) string {
	s = redactEscaped(s)
	for _, r := range redactions {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	return s
}

var reContinuation = regexp.MustCompile(`^(\s|Caused by:|\.\.\. \d+ more|goroutine \d+|created by |During handling of|The above exception)`)

const (
	foldGap      = 2 * time.Second
	foldMaxLines = 200
)

// structured says whether line is a log event of its own in JSON or
// logfmt, which no line of a Go stack trace is.
func structured(line string) bool {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "{") && json.Valid([]byte(line)) {
		return true
	}
	return reLevelKV.MatchString(line[:min(len(line), 160)])
}

// Fold joins the lines of a stack trace that a source delivered as
// separate entries. entries must be in time order per stream.
func Fold(entries []Entry) []Entry {
	var out []Entry
	last := map[string]int{}    // stream → index in out of its open entry
	mode := map[string]string{} // stream → "py" or "go" while such a trace is open
	lines := map[string]int{}
	whole := map[string]bool{} // stream → its open entry is a JSON event
	for _, e := range entries {
		i, open := last[e.Stream]
		if open && e.Time.Sub(out[i].Time) <= foldGap && lines[e.Stream] < foldMaxLines {
			m := mode[e.Stream]
			// An event in JSON or logfmt is whole in its one line: nothing
			// continues a JSON event, and such a line continues nothing,
			// indented or not.
			cont := (reContinuation.MatchString(e.Line) || e.Line == "") && !structured(e.Line) && !whole[e.Stream]
			switch {
			case whole[e.Stream] || structured(e.Line):
			case cont:
			case m == "py": // the line after the indented frames is the error itself
				cont, mode[e.Stream] = true, ""
			case m == "go" && !reTSPrefix.MatchString(e.Line) && reLevelWord.FindString(e.Line) == "" && !structured(e.Line):
				cont = true
			}
			if cont {
				out[i].Line += "\n" + e.Line
				lines[e.Stream]++
				continue
			}
		}
		body := reTSPrefix.ReplaceAllString(e.Line, "")
		switch {
		case strings.Contains(body, "Traceback (most recent call last)"):
			mode[e.Stream] = "py"
		case strings.HasPrefix(body, "panic:") || strings.HasPrefix(body, "fatal error:"):
			mode[e.Stream] = "go"
		default:
			mode[e.Stream] = ""
		}
		t := strings.TrimSpace(e.Line)
		whole[e.Stream] = strings.HasPrefix(t, "{") && json.Valid([]byte(t))
		out = append(out, e)
		last[e.Stream] = len(out) - 1
		lines[e.Stream] = 1
	}
	return out
}
