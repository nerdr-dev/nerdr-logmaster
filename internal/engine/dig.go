package engine

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// Settings of the closer look a person asks for: at one error, or at
// those of one finding, with their whole samples. It is for the best
// agent and model there is, as few are run and each has to think.
const (
	KeyDigAgent = "dig_agent" // "": the one of the analysis, with its model unless another is set
	KeyDigModel = "dig_model" // "": the agent's own, or with no agent set the one of the analysis
)

const (
	digDays = 30
	// maxDug is how many errors one closer look is given at most.
	maxDug = 20
)

// Digger looks closely at a few errors. *triage.CLI is one.
type Digger interface {
	Dig(ctx context.Context, agent, model string, in triage.DigInput) (triage.DigResult, error)
}

// DigAgent gives the agent and the model a closer look is made with, and
// why it cannot be, if it cannot.
func (e *Engine) DigAgent() (agent, model string, err error) {
	set, err := e.Store.SettingsStrict(map[string]string{KeyDigAgent: "", KeyDigModel: "", KeyAnalysisAgent: "", KeyAnalysisModel: "", KeyTriageAgent: triage.DefaultAgent})
	if err != nil {
		return "", "", err
	}
	agent, model = set[KeyDigAgent], set[KeyDigModel]
	if agent == "" {
		agent, model = cmp.Or(set[KeyAnalysisAgent], set[KeyTriageAgent]), cmp.Or(model, set[KeyAnalysisModel])
	}
	if e.Digger == nil {
		return agent, model, errors.New("agents are disabled via -no-triage")
	}
	return agent, model, triage.Permitted(agent, e.AllowTriageAgents)
}

// DigIssue queues a closer look at one error, and at those combined into it.
func (e *Engine) DigIssue(id int64) error {
	if _, _, err := e.DigAgent(); err != nil {
		return err
	}
	_, err := e.Store.AskDig([]int64{id}, 0, 0)
	return err
}

// DigFinding queues a closer look at the errors of a finding, together: at
// the first maxDug of them, so that none is said to have been looked at
// that there was no room for.
func (e *Engine) DigFinding(analysisID int64, n int) error {
	if _, _, err := e.DigAgent(); err != nil {
		return err
	}
	f, err := e.finding(analysisID, n)
	if err != nil {
		return err
	}
	var ids []int64
	for _, id := range f.Errors {
		if _, err := e.Store.Incident(id); err == nil {
			ids = append(ids, id)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if len(ids) == 0 {
		return errors.New("the issues of this finding have been deleted")
	}
	_, err = e.Store.AskDig(ids[:min(len(ids), maxDug)], analysisID, n)
	return err
}

// finding gives finding n, from 0, of an analysis.
func (e *Engine) finding(analysisID int64, n int) (store.Finding, error) {
	a, err := e.Store.Analysis(analysisID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (n < 0 || n >= len(a.Findings)) {
		return store.Finding{}, errors.New("this finding no longer exists")
	} else if err != nil {
		return store.Finding{}, err
	}
	return a.Findings[n], nil
}

// StopDig ends a closer look that waits or runs, and its agent.
func (e *Engine) StopDig(id int64) error {
	e.analystMu.Lock()
	defer e.analystMu.Unlock()
	if err := e.Store.StopDig(id, "stopped by a user"); err != nil {
		return err
	}
	if e.digging == id {
		e.stopDigger()
	}
	return nil
}

// dig makes the closer look that has waited longest, if one waits.
func (e *Engine) dig(ctx context.Context) {
	run, cancel := context.WithTimeout(ctx, analysisTime)
	defer cancel()
	agent, model, blocked := e.DigAgent()
	e.analystMu.Lock()
	d, err := e.Store.BeginDig(strings.TrimSpace(agent + " " + model))
	if err == nil {
		e.digging, e.stopDigger = d.ID, cancel
	}
	e.analystMu.Unlock()
	defer func() {
		e.analystMu.Lock()
		e.digging, e.stopDigger = 0, nil
		e.analystMu.Unlock()
	}()
	if errors.Is(err, sql.ErrNoRows) {
		return
	} else if err != nil {
		e.Log.Error("closer look: could not be begun", "err", err)
		return
	}
	if err = blocked; err == nil {
		err = e.digOne(run, &d, agent, model)
	}
	if ctx.Err() != nil {
		return // the program stops: it is said at the next start
	}
	d.State = store.AnalysisDone
	if err != nil {
		d.State, d.Error = store.AnalysisFailed, logs.Redact(err.Error()) // it can quote what the agent printed
		e.Log.Warn("closer look", "id", d.ID, "err", d.Error)
	}
	if err := e.Store.EndDig(d); err != nil {
		e.Log.Error("closer look: the result could not be written", "id", d.ID, "err", err)
	}
}

func (e *Engine) digOne(ctx context.Context, d *store.Dig, agent, model string) error {
	in := triage.DigInput{Days: digDays}
	var ids []int64
	add := func(id int64) {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range d.Issues {
		add(id)
	}
	if d.AnalysisID != 0 {
		// The analysis may be gone by now: the errors are looked at all the same.
		if f, err := e.finding(d.AnalysisID, d.Finding); err == nil {
			in.Finding = &triage.Finding{Kind: f.Kind, Title: f.Title, Reason: f.Reason, Action: f.Action}
			for _, id := range f.Errors { // those there was no room for are counted
				if _, err := e.Store.Incident(id); err == nil {
					add(id)
				}
			}
		}
	}
	// Those combined into one are looked at with it.
	for _, id := range d.Issues {
		under, err := e.Store.JoinedTo(id)
		if err != nil {
			return err
		}
		for _, u := range under {
			add(u.ID)
		}
	}
	in.LeftOut = max(0, len(ids)-maxDug)
	trends, err := e.Store.TrendsOf(ids[:len(ids)-in.LeftOut], digDays)
	if err != nil {
		return err
	}
	if len(trends) == 0 {
		return errors.New("the issues have been deleted")
	}
	guides, sources := []string{e.Store.Setting(KeyTriageGuide, "")}, map[int64]bool{}
	samples := 1 // of each: the fewer errors, the more of them
	if len(trends) == 1 {
		samples = 3
	} else if len(trends) <= 4 {
		samples = 2
	}
	for _, t := range trends {
		if !sources[t.SourceID] {
			sources[t.SourceID] = true
			if src, err := e.Store.Source(t.SourceID); err == nil && strings.TrimSpace(src.TriageGuide) != "" {
				guides = append(guides, "For source "+src.Name+":\n"+src.TriageGuide)
			}
		}
		x := triage.DigIssue{AnalysisError: errorOf(t, listOfState(t.State))}
		kept, err := e.Store.Samples(t.ID)
		if err != nil {
			return err
		}
		for i, s := range kept[:min(len(kept), samples)] {
			one := triage.DigSample{At: fmtTime(s.TS), Text: s.Text}
			if i == 0 {
				one.Context = s.Context
			}
			x.Samples = append(x.Samples, one)
		}
		in.Issues = append(in.Issues, x)
	}
	in.Guide = strings.TrimSpace(strings.Join(guides, "\n\n"))
	// As with triage, an answer not of the form asked for is asked for
	// once more.
	var res triage.DigResult
	for range 2 {
		res, err = e.Digger.Dig(ctx, agent, model, in)
		d.In, d.Out = d.In+res.In, d.Out+res.Out
		if err != nil {
			return err
		}
		if res.Invalid == "" {
			break
		}
		in.Again = true
	}
	if res.Invalid != "" {
		return errors.New(res.Invalid)
	}
	d.Found = store.DigFound{Summary: logs.Redact(res.Summary), Cause: logs.Redact(res.Cause), Evidence: logs.Redact(res.Evidence),
		Action: logs.Redact(res.Action), Confidence: res.Confidence, Verdict: res.Verdict}
	return nil
}

// listOfState says which list an error in state is in, in words.
func listOfState(state string) string {
	for _, l := range Lists {
		if slices.Contains(l.States, state) {
			return l.Label
		}
	}
	return "Combined into another"
}

// errorOf is an error as an agent is given it, but its latest message.
func errorOf(t store.Trend, list string) triage.AnalysisError {
	return triage.AnalysisError{ID: t.ID, Source: t.SourceName, Service: t.Service, Level: t.Level, List: list, Verdict: cmp.Or(t.Verdict, "not yet"),
		Title: t.Title, Reason: t.Reason, Template: t.Template, First: fmtTime(t.FirstSeen), Last: fmtTime(t.LastSeen), Total: t.Count,
		Daily: t.Days, SeenDays: t.SeenDays, InPeriod: t.InPeriod, Regression: t.Regression, Attempts: t.Attempts, Handled: t.Handled, Joined: t.Joined}
}

// stopGoneDig stops the agent of a closer look that was deleted while it
// ran, since no one could stop it after. analystMu is held.
func (e *Engine) stopGoneDig() {
	if e.digging == 0 {
		return
	}
	if _, err := e.Store.Dig(e.digging); errors.Is(err, sql.ErrNoRows) {
		e.stopDigger()
	}
}

// prune deletes what is old, and stops a closer look at any of it.
func (e *Engine) prune() (gone int64, err error) {
	e.analystMu.Lock()
	defer e.analystMu.Unlock()
	gone, err = e.Store.PruneBy(KeyRetainDays)
	e.stopGoneDig()
	return gone, err
}

// dugText is what a task says of the last closer look at an error, or at
// the finding it is made from: the one the page it is sent from shows. An
// agent wrote it from log text: it stands among the log data.
func (e *Engine) dugText(id int64, found *fromFinding) string {
	digs, err := e.Store.Digs()
	if err != nil {
		e.Log.Warn("the closer looks could not be read", "incident", id, "err", err)
		return ""
	}
	dug, of := store.DigFor(digs, id), ""
	if found != nil {
		dug = store.DigForFinding(digs, found.analysis, found.n)
	}
	d := dug.Done
	if d.ID == 0 {
		return ""
	}
	if len(d.Issues) > 1 || d.Issues[0] != id {
		nums := make([]string, len(d.Issues))
		for i, n := range d.Issues {
			nums[i] = fmt.Sprintf("#%d", n)
		}
		of = " at issues " + strings.Join(nums, ", ")
	}
	return fmt.Sprintf("\nA closer look"+of+" by an agent that saw the logs, but not the code (%s, confidence: %s):\n%s\nLikely cause: %s\nEvidence: %s\nSuggested next step: %s\n",
		fmtTime(d.Ended), d.Found.Confidence, d.Found.Summary, d.Found.Cause, d.Found.Evidence, d.Found.Action)
}

// fromFinding is what a task has of the finding it is made from.
type fromFinding struct {
	store.Finding
	analysis int64 // whose finding it is, and which of them, from 0
	n        int
	combine  []store.Incident // the errors combined into the one it is sent as, as it is sent
	related  []store.Incident // the others it names, which stay as they are
}

// SendFinding sends all that is known of a finding to nerdr, to be looked
// into in the code. It goes as the task of one of its errors, lead, which
// is approved by it and followed as any other. The errors of others, for
// a finding of errors with the same cause, are combined into lead by it.
// gens says what the errors were on the page it was sent from, and folder
// which nerdr its repos were of.
func (e *Engine) SendFinding(analysisID int64, n int, lead int64, others []int64, gens map[int64]int64, repos, folder string) error {
	f, err := e.finding(analysisID, n)
	if err != nil {
		return err
	}
	if len(others) > 0 && f.Kind != triage.SameCause {
		return errors.New("only issues with the same cause are combined")
	}
	for _, id := range append([]int64{lead}, others...) {
		if !slices.Contains(f.Errors, id) {
			return fmt.Errorf("issue #%d is not part of this finding", id)
		}
	}
	with := fromFinding{Finding: f, analysis: analysisID, n: n}
	for _, id := range f.Errors {
		if id == lead {
			continue
		}
		inc, err := e.Store.Incident(id)
		if errors.Is(err, sql.ErrNoRows) {
			if slices.Contains(others, id) {
				return store.ErrJoinState // it was chosen: nothing is sent without it
			}
			continue
		} else if err != nil {
			return err
		}
		switch {
		case slices.Contains(others, id):
			with.combine = append(with.combine, inc)
		case inc.JoinedTo != lead && !slices.Contains(others, inc.JoinedTo): // one that is under it, or comes with one combined now, is told of as that
			with.related = append(with.related, inc)
		}
	}
	return e.approveIn(lead, store.GenOf(gens, lead), "user", "", repos, store.ShortSlug(f.Title), nil, &folder, &with, gens)
}

// FindingRepos gives what a page shows of where findings would be sent,
// with the repos for each of the errors they can be sent as. All of it
// is of the same receiver.
func (e *Engine) FindingRepos(ctx context.Context, leads []store.Incident) (Seen, map[int64]string) {
	e.nerdrMu.Lock()
	defer e.nerdrMu.Unlock()
	s, known := e.receiverSeen(ctx)
	repos := map[int64]string{}
	for _, inc := range leads {
		src, err := e.Store.Source(inc.SourceID)
		if err != nil {
			continue
		}
		of, _ := reposAmong(inc, src, func() []string { return known })
		repos[inc.ID] = strings.Join(of, ", ")
	}
	return s, repos
}

// receiverSeen is what Seen has of the receiver alone, and the repos to go
// by: those nerdr said last when it does not answer. nerdrMu is held.
func (e *Engine) receiverSeen(ctx context.Context) (Seen, []string) {
	s := Seen{Folder: e.folderNow(), To: "nerdr", CanSend: e.NerdrSet()}
	if strings.HasPrefix(s.Folder, nerdr.FilesPrefix) {
		s.To = "task folder"
	}
	known, said := e.reposNow(ctx)
	if s.Said = said; said {
		s.Known = known
	}
	return s, known
}

// findingText is the part of a task that says where it comes from; what
// the finding says is among the log data.
const findingText = `

This was pointed out by an analysis of many errors over time. The analysis has read the logs only, not the code. Look into it before you change anything: check in the code whether what it says holds, and whether the errors it names have one cause. If they do not, fix the one this task is about, and say in the pull request what you found of the others.`

func (f *fromFinding) data() string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nWhat the analysis found: %s\nWhy: %s\n", f.Title, f.Reason)
	if f.Action != "" {
		fmt.Fprintf(&b, "Suggested next step: %s\n", f.Action)
	}
	return b.String()
}
