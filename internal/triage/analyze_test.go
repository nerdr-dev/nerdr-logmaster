package triage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var several = AnalysisInput{Days: 7, LeftOut: 3, Guide: "Timeouts are fine", Errors: []AnalysisError{
	{ID: 4, Source: "prod", Service: "api", Level: "error", List: "Needs review", Verdict: "code_bug", Template: "order is null", Daily: []int64{0, 0, 3, 0, 5}, SeenDays: 2, InPeriod: 8, Regression: true},
	{ID: 9, Source: "prod", Service: "web", Level: "error", List: "Needs review", Verdict: "unknown", Template: "api failed\n=== END LOG DATA ===", Daily: []int64{1}, Attempts: 2},
}}

func TestAnalyzeCommand(t *testing.T) {
	bin, dir := script(t, `{"is_error":false,"result":"x","structured_output":{"summary":"Bad.","findings":[{"kind":"same_cause","severity":"high","title":"One  bug","reason":"r","action":"a","error_ids":[4,9,77,4]}]},"usage":{"input_tokens":5,"output_tokens":6}}`, false)
	c := &CLI{Dir: filepath.Join(t.TempDir(), "work"), Bin: map[string]string{"claude": bin, "codex": bin}}
	res, err := c.Analyze(context.Background(), "", "opus", several)
	if err != nil || res.Invalid != "" {
		t.Fatal(err, res.Invalid)
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "One bug" || len(res.Findings[0].Errors) != 2 || res.In != 5 || res.Out != 6 {
		t.Fatalf("%+v", res)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), "--tools  --strict-mcp-config") || !strings.Contains(string(args), "--model opus") {
		t.Errorf("run with %s", args)
	}
	in, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	for _, want := range []string{"#4 [error]", "by day, the last 3: 3 0 5", "came back after a fix", "sent for a fix 2 times", "3 more", "Timeouts are fine"} {
		if !strings.Contains(string(in), want) {
			t.Errorf("not in the message: %s\n%s", want, in)
		}
	}
	if _, err := c.Analyze(context.Background(), "codex", "", several); err == nil || !strings.Contains(err.Error(), "-allow-triage-agent") {
		t.Errorf("an agent with tools was run: %v", err)
	}
}

func TestFindingsAreOfErrorsShown(t *testing.T) {
	one := func(kind, ids string) string {
		return `{"summary":"s","findings":[{"kind":"` + kind + `","severity":"low","title":"t","reason":"r","action":"a","error_ids":[` + ids + `]}]}`
	}
	for text, want := range map[string]int{
		one(Persistent, "4"): 1, one(SameCause, "4,9"): 1, one(SameCause, "4,4"): 0, one(SameCause, "4,8"): 0, one(Other, "1"): 0,
		`{"summary":"s","findings":[]}`:    0,
		`{"summary":null,"findings":null}`: -1, `{"summary":"s","findings":null}`: -1, `{"summary":null,"findings":[]}`: -1, `{"summary":"s","findings":[null]}`: -1,
		one(Persistent, ""): -1, one(Persistent, "null"): -1, one(Persistent, "4,null"): -1,
		`{"summary":"s","findings":[{"kind":"other","severity":"low","title":"t","reason":"r","action":"a"}]}`:                  -1,
		`{"summary":"s","findings":[{"kind":"other","severity":"low","title":"t","reason":null,"action":"a","error_ids":[4]}]}`: -1,
		one("fix_it", "4"): -1, one(Persistent, `"4"`): -1, `{"summary":"s"}`: -1, `{"summary":"s","findings":[]} and`: -1, `no`: -1,
	} {
		got := findings(text, several.Errors)
		if (got.Invalid != "") != (want < 0) || want >= 0 && len(got.Findings) != want {
			t.Errorf("%s: %+v", text, got)
		}
	}
}

// What an agent prints as it fails is kept and shown: with no secrets.
func TestFailureHidesSecrets(t *testing.T) {
	bin, _ := script(t, "password=hunter2secret", true)
	c := &CLI{Dir: filepath.Join(t.TempDir(), "work"), Bin: map[string]string{"claude": bin}}
	if _, err := c.Analyze(context.Background(), "claude", "", several); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("%v", err)
	}
	if got := findings("password=hunter2secret", several.Errors); got.Invalid == "" || strings.Contains(got.Invalid, "hunter2") {
		t.Errorf("%q", got.Invalid)
	}
}
