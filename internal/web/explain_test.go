package web

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// The lists an issue ends up in when it is not fixed say what sets them
// apart, and one triage put aside says that it needs no rule.
func TestListsOfWhatIsNotFixedSayWhy(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR beta broke", Service: "api"}})
	incs, err := st.Incidents([]string{store.StateNew}, 10, 0)
	if err != nil || len(incs) != 2 {
		t.Fatalf("%d errors, %v", len(incs), err)
	}
	for i, state := range []string{store.StateOther, store.StateProposed} {
		if err := st.Triaged(incs[i].ID, incs[i].Gen, state, "operational", "t", "r", "", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	h := s.Handler()
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	for view, want := range map[string]string{
		"other":      "An agent judged that nothing in the code needs fixing.",
		"suppressed": "You decided not to fix these.",
		"dismissed":  "goes back to triage, unless a do-not-fix rule now covers it.",
		"errors":     "or choose Do not fix to ignore it from now on.",
	} {
		if !strings.Contains(get("/?view="+view), want) {
			t.Errorf("the list %s does not say %q", view, want)
		}
	}
	// Where neither can be chosen, neither is offered.
	for _, view := range []string{"nerdr", "fixed"} {
		if body := get("/?view=" + view); !strings.Contains(body, "grouped into one issue.") || strings.Contains(body, "choose Do not fix") {
			t.Errorf("the list %s offers what cannot be done there, or says nothing", view)
		}
	}
	const leave = "You can also leave this issue under Not a code bug"
	for i, want := range []bool{true, false} {
		if got := strings.Contains(get("/incident/"+strconv.FormatInt(incs[i].ID, 10)), leave); got != want {
			t.Errorf("issue %d: says it can be left there: %v", i, got)
		}
	}
}
