package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"loggmaster/internal/engine"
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
	form := url.Values{engine.KeyAutoMode: {"on"}, engine.KeyAutoMaxOpen: {"mange"}, engine.KeyAutoPerHour: {"9"},
		engine.KeyTriageDaily: {"200"}, engine.KeyCooldownHours: {"24"}}
	if w := post(form); w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Fatalf("a bad number was taken: %d %s", w.Code, w.Header().Get("Location"))
	}
	if st.Setting(engine.KeyAutoMode, "off") != "off" || st.SettingInt(engine.KeyAutoPerHour, 3) != 3 {
		t.Fatalf("a refused form changed settings: auto mode %q", st.Setting(engine.KeyAutoMode, "off"))
	}
	form.Set(engine.KeyAutoMaxOpen, "2")
	if w := post(form); !strings.Contains(w.Header().Get("Location"), "msg=") {
		t.Fatalf("a good form refused: %s", w.Header().Get("Location"))
	}
	if st.Setting(engine.KeyAutoMode, "off") != "on" || st.SettingInt(engine.KeyAutoMaxOpen, 3) != 2 {
		t.Fatal("a good form was not stored")
	}
}
