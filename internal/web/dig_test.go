package web

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

type digger struct{}

func (digger) Dig(context.Context, string, string, triage.DigInput) (triage.DigResult, error) {
	return triage.DigResult{}, nil
}

func TestDigAndSendFromPages(t *testing.T) {
	s, st, eng := newServer(t)
	eng.Nerdr = reposNerdr{"api", "web"}
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"}})
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR beta broke", Service: "web"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	a, b := incs[0], incs[1]
	if a.Service != "api" {
		a, b = b, a
	}
	str := func(n int64) string { return strconv.FormatInt(n, 10) }
	h := s.Handler()
	get := func(path string) string {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	issue := "/incident/" + str(a.ID)
	if body := get("/?view=waiting"); strings.Contains(body, "Dig deeper") {
		t.Error("the list offers what cannot be run")
	}
	if loc := location(postForm(h, issue+"/dig", nil)); !strings.Contains(loc, "err=") {
		t.Error(loc)
	}
	eng.Digger = digger{}
	if body := get("/?view=waiting"); strings.Count(body, `formaction="/incident/`) != 2 {
		t.Error("not each issue in the list can be looked into")
	}
	if loc := location(postForm(h, issue+"/dig", nil)); !strings.HasPrefix(loc, issue+"?msg=") {
		t.Error(loc)
	}
	if body := get(issue); !strings.Contains(body, "Waiting to dig deeper") || !strings.Contains(body, "location.reload") {
		t.Error("the page does not say that it waits")
	}
	if body := get("/?view=waiting"); !strings.Contains(body, "Digging deeper…") {
		t.Error("the list does not say that it waits")
	}
	d, err := st.BeginDig("claude opus")
	if err != nil {
		t.Fatal(err)
	}
	d.State, d.Found = store.AnalysisDone, store.DigFound{Summary: "<b>sum</b>", Cause: "the cause", Evidence: "e", Action: "a", Confidence: "low", Verdict: triage.CodeBug}
	if err := st.EndDig(d); err != nil {
		t.Fatal(err)
	}
	if body := get(issue); !strings.Contains(body, "&lt;b&gt;sum") || !strings.Contains(body, "the cause") || !strings.Contains(body, "low confidence") {
		t.Error("the page does not show what was found")
	}

	st.AskAnalysis(0, 7, []string{"waiting"}, false)
	an, _ := st.BeginAnalysis("claude")
	an.State = store.AnalysisDone
	an.Findings = []store.Finding{{Kind: triage.SameCause, Severity: "high", Title: "One bug", Reason: "r", Errors: []int64{a.ID, b.ID}},
		{Kind: triage.Persistent, Severity: "low", Title: "Goes on", Reason: "r", Errors: []int64{a.ID, b.ID}}}
	if err := st.EndAnalysis(an); err != nil {
		t.Fatal(err)
	}
	finding := "/analysis/" + str(an.ID) + "/findings/"
	body := get("/analysis")
	for _, want := range []string{finding + "0/dig", finding + "1/dig", finding + "0/send", finding + "1/send", `name="repos" data-repos value="api"`, `value="` + str(b.ID) + `"  data-lead-repos="web" aria-label="Combine into`, `value="` + str(b.ID) + `"  data-lead-repos="web" aria-label="Send as`, "Send as issue " + str(b.ID)} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not have %q", want)
		}
	}
	if loc := location(postForm(h, finding+"1/dig", nil)); loc != "/analysis?id="+str(an.ID)+"&msg=Digging deeper. The result is shown with the finding." {
		t.Error(loc)
	}
	// One that runs for the issue alone is not hidden by the newer one, and
	// each can be stopped.
	if loc := location(postForm(h, issue+"/dig", nil)); !strings.Contains(loc, "msg=") {
		t.Error(loc)
	}
	digs, _ := st.Digs()
	if body := get(issue); !strings.Contains(body, "/digs/"+str(digs[0].ID)+"/stop") || !strings.Contains(body, "/digs/"+str(digs[1].ID)+"/stop") {
		t.Error("not every closer look under way can be stopped")
	}
	if loc := location(postForm(h, "/digs/"+str(digs[1].ID)+"/stop", nil)); !strings.Contains(loc, "msg=Stopped") {
		t.Error(loc)
	}
	if body := get(issue); !strings.Contains(body, "/digs/"+str(digs[0].ID)+"/stop") {
		t.Error("the one still under way cannot be stopped")
	}
	if loc := location(postForm(h, "/digs/"+str(digs[0].ID)+"/stop", nil)); !strings.Contains(loc, "msg=Stopped") {
		t.Error(loc)
	}
	for _, bad := range []string{"7", "x", "-1"} {
		if loc := location(postForm(h, finding+bad+"/dig", nil)); !strings.Contains(loc, "err=") {
			t.Errorf("finding %s: %s", bad, loc)
		}
	}
	form := url.Values{"lead": {str(a.ID)}, "id": {str(a.ID), str(b.ID)}, "folder": {""}, "repos_of": {str(a.ID)}, "gen": {str(a.ID) + ":0", str(b.ID) + ":" + str(b.Gen+5)}, "repos": {""}}
	if loc := location(postForm(h, finding+"0/send", form)); !strings.Contains(loc, "at least one repo") {
		t.Error(loc)
	}
	form.Set("repos", "api")
	if loc := location(postForm(h, finding+"0/send", form)); !strings.Contains(loc, "Nothing was sent") {
		t.Error(loc)
	}
	form["gen"] = []string{str(a.ID) + ":" + str(a.Gen), str(b.ID) + ":" + str(b.Gen)}
	form.Set("lead", str(b.ID)) // with the repos still those of the first
	if loc := location(postForm(h, finding+"0/send", form)); !strings.Contains(loc, "chosen for another issue") {
		t.Error(loc)
	}
	form.Set("lead", str(a.ID))
	if loc := location(postForm(h, finding+"0/send", form)); !strings.Contains(loc, "msg=Queued for nerdr as issue #"+str(a.ID)) {
		t.Error(loc)
	}
	if inc, _ := st.Incident(a.ID); inc.State != store.StateApproved || inc.Joined != 1 {
		t.Errorf("%+v", inc)
	}
	if body := get("/analysis"); strings.Contains(body, "/send\"") {
		t.Error("a finding under way can be sent again")
	}

	// It is marked in the list and on its page, with the way back.
	link := `href="/analysis?id=` + str(an.ID) + `#finding-0" title="Sent from the finding: One bug"`
	for _, page := range []string{"/?view=nerdr", issue} {
		if body := get(page); !strings.Contains(body, link) {
			t.Errorf("%s does not say which finding it is from", page)
		}
	}
	if body := get("/analysis"); !strings.Contains(body, `id="finding-0"`) {
		t.Error("the link leads to no finding")
	}
	if o := s.origins([]store.Dispatch{{ID: 1, AnalysisID: 999}, {ID: 2}}); len(o) != 1 || o[1].URL != "" {
		t.Errorf("of a deleted analysis, and of none: %+v", o)
	}

	// With one under way and one that waits, the others can be combined into
	// the first, and it is not offered to be sent as that one.
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR gamma broke", Service: "web"}})
	incs, _ = st.Incidents([]string{store.StateNew}, 10, 0)
	c := incs[0]
	st.AskAnalysis(0, 7, []string{"waiting"}, false)
	an2, _ := st.BeginAnalysis("claude")
	an2.State = store.AnalysisDone
	an2.Findings = []store.Finding{{Kind: triage.SameCause, Severity: "high", Title: "Two", Reason: "r", Errors: []int64{a.ID, c.ID}}}
	if err := st.EndAnalysis(an2); err != nil {
		t.Fatal(err)
	}
	body = get("/analysis")
	for _, want := range []string{`<details class="send" hidden>`, `data-under-way >`, `value="` + str(a.ID) + `" checked  aria-label="Combine into`, `value="` + str(c.ID) + `"  data-lead-repos="web"`} {
		if !strings.Contains(body, want) {
			t.Errorf("with one under way, the page does not have %q", want)
		}
	}
	form = url.Values{"lead": {str(c.ID)}, "repos_of": {str(c.ID)}, "repos": {"web"}, "folder": {""}, "gen": {str(c.ID) + ":" + str(c.Gen)}}
	if loc := location(postForm(h, "/analysis/"+str(an2.ID)+"/findings/0/send", form)); !strings.Contains(loc, "as issue #"+str(c.ID)) {
		t.Error(loc)
	}

	// Stopped after its analysis is gone, one is back at the issue.
	if _, err := st.AskDig([]int64{c.ID}, 999, 0); err != nil {
		t.Fatal(err)
	}
	digs, _ = st.Digs()
	if loc := location(postForm(h, "/digs/"+str(digs[0].ID)+"/stop", nil)); !strings.HasPrefix(loc, "/incident/"+str(c.ID)+"?msg=") {
		t.Error(loc)
	}

	// A result says which finding it was made for, with a link while there is one.
	for analysis, want := range map[int64]string{an.ID: `<a href="/analysis?id=` + str(an.ID) + `#finding-1">a finding of an analysis</a>`, 999: "a finding of an analysis that is deleted"} {
		if _, err := st.AskDig([]int64{c.ID}, analysis, 1); err != nil {
			t.Fatal(err)
		}
		d, err := st.BeginDig("claude")
		if err != nil {
			t.Fatal(err)
		}
		d.State, d.Found = store.AnalysisDone, store.DigFound{Summary: "s", Verdict: triage.CodeBug}
		if err := st.EndDig(d); err != nil {
			t.Fatal(err)
		}
		if body := get("/incident/" + str(c.ID)); !strings.Contains(body, want) {
			t.Errorf("the page does not have %q", want)
		}
	}
}

func TestDigAgentSetting(t *testing.T) {
	s, _, _ := newServer(t)
	form := url.Values{}
	for k, v := range allSettings() {
		form.Set(k, v)
	}
	form["analysis_list"] = []string{"errors"}
	form.Set(engine.KeyDigAgent, "codex")
	if _, err := s.checkSettings(form); fieldOf(err) != engine.KeyDigAgent {
		t.Errorf("an agent that may not be run was taken: %v", err)
	}
	form.Set(engine.KeyDigAgent, "copilot")
	form.Set(engine.KeyDigModel, "best")
	if v, err := s.checkSettings(form); err != nil || v[engine.KeyDigAgent] != "copilot" || v[engine.KeyDigModel] != "best" {
		t.Errorf("%v %v", v, err)
	}
}
