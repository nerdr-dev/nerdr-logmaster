package web

import (
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

func TestManualActionList(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	line := func(what string) logs.Entry {
		return logs.Entry{Time: time.Now(), Line: "ERROR " + what + " broke", Service: "api"}
	}
	eng.Ingest(src, []logs.Entry{line("alpha"), line("beta"), line("gamma")})
	incs, err := st.Incidents([]string{store.StateNew}, 10, 0)
	if err != nil || len(incs) != 3 {
		t.Fatalf("%d errors, %v", len(incs), err)
	}
	for _, inc := range incs {
		if err := st.Triaged(inc.ID, inc.Gen, store.StateManual, "operational", "Broken "+strconv.FormatInt(inc.ID, 10), "r", "", "", 0); err != nil {
			t.Fatal(err)
		}
	}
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
	page := func(i int) string { return "/incident/" + strconv.FormatInt(incs[i].ID, 10) }

	if body := get(page(0)); !strings.Contains(body, "What fixed it?") || !strings.Contains(body, "Approve and") && !strings.Contains(body, "No task receiver") {
		t.Fatal("the page does not offer to mark it done, or to approve it")
	}
	if body := get("/?view=manual"); strings.Contains(body, "returned") || strings.Contains(body, "no description") {
		t.Error("the list says of errors never handled that they were")
	}
	if loc := location(postForm(h, page(0)+"/handled", url.Values{"note": {strings.Repeat("x", maxNote+1)}})); !strings.Contains(loc, "err=") {
		t.Fatalf("a description too long: %s", loc)
	}
	if loc := location(postForm(h, page(0)+"/handled", url.Values{"note": {"Renewed <the> certificate"}, "then": {"next"}})); !strings.HasPrefix(loc, "/incident/") || strings.HasPrefix(loc, page(0)+"?") {
		t.Fatalf("on to %s", loc)
	}
	if body := get("/?view=handled"); !strings.Contains(body, "Renewed &lt;the&gt; certificate") {
		t.Error("the list of what was handled does not say how")
	}
	// The other two at once, and one of them back.
	form := url.Values{"action": {"handled"}, "note": {"Restarted it"}, "reason": {"NOT-THE-NOTE"}, "here": {"view=manual"}, "id": {strconv.FormatInt(incs[1].ID, 10), strconv.FormatInt(incs[2].ID, 10)}}
	if loc := location(postForm(h, "/incidents/bulk", form)); strings.Contains(loc, "err=") {
		t.Fatal(loc)
	}
	if n := st.StateCounts()[store.StateHandled]; n != 3 {
		t.Fatalf("%d handled", n)
	}
	if done, _ := st.Resolutions(incs[1].ID); len(done) != 1 || done[0].Note != "Restarted it" {
		t.Fatalf("kept as done: %+v", done)
	}
	kept, _ := st.Samples(incs[1].ID)
	eng.Ingest(src, []logs.Entry{{Time: time.Now().Add(time.Second), Line: kept[0].Text, Service: "api"}})
	if body := get("/?view=manual"); !strings.Contains(body, "returned") || !strings.Contains(body, "Restarted it") {
		t.Error("the list does not say what was done before")
	}
	if body := get(page(1)); !strings.Contains(body, "Handled manually before") || !strings.Contains(body, "Restarted it") {
		t.Error("the page does not say what was done before")
	}
	// The last one done goes back to the list it was in.
	if loc := location(postForm(h, page(1)+"/handled", url.Values{"then": {"next"}})); !strings.HasPrefix(loc, "/?view=manual&") {
		t.Errorf("after the last, to %s", loc)
	}
	// What was written under Done does not become the reason of a rule,
	// which the triage agent is shown.
	postForm(h, page(2)+"/manual", nil)
	postForm(h, "/incidents/bulk", url.Values{"action": {"reject"}, "note": {"PRIVATE"}, "reason": {""}, "here": {"view=manual"}, "id": {strconv.FormatInt(incs[2].ID, 10)}})
	if rules, _ := st.Rules(0); len(rules) != 1 || strings.Contains(rules[0].Reason, "PRIVATE") {
		t.Errorf("the rules: %+v", rules)
	}
	// One taken for another handled before shows what was done about that.
	eng.Ingest(src, []logs.Entry{line("delta")})
	delta, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	if len(delta) != 1 {
		t.Fatalf("%d new errors", len(delta))
	}
	if err := st.TriagedLike(delta[0].ID, delta[0].Gen, store.StateManual, "operational", "Delta", "r", "", "", 0, incs[0].ID); err != nil {
		t.Fatal(err)
	}
	if body := get("/incident/" + strconv.FormatInt(delta[0].ID, 10)); !strings.Contains(body, "Similar issue handled manually") || !strings.Contains(body, "Renewed &lt;the&gt; certificate") {
		t.Error("the page does not say what was done about the similar issue")
	}
	if body := get("/?view=manual"); !strings.Contains(body, "similar to #"+strconv.FormatInt(incs[0].ID, 10)) {
		t.Error("the list does not say that a similar error was handled")
	}
	// A person can move one between the lists.
	postForm(h, page(0)+"/manual", nil)
	postForm(h, page(0)+"/promote", nil)
	if inc, _ := st.Incident(incs[0].ID); inc.State != store.StateProposed {
		t.Errorf("moved, it is %s", inc.State)
	}
}
