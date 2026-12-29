package engine

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// Settings of the analysis. It reads many errors at once and has to weigh
// them against each other, so it can be given another agent and model
// than triage, which judges one error at a time and is run far more often.
const (
	KeyAnalysisAgent = "analysis_agent" // "": the one triage has
	KeyAnalysisModel = "analysis_model" // "": the agent's own, not the one of triage

	// When it runs by itself, and on what. A person looks at what it finds
	// unless it is let do something about it: each of those is off at first.
	KeyAnalysisEvery   = "analysis_every"   // days between them; "0": only when a person asks
	KeyAnalysisDays    = "analysis_days"    // how far back it looks
	KeyAnalysisLists   = "analysis_lists"   // the lists, by their keys
	KeyAnalysisCombine = "analysis_combine" // "1": errors with the same cause are combined
	KeyAnalysisRaise   = "analysis_raise"   // "1": those misjudged as no bug go back to be reviewed
)

// ScheduleDefaults are the settings of the scheduled analysis when they
// are not set: the lists are those of errors set aside for a person, and
// of those set aside from them.
var ScheduleDefaults = map[string]string{KeyAnalysisEvery: "0", KeyAnalysisDays: "30", KeyAnalysisLists: "errors,manual,other", KeyAnalysisCombine: "0", KeyAnalysisRaise: "0"}

// Schedule is when the analysis runs by itself, and what it does.
type Schedule struct {
	Every, Days    int
	Lists          []string
	Combine, Raise bool
	Next           time.Time // not after now: as soon as it can
}

// AnalysisSchedule reads it. What cannot be read is an error, and never
// taken as leave to run or to change anything.
func (e *Engine) AnalysisSchedule() (Schedule, error) {
	defs := map[string]string{store.KeyAnalysisLast: "0"}
	for k, v := range ScheduleDefaults {
		defs[k] = v
	}
	set, err := e.Store.SettingsStrict(defs)
	if err != nil {
		return Schedule{}, err
	}
	x := Schedule{Lists: strings.Split(set[KeyAnalysisLists], ","), Combine: set[KeyAnalysisCombine] == "1", Raise: set[KeyAnalysisRaise] == "1"}
	if x.Every, err = strconv.Atoi(set[KeyAnalysisEvery]); err != nil {
		return Schedule{}, err
	}
	if x.Days, err = strconv.Atoi(set[KeyAnalysisDays]); err != nil {
		return Schedule{}, err
	}
	last, err := strconv.ParseInt(set[store.KeyAnalysisLast], 10, 64)
	x.Next = time.Unix(last+int64(x.Every)*86400, 0)
	return x, err
}

// schedule queues the analysis when its time has come. When it cannot run
// now, as one is under way already or its agent may not, it is tried again.
func (e *Engine) schedule() {
	x, err := e.AnalysisSchedule()
	if err != nil {
		e.Log.Error("analysis: its schedule could not be read", "err", err)
		return
	}
	if x.Every < 1 || time.Now().Before(x.Next) {
		return
	}
	if _, _, err := e.AnalysisAgent(); err != nil {
		return // the page says why
	}
	if _, err := e.askAnalysis(0, x.Days, x.Lists, true); err != nil && !errors.Is(err, store.ErrAnalysisBusy) {
		e.Log.Error("analysis: could not be queued", "err", err)
	}
}

// Analyst looks at many errors together. *triage.CLI is one.
type Analyst interface {
	Analyze(ctx context.Context, agent, model string, in triage.AnalysisInput) (triage.AnalysisResult, error)
}

// List is one of the lists errors are in, for a person.
type List struct {
	Key, Label string
	States     []string
}

// Lists are the lists of errors, in the order they are shown.
var Lists = []List{
	{"errors", "Needs review", []string{store.StateProposed, store.StateFailed, store.StateClosed}},
	{"manual", "Needs manual action", []string{store.StateManual}},
	{"waiting", "Waiting for triage", []string{store.StateNew}},
	{"nerdr", "In progress", []string{store.StateApproved, store.StateSent}},
	{"watching", "Merged, watching", []string{store.StateWatching}},
	{"fixed", "Fixed", []string{store.StateMerged}},
	{"handled", "Handled manually", []string{store.StateHandled}},
	{"dismissed", "Dismissed", []string{store.StateDismissed}},
	{"other", "Not a code bug", []string{store.StateOther}},
	{"suppressed", "Do not fix", []string{store.StateSuppressed}},
}

const (
	// maxAnalyzed is how many errors an analysis is given at most: what a
	// model can still weigh against each other.
	maxAnalyzed = 200
	// analysisTime is how long one may take: a large model thinks for minutes.
	analysisTime = 20 * time.Minute
)

// AnalysisAgent gives the agent and the model analyses are run with, and
// why they cannot be, if they cannot. That triage is turned off in the
// settings is no hindrance: a person asks for an analysis, or has set
// when it runs.
func (e *Engine) AnalysisAgent() (agent, model string, err error) {
	set, err := e.Store.SettingsStrict(map[string]string{KeyAnalysisAgent: "", KeyAnalysisModel: "", KeyTriageAgent: triage.DefaultAgent})
	if err != nil {
		return "", "", err
	}
	agent, model = cmp.Or(set[KeyAnalysisAgent], set[KeyTriageAgent]), set[KeyAnalysisModel]
	if e.Analyst == nil {
		return agent, model, errors.New("agents are disabled via -no-triage")
	}
	return agent, model, triage.Permitted(agent, e.AllowTriageAgents)
}

// AskAnalysis queues an analysis of the errors in the lists named, seen
// in the last days, of one source or with 0 of all.
func (e *Engine) AskAnalysis(sourceID int64, days int, lists []string) (int64, error) {
	return e.askAnalysis(sourceID, days, lists, false)
}

func (e *Engine) askAnalysis(sourceID int64, days int, lists []string, scheduled bool) (int64, error) {
	if _, _, err := e.AnalysisAgent(); err != nil {
		return 0, err
	}
	if days < 1 || days > store.MaxTrendDays {
		return 0, fmt.Errorf("the period must be between 1 and %d days", store.MaxTrendDays)
	}
	if sourceID != 0 {
		if _, err := e.Store.Source(sourceID); err != nil {
			return 0, errors.New("the source no longer exists")
		}
	}
	var keys []string
	for _, l := range Lists {
		if slices.Contains(lists, l.Key) {
			keys = append(keys, l.Key)
		}
	}
	if len(keys) == 0 {
		return 0, errors.New("choose at least one list to analyze")
	}
	return e.Store.AskAnalysis(sourceID, days, keys, scheduled)
}

// StopAnalysis ends the analysis that waits or runs, and its agent.
func (e *Engine) StopAnalysis(id int64) error {
	e.analystMu.Lock()
	defer e.analystMu.Unlock()
	if err := e.Store.StopAnalysis(id, "stopped by a user"); err != nil {
		return err
	}
	if e.analyzing == id {
		e.stopAnalyst()
	}
	return nil
}

// DeleteSource deletes a source, and with it the analyses and closer looks
// that had errors of it: one that runs is stopped, since no one could stop it after.
func (e *Engine) DeleteSource(id int64) error {
	e.analystMu.Lock()
	defer e.analystMu.Unlock()
	if err := e.Store.DeleteSource(id); err != nil {
		return err
	}
	if e.analyzing != 0 {
		if _, err := e.Store.Analysis(e.analyzing); errors.Is(err, sql.ErrNoRows) {
			e.stopAnalyst()
		}
	}
	e.stopGoneDig()
	return nil
}

// pickErrors gives the errors an analysis is to look at, and how many
// there was no room for. Which sources they are of is written down before
// any of those can be deleted.
func (e *Engine) pickErrors(a store.Analysis, states []string) ([]store.Trend, int, error) {
	e.analystMu.Lock()
	defer e.analystMu.Unlock()
	trends, err := e.Store.Trends(states, a.SourceID, a.Days)
	if err != nil {
		return nil, 0, err
	}
	// With no room for all, those that came back or are fatal go before
	// the ones seen on the most days: once can be enough.
	slices.SortStableFunc(trends, func(x, y store.Trend) int { return rank(x) - rank(y) })
	left := max(0, len(trends)-maxAnalyzed)
	trends = trends[:len(trends)-left]
	var sources []int64
	for _, t := range trends {
		if !slices.Contains(sources, t.SourceID) {
			sources = append(sources, t.SourceID)
		}
	}
	return trends, left, e.Store.AnalysisOf(a.ID, sources)
}

// analyze runs the analysis that waits, if one does.
func (e *Engine) analyze(ctx context.Context) {
	run, cancel := context.WithTimeout(ctx, analysisTime)
	defer cancel()
	agent, model, blocked := e.AnalysisAgent()
	e.analystMu.Lock()
	a, err := e.Store.BeginAnalysis(strings.TrimSpace(agent + " " + model))
	if err == nil {
		e.analyzing, e.stopAnalyst = a.ID, cancel
	}
	e.analystMu.Unlock()
	defer func() {
		e.analystMu.Lock()
		e.analyzing, e.stopAnalyst = 0, nil
		e.analystMu.Unlock()
	}()
	if errors.Is(err, sql.ErrNoRows) {
		return
	} else if err != nil {
		e.Log.Error("analysis: could not be begun", "err", err)
		return
	}
	var asked store.Leave
	if err = blocked; err == nil {
		asked, err = e.analyzeOne(run, &a, agent, model)
	}
	if ctx.Err() != nil {
		return // the program stops: it is said at the next start
	}
	a.State = store.AnalysisDone
	if err != nil {
		a.State, a.Error = store.AnalysisFailed, logs.Redact(err.Error()) // it can quote what the agent printed
		e.Log.Warn("analysis", "id", a.ID, "err", a.Error)
	}
	// Under the lock: one stopped, or whose source is deleted, does nothing
	// after that.
	e.analystMu.Lock()
	defer e.analystMu.Unlock()
	if a.Scheduled && a.State == store.AnalysisDone {
		err := e.Store.EndAnalysisActing(a, e.leave(asked))
		if err == nil {
			return
		}
		// Nothing was done, then: what it found is still worth reading.
		e.Log.Error("analysis: nothing could be done about its findings", "id", a.ID, "err", err)
	}
	if err := e.Store.EndAnalysis(a); err != nil {
		e.Log.Error("analysis: the result could not be written", "id", a.ID, "err", err)
	}
}

// leave is what a scheduled analysis may do about its findings, now that
// its answer is there: what it was let when the agent was asked, which was
// then told to be sure, and still is. A person may have turned it off since.
func (e *Engine) leave(asked store.Leave) store.Leave {
	x, err := e.AnalysisSchedule()
	if err != nil {
		e.Log.Error("analysis: nothing is done about its findings", "err", err)
		return store.Leave{}
	}
	asked.Combine = asked.Combine && x.Every > 0 && x.Combine
	asked.Raise = asked.Raise && x.Every > 0 && x.Raise
	return asked
}

func (e *Engine) analyzeOne(ctx context.Context, a *store.Analysis, agent, model string) (asked store.Leave, err error) {
	var states []string
	list := map[string]string{} // state → the list it is in
	for _, l := range Lists {
		if slices.Contains(a.Views, l.Key) {
			states = append(states, l.States...)
		}
		for _, st := range l.States {
			list[st] = l.Label
		}
	}
	trends, left, err := e.pickErrors(*a, states)
	if err != nil {
		return asked, err
	}
	if len(trends) == 0 {
		a.Summary = "No issues in these lists were seen in the period."
		return asked, nil
	}
	in := triage.AnalysisInput{Days: a.Days, LeftOut: left}
	if a.Scheduled {
		x, err := e.AnalysisSchedule()
		if err != nil {
			return asked, err
		}
		in.Combines, in.Raises = x.Every > 0 && x.Combine, x.Every > 0 && x.Raise
		asked = store.Leave{Combine: in.Combines, Raise: in.Raises, Was: map[int64]store.Incident{}}
		for _, t := range trends {
			asked.Was[t.ID] = t.Incident
		}
	}
	ids := make([]int64, len(trends))
	for i, t := range trends {
		ids[i] = t.ID
	}
	samples := e.Store.SamplesOf(ids)
	for _, t := range trends {
		x := errorOf(t, list[t.State])
		if s := samples[t.ID]; len(s) > 0 {
			x.Message = cmp.Or(s[0].Message, s[0].Text)
		}
		in.Errors = append(in.Errors, x)
	}
	in.Guide = e.Store.Setting(KeyTriageGuide, "")
	if src, err := e.Store.Source(a.SourceID); err == nil {
		in.Guide = strings.TrimSpace(in.Guide + "\n\n" + src.TriageGuide)
	}
	a.Errors, a.LeftOut = len(in.Errors), in.LeftOut
	// As with triage, an answer not of the form asked for is asked for
	// once more.
	var res triage.AnalysisResult
	for range 2 {
		res, err = e.Analyst.Analyze(ctx, agent, model, in)
		a.In, a.Out = a.In+res.In, a.Out+res.Out
		if err != nil {
			return asked, err
		}
		if res.Invalid == "" {
			break
		}
		in.Again = true
	}
	if res.Invalid != "" {
		return asked, errors.New(res.Invalid)
	}
	// What the agent wrote it wrote from log text, with its secrets
	// removed; one with tools may have read more.
	a.Summary = logs.Redact(res.Summary)
	for _, f := range res.Findings {
		a.Findings = append(a.Findings, store.Finding{Kind: f.Kind, Severity: f.Severity, Title: logs.Redact(f.Title), Reason: logs.Redact(f.Reason), Action: logs.Redact(f.Action), Errors: f.Errors})
	}
	return asked, nil
}

func rank(t store.Trend) int {
	if t.Regression || t.Level == "fatal" {
		return 0
	}
	return 1
}

const (
	MaxJoinedShown  = 5
	maxJoinedSample = 2000
	maxJoinedLine   = 200 // of one listed without a sample
)

// joined is what a task says of the errors combined with inc, and of more,
// which are being combined with it. All of it is from the logs, and stands
// with the rest of them.
func (e *Engine) joined(inc store.Incident, more []store.Incident, room *int) string {
	var others []store.Incident
	for _, x := range append([]store.Incident{inc}, more...) {
		if x.ID != inc.ID {
			others = append(others, x)
		}
		if x.Joined == 0 {
			continue
		}
		under, err := e.Store.JoinedTo(x.ID)
		if err != nil {
			e.Log.Warn("the combined errors could not be read", "incident", x.ID, "err", err)
			continue
		}
		others = append(others, under...)
	}
	if len(others) == 0 {
		return ""
	}
	return fmt.Sprintf("\n%d other errors were found to have the same cause. The fix should end them too:\n", len(others)) + e.alsoSeen(others, room)
}

// alsoSeen lists errors in a task, as many of them with a sample each as
// room says the task has left, which it takes them from.
func (e *Engine) alsoSeen(others []store.Incident, room *int) string {
	var b strings.Builder
	short := false
	for _, o := range others {
		if *room == 0 {
			if !short {
				b.WriteString("\nWithout samples:\n")
				short = true
			}
			line := []rune(strings.Join(strings.Fields(o.Template), " "))
			if len(line) > maxJoinedLine {
				line = append(line[:maxJoinedLine], '…')
			}
			fmt.Fprintf(&b, "- error #%d, service %s, %d times: %s\n", o.ID, o.Service, o.Count, string(line))
			continue
		}
		*room--
		fmt.Fprintf(&b, "\nAlso seen as (error #%d, service %s, %d times): %s\n", o.ID, o.Service, o.Count, o.Template)
		if s, _ := e.Store.Samples(o.ID); len(s) > 0 {
			text := []rune(s[0].Text)
			if len(text) > maxJoinedSample {
				text = append(text[:maxJoinedSample], []rune("\n… (cut)")...)
			}
			fmt.Fprintf(&b, "Sample (%s):\n%s\n", fmtTime(s[0].TS), string(text))
		}
	}
	return b.String()
}
