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

func TestWatchedPages(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	if len(incs) != 1 {
		t.Fatal(len(incs))
	}
	if err := st.SetState(incs[0].ID, store.StateWatching, store.StateNew); err != nil {
		t.Fatal(err)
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
	page := "/incident/" + strconv.FormatInt(incs[0].ID, 10)
	if !strings.Contains(get("/?view=watching"), page) {
		t.Error("not in the list of those watched")
	}
	if body := get(page); !strings.Contains(body, "Mark as fixed now") || strings.Contains(body, "Do not fix &amp; next") {
		t.Error("the page does not offer to confirm it, or offers what cannot be done")
	}
	// The page was opened, and the error came back before it was sent.
	form := url.Values{"merged": {strconv.FormatInt(incs[0].MergedAt, 10)}}
	st.SetState(incs[0].ID, store.StateProposed, store.StateWatching)
	if loc := location(postForm(h, page+"/confirm", form)); !strings.Contains(loc, "err=") {
		t.Fatal("an old page closed an error that came back")
	}
	if got, _ := st.Incident(incs[0].ID); got.State != store.StateProposed {
		t.Fatal(got.State)
	}
	st.SetState(incs[0].ID, store.StateWatching, store.StateProposed)
	if loc := location(postForm(h, page+"/confirm", form)); strings.Contains(loc, "err=") {
		t.Fatal(loc)
	}
	if !strings.Contains(get("/?view=fixed"), page) {
		t.Error("not fixed")
	}
	// Fixed, but not in the code: moved to those handled by hand.
	if body := get(page); !strings.Contains(body, "Move to Handled manually") || !strings.Contains(body, "What fixed it?") {
		t.Error("the page of a fixed one does not offer to move it")
	}
	fixed, _ := st.Incident(incs[0].ID)
	if loc := location(postForm(h, page+"/handled", url.Values{"gen": {strconv.FormatInt(fixed.Gen, 10)}, "note": {"Restarted it"}})); strings.Contains(loc, "err=") {
		t.Fatal(loc)
	}
	if body := get("/?view=handled"); !strings.Contains(body, page) || !strings.Contains(body, "Restarted it") {
		t.Error("not among those handled by hand")
	}
	if body := get("/settings"); !strings.Contains(body, `value="quiet" selected`) {
		t.Error("watching is not what is chosen from the start")
	}
}
