package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loggmaster/internal/engine"
	"loggmaster/internal/logs"
	"loggmaster/internal/store"
)

func TestRefusedSettingsChangeNothing(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := (&Server{Engine: eng, Store: st}).Handler()
	post := func(form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/settings", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	form := url.Values{engine.KeyAutoMode: {"shadow"}, engine.KeyAutoMaxOpen: {"many"}, engine.KeyAutoPerHour: {"9"},
		engine.KeyTriageDaily: {"200"}, engine.KeyCooldownHours: {"24"}}
	if w := post(form); w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Fatalf("a bad number was taken: %d %s", w.Code, w.Header().Get("Location"))
	}
	if st.Setting(engine.KeyAutoMode, store.DefaultAutoMode) != "on" || st.SettingInt(engine.KeyAutoPerHour, 3) != 3 {
		t.Fatalf("a refused form changed settings: auto mode %q", st.Setting(engine.KeyAutoMode, store.DefaultAutoMode))
	}
	form.Set(engine.KeyAutoMaxOpen, "2")
	if w := post(form); !strings.Contains(w.Header().Get("Location"), "msg=") {
		t.Fatalf("a good form refused: %s", w.Header().Get("Location"))
	}
	if st.Setting(engine.KeyAutoMode, store.DefaultAutoMode) != "shadow" || st.SettingInt(engine.KeyAutoMaxOpen, 3) != 2 {
		t.Fatal("a good form was not stored")
	}
}

// Every error in a list can be reached, however many there are.
func TestErrorListHasPages(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	words := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta", "iota", "kappa", "lambda", "mu", "nu", "xi", "omicron", "pi", "rho", "sigma"}
	var entries []logs.Entry
	n := 0
	for _, a := range words {
		for _, b := range words {
			if n++; n <= 3*pageSize+1 {
				entries = append(entries, logs.Entry{Time: time.Unix(int64(1800000000+n), 0), Line: "ERROR " + a + " broke in " + b, Service: "api"})
			}
		}
	}
	eng.Ingest(src, entries)
	for i := 0; i < 100 && st.StateCounts()[store.StateNew] > 0; i++ {
		eng.Tick(context.Background()) // no triager: all go to the error list, five a tick
	}
	if got := st.StateCounts()[store.StateProposed]; got != 3*pageSize+1 {
		t.Fatalf("%d errors in the list, want %d", got, 3*pageSize+1)
	}
	h := (&Server{Engine: eng, Store: st}).Handler()
	get := func(path string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Body.String()
	}
	seen := map[string]bool{}
	for page := 1; page <= 4; page++ {
		body := get("/?view=errors&page=" + strconv.Itoa(page))
		for _, part := range strings.Split(body, `<a href="/incident/`)[1:] {
			seen[part[:strings.Index(part, `"`)]] = true
		}
		if page < 4 && !strings.Contains(body, "page="+strconv.Itoa(page+1)) {
			t.Fatalf("page %d has no link to the next", page)
		}
	}
	if len(seen) != 3*pageSize+1 {
		t.Fatalf("%d errors can be reached, want %d", len(seen), 3*pageSize+1)
	}
}
