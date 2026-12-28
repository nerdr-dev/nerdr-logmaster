package nerdr

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFindingOfTaskFile(t *testing.T) {
	f := NewFiles(t.TempDir())
	ctx := context.Background()
	if err := f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, "logmaster-inc-1-1.status.json")
	say := func(body string, at time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(path, at, at)
	}
	tab := func() Tab {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatal(err, st)
		}
		return st.Tabs[0]
	}
	found := func() bool { _, ok := FindingOf(tab().Status); return ok }
	start := time.Now()

	// Only the state makes a finding, not how a note starts.
	for _, state := range []string{"open", "taken", ""} {
		for _, note := range []string{"Manual action: later", "Not a bug: maybe"} {
			say(`{"state":"`+state+`","note":"`+note+`"}`, start)
			if found() || tab().Status == "" {
				t.Errorf("%q with %q: %q", state, note, tab().Status)
			}
		}
	}
	// Nor a state that has the words of one: it is not weighed against GitHub.
	for _, state := range []string{"Manual action: Renew it", "Manual action", "Not a bug"} {
		say(`{"state":"`+state+`","note":"later"}`, start)
		if found() || tab().Status == "" {
			t.Errorf("%q: %q", state, tab().Status)
		}
	}
	say(`{"state":"not_a_bug","note":"expected"}`, start.Add(-time.Minute))
	if !found() {
		t.Fatal("not found, with GitHub not asked at all")
	}

	// With GitHub asked, not before it has answered.
	asked, there := 0, false
	f.Lookup = func() bool { return true }
	f.Pull = func(context.Context, string, string) (StatusPull, bool, error) {
		asked++
		return StatusPull{URL: "https://example.test/1", State: "open"}, there, nil
	}
	if found() {
		t.Fatal("said before GitHub has answered")
	}
	f.Refresh(ctx)
	if !found() {
		t.Fatal("not said, though GitHub has no pull request")
	}
	// Nor by an answer older than the client's word: GitHub is asked anew,
	// and sooner than it otherwise would be.
	f.mu.Lock()
	for k, was := range f.looked {
		was.at, was.answered = start.Add(-lookRetry-time.Second), start.Add(-2*time.Minute)
		f.looked[k] = was
	}
	f.mu.Unlock()
	if found() {
		t.Fatal("said by an old answer")
	}
	there = true
	f.Refresh(ctx)
	if b := tab().Branches[0]; asked != 2 || b.PRState != "open" {
		t.Fatalf("asked %d times, %+v", asked, b)
	}
}
