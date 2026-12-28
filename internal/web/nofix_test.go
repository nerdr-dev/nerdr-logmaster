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

func TestFindingIsShown(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	d, err := st.Approve(incs[0].ID, store.Dispatch{Branch: "x", Repo: "api", Task: "t", Actor: "user"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, why := store.DispatchNoFix, "the card was <declined>"
	if err := st.UpdateDispatch(d.ID, store.DispatchUpdate{State: &state, Status: &why, NoFix: store.NoFix{State: store.StateOther, Verdict: "not_an_error"}}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/?view=other", "/incident/" + strconv.FormatInt(incs[0].ID, 10)} {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if body := w.Body.String(); w.Code != 200 || !strings.Contains(body, "the card was &lt;declined&gt;") || !strings.Contains(body, "Finding") {
			t.Errorf("%s: %d, no finding", path, w.Code)
		}
	}
}
