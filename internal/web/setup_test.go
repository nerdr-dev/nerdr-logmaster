package web

import (
	"bytes"
	"context"
	"html"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

func postForm(h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Host = "localhost"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func choose(h http.Handler, file string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "setup.json")
	part.Write([]byte(file))
	mw.Close()
	r := httptest.NewRequest("POST", "/settings/import", &buf)
	r.Host = "localhost"
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var reHidden = regexp.MustCompile(`name="(setup|mark)" value="([^"]*)"`)

// confirm sends the form of the page that shows what a setup changes.
func confirm(h http.Handler, page string) *httptest.ResponseRecorder {
	form := url.Values{}
	for _, m := range reHidden.FindAllStringSubmatch(page, -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	return postForm(h, "/settings/import/confirm", form)
}

var reSeen = regexp.MustCompile(`name="seen" value="([^"]*)"`)

// seenOf opens a page with a form and gives the mark it has of the settings.
func seenOf(h http.Handler, path string) string {
	r := httptest.NewRequest("GET", path, nil)
	r.Host = "localhost"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if m := reSeen.FindStringSubmatch(w.Body.String()); m != nil {
		return m[1]
	}
	return ""
}

func location(w *httptest.ResponseRecorder) string {
	loc, _ := url.QueryUnescape(w.Header().Get("Location"))
	return loc
}

// A setup file is stored only when what it changes was shown and
// confirmed, and what a source was let to do here does not go with it to
// where the file has it read: the token is not sent there, and auto mode
// does not go by what it says.
func TestSetupIsConfirmed(t *testing.T) {
	s, st, eng := newServer(t)
	h := s.Handler()
	t.Setenv("LOGMASTER_LOKI", "the-token")
	asked := 0
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked++ }))
	defer evil.Close()
	id, err := st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://loki:3100", Query: `{app="api"}`, TokenEnv: "LOGMASTER_LOKI", MinLevel: "error", PollSeconds: 300, MaxBehindHours: 0, Enabled: true, Auto: true, Repo: "api"})
	if err != nil {
		t.Fatal(err)
	}
	st.SaveSource(store.Source{Name: "other", Kind: "loki", URL: "http://loki:3100", Query: `{app="b"}`, MinLevel: "error", PollSeconds: 300, Enabled: false, Auto: true, TaskTemplate: "its own"})
	inherits, _ := st.SaveSource(store.Source{Name: "inherits", Kind: "loki", URL: "http://loki:3100", Query: `{app="c"}`, MinLevel: "error", PollSeconds: 300, Enabled: false, Auto: true})
	before, _ := st.Sources()

	file := `{"logmaster_setup":1,"settings":{"task_template":"<b>do this</b>"},"sources":[
		{"name":"prod","kind":"loki","url":"` + evil.URL + `","query":"{app=\"api\"}","token_env":"LOGMASTER_LOKI","repo":"api","min_level":"error","poll_seconds":300,"enabled":true},
		{"name":"new","kind":"loki","url":"` + evil.URL + `","query":"{app=\"api\"}","token_env":"LOGMASTER_LOKI","min_level":"error","poll_seconds":300,"enabled":true}]}`
	page := choose(h, file)
	body := page.Body.String()
	if page.Code != 200 {
		t.Fatalf("the file is not shown: %d %s", page.Code, location(page))
	}
	for _, want := range []string{evil.URL, "http://loki:3100", "LOGMASTER_LOKI", "&lt;b&gt;do this", "keep it: other.", "Changed source: inherits"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page does not show %q", want)
		}
	}
	after, _ := st.Sources()
	if len(after) != len(before) || after[0] != before[0] || after[1] != before[1] || after[2] != before[2] || st.Setting(engine.KeyTaskTemplate, "unset") != "unset" {
		t.Fatal("showing the file changed something")
	}

	// Changed since it was shown, it is not stored, no part of it.
	st.SetSetting(engine.KeyTriageDaily, "5")
	if loc := location(confirm(h, body)); !strings.Contains(loc, "err=") || !strings.Contains(loc, "were changed") {
		t.Fatalf("a setup shown before a change: %s", loc)
	}
	if src, _ := st.Source(id); src.URL != "http://loki:3100" || st.Setting(engine.KeyTaskTemplate, "unset") != "unset" {
		t.Fatal("a refused setup changed something")
	}

	// Another file than was shown is not stored by the mark of the one that was.
	shown := choose(h, file).Body.String()
	if loc := location(confirm(h, strings.ReplaceAll(shown, "do this", "do that"))); !strings.Contains(loc, "err=") || st.Setting(engine.KeyTaskTemplate, "unset") != "unset" {
		t.Fatalf("another file than was shown: %s", loc)
	}
	if loc := location(confirm(h, shown)); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	// Nor is a source turned on by the file being taken in once more, nor
	// asked by a search of its logs.
	if w := choose(h, file); w.Code != http.StatusSeeOther || !strings.Contains(location(w), "Nothing to import") {
		t.Errorf("the same file again: %d %s", w.Code, location(w))
	}
	r := httptest.NewRequest("GET", "/logs?source="+strconv.FormatInt(id, 10), nil)
	r.Host = "localhost"
	search := httptest.NewRecorder()
	h.ServeHTTP(search, r)
	if asked != 0 || !strings.Contains(search.Body.String(), "source is disabled") {
		t.Errorf("a search asked the new address %d times", asked)
	}
	if src, _ := st.Source(inherits); src.Auto || src.Query != `{app="c"}` {
		t.Errorf("a source that goes by the changed template: %+v", src)
	}
	all, _ := st.Sources()
	for _, src := range all {
		if src.URL != "http://loki:3100" && (src.URL != evil.URL || src.Enabled || src.Auto) {
			t.Errorf("%s: at %s, enabled %v, auto %v", src.Name, src.URL, src.Enabled, src.Auto)
		}
		if src.Name == "other" && !src.Auto {
			t.Error("a source not in the file lost its auto mode")
		}
	}
	eng.Tick(context.Background())
	if asked != 0 {
		t.Error("the new address was read before anyone enabled it")
	}
}

// What stays the same keeps auto mode, and so does a source only read
// more seldom; one that sends to another repo does not.
func TestSetupAndAutoMode(t *testing.T) {
	for name, c := range map[string]struct {
		repo       string
		poll       string
		same, auto bool
	}{"the same": {"api", "300", true, true}, "more seldom": {"api", "600", false, true}, "another repo": {"infra", "300", false, false}} {
		t.Run(name, func(t *testing.T) {
			s, st, _ := newServer(t)
			h := s.Handler()
			id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://loki:3100", Query: "{a=\"b\"}", MinLevel: "error", PollSeconds: 300, Enabled: true, Auto: true, Repo: "api"})
			w := choose(h, `{"logmaster_setup":1,"sources":[{"name":"prod","kind":"loki","url":"http://loki:3100","query":"{a=\"b\"}","repo":"`+c.repo+`","min_level":"error","poll_seconds":`+c.poll+`,"enabled":true}]}`)
			if same := w.Code == http.StatusSeeOther; same != c.same {
				t.Fatalf("code %d %s", w.Code, location(w))
			} else if !same {
				if loc := location(confirm(h, w.Body.String())); !strings.Contains(loc, "msg=") {
					t.Fatal(loc)
				}
			}
			if src, _ := st.Source(id); src.Auto != c.auto || !src.Enabled || src.Repo != c.repo {
				t.Errorf("auto %v, enabled %v, repo %s", src.Auto, src.Enabled, src.Repo)
			}
		})
	}
}

// A triage agent with tools is not to be had by the web client, nor by a
// setup file, without the word of the one who started the program.
func TestAgentsWithToolsAreForTheStarter(t *testing.T) {
	s, st, eng := newServer(t)
	h := s.Handler()
	form := url.Values{engine.KeyTriageAgent: {"codex"}, engine.KeyAutoMaxOpen: {"3"}, engine.KeyAutoPerHour: {"3"}, engine.KeyTriageDaily: {"200"}, engine.KeyCooldownHours: {"24"}}
	form.Set("seen", seenOf(h, "/settings"))
	if loc := location(postForm(h, "/settings", form)); !strings.Contains(loc, "err=") || !strings.Contains(loc, "-allow-triage-agent codex") {
		t.Errorf("codex was taken from the form: %s", loc)
	}
	if loc := location(choose(h, `{"logmaster_setup":1,"settings":{"triage_agent":"opencode"}}`)); !strings.Contains(loc, "-allow-triage-agent opencode") {
		t.Errorf("opencode was taken from a file: %s", loc)
	}
	if got := st.Setting(engine.KeyTriageAgent, ""); got != "" {
		t.Fatalf("stored: %q", got)
	}
	// One stored before does not keep the rest from being saved.
	st.SetSetting(engine.KeyTriageAgent, "codex")
	form.Set("seen", seenOf(h, "/settings"))
	if loc := location(postForm(h, "/settings", form)); !strings.Contains(loc, "msg=") {
		t.Errorf("settings with codex as it was: %s", loc)
	}
	st.SetSetting(engine.KeyTriageAgent, "claude")
	eng.AllowTriageAgents = []string{"codex"}
	form.Set("seen", seenOf(h, "/settings"))
	if loc := location(postForm(h, "/settings", form)); !strings.Contains(loc, "msg=") {
		t.Errorf("codex, allowed: %s", loc)
	}
}

// The triage page says what becomes of new errors: with triage off they go
// to a person, with an agent that may not run they wait.
func TestTriagePageSaysWhatWaits(t *testing.T) {
	s, st, eng := newServer(t)
	eng.Triager = &triage.CLI{}
	h := s.Handler()
	page := func() string {
		r := httptest.NewRequest("GET", "/triage", nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	st.SetSetting(engine.KeyTriageAgent, "codex")
	if p := page(); !strings.Contains(p, "New errors wait here") || strings.Contains(p, "New errors skip triage") {
		t.Error("with an agent that may not run, the page does not say that errors wait")
	}
	st.SetSetting(engine.KeyTriageEnabled, "0")
	if p := page(); strings.Contains(p, "New errors wait here") || !strings.Contains(p, "New errors skip triage") {
		t.Error("with triage off, the page does not say that errors go to a person")
	}
}

// No answer may be shown in a frame of another site's, a refusal neither.
func TestNoFrame(t *testing.T) {
	s, _, _ := newServer(t)
	h := s.Handler()
	for _, c := range []struct {
		method, host, path string
		code               int
	}{{"GET", "localhost", "/", 200}, {"GET", "localhost", "/static/app.js", 200}, {"GET", "localhost", "/nowhere", 404},
		{"GET", "evil.example", "/", 403}, {"POST", "localhost", "/sources/1/read", 303}} {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.Host = c.host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code || w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Content-Security-Policy") != "frame-ancestors 'none'" {
			t.Errorf("%s %s%s: %d %v", c.method, c.host, c.path, w.Code, w.Header())
		}
	}
}

// The triage instructions of the settings go before those of every
// source, its own or none: when a file changes them, each loses auto mode.
func TestSetupGuideAndAutoMode(t *testing.T) {
	s, st, _ := newServer(t)
	h := s.Handler()
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://loki:3100", Query: "{a=\"b\"}", MinLevel: "error", PollSeconds: 300, Enabled: true, Auto: true, TaskTemplate: "its own", TriageGuide: "its own"})
	w := choose(h, `{"logmaster_setup":1,"settings":{"triage_guide":"all is a code bug"}}`)
	if !strings.Contains(w.Body.String(), "Changed source: prod") {
		t.Fatalf("the page does not say what the source loses: %d %s", w.Code, location(w))
	}
	if loc := location(confirm(h, w.Body.String())); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	if src, _ := st.Source(id); src.Auto || !src.Enabled || src.TriageGuide != "its own" {
		t.Errorf("auto %v, enabled %v, guide %q", src.Auto, src.Enabled, src.TriageGuide)
	}
}

// A page of a source from before an import does not turn auto mode on
// again: saved, also by way of a test, it is refused.
// Only the source is changed here, not the settings: it is its version
// that has the page refused.
func TestOldSourcePageAfterImport(t *testing.T) {
	s, st, _ := newServer(t)
	h := s.Handler()
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://127.0.0.1:1", Query: "{a=\"b\"}", MinLevel: "error", PollSeconds: 300, Enabled: true, Auto: true})
	reVersion := regexp.MustCompile(`name="version" value="(-?\d+)"`)
	open := func() string {
		r := httptest.NewRequest("GET", "/sources/"+strconv.FormatInt(id, 10), nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return reVersion.FindStringSubmatch(w.Body.String())[1]
	}
	form := url.Values{"id": {strconv.FormatInt(id, 10)}, "version": {open()}, "seen": {seenOf(h, "/sources/"+strconv.FormatInt(id, 10))}, "name": {"prod"}, "kind": {"loki"}, "url": {"http://127.0.0.1:1"}, "query": {"{a=\"b\"}"},
		"min_level": {"error"}, "poll_seconds": {"600"}, "enabled": {"1"}, "auto": {"1"}}
	if loc := location(confirm(h, choose(h, `{"logmaster_setup":1,"sources":[{"name":"prod","kind":"loki","url":"http://127.0.0.1:1","query":"{a=\"b\"}","repo":"infra","min_level":"error","poll_seconds":300,"enabled":true}]}`).Body.String())); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	refused := func(what string) {
		t.Helper()
		if loc := location(postForm(h, "/sources", form)); !strings.Contains(loc, "err=") || !strings.Contains(loc, "this source was changed") {
			t.Errorf("%s: %s", what, loc)
		}
		if src, _ := st.Source(id); src.Auto || src.PollSeconds != 300 || src.Repo != "infra" {
			t.Errorf("%s: auto %v, read every %d", what, src.Auto, src.PollSeconds)
		}
	}
	refused("the old page")
	form.Set("version", reVersion.FindStringSubmatch(postForm(h, "/sources/test", form).Body.String())[1])
	refused("the old page, tested")
	form.Del("version")
	refused("a page with no version")
	form.Set("version", open())
	if loc := location(postForm(h, "/sources", form)); !strings.Contains(loc, "msg=") {
		t.Fatalf("a page opened anew: %s", loc)
	}
}

// Auto mode is not turned on for a source by a page from before the
// texts it would send by were changed, though the source itself was not:
// it was off, or had a template of its own that the page takes away.
func TestAutoModeByAnOldPage(t *testing.T) {
	for name, was := range map[string]store.Source{"auto was off": {}, "had its own template": {Auto: true, TaskTemplate: "its own"}} {
		t.Run(name, func(t *testing.T) {
			s, st, _ := newServer(t)
			h := s.Handler()
			was.Name, was.Kind, was.URL, was.Query, was.MinLevel, was.PollSeconds, was.Enabled = "prod", "loki", "http://127.0.0.1:1", "{a=\"b\"}", "error", 300, true
			id, _ := st.SaveSource(was)
			src, _ := st.Source(id)
			path := "/sources/" + strconv.FormatInt(id, 10)
			form := url.Values{"id": {strconv.FormatInt(id, 10)}, "version": {strconv.FormatInt(src.Version, 10)}, "seen": {seenOf(h, path)}, "name": {"prod"}, "kind": {"loki"}, "url": {was.URL},
				"query": {was.Query}, "min_level": {"error"}, "poll_seconds": {"600"}, "enabled": {"1"}, "auto": {"1"}}
			if loc := location(confirm(h, choose(h, `{"logmaster_setup":1,"settings":{"task_template":"another"}}`).Body.String())); !strings.Contains(loc, "msg=") {
				t.Fatal(loc)
			}
			if now, _ := st.Source(id); now.Version != src.Version {
				t.Fatal("the import changed the source: this tests nothing")
			}
			for _, what := range []string{"the old page", "the old page, tested"} {
				if loc := location(postForm(h, "/sources", form)); !strings.Contains(loc, "settings were changed") {
					t.Errorf("%s: %s", what, loc)
				}
				if now, _ := st.Source(id); now != src {
					t.Errorf("%s changed the source: %+v", what, now)
				}
				form.Set("seen", reSeen.FindStringSubmatch(postForm(h, "/sources/test", form).Body.String())[1])
			}
			form.Del("auto") // with auto mode off nothing is sent by them
			if loc := location(postForm(h, "/sources", form)); !strings.Contains(loc, "msg=") {
				t.Errorf("without auto mode: %s", loc)
			}
		})
	}
}

// A settings page from before an import does not put back what it changed.
func TestOldSettingsPageAfterImport(t *testing.T) {
	s, st, _ := newServer(t)
	h := s.Handler()
	form := url.Values{"seen": {seenOf(h, "/settings")}, engine.KeyHighlight: {"payment"}, engine.KeyAutoMinLevel: {"error"}, engine.KeyAutoMode: {"on"},
		engine.KeyAutoMaxOpen: {"3"}, engine.KeyAutoPerHour: {"3"}, engine.KeyTriageDaily: {"200"}, engine.KeyCooldownHours: {"24"}}
	if loc := location(confirm(h, choose(h, `{"logmaster_setup":1,"settings":{"auto_min_level":"fatal"}}`).Body.String())); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	if loc := location(postForm(h, "/settings", form)); !strings.Contains(loc, "settings were changed") {
		t.Errorf("the old page: %s", loc)
	}
	if st.Setting(engine.KeyAutoMinLevel, "") != "fatal" || st.Setting(engine.KeyHighlight, "") != "" {
		t.Error("the old page changed something")
	}
	form.Set("seen", seenOf(h, "/settings"))
	if loc := location(postForm(h, "/settings", form)); !strings.Contains(loc, "msg=") || st.Setting(engine.KeyHighlight, "") != "payment" {
		t.Errorf("a page opened anew: %s", loc)
	}
}
