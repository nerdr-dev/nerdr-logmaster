package triage

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var input = Input{Source: "prod", Service: "api", Level: "error", Count: 12,
	Template: "NullPointerException: Cannot invoke Order.getId() because order is null",
	Sample:   "ERROR NullPointerException: Cannot invoke Order.getId() because order is null\n\tat com.acme.Orders.total(Orders.java:41)\n\tat com.acme.Api.handle(Api.java:12)",
	Rules:    []Rule{{ID: 7, Title: "Betalingstenesta svarar seint", Reason: "ikkje vår kode", Template: "upstream billing timed out"}}}

// script puts a command in a folder of its own that prints out and, with
// fail, exits with an error; it keeps what it was given in the folder.
func script(t *testing.T, out string, fail bool) (bin, dir string) {
	dir = t.TempDir()
	bin = filepath.Join(dir, "agent")
	body := "#!/bin/sh\necho \"$@\" > " + dir + "/args\nenv > " + dir + "/env\ncat > " + dir + "/stdin\ncat <<'EOF_OUT'\n" + out + "\nEOF_OUT\n"
	if fail {
		body += "echo 'not signed in' >&2\nexit 1\n"
	}
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func TestClaudeCommand(t *testing.T) {
	bin, dir := script(t, `{"is_error":false,"result":"x","structured_output":{"verdict":"code_bug","matching_rule_id":99,"title":"Ordre  manglar","reason":"fordi"},"usage":{"input_tokens":2,"cache_creation_input_tokens":100,"output_tokens":30}}`, false)
	t.Setenv("ANTHROPIC_API_KEY", "sk-not-to-be-used")
	c := &CLI{Dir: filepath.Join(t.TempDir(), "work"), Bin: map[string]string{"claude": bin}}
	res, err := c.Triage(context.Background(), "claude", "haiku", input)
	if err != nil {
		t.Fatal(err)
	}
	// Rule 99 was not shown: the model may not point at it.
	if res.Verdict != CodeBug || res.RuleID != 0 || res.Title != "Ordre manglar" || res.In != 102 || res.Out != 30 {
		t.Fatalf("result %+v", res)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"-p", "--tools  --strict-mcp-config", "--model haiku", "--json-schema"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("claude not run with %q: %s", want, args)
		}
	}
	if env, _ := os.ReadFile(filepath.Join(dir, "env")); strings.Contains(string(env), "sk-not-to-be-used") {
		t.Error("the API key was passed on to the agent")
	}
	if stdin, _ := os.ReadFile(filepath.Join(dir, "stdin")); !strings.Contains(string(stdin), "Orders.java:41") {
		t.Errorf("the sample is not in the prompt: %s", stdin)
	}
}

func TestCodexCommand(t *testing.T) {
	bin, _ := script(t, `{"type":"thread.started"}
{"type":"item.completed","item":{"type":"agent_message","text":"{\"verdict\":\"operational\",\"matching_rule_id\":7,\"title\":\"Same sak\",\"reason\":\"r\"}"}}
{"type":"turn.completed","usage":{"input_tokens":900,"output_tokens":20}}`, false)
	c := &CLI{Dir: filepath.Join(t.TempDir(), "work"), Bin: map[string]string{"codex": bin}}
	res, err := c.Triage(context.Background(), "codex", "", input)
	if err != nil || res.Verdict != Operational || res.RuleID != 7 || res.In != 900 {
		t.Fatalf("result %+v, %v", res, err)
	}
}

func TestAgentFailuresAreSaid(t *testing.T) {
	bin, _ := script(t, `{"is_error":true,"result":"Invalid API key · Please run /login"}`, true)
	c := &CLI{Dir: filepath.Join(t.TempDir(), "work"), Bin: map[string]string{"claude": bin, "codex": "/no/such/codex"}}
	if _, err := c.Triage(context.Background(), "claude", "", input); err == nil || !strings.Contains(err.Error(), "Please run /login") {
		t.Fatalf("claude's own error is not passed on: %v", err)
	}
	if _, err := c.Triage(context.Background(), "codex", "", input); err == nil || !strings.Contains(err.Error(), "not in PATH") {
		t.Fatalf("a missing command: %v", err)
	}
	if _, err := c.Triage(context.Background(), "gemini", "", input); err == nil {
		t.Fatal("an unknown agent was taken")
	}
}

// With LOGGMASTER_LIVE=1 the real commands judge a real error.
func TestLive(t *testing.T) {
	if os.Getenv("LOGGMASTER_LIVE") == "" {
		t.Skip("set LOGGMASTER_LIVE=1 to run the real claude and codex")
	}
	for _, agent := range Agents {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		res, err := (&CLI{Dir: filepath.Join(t.TempDir(), "work")}).Triage(ctx, agent, os.Getenv("LOGGMASTER_LIVE_MODEL_"+strings.ToUpper(agent)), input)
		cancel()
		if err != nil {
			t.Errorf("%s: %v", agent, err)
			continue
		}
		t.Logf("%s: %+v", agent, res)
		if res.Verdict != CodeBug || res.RuleID != 0 || res.Title == "" {
			t.Errorf("%s judged a null dereference as %+v", agent, res)
		}
	}
}
