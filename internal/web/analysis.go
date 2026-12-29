package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

var findingLabels = map[string]string{triage.SameCause: "Same cause", triage.Persistent: "Over time", triage.Misplaced: "Possibly misjudged", triage.Other: "Worth knowing"}

// analysisDays are the periods to choose from.
var analysisDays = []int{7, 14, 30, store.MaxTrendDays}

const (
	defaultAnalysisDays = 30
	recurringShown      = 10
)

// findingView is a finding with its errors as they are now.
type findingView struct {
	store.Finding
	Label   string
	Errors  []store.Incident
	Gone    int              // how many of them are deleted since
	Lead    int64            // the one the others would be combined into; 0 when that cannot be done
	Send    int64            // the one it would be sent to nerdr as; 0 when none of them can be sent now
	Choose  bool             // which one that is can be chosen, and not by what is combined
	Repos   map[int64]string // for each of the errors it can be sent as
	Dig     digView
	LeftOut int // how many of its errors the closer look shown had no room for
}

// analysisPage shows what fails over time, by the counts alone, and what
// an agent made of it: the analysis asked for, else the latest.
func (s *Server) analysisPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	all, err := s.Store.Analyses()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sources, err := s.Store.Sources()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	names := map[int64]string{0: "All sources"}
	for _, src := range sources {
		names[src.ID] = src.Name
	}
	// The form starts as the analysis shown was made.
	form := store.Analysis{Days: defaultAnalysisDays}
	for _, l := range engine.Lists {
		form.Views = append(form.Views, l.Key)
	}
	d := map[string]any{"All": all, "Sources": sources, "Names": names, "Lists": engine.Lists, "Days": analysisDays}
	if len(all) > 0 {
		shown := all[0]
		if want, err := strconv.ParseInt(q.Get("id"), 10, 64); err == nil {
			i := slices.IndexFunc(all, func(a store.Analysis) bool { return a.ID == want })
			if i < 0 {
				http.NotFound(w, r)
				return
			}
			shown = all[i]
		}
		form = shown
		found, seen, err := s.findingViews(r, shown)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		d["A"], d["Findings"], d["To"], d["Samples"] = shown, found, seen, engine.MaxJoinedShown
		d["Digging"] = slices.ContainsFunc(found, func(f findingView) bool { return len(f.Dig.Active) > 0 })
		d["In"] = listNames(shown.Views)
		busy := all[0].State == store.AnalysisWaiting || all[0].State == store.AnalysisRunning
		d["Busy"] = busy
	}
	d["Form"] = form
	plan, err := s.Engine.AnalysisSchedule()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	d["Plan"], d["PlanIn"], d["PlanNext"] = plan, listNames(plan.Lists), int64(0)
	if plan.Next.After(time.Now()) {
		d["PlanNext"] = plan.Next.Unix()
	}
	agent, model, why := s.Engine.AnalysisAgent()
	d["Agent"], d["Why"] = strings.TrimSpace(agent+" "+model), why

	// Not those kept away or fixed: what is still to be done something about.
	var states []string
	for _, l := range engine.Lists {
		if l.Key != "suppressed" && l.Key != "fixed" {
			states = append(states, l.States...)
		}
	}
	trends, err := s.Store.Trends(states, form.SourceID, form.Days)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	trends = trends[:min(len(trends), recurringShown)]
	if i := slices.IndexFunc(trends, func(t store.Trend) bool { return t.SeenDays < 2 }); i >= 0 {
		trends = trends[:i]
	}
	incs := make([]store.Incident, len(trends))
	for i, t := range trends {
		incs[i] = t.Incident
	}
	d["Trends"], d["Says"] = trends, messages(incs, s.samplesOf(incs))
	s.render(w, r, "analysis", "analysis", d)
}

// listNames says which lists the keys are of.
func listNames(keys []string) string {
	var out []string
	for _, l := range engine.Lists {
		if slices.Contains(keys, l.Key) {
			out = append(out, l.Label)
		}
	}
	if len(out) == len(engine.Lists) {
		return "all lists"
	}
	return strings.Join(out, ", ")
}

// findingViews gives the findings of an analysis, and what the page shows
// of where they would be sent.
func (s *Server) findingViews(r *http.Request, a store.Analysis) ([]findingView, engine.Seen, error) {
	digs, err := s.Store.Digs()
	if err != nil {
		return nil, engine.Seen{}, err
	}
	var out []findingView
	var leads []store.Incident
	for n, f := range a.Findings {
		v := findingView{Finding: f, Label: findingLabels[f.Kind]}
		joinable := 0
		for _, id := range f.Errors {
			inc, err := s.Store.Incident(id)
			if err != nil {
				v.Gone++
				continue
			}
			v.Errors = append(v.Errors, inc)
			if store.CanJoin(inc.State) {
				joinable++
			}
		}
		if f.Kind == triage.SameCause {
			for _, inc := range v.Errors {
				others := joinable
				if store.CanJoin(inc.State) {
					others--
				}
				if store.CanLead(inc.State) && others > 0 {
					v.Lead = inc.ID
					break
				}
			}
		}
		// Sent as the one the others are combined into, where they are,
		// else as the first that a person can decide on.
		sendable := 0
		for _, inc := range v.Errors {
			if !store.CanJoin(inc.State) {
				continue
			}
			if sendable++; v.Send == 0 || inc.ID == v.Lead {
				v.Send = inc.ID
			}
		}
		v.Choose = v.Lead == 0 && sendable > 1
		for _, inc := range v.Errors {
			if v.Send != 0 && (store.CanJoin(inc.State) || store.CanLead(inc.State)) {
				leads = append(leads, inc)
			}
		}
		v.Dig = s.digViewOf(store.DigForFinding(digs, a.ID, n))
		if v.Dig.Done.ID != 0 {
			for _, inc := range v.Errors {
				if !slices.Contains(v.Dig.Done.Issues, inc.ID) {
					v.LeftOut++
				}
			}
		}
		out = append(out, v)
	}
	if len(leads) == 0 {
		return out, engine.Seen{}, nil // nerdr is not asked for nothing
	}
	seen, repos := s.Engine.FindingRepos(r.Context(), leads)
	for i := range out {
		out[i].Repos = repos
	}
	return out, seen, nil
}

// digView is the closer looks at something, as a page shows them.
type digView struct {
	store.Dug
	Agent string
	Why   error // why none can be made now
}

func (s *Server) digViewOf(dug store.Dug) digView {
	agent, model, why := s.Engine.DigAgent()
	return digView{Dug: dug, Agent: strings.TrimSpace(agent + " " + model), Why: why}
}

// findingOf reads which finding an address is of, and where its page is.
func findingOf(r *http.Request) (analysis int64, n int, here string) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		n = -1
	}
	return id(r), n, fmt.Sprintf("/analysis?id=%d", id(r))
}

func (s *Server) findingDig(w http.ResponseWriter, r *http.Request) {
	a, n, here := findingOf(r)
	back(w, r, here, "Digging deeper. The result is shown with the finding.", s.Engine.DigFinding(a, n))
}

// findingSend sends a finding to nerdr: the errors ticked at it, when they
// have the same cause, are combined into the one chosen by that.
func (s *Server) findingSend(w http.ResponseWriter, r *http.Request) {
	a, n, here := findingOf(r)
	r.Body = http.MaxBytesReader(w, r.Body, maxActionForm)
	if err := r.ParseForm(); err != nil {
		back(w, r, here, "", errors.New("could not read the full form submission; nothing was sent"))
		return
	}
	lead, others := chosen(r)
	if lead == 0 {
		back(w, r, here, "", errors.New("choose the issue to send this as"))
		return
	}
	// The repos are those of the error it is sent as: chosen for another,
	// where the page could not follow the choice, they may be the wrong ones.
	if r.PostForm.Get("repos_of") != strconv.FormatInt(lead, 10) {
		back(w, r, here, "", fmt.Errorf("the repos were chosen for another issue than #%d. Nothing was sent; choose the issue again and check the repos, or approve the issue on its own page", lead))
		return
	}
	repos, err := engine.SplitRepos(strings.Join(r.PostForm["repos"], ","))
	if err == nil && len(repos) == 0 {
		err = errors.New("choose at least one repo to look into")
	}
	if err == nil {
		err = s.Engine.SendFinding(a, n, lead, others, gensOf(r), strings.Join(repos, ","), r.PostForm.Get("folder"))
	}
	if errors.Is(err, store.ErrState) || errors.Is(err, store.ErrJoinState) {
		err = errors.New("one of these issues has changed since the page was opened, or is already being handled. Nothing was sent; check the finding and try again")
	}
	back(w, r, here, fmt.Sprintf("Queued for %s as issue #%d.", s.Engine.ReceiverName(), lead), err)
}

func (s *Server) digStop(w http.ResponseWriter, r *http.Request) {
	here := "/analysis"
	if d, err := s.Store.Dig(id(r)); err == nil {
		here = fmt.Sprintf("/incident/%d", d.Issues[0])
		if d.AnalysisID != 0 { // which may be deleted by now
			if _, err := s.Store.Analysis(d.AnalysisID); err == nil {
				here = fmt.Sprintf("/analysis?id=%d", d.AnalysisID)
			}
		}
	}
	back(w, r, here, "Stopped.", s.Engine.StopDig(id(r)))
}

// chosen reads the error chosen at a finding, and the others ticked.
func chosen(r *http.Request) (lead int64, others []int64) {
	lead, _ = strconv.ParseInt(r.PostForm.Get("lead"), 10, 64)
	for _, v := range r.PostForm["id"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n != lead {
			others = append(others, n)
		}
	}
	return lead, others
}

func (s *Server) analysisStart(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	src, _ := strconv.ParseInt(r.PostForm.Get("source"), 10, 64)
	days, _ := strconv.Atoi(r.PostForm.Get("days"))
	_, err := s.Engine.AskAnalysis(src, days, r.PostForm["list"])
	back(w, r, "/analysis", "Analysis queued.", err)
}

func (s *Server) analysisStop(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/analysis", "Analysis stopped.", s.Engine.StopAnalysis(id(r)))
}

// combine puts the errors ticked at a finding into the one chosen there.
func (s *Server) combine(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	here := "/analysis"
	if n, err := strconv.ParseInt(r.PostForm.Get("analysis"), 10, 64); err == nil {
		here += "?id=" + strconv.FormatInt(n, 10)
	}
	lead, ids := chosen(r)
	if lead == 0 {
		back(w, r, here, "", errors.New("choose the issue to combine the others into"))
		return
	}
	back(w, r, here, fmt.Sprintf("%d issues combined into #%d.", len(ids), lead), s.Store.JoinSeen(lead, ids, gensOf(r)))
}

// combineMost combines the errors ticked in a list into the one of them
// that was seen most.
func (s *Server) combineMost(ids []int64, gens map[int64]int64) (int64, error) {
	var lead store.Incident
	for _, id := range ids {
		inc, err := s.Store.Incident(id)
		if err != nil {
			return 0, store.ErrJoinState
		}
		if lead.ID == 0 || inc.Count > lead.Count {
			lead = inc
		}
	}
	return lead.ID, s.Store.JoinSeen(lead.ID, ids, gens)
}

// origin is the finding a task was sent from, as a page links to it.
type origin struct {
	Title string // "" when the analysis is deleted
	URL   string
}

// originOf gives where finding n of an analysis is, if it still is.
func (s *Server) originOf(analysis int64, n int) origin {
	a, err := s.Store.Analysis(analysis)
	if err != nil || n < 0 || n >= len(a.Findings) {
		return origin{}
	}
	return origin{Title: a.Findings[n].Title, URL: fmt.Sprintf("/analysis?id=%d#finding-%d", a.ID, n)}
}

// origins gives where those of tasks that were sent from a finding come
// from, by the ID of the task.
func (s *Server) origins(tasks []store.Dispatch) map[int64]origin {
	out := map[int64]origin{}
	for _, t := range tasks {
		if t.AnalysisID != 0 {
			out[t.ID] = s.originOf(t.AnalysisID, t.Finding)
		}
	}
	return out
}
