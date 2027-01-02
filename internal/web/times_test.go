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
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

func TestLayouts(t *testing.T) {
	afternoon := time.Date(2026, time.March, 4, 15, 6, 7, 0, time.UTC)
	midnight := time.Date(2026, time.March, 4, 0, 6, 7, 0, time.UTC)
	for _, c := range []struct {
		date, clock string
		t           time.Time
		at, line    string
	}{
		{"", "", afternoon, "2026-03-04 15:06", "03-04 15:06:07"},
		{"nonsense", "nonsense", afternoon, "2026-03-04 15:06", "03-04 15:06:07"},
		{"ymd", "12", afternoon, "2026-03-04 3:06 PM", "03-04 3:06:07 PM"},
		{"dmy_dot", "24", afternoon, "04.03.2026 15:06", "04.03. 15:06:07"},
		{"dmy_slash", "24", midnight, "04/03/2026 00:06", "04/03 00:06:07"},
		{"mdy_slash", "12", midnight, "03/04/2026 12:06 AM", "03/04 12:06:07 AM"},
		{"dmy_text", "12", afternoon, "4 Mar 2026 3:06 PM", "4 Mar 3:06:07 PM"},
	} {
		l := layoutsOf(c.date, c.clock)
		if at, line := c.t.Format(l.At), c.t.Format(l.Line); at != c.at || line != c.line {
			t.Errorf("%q, %q: %q and %q, want %q and %q", c.date, c.clock, at, line, c.at, c.line)
		}
	}
}

// What is chosen in the settings is what the next page shows.
func TestTimeFormatIsUsed(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rule := store.FileRule{Title: "boom", Fingerprints: []string{"0123456789abcdef"}}
	if _, err := st.ImportRules(store.RuleFile{Format: store.RuleFileFormat, Rules: []store.FileRule{rule}}); err != nil {
		t.Fatal(err)
	}
	h := (&Server{Engine: &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, Store: st, Hosts: []string{"example.com"}}).Handler()
	get := func(path string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Body.String()
	}
	save := func(date, clock string) {
		t.Helper()
		form := url.Values{"seen": {seenOf(h, "/settings")}, engine.KeyAutoMaxOpen: {"2"}, engine.KeyAutoPerHour: {"3"}, engine.KeyTriageDaily: {"200"},
			engine.KeyCooldownHours: {"24"}, engine.KeyDateFormat: {date}, engine.KeyTimeFormat: {clock}}
		r := httptest.NewRequest("POST", "/settings", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "msg=") {
			t.Fatalf("not saved: %d %s", w.Code, w.Header().Get("Location"))
		}
	}
	rules, err := st.Rules(0)
	if err != nil || len(rules) != 1 {
		t.Fatalf("%v %v", rules, err)
	}
	made := time.Unix(rules[0].CreatedAt, 0)
	if page := get("/rules"); !strings.Contains(page, made.Format("2006-01-02 15:04")) {
		t.Error("the default format is not used")
	}
	save("mdy_slash", "12")
	if page := get("/rules"); !strings.Contains(page, made.Format("01/02/2006 3:04 PM")) {
		t.Error("the chosen format is not used")
	}
	page := get("/settings")
	for _, want := range []string{`<option value="mdy_slash" selected>`, `<option value="12" selected>`} {
		if !strings.Contains(page, want) {
			t.Errorf("the settings do not show %s", want)
		}
	}
	save("nonsense", "nonsense")
	if d, c := st.Setting(engine.KeyDateFormat, ""), st.Setting(engine.KeyTimeFormat, ""); d != "ymd" || c != "24" {
		t.Errorf("stored %q and %q", d, c)
	}
}

// hookWriter calls hook once, when text has been written.
type hookWriter struct {
	*httptest.ResponseRecorder
	text string
	hook func()
}

func (w *hookWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	if hook := w.hook; hook != nil && strings.Contains(w.Body.String(), w.text) {
		w.hook = nil
		hook()
	}
	return n, err
}

// A page has one format all through, also when another is chosen, and another
// page is shown with it, while the first is being written.
func TestPageKeepsItsTimeFormat(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ImportRules(store.RuleFile{Format: store.RuleFileFormat, Rules: []store.FileRule{
		{Title: "one", Fingerprints: []string{"0123456789abcdef"}}, {Title: "two", Fingerprints: []string{"fedcba9876543210"}}}}); err != nil {
		t.Fatal(err)
	}
	rules, err := st.Rules(0)
	if err != nil || len(rules) != 2 {
		t.Fatalf("%v %v", rules, err)
	}
	h := (&Server{Engine: &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, Store: st, Hosts: []string{"example.com"}}).Handler()
	count := func(page, layout string) (n int) {
		seen := map[string]bool{}
		for _, r := range rules {
			if at := time.Unix(r.CreatedAt, 0).Format(layout); !seen[at] {
				seen[at] = true
				n += strings.Count(page, at)
			}
		}
		return n
	}
	const before, after = "2006-01-02 15:04", "01/02/2006 3:04 PM"
	other := httptest.NewRecorder()
	w := &hookWriter{ResponseRecorder: httptest.NewRecorder(), text: time.Unix(rules[0].CreatedAt, 0).Format(before)}
	w.hook = func() {
		if n := count(w.Body.String(), before); n != 1 {
			t.Errorf("%d times were written before the format changed, want 1", n)
		}
		if err := st.SetSettings(map[string]string{engine.KeyDateFormat: "mdy_slash", engine.KeyTimeFormat: "12"}); err != nil {
			t.Error(err)
		}
		h.ServeHTTP(other, httptest.NewRequest("GET", "/rules", nil))
	}
	h.ServeHTTP(w, httptest.NewRequest("GET", "/rules", nil))
	if w.hook != nil {
		t.Fatal("the format was never changed")
	}
	if a, b := count(w.Body.String(), before), count(w.Body.String(), after); a != 2 || b != 0 {
		t.Errorf("the page being written has %d times as before and %d as after", a, b)
	}
	if a, b := count(other.Body.String(), before), count(other.Body.String(), after); a != 0 || b != 2 {
		t.Errorf("the other page has %d times as before and %d as after", a, b)
	}
}
