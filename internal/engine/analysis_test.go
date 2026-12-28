package engine

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

type fakeAnalyst func(ctx context.Context, agent, model string, in triage.AnalysisInput) (triage.AnalysisResult, error)

func (f fakeAnalyst) Analyze(ctx context.Context, agent, model string, in triage.AnalysisInput) (triage.AnalysisResult, error) {
	return f(ctx, agent, model, in)
}

func TestAnalysis(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke"), entry("api", "ERROR beta broke")})
	if _, err := e.AskAnalysis(0, 7, []string{"waiting"}); err == nil {
		t.Fatal("an analysis with no agent to run it")
	}
	runs := 0
	e.Analyst = fakeAnalyst(func(_ context.Context, agent, model string, in triage.AnalysisInput) (triage.AnalysisResult, error) {
		runs++
		if agent != "claude" || model != "opus" {
			t.Errorf("run with %q %q", agent, model)
		}
		if len(in.Errors) != 2 || in.Errors[0].List != "Waiting for triage" || in.Errors[0].InPeriod != 1 || in.Errors[0].Message == "" {
			t.Errorf("given %+v", in.Errors)
		}
		if !in.Again {
			return triage.AnalysisResult{Invalid: "not JSON", In: 1}, nil
		}
		return triage.AnalysisResult{Summary: "password=hunter2secret", In: 2, Findings: []triage.Finding{{Kind: triage.Persistent, Severity: "high", Title: "t", Errors: []int64{in.Errors[0].ID}}}}, nil
	})
	// Its model is its own: that of triage is not used.
	e.Store.SetSettings(map[string]string{KeyTriageModel: "haiku", KeyAnalysisModel: "opus", KeyTriageEnabled: "0"})
	for _, bad := range []func() (int64, error){
		func() (int64, error) { return e.AskAnalysis(0, 0, []string{"waiting"}) },
		func() (int64, error) { return e.AskAnalysis(0, 7, []string{"nothing"}) },
		func() (int64, error) { return e.AskAnalysis(99, 7, []string{"waiting"}) },
	} {
		if _, err := bad(); err == nil {
			t.Error("an analysis of nothing was queued")
		}
	}
	e.analyze(ctx) // nothing waits
	id, err := e.AskAnalysis(src.ID, 7, []string{"waiting"})
	if err != nil {
		t.Fatal(err)
	}
	e.analyze(ctx)
	a, err := e.Store.Analysis(id)
	if err != nil || a.State != store.AnalysisDone || runs != 2 || a.In != 3 || a.Errors != 2 || len(a.Findings) != 1 || strings.Contains(a.Summary, "hunter2") {
		t.Fatalf("%d runs, %+v, %v", runs, a, err)
	}
	// With nothing in the lists the agent is not run at all.
	id, _ = e.AskAnalysis(0, 7, []string{"fixed"})
	e.analyze(ctx)
	if a, _ = e.Store.Analysis(id); a.State != store.AnalysisDone || runs != 2 {
		t.Errorf("%d runs, %+v", runs, a)
	}
	// An agent that may not be run is not, though it was let when asked.
	id, _ = e.AskAnalysis(0, 7, []string{"waiting"})
	e.Store.SetSetting(KeyAnalysisAgent, "codex")
	e.analyze(ctx)
	if a, _ = e.Store.Analysis(id); a.State != store.AnalysisFailed || !strings.Contains(a.Error, "-allow-triage-agent") || runs != 2 {
		t.Errorf("%d runs, %+v", runs, a)
	}
}

func TestStoppedAnalysis(t *testing.T) {
	e, _, _, src := setup(t)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	begun := make(chan bool)
	e.Analyst = fakeAnalyst(func(ctx context.Context, _, _ string, _ triage.AnalysisInput) (triage.AnalysisResult, error) {
		begun <- true
		<-ctx.Done()
		return triage.AnalysisResult{}, errors.New("killed")
	})
	id, err := e.AskAnalysis(0, 7, []string{"waiting"})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan bool)
	go func() { e.analyze(context.Background()); close(ended) }()
	<-begun
	if err := e.StopAnalysis(id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent goes on")
	}
	if a, _ := e.Store.Analysis(id); a.State != store.AnalysisFailed || !strings.Contains(a.Error, "stopped") {
		t.Errorf("%+v", a)
	}
}

// The agent that fixes an error is told of those combined with it.
func TestTaskNamesCombinedErrors(t *testing.T) {
	e, _, _, src := setup(t)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke"), entry("api", "ERROR beta broke")})
	incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
	if err := e.Store.Join(incs[0].ID, []int64{incs[1].ID}); err != nil {
		t.Fatal(err)
	}
	inc, _ := e.Store.Incident(incs[0].ID)
	task := e.BuildTask(inc, src)
	at, end := strings.Index(task, incs[1].Template), strings.LastIndex(task, ">>> LOGDATA-")
	if at < strings.Index(task, "<<< LOGDATA-") || at > end {
		t.Errorf("the combined error is not among the log data:\n%s", task)
	}
}

// Stopping one that waits leaves the next alone, however close they come.
func TestStopHitsOnlyItsOwnAnalysis(t *testing.T) {
	e, _, _, src := setup(t)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	e.Analyst = fakeAnalyst(func(ctx context.Context, _, _ string, _ triage.AnalysisInput) (triage.AnalysisResult, error) {
		return triage.AnalysisResult{Summary: "fine"}, ctx.Err()
	})
	for range 40 {
		first, err := e.AskAnalysis(0, 7, []string{"waiting"})
		if err != nil {
			t.Fatal(err)
		}
		ended := make(chan bool)
		go func() { e.analyze(context.Background()); close(ended) }()
		e.StopAnalysis(first) // it may have ended
		second, err := e.AskAnalysis(0, 7, []string{"waiting"})
		if err != nil {
			t.Fatal(err)
		}
		if err := e.StopAnalysis(first); err == nil {
			t.Fatal("stopped twice")
		}
		<-ended
		e.analyze(context.Background())
		if a, _ := e.Store.Analysis(second); a.State != store.AnalysisDone {
			t.Fatalf("the second: %+v", a)
		}
	}
}

func TestFailedAnalysisHidesSecrets(t *testing.T) {
	e, _, _, src := setup(t)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	for _, c := range []struct {
		res triage.AnalysisResult
		err error
	}{{err: errors.New("claude: password=hunter2secret")}, {res: triage.AnalysisResult{Invalid: "password=hunter2secret"}}} {
		e.Analyst = fakeAnalyst(func(context.Context, string, string, triage.AnalysisInput) (triage.AnalysisResult, error) {
			return c.res, c.err
		})
		id, err := e.AskAnalysis(0, 7, []string{"waiting"})
		if err != nil {
			t.Fatal(err)
		}
		e.analyze(context.Background())
		if a, _ := e.Store.Analysis(id); a.State != store.AnalysisFailed || a.Error == "" || strings.Contains(a.Error, "hunter2") {
			t.Errorf("%+v", a)
		}
	}
}

// A source deleted while its errors are analyzed stops the agent, and
// one that has none among them does not.
func TestDeletedSourceStopsItsAnalysis(t *testing.T) {
	e, _, _, src := setup(t)
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	other, err := e.Store.SaveSource(store.Source{Name: "quiet", Kind: "file", URL: "/nowhere", MinLevel: "error"})
	if err != nil {
		t.Fatal(err)
	}
	begun := make(chan context.Context)
	e.Analyst = fakeAnalyst(func(ctx context.Context, _, _ string, _ triage.AnalysisInput) (triage.AnalysisResult, error) {
		begun <- ctx
		<-ctx.Done()
		return triage.AnalysisResult{}, ctx.Err()
	})
	id, err := e.AskAnalysis(0, 7, []string{"waiting"})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan bool)
	go func() { e.analyze(context.Background()); close(ended) }()
	run := <-begun
	if err := e.DeleteSource(other); err != nil || run.Err() != nil {
		t.Fatalf("stopped by another source: %v, %v", err, run.Err())
	}
	if err := e.DeleteSource(src.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent goes on, and no one can stop it")
	}
	if _, err := e.Store.Analysis(id); err == nil {
		t.Error("the analysis is left")
	}
}

// By the clock an analysis runs when it is due, once, and does about its
// findings only what it is let do.
func TestScheduledAnalysis(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke"), entry("api", "ERROR beta broke"), entry("api", "ERROR gamma broke")})
	incs, _ := e.Store.Incidents([]string{store.StateNew}, 9, 0)
	a, b, c := incs[0].ID, incs[1].ID, incs[2].ID
	for id, to := range map[int64]string{a: store.StateManual, b: store.StateManual, c: store.StateOther} {
		if err := e.Store.SetState(id, to, store.StateNew); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id int64) string { inc, _ := e.Store.Incident(id); return inc.State }
	var given triage.AnalysisInput
	stop := func() {}
	runs := 0
	e.Analyst = fakeAnalyst(func(_ context.Context, _, _ string, in triage.AnalysisInput) (triage.AnalysisResult, error) {
		given = in
		runs++
		stop()
		return triage.AnalysisResult{Summary: "s", Findings: []triage.Finding{
			{Kind: triage.SameCause, Severity: "high", Title: "one bug", Errors: []int64{a, b, c}},
			{Kind: triage.Misplaced, Severity: "high", Title: "it matters", Errors: []int64{c}}}}, nil
	})
	round := func() store.Analysis {
		t.Helper()
		e.schedule()
		e.analyze(ctx)
		all, err := e.Store.Analyses()
		if err != nil {
			t.Fatal(err)
		}
		if len(all) == 0 {
			return store.Analysis{}
		}
		return all[0]
	}
	due := func(ago time.Duration) {
		e.Store.SetSetting(store.KeyAnalysisLast, strconv.FormatInt(time.Now().Add(-ago).Unix(), 10))
	}
	if round(); runs != 0 {
		t.Fatal("it runs though no one has turned it on")
	}
	e.Store.SetSettings(map[string]string{KeyAnalysisEvery: "7", KeyAnalysisDays: "14"})
	x := round()
	if runs != 1 || !x.Scheduled || x.State != store.AnalysisDone || x.Days != 14 || len(given.Errors) != 3 || given.Combines || given.Raises {
		t.Fatalf("%d runs, %+v, given %+v", runs, x, given)
	}
	if state(b) != store.StateManual || state(c) != store.StateOther {
		t.Error("something was done, and it was only to suggest")
	}
	e.Store.SetSettings(map[string]string{KeyAnalysisCombine: "1", KeyAnalysisRaise: "1"})
	if due(6 * 24 * time.Hour); round().ID != x.ID {
		t.Error("it runs before its time")
	}
	// One that a person begins only suggests, whatever is set.
	e.AskAnalysis(0, 7, []string{"errors", "manual", "other"})
	if e.analyze(ctx); runs != 2 || given.Combines || state(b) != store.StateManual {
		t.Errorf("%d runs, %+v, %s", runs, given, state(b))
	}
	// Stopped as it ends, it does nothing.
	due(8 * 24 * time.Hour)
	stop = func() { e.StopAnalysis(e.analyzing) }
	if x = round(); x.State != store.AnalysisFailed || state(b) != store.StateManual || state(c) != store.StateOther {
		t.Errorf("stopped: %+v, %s %s", x, state(b), state(c))
	}
	// Turned off, or first turned on, while the agent works: nothing is done.
	for _, change := range []func(){
		func() { e.Store.SetSetting(KeyAnalysisEvery, "0") },
		func() { e.Store.SetSettings(map[string]string{KeyAnalysisCombine: "0", KeyAnalysisRaise: "0"}) },
		func() { e.Store.SetSettings(map[string]string{KeyAnalysisCombine: "1", KeyAnalysisRaise: "1"}) },
	} {
		stop = change
		due(8 * 24 * time.Hour)
		if x = round(); x.State != store.AnalysisDone || state(b) != store.StateManual || state(c) != store.StateOther {
			t.Errorf("%+v, %s %s", x, state(b), state(c))
		}
		e.Store.SetSetting(KeyAnalysisEvery, "7")
	}
	runs -= 3
	stop = func() {}
	due(8 * 24 * time.Hour)
	x = round()
	if runs != 4 || !given.Combines || !given.Raises || state(b) != store.StateJoined || state(c) != store.StateProposed {
		t.Fatalf("%d runs, %+v, %s %s", runs, given, state(b), state(c))
	}
	if f := x.Findings; f[0].Into != a || !slices.Equal(f[0].Combined, []int64{b}) || !slices.Equal(f[1].Raised, []int64{c}) {
		t.Errorf("not written down: %+v", f)
	}
	if round(); runs != 4 {
		t.Error("it runs twice at a time")
	}
	if inc, _ := e.Store.Incident(c); inc.Joined != 0 {
		t.Error("the one brought back is combined at once")
	}
}
