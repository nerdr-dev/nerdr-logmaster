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

// The arrows of an error's page go through the list it was opened from,
// with its filter and its order, also from an error that just left it.
func TestArrowsFollowTheList(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	var lines []logs.Entry
	start := time.Now().Add(-time.Hour)
	for i, what := range []string{"alpha one", "beta", "alpha two", "alpha three"} {
		lines = append(lines, logs.Entry{Time: start.Add(time.Duration(i) * time.Minute), Line: "ERROR " + what + " broke", Service: "api"})
	}
	eng.Ingest(src, lines)
	// The oldest is seen again: last in the order of the first seen, and
	// first in that of the last seen.
	eng.Ingest(src, []logs.Entry{{Time: start.Add(10 * time.Minute), Line: "ERROR alpha one broke", Service: "api"}})
	incs, err := st.Incidents([]string{store.StateNew}, 10, 0) // the last seen first
	if err != nil || len(incs) != 4 {
		t.Fatalf("%d errors, %v", len(incs), err)
	}
	for _, inc := range incs {
		if err := st.SetState(inc.ID, store.StateProposed, store.StateNew); err != nil {
			t.Fatal(err)
		}
	}
	h := s.Handler()
	page := func(i int) string { return "/incident/" + strconv.FormatInt(incs[i].ID, 10) }
	check := func(path, prev, next, where string) {
		t.Helper()
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		for rel, to := range map[string]string{"prev": prev, "next": next} {
			link := `<a href="` + strings.ReplaceAll(to, "&", "&amp;") + `" rel="` + rel + `"`
			if to == "" && strings.Contains(body, `rel="`+rel+`"`) || to != "" && !strings.Contains(body, link) {
				t.Errorf("%s: %s is not %q", path, rel, to)
			}
		}
		if !strings.Contains(body, "<b>"+where+"</b>") {
			t.Errorf("%s: does not say %s", path, where)
		}
	}
	check(page(0), "", page(1)+"?view=errors", "1 / 4")
	check(page(3), page(2)+"?view=errors", "", "4 / 4")
	// Last seen: alpha one, alpha three, alpha two, beta. Filtered, beta is
	// not there; by the first seen, alpha one is the last.
	list, first := "?view=errors&q=alpha", "?view=errors&q=alpha&sort=first"
	check(page(2)+list, page(1)+list, "", "3 / 3")
	check(page(2)+first, page(1)+first, page(0)+first, "2 / 3")
	// On to the next in that order, and then from one that has left it.
	if loc := location(postForm(h, page(2)+"/dismiss"+first, url.Values{"then": {"next"}})); !strings.HasPrefix(loc, page(0)+first+"&msg=") {
		t.Errorf("by the first seen, on to %s", loc)
	}
	if loc := location(postForm(h, page(2)+"/reopen"+first, nil)); !strings.HasPrefix(loc, page(2)+first+"&msg=") {
		t.Errorf("done, to %s", loc)
	}
	check(page(2)+first, page(1)+first, page(0)+first, "2")
	if loc := location(postForm(h, page(0)+"/dismiss"+list, url.Values{"then": {"next"}})); !strings.HasPrefix(loc, page(1)+list+"&msg=") {
		t.Errorf("by the last seen, on to %s", loc)
	}
}

// A rule for all sources takes the same error of another source out of
// the list too: the next is one that is still there.
func TestNextSkipsWhatTheRuleTook(t *testing.T) {
	for _, others := range []bool{true, false} {
		s, st, eng := newServer(t)
		now := time.Now()
		for i, name := range []string{"one", "two"} {
			id, _ := st.SaveSource(store.Source{Name: name, Kind: "file", URL: "/nowhere/" + name, MinLevel: "error", PollSeconds: 3600, Repo: "api"})
			src, _ := st.Source(id)
			lines := []logs.Entry{{Time: now.Add(-time.Duration(i) * time.Minute), Line: "ERROR same broke", Service: "api"}}
			if others && i == 1 {
				lines = append(lines, logs.Entry{Time: now.Add(-time.Hour), Line: "ERROR other broke", Service: "api"})
			}
			eng.Ingest(src, lines)
		}
		incs, err := st.Incidents([]string{store.StateNew}, 10, 0)
		if err != nil || len(incs) < 2 || incs[0].Fingerprint != incs[1].Fingerprint {
			t.Fatalf("%+v, %v", incs, err)
		}
		for _, inc := range incs {
			if err := st.SetState(inc.ID, store.StateProposed, store.StateNew); err != nil {
				t.Fatal(err)
			}
		}
		want := "/?view=errors&"
		if others {
			want = "/incident/" + strconv.FormatInt(incs[2].ID, 10) + "?"
		}
		loc := location(postForm(s.Handler(), "/incident/"+strconv.FormatInt(incs[0].ID, 10)+"/reject?view=errors", url.Values{"then": {"next"}, "scope": {"all"}}))
		if !strings.HasPrefix(loc, want) {
			t.Errorf("on to %s, want %s", loc, want)
		}
	}
}
