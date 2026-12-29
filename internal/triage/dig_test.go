package triage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const digAnswer = `{"summary":"s","cause":"c","evidence":"e","action":"a","confidence":"medium","verdict":"code_bug"}`

func TestDigCommand(t *testing.T) {
	bin, dir := script(t, `{"is_error":false,"result":"x","structured_output":`+digAnswer+`,"usage":{"input_tokens":5,"output_tokens":6}}`, false)
	c := &CLI{Dir: filepath.Join(t.TempDir(), "work"), Bin: map[string]string{"claude": bin, "codex": bin}}
	in := DigInput{Days: 30, LeftOut: 2, Finding: &Finding{Kind: SameCause, Title: "One bug", Reason: "same table"},
		Issues: []DigIssue{{AnalysisError: several.Errors[0], Samples: []DigSample{{At: "now", Text: "panic: order\n\tat pay.go:7", Context: "paying 12"}}}}}
	res, err := c.Dig(context.Background(), "", "opus", in)
	if err != nil || res.Invalid != "" || res.Cause != "c" || res.Confidence != "medium" || res.In != 5 {
		t.Fatalf("%+v %v", res, err)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), "--tools  --strict-mcp-config") || !strings.Contains(string(args), "--model opus") {
		t.Errorf("run with %s", args)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	data := string(stdin)[strings.Index(string(stdin), "=== LOG DATA"):strings.LastIndex(string(stdin), "=== END LOG DATA")]
	for _, want := range []string{"#4 [error]", "\tat pay.go:7", "paying 12", "One bug", "same table"} {
		if !strings.Contains(data, want) {
			t.Errorf("not among the log data: %s\n%s", want, stdin)
		}
	}
	if _, err := c.Dig(context.Background(), "codex", "", in); err == nil || !strings.Contains(err.Error(), "-allow-triage-agent") {
		t.Errorf("an agent with tools was run: %v", err)
	}
}

func TestDigAnswerIsWhole(t *testing.T) {
	if got := dug(digAnswer); got.Invalid != "" || got.Verdict != CodeBug {
		t.Errorf("%+v", got)
	}
	for _, bad := range []string{"no", digAnswer + " and", strings.Replace(digAnswer, `"c"`, `""`, 1), strings.Replace(digAnswer, `"c"`, `null`, 1), strings.Replace(digAnswer, `"c"`, `4`, 1),
		strings.Replace(digAnswer, "medium", "sure", 1), strings.Replace(digAnswer, "code_bug", "fix_it", 1), strings.Replace(digAnswer, `"cause":"c",`, "", 1), strings.Replace(digAnswer, `{`, `{"more":"x",`, 1)} {
		if got := dug(bad); got.Invalid == "" {
			t.Errorf("taken: %s", bad)
		}
	}
}
