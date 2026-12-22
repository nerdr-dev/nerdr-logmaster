package web

import (
	"html"
	"regexp"
	"strings"
	"testing"
)

var reTag = regexp.MustCompile(`</?span[^>]*>`)

// shown is what a reader sees of a sample, the colours aside.
func shown(text string) string {
	return html.UnescapeString(reTag.ReplaceAllString(string(logView(text)), ""))
}

func TestLogView(t *testing.T) {
	java := "2026-01-02 10:00:00 ERROR Request failed\n\tat org.springframework.web.Servlet.run(Servlet.java:9)\nCaused by: java.lang.NullPointerException: address is null\n\tat com.acme.Zone.of(Zone.java:52)\n\t... 41 more"
	if got := shown(java); got != java || reshaped(java) {
		t.Errorf("a plain trace is shown as\n%s", got)
	}
	view := string(logView(java))
	for _, want := range []string{
		`<span class="l-bad">ERROR </span>Request failed`,
		`<span class="l-lib">	at org.springframework.web.Servlet.run(Servlet.java:9)</span>`,
		`<span class="l-warn">Caused by: </span><span class="l-bad">java.lang.NullPointerException</span>: address is null`,
		`com.acme.Zone.of(<span class="l-place">Zone.java:52</span>)`,
	} {
		if !strings.Contains(view, want) {
			t.Errorf("without %s:\n%s", want, view)
		}
	}
	for text, want := range map[string]string{
		// A field a line, in their order, the breaks in a string made real.
		`{"level":"error","n":3,"stack":"TypeError: x\n    at f (/app/a.ts:3:7)\n","err":{"code":null,"at":[1, 2]}}`: "level: error\nn: 3\nstack:\n  TypeError: x\n      at f (/app/a.ts:3:7)\nerr:\n  code: null\n  at: [1,2]",
		// Cut short it is no JSON, and one of logfmt never was.
		`{"stack":"TypeError: x\n    at f (/app/a.ts:3:7)\n    at g`:                             "{\"stack\":\"TypeError: x\n    at f (/app/a.ts:3:7)\n    at g",
		`level=error stack="Boom\n\tat a.B.c(B.java:1)"`:                                         "level=error stack=\"Boom\n\tat a.B.c(B.java:1)\"",
		`{"exc":"Traceback (most recent call last):\n  File \"app.py\", line 7, in run\n    go(`: "{\"exc\":\"Traceback (most recent call last):\n  File \"app.py\", line 7, in run\n    go(",
		// A backslash that is no line break stays.
		`cannot open C:\new\table`: `cannot open C:\new\table`,
		`{}`:                       `{}`,
		"":                         "",
	} {
		if got := shown(text); got != want {
			t.Errorf("%s is shown as\n%q, want\n%q", text, got, want)
		}
		if reshaped(text) != (want != text) {
			t.Errorf("%s: reshaped %v", text, reshaped(text))
		}
	}
}

// Nothing of a log is markup in the page, wherever in a sample it stands.
func TestLogViewEscapes(t *testing.T) {
	const x = `<script>alert("1")</script>`
	for _, text := range []string{
		x, "ERROR " + x, "panic: " + x, "\tat " + x + "(A.java:1)", "\tat a(" + x + ".java:1)", `  File "` + x + `", line 3, in ` + x,
		"Caused by: FooError: " + x, "2026-01-02 10:00:00 " + x,
		`{"<script>":"<script>","a":{"<script>":["<script>"]},"s":"x\n    at <script> (/a.ts:1:1)"}`,
		`s="x\n\tat <script>(A.java:1)`,
	} {
		if left := reTag.ReplaceAllString(string(logView(text)), ""); strings.ContainsAny(left, "<>") {
			t.Errorf("%s gives %s", text, left)
		}
	}
}
