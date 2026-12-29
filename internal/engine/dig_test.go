package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

type fakeDigger func(ctx context.Context, agent, model string, in triage.DigInput) (triage.DigResult, error)

func (f fakeDigger) Dig(ctx context.Context, agent, model string, in triage.DigInput) (triage.DigResult, error) {
	return f(ctx, agent, model, in)
}

// withFinding gives errors, one for each of names, and an analysis with a
// finding of kind that names them all.
func withFinding(t *testing.T, e *Engine, src store.Source, kind string, names ...string) (ids []int64, analysis int64) {
	t.Helper()
	for _, name := range names {
		e.Ingest(src, []logs.Entry{entry("api", "ERROR "+name+" broke")})
		incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
		for _, inc := range incs {
			if !slices.Contains(ids, inc.ID) {
				ids = append(ids, inc.ID)
			}
		}
	}
	id, err := e.Store.AskAnalysis(0, 7, []string{"waiting"}, false)
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.Store.BeginAnalysis("claude")
	if err != nil {
		t.Fatal(err)
	}
	a.State, a.Findings = store.AnalysisDone, []store.Finding{{Kind: kind, Severity: "high", Title: "Lost connection in pool", Reason: "the-reason", Action: "the-action", Errors: ids}}
	if err := e.Store.EndAnalysis(a); err != nil {
		t.Fatal(err)
	}
	return ids, id
}

func gensNow(e *Engine, ids []int64) map[int64]int64 {
	gens := map[int64]int64{}
	for _, id := range ids {
		inc, _ := e.Store.Incident(id)
		gens[id] = inc.Gen
	}
	return gens
}

func TestDig(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	ids, analysis := withFinding(t, e, src, triage.SameCause, "alpha", "beta")
	if err := e.DigIssue(ids[0]); err == nil {
		t.Fatal("queued with no agent to run it")
	}
	var got triage.DigInput
	var used string
	e.Digger = fakeDigger(func(_ context.Context, agent, model string, in triage.DigInput) (triage.DigResult, error) {
		got, used = in, agent+" "+model
		if !in.Again {
			return triage.DigResult{Invalid: "not JSON", In: 1}, nil
		}
		return triage.DigResult{Summary: "sum", Cause: "password=hunter2secret", Evidence: "ev", Action: "act", Confidence: "high", Verdict: triage.CodeBug, In: 2}, nil
	})
	// With nothing of its own it is as the analysis, and then as set.
	e.Store.SetSettings(map[string]string{KeyAnalysisAgent: "copilot", KeyAnalysisModel: "big"})
	if a, m, _ := e.DigAgent(); a != "copilot" || m != "big" {
		t.Errorf("%s %s", a, m)
	}
	e.Store.SetSettings(map[string]string{KeyDigAgent: "claude"})
	if a, m, _ := e.DigAgent(); a != "claude" || m != "" {
		t.Errorf("another agent was given the model of the analysis: %s %s", a, m)
	}
	e.Store.SetSettings(map[string]string{KeyDigModel: "opus"})
	if err := e.DigFinding(analysis, 1); err == nil {
		t.Error("a finding that is not there")
	}
	if err := e.DigIssue(999); err == nil {
		t.Error("an issue that is not there")
	}
	if err := e.DigFinding(analysis, 0); err != nil {
		t.Fatal(err)
	}
	if err := e.DigFinding(analysis, 0); !errors.Is(err, store.ErrDigBusy) {
		t.Errorf("queued twice: %v", err)
	}
	e.dig(ctx)
	digs, _ := e.Store.Digs()
	if len(digs) != 1 || digs[0].State != store.AnalysisDone || digs[0].In != 3 || used != "claude opus" || strings.Contains(digs[0].Found.Cause, "hunter2") {
		t.Fatalf("%q %+v", used, digs)
	}
	if len(got.Issues) != 2 || got.Finding == nil || got.Finding.Title != "Lost connection in pool" || len(got.Issues[0].Samples) != 1 {
		t.Errorf("given %+v", got)
	}
	// Each of its errors has it, and the task among what is from the logs.
	inc, _ := e.Store.Incident(ids[1])
	task := e.BuildTask(inc, src)
	if at := strings.Index(task, "A closer look"); at < strings.Index(task, "<<< LOGDATA-") || at > strings.LastIndex(task, ">>> LOGDATA-") {
		t.Errorf("not among the log data:\n%s", task)
	}
	// Those combined into one are looked at with it.
	if err := e.Store.Join(ids[0], ids[1:]); err != nil {
		t.Fatal(err)
	}
	if err := e.DigIssue(ids[0]); err != nil {
		t.Fatal(err)
	}
	e.dig(ctx)
	if len(got.Issues) != 2 || got.Finding != nil || got.Issues[1].List != "Combined into another" {
		t.Errorf("given %+v", got)
	}
	e.dig(ctx) // nothing waits
	if err := e.DeleteSource(src.ID); err != nil {
		t.Fatal(err)
	}
	if digs, _ = e.Store.Digs(); len(digs) != 0 {
		t.Errorf("kept after its source: %+v", digs)
	}
}

func TestStoppedDig(t *testing.T) {
	for name, stop := range map[string]func(e *Engine, id, source int64) error{
		"stopped": func(e *Engine, id, _ int64) error { return e.StopDig(id) },
		"deleted": func(e *Engine, _, source int64) error { return e.DeleteSource(source) },
		"pruned": func(e *Engine, _, _ int64) error {
			e.Store.SetSetting(KeyRetainDays, "1")
			if gone, err := e.prune(); err != nil || gone != 1 {
				return fmt.Errorf("deleted %d: %v", gone, err)
			}
			return nil
		},
	} {
		e, _, _, src := setup(t)
		old := entry("api", "ERROR alpha broke")
		old.Time = time.Now().Add(-72 * time.Hour)
		e.Ingest(src, []logs.Entry{old})
		incs, _ := e.Store.Incidents([]string{store.StateNew}, 1, 0)
		if err := e.Store.SetState(incs[0].ID, store.StateOther, store.StateNew); err != nil {
			t.Fatal(err)
		}
		begun := make(chan bool)
		e.Digger = fakeDigger(func(ctx context.Context, _, _ string, _ triage.DigInput) (triage.DigResult, error) {
			begun <- true
			<-ctx.Done()
			return triage.DigResult{}, errors.New("killed")
		})
		if err := e.DigIssue(incs[0].ID); err != nil {
			t.Fatal(err)
		}
		ended := make(chan bool)
		go func() { e.dig(context.Background()); close(ended) }()
		<-begun
		digs, _ := e.Store.Digs()
		if err := stop(e, digs[0].ID, src.ID); err != nil {
			t.Fatal(name, err)
		}
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatal(name + ": the agent goes on")
		}
		d, err := e.Store.Dig(digs[0].ID)
		if name == "stopped" && !strings.Contains(d.Error, "stopped") || name != "stopped" && !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%s: %+v %v", name, d, err)
		}
	}
}

// A finding is sent as one of its errors, with the others combined into
// it, all or nothing, and what it says stands among the log data.
func TestSendFinding(t *testing.T) {
	e, _, _, src := setup(t)
	ids, analysis := withFinding(t, e, src, triage.SameCause, "alpha", "beta", "gamma")
	old := gensNow(e, ids)
	folder := e.folderNow()
	for name, err := range map[string]error{
		"an error of another finding": e.SendFinding(analysis, 0, 999, nil, old, "api", folder),
		"another nerdr":               e.SendFinding(analysis, 0, ids[0], ids[1:2], old, "api", folder+"x"),
		"another finding":             e.SendFinding(analysis, 3, ids[0], nil, old, "api", folder),
	} {
		if err == nil {
			t.Errorf("sent: %s", name)
		}
	}
	// One that has changed since the page was made stops all of it.
	if err := e.Store.Dismiss(ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := e.SendFinding(analysis, 0, ids[0], ids[1:2], old, "api", folder); err == nil {
		t.Error("sent from an old page")
	}
	if inc, _ := e.Store.Incident(ids[0]); inc.State != store.StateNew || inc.Joined != 0 {
		t.Errorf("half done: %+v", inc)
	}
	if err := e.Store.Reopen(ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := e.SendFinding(analysis, 0, ids[0], ids[1:2], gensNow(e, ids), "api", folder); err != nil {
		t.Fatal(err)
	}
	inc, _ := e.Store.Incident(ids[0])
	ds, _ := e.Store.Dispatches(ids[0])
	if inc.State != store.StateApproved || inc.Joined != 1 || len(ds) != 1 || !strings.HasPrefix(ds[0].Branch, "lost-connection-in-pool-") {
		t.Fatalf("%+v %+v", inc, ds)
	}
	task := ds[0].Task
	from, to := strings.Index(task, "<<< LOGDATA-"), strings.LastIndex(task, ">>> LOGDATA-")
	if !strings.Contains(task[:from], "pointed out by an analysis") || !strings.Contains(task[:from], "seen 2 times") {
		t.Errorf("the task does not say where it comes from:\n%s", task)
	}
	for _, want := range []string{"Lost connection in pool", "the-reason", "the-action", "beta broke", "gamma broke", "not part of this task"} {
		if at := strings.Index(task, want); at < from || at > to {
			t.Errorf("%q is not among the log data:\n%s", want, task)
		}
	}
	if left, _ := e.Store.Incident(ids[2]); left.State != store.StateNew {
		t.Errorf("one that was not chosen was changed: %+v", left)
	}
}

func TestSendFindingCombinesOnlySameCause(t *testing.T) {
	e, _, _, src := setup(t)
	ids, analysis := withFinding(t, e, src, triage.Persistent, "alpha", "beta")
	if err := e.SendFinding(analysis, 0, ids[0], ids[1:], gensNow(e, ids), "api", e.folderNow()); err == nil {
		t.Fatal("combined what has not the same cause")
	}
	if err := e.SendFinding(analysis, 0, ids[0], nil, gensNow(e, ids), "api", e.folderNow()); err != nil {
		t.Fatal(err)
	}
	if other, _ := e.Store.Incident(ids[1]); other.State != store.StateNew {
		t.Errorf("%+v", other)
	}
}

// One that was chosen and is deleted since the page was made stops all of it.
func TestSendFindingWithOneDeleted(t *testing.T) {
	e, _, _, src := setup(t)
	ids, analysis := withFinding(t, e, src, triage.SameCause, "alpha")
	a, err := e.Store.AskAnalysis(0, 7, []string{"waiting"}, false)
	if err != nil {
		t.Fatal(err)
	}
	an, _ := e.Store.BeginAnalysis("claude")
	an.State, an.Findings = store.AnalysisDone, []store.Finding{{Kind: triage.SameCause, Title: "One", Errors: []int64{ids[0], 999}}}
	if err := e.Store.EndAnalysis(an); err != nil || a == analysis {
		t.Fatal(err)
	}
	if err := e.SendFinding(a, 0, ids[0], []int64{999}, gensNow(e, ids), "api", e.folderNow()); !errors.Is(err, store.ErrJoinState) {
		t.Errorf("%v", err)
	}
	inc, _ := e.Store.Incident(ids[0])
	if ds, _ := e.Store.Dispatches(ids[0]); inc.State != store.StateNew || len(ds) != 0 {
		t.Errorf("%+v %+v", inc, ds)
	}
}

// A task from a finding has the closer look at that finding, not a newer
// one at another with the same error.
func TestTaskHasTheDigOfItsFinding(t *testing.T) {
	e, _, _, src := setup(t)
	ids, first := withFinding(t, e, src, triage.Persistent, "alpha", "beta")
	_, second := withFinding(t, e, src, triage.Persistent, "alpha", "beta")
	_, third := withFinding(t, e, src, triage.Persistent, "alpha", "beta")
	said := ""
	e.Digger = fakeDigger(func(context.Context, string, string, triage.DigInput) (triage.DigResult, error) {
		return triage.DigResult{Summary: said, Confidence: "high", Verdict: triage.CodeBug}, nil
	})
	for _, x := range []struct {
		id   int64
		says string
	}{{first, "of-the-first"}, {second, "of-the-second"}} {
		if err := e.DigFinding(x.id, 0); err != nil {
			t.Fatal(err)
		}
		said = x.says
		e.dig(context.Background())
	}
	inc, _ := e.Store.Incident(ids[0])
	task := func(analysis int64) string {
		return e.buildTask(inc, src, []string{"api"}, &fromFinding{analysis: analysis})
	}
	if got := task(first); !strings.Contains(got, "of-the-first") || strings.Contains(got, "of-the-second") {
		t.Errorf("not that of the finding:\n%s", got)
	}
	if got := task(third); strings.Contains(got, "A closer look") {
		t.Errorf("one of another finding:\n%s", got)
	}
}

// What there was no room for is not said to have been looked at.
func TestDigLeavesOut(t *testing.T) {
	e, _, _, src := setup(t)
	var names []string
	for i := range maxDug + 2 {
		names = append(names, "part"+string(rune('a'+i))+"x")
	}
	ids, analysis := withFinding(t, e, src, triage.Persistent, names...)
	if len(ids) != maxDug+2 {
		t.Fatalf("%d issues", len(ids))
	}
	var got triage.DigInput
	e.Digger = fakeDigger(func(_ context.Context, _, _ string, in triage.DigInput) (triage.DigResult, error) {
		got = in
		return triage.DigResult{Summary: "sum", Confidence: "high", Verdict: triage.CodeBug}, nil
	})
	if err := e.DigFinding(analysis, 0); err != nil {
		t.Fatal(err)
	}
	e.dig(context.Background())
	if len(got.Issues) != maxDug || got.LeftOut != 2 {
		t.Errorf("given %d, left out %d", len(got.Issues), got.LeftOut)
	}
	for i, want := range map[int]bool{0: true, maxDug - 1: true, maxDug: false, maxDug + 1: false} {
		inc, _ := e.Store.Incident(ids[i])
		if strings.Contains(e.BuildTask(inc, src), "A closer look") != want {
			t.Errorf("issue %d of the finding: want a closer look in its task: %v", i, want)
		}
	}
}

// One that comes along with an error combined now is part of the task, and
// is not also said to be no part of it.
func TestSendFindingWithEarlierCombined(t *testing.T) {
	e, _, _, src := setup(t)
	ids, analysis := withFinding(t, e, src, triage.SameCause, "alpha", "beta", "gamma")
	if err := e.Store.Join(ids[1], ids[2:]); err != nil {
		t.Fatal(err)
	}
	if err := e.SendFinding(analysis, 0, ids[0], ids[1:2], gensNow(e, ids), "api", e.folderNow()); err != nil {
		t.Fatal(err)
	}
	ds, _ := e.Store.Dispatches(ids[0])
	if len(ds) != 1 || strings.Contains(ds[0].Task, "not part of this task") || strings.Count(ds[0].Task, fmt.Sprintf("(error #%d,", ids[2])) != 1 {
		t.Errorf("%+v", ds)
	}
}

// Every error combined is named in the task, also those with no room for a sample.
func TestSendFindingNamesAll(t *testing.T) {
	e, _, _, src := setup(t)
	ids, analysis := withFinding(t, e, src, triage.SameCause, "alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta")
	if err := e.SendFinding(analysis, 0, ids[0], ids[1:], gensNow(e, ids), "api", e.folderNow()); err != nil {
		t.Fatal(err)
	}
	ds, _ := e.Store.Dispatches(ids[0])
	if len(ds) != 1 || len(ids) != 8 {
		t.Fatalf("%d issues, %d tasks", len(ids), len(ds))
	}
	for _, id := range ids[1:] {
		if strings.Count(ds[0].Task, fmt.Sprintf("error #%d,", id)) != 1 {
			t.Errorf("#%d is not named once:\n%s", id, ds[0].Task)
		}
	}
}

// Those combined and those only named share the room there is for samples.
func TestSendFindingSharesRoom(t *testing.T) {
	e, _, _, src := setup(t)
	names := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"}
	ids, analysis := withFinding(t, e, src, triage.SameCause, names...)
	for _, n := range []int{3, 5} { // combined: with room left for others, and without
		inc, _ := e.Store.Incident(ids[0])
		with := fromFinding{analysis: analysis}
		for i, id := range ids[1:] {
			o, _ := e.Store.Incident(id)
			if i < n {
				with.combine = append(with.combine, o)
			} else {
				with.related = append(with.related, o)
			}
		}
		task := e.buildTask(inc, src, []string{"api"}, &with)
		for i, name := range names[1:] {
			if got := strings.Contains(task, "ERROR "+name+" broke"); got != (i < MaxJoinedShown) {
				t.Errorf("%d combined: a sample of %s: %v\n%s", n, name, got, task)
			}
			if !strings.Contains(task, fmt.Sprintf("error #%d,", ids[i+1])) {
				t.Errorf("%d combined: %s is not named", n, name)
			}
		}
	}
}
