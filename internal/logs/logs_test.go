package logs

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fp(service, line string) string {
	e := Entry{Service: service, Line: line}
	Parse(&e)
	f, _ := Fingerprint(&e)
	return f
}

func TestFingerprintIgnoresVariableParts(t *testing.T) {
	same := [][2]string{
		{"ERROR User 4812 not found in org 7f3a9c1e-1111-2222-3333-444455556666", "ERROR User 9033 not found in org 0a0b0c0d-9999-8888-7777-666655554444"},
		{"2026-12-19T10:00:01Z ERROR timeout calling 10.0.0.5:8080 after 3000ms", "2026-12-19T11:30:44Z ERROR timeout calling 10.2.3.4:9090 after 12ms"},
		{`ERROR order ord_88213 failed for "alice"`, `ERROR order ord_10007 failed for "bob"`},
		{`{"level":"error","msg":"job 12 crashed","ts":"2026-01-01T00:00:00Z"}`, `{"level":"error","msg":"job 977 crashed","ts":"2026-02-02T00:00:00Z"}`},
	}
	for _, p := range same {
		if fp("api", p[0]) != fp("api", p[1]) {
			t.Errorf("different fingerprints:\n %s\n %s", p[0], p[1])
		}
	}
	if fp("api", "ERROR user not found") == fp("api", "ERROR order not found") {
		t.Error("different errors share a fingerprint")
	}
	if fp("api", "ERROR user not found") == fp("web", "ERROR user not found") {
		t.Error("services share a fingerprint")
	}
	if fp("api", "ERROR decode utf8 failed") == fp("api", "ERROR decode utf16 failed") {
		t.Error("utf8 and utf16 share a fingerprint")
	}
}

func TestFingerprintStackBeatsMessage(t *testing.T) {
	stack := "\n\tat com.acme.Repo.find(Repo.java:%s)\n\tat com.acme.Svc.get(Svc.java:88)\n\tat com.acme.Api.handle(Api.java:12)"
	a := "ERROR java.lang.IllegalStateException: no row for customer Kari Nordmann" + strings.ReplaceAll(stack, "%s", "41")
	b := "ERROR java.lang.IllegalStateException: no row for customer Ola Hansen" + strings.ReplaceAll(stack, "%s", "45")
	if fp("api", a) != fp("api", b) {
		t.Error("same stack, different free text: fingerprints differ")
	}
	c := strings.Replace(a, "Repo.find", "Cache.find", 1)
	if fp("api", a) == fp("api", c) {
		t.Error("different stacks share a fingerprint")
	}
}

func TestParseLevel(t *testing.T) {
	cases := map[string]string{
		"2026-12-19 10:00:00 ERROR boom":           "error",
		"level=warn msg=slow":                      "warn",
		`{"severity":"CRITICAL","message":"x"}`:    "fatal",
		"there was no error here":                  "",
		"panic: runtime error: index out of range": "fatal",
		"ValueError: bad input":                    "error",
		"INFO request ok":                          "info",
		"Traceback (most recent call last):\n  File \"a.py\", line 1, in f\nKeyError: 'x'": "error",
	}
	for line, want := range cases {
		e := Entry{Line: line}
		Parse(&e)
		if e.Level != want {
			t.Errorf("%q: level %q, want %q", line, e.Level, want)
		}
	}
	e := Entry{Line: "Traceback (most recent call last):\n  File \"a.py\", line 1, in f\nKeyError: 'x'"}
	Parse(&e)
	if e.Message != "KeyError: 'x'" {
		t.Errorf("python message: %q", e.Message)
	}
}

func TestRedact(t *testing.T) {
	in := `login failed password=hunter2 Authorization: Bearer abc.def.ghi-123456789012 url=postgres://app:s3cret@db/x user kari@example.com key AKIAABCDEFGHIJKLMNOP`
	out := Redact(in)
	for _, secret := range []string{"hunter2", "abc.def.ghi", "s3cret", "kari@example.com", "AKIAABCDEFGHIJKLMNOP"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q left in %q", secret, out)
		}
	}
	if !strings.Contains(out, "login failed") {
		t.Errorf("too much removed: %q", out)
	}
}

func TestFold(t *testing.T) {
	t0 := time.Unix(1000, 0)
	mk := func(stream string, lines ...string) []Entry {
		var es []Entry
		for i, l := range lines {
			es = append(es, Entry{Time: t0.Add(time.Duration(i) * time.Millisecond), Line: l, Stream: stream})
		}
		return es
	}
	got := Fold(mk("a",
		"ERROR java.lang.RuntimeException: boom",
		"\tat a.B.c(B.java:1)",
		"Caused by: java.io.IOException: disk",
		"\tat a.D.e(D.java:2)",
		"INFO next request",
		"Traceback (most recent call last):",
		`  File "a.py", line 1, in f`,
		"KeyError: 'x'",
		"INFO after",
	))
	if len(got) != 4 {
		t.Fatalf("got %d entries, want 4: %#v", len(got), got)
	}
	if strings.Count(got[0].Line, "\n") != 3 || !strings.HasSuffix(got[2].Line, "KeyError: 'x'") {
		t.Errorf("wrong folding: %q / %q", got[0].Line, got[2].Line)
	}
}

func TestPythonFramesKeepTheirFile(t *testing.T) {
	tb := func(file string, line int) string {
		return "Traceback (most recent call last):\n  File \"" + file + "\", line " + strings.Repeat("1", line) + ", in <module>\n    run()\n  File \"" + file + "\", line 7, in run\n    go()\nValueError: bad value 42"
	}
	if fp("job", tb("/app/billing.py", 1)) != fp("job", tb("/app/billing.py", 2)) {
		t.Error("a changed line number changed the fingerprint")
	}
	if fp("job", tb("/app/billing.py", 1)) == fp("job", tb("/app/mailer.py", 1)) {
		t.Error("tracebacks in different files share a fingerprint")
	}
}

func TestFoldEndsGoTraceAtStructuredLine(t *testing.T) {
	now := time.Now()
	var in []Entry
	for _, l := range []string{
		"panic: runtime error: index out of range",
		"",
		"goroutine 1 [running]:",
		"main.run(...)",
		"\t/app/main.go:12 +0x1d",
		`{"level":"error","msg":"next"}`,
		`level=error msg="and another"`,
	} {
		in = append(in, Entry{Time: now, Line: l, Stream: "s"})
	}
	out := Fold(in)
	if len(out) != 3 || !strings.Contains(out[0].Line, "main.go:12") || out[1].Line != in[5].Line || out[2].Line != in[6].Line {
		t.Fatalf("folded to %d entries: %q", len(out), out)
	}
}

func TestFoldKeepsJSONEventsApart(t *testing.T) {
	now := time.Now()
	var in []Entry
	for _, l := range []string{
		`{"level":"info","msg":"fine"}`,
		"",
		`  {"level":"error","msg":"indented, and its own event"}`,
		"INFO plain line",
		`  {"level":"error","msg":"after a plain one"}`,
		"  at com.acme.Api.handle(Api.java:12)",
	} {
		in = append(in, Entry{Time: now, Line: l, Stream: "s"})
	}
	out := Fold(in)
	var errs int
	for _, e := range out {
		Parse(&e)
		if e.Level == "error" {
			errs++
		}
		if strings.Count(e.Line, `"msg"`) > 1 || (strings.Contains(e.Line, "plain line") && strings.Contains(e.Line, "msg")) {
			t.Errorf("two events folded into one: %q", e.Line)
		}
	}
	if errs != 2 {
		t.Fatalf("%d errors found, want 2: %q", errs, out)
	}
}

// A secret's name with words before it is a secret's name still.
func TestRedactNamesWithWordsBefore(t *testing.T) {
	for _, in := range []string{
		`ERROR request /callback?access_token=opaqueValue1&refresh_token=opaqueValue2&id_token=opaqueValue3`,
		`{"level":"error","msg":"failed: access_token=opaqueValue1 refresh_token=\"opaqueValue2 x\" db-password=opaqueValue3"}`,
	} {
		out := Redact(in)
		if strings.Contains(out, "opaqueValue") || !strings.Contains(out, "refresh_token") {
			t.Errorf("not redacted: %s", out)
		}
	}
}

// A quoted secret with an escaped quote in it goes whole.
func TestRedactQuotedWithEscapes(t *testing.T) {
	out := Redact(`level=error db_password="abc\"sensitive-tail" user=kim`)
	if strings.Contains(out, "sensitive") || strings.Contains(out, "abc") || !strings.Contains(out, "user=kim") {
		t.Errorf("got %s", out)
	}
}

// A quoted secret whose quote never ends, in a line cut short, goes to
// the end of the line.
func TestRedactUnendedQuote(t *testing.T) {
	for _, in := range []string{
		`level=error password="sensitive tail`,
		`level=error password='sensitive tail`,
		`level=error password="sensitive tail\`,
		`level=error password='sensitive \' tail\`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || !strings.Contains(out, "level=error") {
			t.Errorf("%s gave %s", in, out)
		}
	}
}

// A quoted secret inside a quoted field has its quotes escaped.
func TestRedactQuotedInsideQuoted(t *testing.T) {
	for _, in := range []string{
		`level=error msg="login failed password=\"sensitive tail\"" user=kim`,
		`level=error msg="login failed password=\"sensitive tail`,
		`level=error msg="login failed password=\'sensitive tail\' again"`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || !strings.Contains(out, "login failed") {
			t.Errorf("%s gave %s", in, out)
		}
	}
	if out := Redact(`level=error msg="login failed password=\"sensitive tail\"" user=kim`); !strings.Contains(out, "user=kim") {
		t.Errorf("the next field went too: %s", out)
	}
}

// JSON inside a quoted field, and a quote escaped twice inside a value.
func TestRedactEscapedTwice(t *testing.T) {
	for _, in := range []string{
		`level=error msg="{\"password\":\"sensitive tail\"}"`,
		`level=error msg="password=\"abc\\\"sensitive-tail\""`,
		`level=error msg="{\"password\":\"sensitive tail`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || !strings.Contains(out, "level=error") {
			t.Errorf("%s gave %s", in, out)
		}
	}
}

// A line cut short inside a later field leaves no quote to trust as the
// end of an escaped secret: nothing of either value is left.
func TestRedactEscapedOnCutLine(t *testing.T) {
	for _, in := range []string{
		`level=error msg="password=\"abc\"" token="sensitive tail`,
		`level=error msg="password=\"abc\\\"sensitive tail`,
		`level=error msg="{\"password\":\"abc\\\"sensitive tail\\\" more`,
		`level=error msg="password=\"abc\"" note="x" token="sensitive tail`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || strings.Contains(out, "abc") || !strings.Contains(out, "level=error") {
			t.Errorf("%s gave %s", in, out)
		}
	}
	// The line after a cut one is its own.
	if out := Redact("msg=\"password=\\\"abc\nuser=kim"); strings.Contains(out, "abc") || !strings.Contains(out, "user=kim") {
		t.Errorf("gave %s", out)
	}
}

// A value that ends in a backslash ends all the same, and the secret
// after it on the line goes too.
func TestRedactEscapedEndsInBackslash(t *testing.T) {
	for _, in := range []string{
		`level=error msg="password=\"abc\\\\\" token=\"sensitive tail\""`,
		`level=error msg="password=\"abc\\\\\" note=\"x\" token=\"sensitive tail\""`,
		`level=error msg="password=\"abc\\\"def\\\\\" token=\"sensitive tail\""`,
		`level=error msg="password=\"abc" token="sensitive tail"`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || strings.Contains(out, "abc") || strings.Contains(out, "def") || !strings.Contains(out, "level=error") {
			t.Errorf("%s gave %s", in, out)
		}
	}
	if out := Redact(`msg="password=\"abc\\\\\" user=kim"`); strings.Contains(out, "abc") || !strings.Contains(out, "user=kim") {
		t.Errorf("the next field went too: %s", out)
	}
}

// The field around a cut value may have the other kind of quote.
func TestRedactEscapedOtherQuoteAround(t *testing.T) {
	for _, in := range []string{
		`level=error msg="password=\'abc" note="token=\'sensitive tail\'"`,
		`level=error msg='password=\"abc' note='token=\"sensitive tail\"'`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || strings.Contains(out, "abc") || !strings.Contains(out, "level=error") {
			t.Errorf("%s gave %s", in, out)
		}
	}
}

// In a quoted field the space before the value may be written out.
func TestRedactEscapedSpaceBeforeValue(t *testing.T) {
	for _, in := range []string{
		`level=error msg="{\"password\":\n  \"sensitive tail\"}"`,
		`level=error msg="{\"password\":\t\"sensitive tail\"}"`,
		`level=error msg="{\"password\"\n:\r\n\t \"sensitive tail\"}"`,
		`level=error msg="{\\\"password\\\":\\n\\\"sensitive tail\\\"}"`,
	} {
		if out := Redact(in); strings.Contains(out, "sensitive") || strings.Contains(out, "tail") || !strings.Contains(out, "level=error") {
			t.Errorf("%s gave %s", in, out)
		}
	}
}

// A structured logger's message says little; what went wrong is in the
// error field, and is part of what the error is.
func TestJSONErrorFieldTellsErrorsApart(t *testing.T) {
	a := fp("api", `{"level":"error","msg":"request failed","err":"user 4812 not found"}`)
	b := fp("api", `{"level":"error","msg":"request failed","err":"user 9033 not found"}`)
	c := fp("api", `{"level":"error","msg":"request failed","error":{"message":"connection refused"}}`)
	if a != b {
		t.Fatal("the same error with another ID is another error")
	}
	if a == c {
		t.Fatal("two errors under one message are one error")
	}
	// So it is too when the lines carry the stack of where they were logged from.
	stack := `,"stack":"goroutine 1 [running]:\nmain.handle(...)\n\t/app/handler.go:42 +0x1d\nmain.serve(...)\n\t/app/server.go:17 +0x2a"}`
	d := fp("api", `{"level":"error","msg":"request failed","err":"disk full"`+stack)
	f := fp("api", `{"level":"error","msg":"request failed","err":"connection 7 refused"`+stack)
	g := fp("api", `{"level":"error","msg":"request failed","err":"connection 8 refused"`+stack)
	if d == f || f != g {
		t.Fatal("with a stack, the error field does not tell two errors apart, or tells one error apart from itself")
	}
	e := Entry{Line: `{"level":"error","msg":"save failed: disk full","error":"disk full"}`}
	Parse(&e)
	if e.Message != "save failed: disk full" {
		t.Fatalf("an error the message already says is said twice: %q", e.Message)
	}
	// And such lines too are told apart by the error, with the same stack.
	h := fp("api", `{"level":"error","msg":"save failed: disk full","error":"disk full"`+stack)
	i := fp("api", `{"level":"error","msg":"save failed: permission denied","error":"permission denied"`+stack)
	if h == i {
		t.Fatal("two errors the message itself says are one error")
	}
	// And with no stack, under a message so long that it is cut before the error.
	long := strings.Repeat("the request could not be carried out ", 20)
	j := fp("api", `{"level":"error","msg":"`+long+`","err":"disk full"}`)
	k := fp("api", `{"level":"error","msg":"`+long+`","err":"permission denied"}`)
	if j == k {
		t.Fatal("two errors under one long message are one error")
	}
	e = Entry{Line: `{"level":"error","error":"disk full"}`}
	if Parse(&e); e.Message != "disk full" {
		t.Fatalf("message %q", e.Message)
	}
}

// Thousands of names that become the same are cleaned in no time, each
// value is kept once, and a name that looks like a number given is not
// written over.
func TestRedactManyNamesMadeTheSame(t *testing.T) {
	const n = 20000
	in := map[string]any{"<email>#2": "two", "<email>#3": "three"}
	for i := range n {
		in["user"+strconv.Itoa(i)+"@example.com"] = i
	}
	line, _ := json.Marshal(in)
	done := make(chan string, 1)
	go func() { done <- Redact(string(line)) }()
	var out string
	select {
	case out = <-done:
	case <-time.After(20 * time.Second): // it was many minutes
		t.Fatal("one line takes too long")
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != n+2 {
		t.Fatalf("%d names of %d, %v", len(got), n+2, err)
	}
	seen := map[any]bool{}
	for _, v := range got {
		seen[v] = true
	}
	if len(seen) != n+2 || strings.Contains(out, "example.com") {
		t.Fatalf("%d values of %d; an address is left: %v", len(seen), n+2, strings.Contains(out, "example.com"))
	}
}
