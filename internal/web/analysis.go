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
	Label  string
	Errors []store.Incident
	Gone   int   // how many of them are deleted since
	Lead   int64 // the one the others would be combined into; 0 when that cannot be done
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
		d["A"], d["Findings"] = shown, s.findingViews(shown.Findings)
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

func (s *Server) findingViews(found []store.Finding) []findingView {
	var out []findingView
	for _, f := range found {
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
		out = append(out, v)
	}
	return out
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
	lead, _ := strconv.ParseInt(r.PostForm.Get("lead"), 10, 64)
	if lead == 0 {
		back(w, r, here, "", errors.New("choose the issue to combine the others into"))
		return
	}
	var ids []int64
	for _, v := range r.PostForm["id"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n != lead {
			ids = append(ids, n)
		}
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
