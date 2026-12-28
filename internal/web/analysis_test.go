package web

import (
	"context"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

type analyst struct{}

func (analyst) Analyze(context.Context, string, string, triage.AnalysisInput) (triage.AnalysisResult, error) {
	return triage.AnalysisResult{}, nil
}

func TestAnalysisPage(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	line := func(what string, ago time.Duration) logs.Entry {
		return logs.Entry{Time: time.Now().Add(-ago), Line: "ERROR " + what + " broke", Service: "api"}
	}
	eng.Ingest(src, []logs.Entry{line("alpha", 0), line("alpha", 30*time.Hour), line("beta", 0), line("gamma", 0)})
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	ids := map[string]int64{}
	for _, inc := range incs {
		ids[strings.Fields(inc.Template)[len(strings.Fields(inc.Template))-2]] = inc.ID
	}
	str := func(name string) string { return strconv.FormatInt(ids[name], 10) }
	h := s.Handler()
	get := func(path string, want int) string {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if body := get("/analysis", 200); !strings.Contains(body, "No analyses yet") || !strings.Contains(body, "Cannot run") || !strings.Contains(body, "2 / 30") {
		t.Fatalf("with no agent and no analysis: %s", body)
	}
	form := url.Values{"source": {"0"}, "days": {"7"}, "list": {"waiting"}}
	if loc := location(postForm(h, "/analysis", form)); !strings.Contains(loc, "err=") {
		t.Fatalf("begun with no agent: %s", loc)
	}
	eng.Analyst = analyst{}
	if loc := location(postForm(h, "/analysis", form)); strings.Contains(loc, "err=") {
		t.Fatal(loc)
	}
	if body := get("/analysis", 200); !strings.Contains(body, "Analysis queued") || !strings.Contains(body, "location.reload") {
		t.Fatal("the page does not say that it waits")
	}
	a, err := st.BeginAnalysis("claude")
	if err != nil {
		t.Fatal(err)
	}
	a.State, a.Summary = store.AnalysisDone, "All <b>bad</b>"
	a.Findings = []store.Finding{{Kind: triage.SameCause, Severity: "high", Title: "One bug", Reason: "r", Errors: []int64{ids["alpha"], ids["beta"], 999}}}
	if err := st.EndAnalysis(a); err != nil {
		t.Fatal(err)
	}
	body := get("/analysis", 200)
	for _, want := range []string{"All &lt;b&gt;bad", "One bug", "Combine selected", "1 of these issues have been deleted"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not have %q", want)
		}
	}
	get("/analysis?id=99", 404)

	if loc := location(postForm(h, "/incidents/combine", url.Values{"analysis": {"1"}, "lead": {str("alpha")}, "id": {str("alpha"), str("beta")}})); loc != "/analysis?id=1&msg=1 issues combined into #"+str("alpha")+"." {
		t.Fatal(loc)
	}
	if body := get("/analysis?id=1", 200); strings.Contains(body, "Combine selected") || !strings.Contains(body, "Combined into #") {
		t.Error("the finding still offers to combine what is combined")
	}
	if body := get("/incident/"+str("alpha"), 200); !strings.Contains(body, "Combined issues") || !strings.Contains(body, "/incident/"+str("beta")+"/separate") {
		t.Error("the page does not show what is combined with it")
	}
	if body := get("/incident/"+str("beta"), 200); !strings.Contains(body, "Combined into") || strings.Contains(body, "Approve and send") {
		t.Error("the combined error can be decided on by itself")
	}
	if body := get("/?view=waiting", 200); !strings.Contains(body, "+1 combined") {
		t.Error("the list does not say that one stands for another")
	}
	postForm(h, "/incident/"+str("beta")+"/separate", nil)
	if inc, _ := st.Incident(ids["beta"]); inc.State != store.StateNew {
		t.Errorf("separated: %s", inc.State)
	}
	// By its number, and many from the list, into the one seen most.
	if loc := location(postForm(h, "/incident/"+str("beta")+"/combine", url.Values{"lead": {"x"}})); !strings.Contains(loc, "err=") {
		t.Error(loc)
	}
	if loc := location(postForm(h, "/incident/"+str("beta")+"/combine", url.Values{"lead": {"#" + str("gamma")}})); !strings.HasPrefix(loc, "/incident/"+str("gamma")+"?msg") {
		t.Error(loc)
	}
	// Beta is under gamma since the old list was made, and a finding too.
	many := url.Values{"action": {"combine"}, "here": {"view=waiting"}, "lead": {str("alpha")}, "id": {str("gamma"), str("alpha")}}
	for _, gen := range []string{"0", "-2", "x"} {
		many["gen"] = []string{str("gamma") + ":" + gen}
		for _, path := range []string{"/incidents/bulk", "/incidents/combine"} {
			if loc := location(postForm(h, path, many)); !strings.Contains(loc, "Nothing was combined") {
				t.Errorf("%s from an old page, gen %s: %s", path, gen, loc)
			}
		}
		if loc := location(postForm(h, "/incident/"+str("gamma")+"/combine", url.Values{"lead": {str("alpha")}, "gen": {gen}})); !strings.Contains(loc, "Nothing was combined") {
			t.Errorf("from its old page, gen %s: %s", gen, loc)
		}
	}
	many["gen"] = nil
	for _, name := range []string{"gamma", "alpha"} {
		inc, _ := st.Incident(ids[name])
		many.Add("gen", str(name)+":"+strconv.FormatInt(inc.Gen, 10))
	}
	postForm(h, "/incidents/bulk", many)
	if inc, _ := st.Incident(ids["gamma"]); inc.Joined != 2 || inc.Count != 4 {
		t.Errorf("combined from the list: %+v", inc)
	}
}

func TestAnalysisAgentSetting(t *testing.T) {
	s, _, _ := newServer(t)
	form := url.Values{}
	for _, k := range settingKeys {
		form.Set(k, settingDefaults[k])
	}
	form.Set(engine.KeyAnalysisAgent, "codex")
	if _, err := s.checkSettings(form); fieldOf(err) != engine.KeyAnalysisAgent {
		t.Errorf("an agent with tools was taken: %v", err)
	}
	form.Set(engine.KeyAnalysisAgent, "copilot")
	form.Set(engine.KeyAnalysisModel, "big")
	if v, err := s.checkSettings(form); err != nil || v[engine.KeyAnalysisAgent] != "copilot" || v[engine.KeyAnalysisModel] != "big" {
		t.Error(v, err)
	}
}

func TestScheduleSettings(t *testing.T) {
	s, st, eng := newServer(t)
	eng.Analyst = analyst{}
	h := s.Handler()
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return w.Body.String()
	}
	if body := get("/analysis"); !strings.Contains(body, "Set up a schedule") {
		t.Error("the page does not say that it can run by itself")
	}
	if body := get("/settings"); strings.Count(body, `name="analysis_list" value="`) != len(engine.Lists) || !strings.Contains(body, `value="manual" checked`) || strings.Contains(body, `value="dismissed" checked`) {
		t.Error("the lists are not in the settings")
	}
	form := url.Values{}
	for _, k := range settingKeys {
		form.Set(k, settingDefaults[k])
	}
	form.Set(engine.KeyAnalysisEvery, "7")
	form.Set(engine.KeyAnalysisDays, "90")
	form.Set(engine.KeyAnalysisCombine, "1")
	if _, err := s.checkSettings(form); fieldOf(err) != engine.KeyAnalysisLists {
		t.Errorf("a schedule for no lists: %v", err)
	}
	form["analysis_list"] = []string{"manual", "nothing", "errors"}
	v, err := s.checkSettings(form)
	if err != nil || v[engine.KeyAnalysisLists] != "errors,manual" || v[engine.KeyAnalysisRaise] != "0" {
		t.Fatal(v, err)
	}
	st.SetSettings(v)
	if body := get("/analysis"); !strings.Contains(body, "Runs every 7 days on Needs review, Needs manual action, last 90 days") || !strings.Contains(body, "Combines waiting") {
		t.Error("the page does not say when it runs")
	}
	// With it on, a setup file can be read, and leaves it as it is.
	if p, err := s.planSetup(SetupFile{Settings: map[string]string{engine.KeyTriageDaily: "7"}}); err != nil {
		t.Errorf("no setup file can be read: %v, %+v", err, p)
	}
	// A setup file does not turn it on elsewhere.
	for _, k := range []string{engine.KeyAnalysisEvery, engine.KeyAnalysisCombine, engine.KeyAnalysisRaise} {
		if slices.Contains(portable, k) {
			t.Error(k, "is in the setup file")
		}
	}
}

// A page made before another error was combined into the one it shows
// rejects neither.
func TestOldPageRejectsNothingUnseen(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"}, {Time: time.Now(), Line: "ERROR beta broke", Service: "api"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 9, 0)
	a, b := incs[0], incs[1]
	h := s.Handler()
	page := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	n, gen := strconv.FormatInt(a.ID, 10), strconv.FormatInt(a.Gen, 10)
	if !strings.Contains(page("/incident/"+n), `name="gen" value="`+gen+`"`) || !strings.Contains(page("/?view=waiting"), `name="gen" value="`+n+`:`+gen+`"`) {
		t.Fatal("the pages do not say what they show")
	}
	if err := st.Join(a.ID, []int64{b.ID}); err != nil {
		t.Fatal(err)
	}
	if loc := location(postForm(h, "/incident/"+n+"/reject", url.Values{"gen": {gen}, "scope": {"all"}, "days": {"0"}})); !strings.Contains(loc, "err=") {
		t.Error(loc)
	}
	was := func(what, state string) {
		t.Helper()
		if x, _ := st.Incident(a.ID); x.State != state {
			t.Errorf("%s from an old page: %s", what, x.State)
		}
	}
	eng.Nerdr = reposNerdr{"api"}
	for _, state := range []string{store.StateProposed, store.StateManual} {
		if err := st.SetState(a.ID, state, store.StateNew, store.StateProposed); err != nil {
			t.Fatal(err)
		}
		for _, old := range []url.Values{{"gen": {gen}}, {}} {
			old.Set("repos", "api")
			for _, act := range []string{"resolve", "dismiss", "handled", "approve", "retriage"} {
				if loc := location(postForm(h, "/incident/"+n+"/"+act, old)); !strings.Contains(loc, "state has already changed") {
					t.Errorf("%s: %s", act, loc)
				}
				was(act, state)
			}
		}
		for _, act := range []string{"resolve", "dismiss", "handled", "retriage", "reject"} {
			for _, old := range []string{gen, "-2"} {
				postForm(h, "/incidents/bulk", url.Values{"action": {act}, "here": {"view=errors"}, "id": {n}, "gen": {n + ":" + old}})
				was("many: "+act+" at "+old, state)
			}
		}
	}
	list := url.Values{"action": {"reject"}, "here": {"view=waiting"}, "id": {n}, "gen": {n + ":" + gen}}
	postForm(h, "/incidents/bulk", list)
	if rules, _ := st.Rules(0); len(rules) != 0 {
		t.Fatalf("rejected: %+v", rules)
	}
	now, _ := st.Incident(a.ID)
	list.Set("gen", n+":"+strconv.FormatInt(now.Gen, 10))
	postForm(h, "/incidents/bulk", list)
	if rules, _ := st.Rules(0); len(rules) != 1 {
		t.Error("not rejected as it is shown now")
	}
	// As they are shown, each is done.
	for i, c := range [][2]string{{"resolve", store.StateMerged}, {"dismiss", store.StateDismissed}, {"handled", store.StateHandled}, {"retriage", store.StateNew}, {"approve", store.StateApproved}} {
		eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR " + strings.Repeat("x", i+4) + "yz failed", Service: "api"}})
		incs, _ := st.Incidents([]string{store.StateNew}, 9, 0)
		x := incs[0]
		st.SetState(x.ID, store.StateManual, store.StateNew)
		x, _ = st.Incident(x.ID)
		loc := location(postForm(h, "/incident/"+strconv.FormatInt(x.ID, 10)+"/"+c[0], url.Values{"gen": {strconv.FormatInt(x.Gen, 10)}, "repos": {"api"}}))
		if x, _ = st.Incident(x.ID); x.State != c[1] {
			t.Errorf("%s: %s, %s", c[0], x.State, loc)
		}
	}
}
