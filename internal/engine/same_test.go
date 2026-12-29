package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

const goneLine = "ERROR Unusual error calling https://registry.example/units/934671864. Got 410"

// The same error with and without a stack trace is two to the grouping,
// and one after triage, which auto mode still sends, once.
func TestTriageCombinesTheSameError(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	tr.fn = func(in triage.Input) triage.Result {
		res := triage.Result{Verdict: triage.CodeBug, Title: "410 not handled", Reason: "r"}
		if len(in.Open) > 0 {
			res.Same = in.Open[0].ID
		}
		return res
	}
	e.Ingest(src, []logs.Entry{
		entry("api", goneLine),
		entry("api", goneLine+"\n\tat x.Units.find(Units.java:10)\n\tat x.Api.get(Api.java:20)"),
	})
	if n := e.Store.StateCounts()[store.StateNew]; n != 2 {
		t.Fatalf("%d new issues, want 2", n)
	}
	e.Tick(ctx)
	lead := one(t, e, store.StateProposed)
	if lead.Joined != 1 || lead.Count != 2 {
		t.Fatalf("%+v", lead)
	}
	if under := one(t, e, store.StateJoined); under.JoinedTo != lead.ID || under.Title == "" {
		t.Errorf("%+v", under)
	}
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 1 {
		t.Errorf("auto mode sent %d, want 1", len(nd.newTabs))
	}
}

// What a person separated is not combined again, one of another repository
// is not offered, and one like a rejected error waits for a person.
func TestTriageDoesNotCombine(t *testing.T) {
	e, tr, _, src := setup(t)
	ctx := context.Background()
	var open int
	tr.fn = func(in triage.Input) triage.Result {
		open = len(in.Open)
		res := triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r"}
		if open > 0 {
			res.Same = in.Open[0].ID
		}
		return res
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
	e.Tick(ctx)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR second thing")})
	e.Tick(ctx)
	under := one(t, e, store.StateJoined)
	if _, err := e.Store.Part(under.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.SetState(under.ID, store.StateNew, store.StateProposed); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	if n := e.Store.StateCounts()[store.StateProposed]; open != 0 || n != 2 {
		t.Errorf("shown %d open, %d to review", open, n)
	}

	other := entry("api", "ERROR third thing")
	other.Repo = "elsewhere"
	e.Ingest(src, []logs.Entry{other})
	e.Tick(ctx)
	if n := e.Store.StateCounts()[store.StateProposed]; open != 0 || n != 3 {
		t.Errorf("another repo: shown %d open, %d to review", open, n)
	}

	if err := e.Store.Reject(under.ID, "noise", false, 0); err != nil {
		t.Fatal(err)
	}
	tr.fn = func(in triage.Input) triage.Result {
		return triage.Result{Verdict: triage.CodeBug, Title: "ruled", RuleID: in.Rules[0].ID, Same: in.Open[0].ID}
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR fourth thing")})
	e.Tick(ctx)
	if n := e.Store.StateCounts()[store.StateJoined]; n != 0 {
		t.Error("one like a rejected error was combined")
	}
}

// When the open issue is decided on while the agent judges, the new one is
// judged again.
func TestTriageCombineLeadGone(t *testing.T) {
	e, tr, _, src := setup(t)
	ctx := context.Background()
	e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
	e.Tick(ctx)
	first := one(t, e, store.StateProposed)
	runs := 0
	tr.fn = func(in triage.Input) triage.Result {
		if runs++; runs > 1 {
			if len(in.Open) != 0 {
				t.Errorf("still shown: %+v", in.Open)
			}
			return triage.Result{Verdict: triage.CodeBug, Title: "second"}
		}
		if err := e.Store.SetState(first.ID, store.StateDismissed, store.StateProposed); err != nil {
			t.Fatal(err)
		}
		return triage.Result{Verdict: triage.CodeBug, Title: "x", Same: first.ID}
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR second thing")})
	e.Tick(ctx)
	e.Tick(ctx)
	if inc := one(t, e, store.StateProposed); inc.Title != "second" || runs != 2 {
		t.Errorf("%+v after %d runs", inc, runs)
	}
}

// joinsFirst answers verdict, and that the error has the same cause as the
// first open issue shown, if any.
func joinsFirst(verdict, repo string) func(triage.Input) triage.Result {
	return func(in triage.Input) triage.Result {
		res := triage.Result{Verdict: verdict, Title: "t", Reason: "r", Repo: repo}
		if len(in.Open) > 0 {
			res.Same = in.Open[0].ID
		}
		return res
	}
}

// Services that are fixed in different repositories are not combined,
// whether the source's map or triage says which.
func TestTriageCombinesWithinRepos(t *testing.T) {
	for name, c := range map[string]struct {
		repoMap, first, second string // the map, and what triage says of each
		joined                 int
	}{
		"mapped apart":    {"api = one\nweb = two", "", "", 0},
		"mapped together": {"api = one\nweb = one", "", "", 1},
		"chosen apart":    {"", "one", "two", 0},
		"chosen together": {"", "one", "one", 1},
		"not known":       {"", "", "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			e, tr, nd, src := setup(t)
			ctx := context.Background()
			nd.repos = []string{"one", "two"}
			src.Repo, src.RepoMap = "", c.repoMap
			if _, err := e.Store.SaveSource(src); err != nil {
				t.Fatal(err)
			}
			src, _ = e.Store.Source(src.ID)
			tr.fn = joinsFirst(triage.CodeBug, c.first)
			e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
			e.Tick(ctx)
			tr.fn = joinsFirst(triage.CodeBug, c.second)
			e.Ingest(src, []logs.Entry{entry("web", "ERROR second thing")})
			e.Tick(ctx)
			n := e.Store.StateCounts()
			if n[store.StateJoined] != c.joined || n[store.StateProposed] != 2-c.joined {
				t.Errorf("%v", n)
			}
		})
	}
}

// What auto mode would not send by itself does not go along with, or bring
// up to the limit, an issue it may send.
func TestTriageCombineKeepsAutoModeOut(t *testing.T) {
	for name, c := range map[string]struct {
		verdict string
		like    bool
		sent    int
		in      string // the state of the second error
	}{
		"a bug":           {triage.CodeBug, false, 1, store.StateJoined},
		"unsure":          {triage.Unknown, false, 0, store.StateJoined},
		"operational":     {triage.Operational, false, 0, store.StateJoined},
		"like one before": {triage.CodeBug, true, 0, store.StateManual},
	} {
		t.Run(name, func(t *testing.T) {
			e, tr, nd, src := setup(t)
			ctx := context.Background()
			src.Auto = true
			e.Store.SaveSource(src)
			src, _ = e.Store.Source(src.ID)
			var before int64
			if c.like {
				tr.fn = joinsFirst(triage.Operational, "")
				e.Ingest(src, []logs.Entry{entry("api", "ERROR handled thing")})
				e.Tick(ctx)
				before = one(t, e, store.StateManual).ID
				if err := e.Store.Handle(before, "done"); err != nil {
					t.Fatal(err)
				}
			}
			e.Store.SetSettings(map[string]string{KeyAutoMode: "on", KeyAutoMinCount: "2"})
			tr.fn = joinsFirst(triage.CodeBug, "")
			e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
			e.Tick(ctx)
			lead := one(t, e, store.StateProposed)
			tr.fn = func(in triage.Input) triage.Result {
				res := joinsFirst(c.verdict, "")(in)
				res.Like = before
				return res
			}
			e.Ingest(src, []logs.Entry{entry("api", "ERROR second thing")})
			for range 3 {
				e.Tick(ctx)
			}
			if second := one(t, e, c.in); second.ID == lead.ID {
				t.Errorf("%+v", second)
			}
			if len(nd.newTabs) != c.sent {
				t.Errorf("sent %d, want %d", len(nd.newTabs), c.sent)
			}
		})
	}
}

// An issue that only triage says belongs in a repo is combined into one that
// is mapped there, and then goes along only where auto mode may go by that.
func TestTriageCombineGuessedRepo(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	nd.repos = []string{"one", "two"}
	src.Repo, src.RepoMap, src.Auto = "", "api = one", true
	if _, err := e.Store.SaveSource(src); err != nil {
		t.Fatal(err)
	}
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSettings(map[string]string{KeyAutoMode: "on", KeyAutoMinCount: "2", KeyAutoGuessed: "0"})
	tr.fn = joinsFirst(triage.CodeBug, "")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
	e.Tick(ctx)
	tr.fn = joinsFirst(triage.CodeBug, "one")
	e.Ingest(src, []logs.Entry{entry("web", "ERROR second thing")})
	for range 3 {
		e.Tick(ctx)
	}
	lead := one(t, e, store.StateProposed)
	if lead.Joined != 1 || lead.Count != 2 || len(nd.newTabs) != 0 {
		t.Fatalf("%+v, %d sent", lead, len(nd.newTabs))
	}
	if _, why := e.AutoWhy(lead, src); len(why) != 1 || !strings.Contains(why[0], "triage agent") {
		t.Errorf("why not: %q", why)
	}
	// Asked past the first look at it, too.
	if err := e.approve(lead.ID, "auto", "", "", &store.Auto{MaxOpen: 3, PerHour: 3}); err == nil {
		t.Error("approved by auto mode")
	}
	e.Store.SetSetting(KeyAutoGuessed, "1")
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 1 {
		t.Fatalf("allowed: %d sent, want 1", len(nd.newTabs))
	}
	if ds, _ := e.Store.Dispatches(lead.ID); len(ds) != 1 || !ds[0].Guessed {
		t.Errorf("%+v", ds)
	}
}

// When the source's map is changed so that combined issues are fixed in
// different repos, auto mode sends none of them, whatever it may guess.
func TestTriageCombinedThenMappedApart(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	nd.repos = []string{"one", "two"}
	remap := func(m string) {
		t.Helper()
		src.Repo, src.RepoMap, src.Auto = "", m, true
		if _, err := e.Store.SaveSource(src); err != nil {
			t.Fatal(err)
		}
		src, _ = e.Store.Source(src.ID)
	}
	remap("api = one\nweb = one")
	e.Store.SetSettings(map[string]string{KeyAutoMode: "on", KeyAutoMinCount: "3", KeyAutoGuessed: "1"})
	tr.fn = joinsFirst(triage.CodeBug, "")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
	e.Tick(ctx)
	e.Ingest(src, []logs.Entry{entry("web", "ERROR second thing")})
	e.Tick(ctx)
	one(t, e, store.StateJoined)

	remap("api = one\nweb = two")
	e.Ingest(src, []logs.Entry{entry("web", "ERROR second thing")})
	for range 3 {
		e.Tick(ctx)
	}
	lead := one(t, e, store.StateProposed)
	if lead.Count != 3 || len(nd.newTabs) != 0 {
		t.Fatalf("%+v, %d sent", lead, len(nd.newTabs))
	}
	if _, why := e.AutoWhy(lead, src); len(why) != 1 || !strings.Contains(why[0], "another repo") {
		t.Errorf("why not: %q", why)
	}
	if err := e.approve(lead.ID, "auto", "", "", &store.Auto{MaxOpen: 3, PerHour: 3}); err == nil {
		t.Error("approved by auto mode")
	}

	remap("api = one\nweb = one")
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 1 {
		t.Errorf("mapped together again: %d sent, want 1", len(nd.newTabs))
	}
}

// Of one that was sent, the repo it was sent to counts, not the one the
// source names for it.
func TestTriageCombinesByRepoSentTo(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	nd.repos = []string{"api", "other"}
	src.RepoMap = "web = other" // and api by default
	if _, err := e.Store.SaveSource(src); err != nil {
		t.Fatal(err)
	}
	src, _ = e.Store.Source(src.ID)
	tr.fn = joinsFirst(triage.CodeBug, "")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
	e.Tick(ctx)
	lead := one(t, e, store.StateProposed)
	if err := e.Approve(lead.ID, "user", "", "other"); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	tab := nerdr.Tab{ID: "t1", Branches: []nerdr.Branch{{Repo: "other", Branch: nd.newTabs[0]["branch"].(string)}}}
	nd.tabs = []nerdr.Tab{tab}
	e.HandleEvent(ctx, nerdr.Event{Event: "tab_opened", Tab: &tab})
	one(t, e, store.StateSent)

	e.Ingest(src, []logs.Entry{entry("web", "ERROR second thing")})
	e.Tick(ctx)
	if under := one(t, e, store.StateJoined); under.Service != "web" || under.JoinedTo != lead.ID {
		t.Errorf("%+v", under)
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR third thing")})
	e.Tick(ctx)
	if apart := one(t, e, store.StateProposed); apart.Service != "api" {
		t.Errorf("%+v", apart)
	}
}

// A new form of an error whose fix is under way goes under it: nothing more
// is sent, and seen after the merge it brings that one back.
func TestTriageCombinesIntoSent(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	e.Store.SetSetting(KeyCooldownHours, "1")
	tr.fn = joinsFirst(triage.CodeBug, "")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR first thing")})
	e.Tick(ctx)
	lead := one(t, e, store.StateProposed)
	if err := e.Approve(lead.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	branch := nd.newTabs[0]["branch"].(string)
	tab := nerdr.Tab{ID: "t1", Branches: []nerdr.Branch{{Repo: "api", Branch: branch}}}
	nd.tabs = []nerdr.Tab{tab}
	e.HandleEvent(ctx, nerdr.Event{Event: "tab_opened", Tab: &tab})
	one(t, e, store.StateSent)
	was, _ := e.Store.Dispatches(lead.ID)

	e.Ingest(src, []logs.Entry{entry("api", "ERROR second thing")})
	e.Tick(ctx)
	e.Tick(ctx)
	if inc := one(t, e, store.StateSent); inc.ID != lead.ID || inc.Joined != 1 {
		t.Fatalf("%+v", inc)
	}
	under := one(t, e, store.StateJoined)
	if ds, _ := e.Store.Dispatches(lead.ID); len(ds) != 1 || ds[0].Task != was[0].Task || ds[0].State != was[0].State {
		t.Errorf("the task changed: %+v", ds)
	}
	if ds, _ := e.Store.Dispatches(under.ID); len(ds) != 0 || len(nd.newTabs) != 1 {
		t.Errorf("sent again: %+v, %d tabs", ds, len(nd.newTabs))
	}

	merged := nerdr.Tab{ID: "t1", Branches: []nerdr.Branch{{Repo: "api", Branch: branch, PRURL: "http://pr/7", PRState: "merged"}}}
	e.HandleEvent(ctx, nerdr.Event{Event: "tab", Tab: &merged})
	one(t, e, store.StateMerged)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR second thing")}) // before the wait is over
	one(t, e, store.StateMerged)
	late := entry("api", "ERROR second thing")
	late.Time = time.Now().Add(2 * time.Hour)
	e.Ingest(src, []logs.Entry{late})
	if inc := one(t, e, store.StateProposed); inc.ID != lead.ID || !inc.Regression {
		t.Errorf("%+v", inc)
	}
}
