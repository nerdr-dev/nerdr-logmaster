package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

func newServer(t *testing.T) (*Server, *store.Store, *engine.Engine) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return &Server{Engine: eng, Store: st}, st, eng
}

// The web client cannot be made to read any file, or to send any
// variable of the environment as a token.
func TestWhatASourceMayRead(t *testing.T) {
	s, st, _ := newServer(t)
	logsDir := t.TempDir()
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "secret"), []byte("x"), 0o600)
	os.Symlink(filepath.Join(other, "secret"), filepath.Join(logsDir, "link.log"))
	s.FileDirs = []string{logsDir}
	s.TokenEnvs = []string{"LOKI_TOKEN=loki.internal:3100", "ANYWHERE"}
	file := func(path string) store.Source { return store.Source{Kind: "file", URL: path} }
	loki := func(addr, env string) store.Source { return store.Source{Kind: "loki", URL: addr, TokenEnv: env} }
	for _, c := range []struct {
		src store.Source
		ok  bool
	}{
		{file(filepath.Join(logsDir, "app.log")), true},
		{file(filepath.Join(logsDir, "sub", "app.log")), true},
		{file(filepath.Join(other, "secret")), false},
		{file(filepath.Join(logsDir, "..", filepath.Base(other), "secret")), false},
		{file(filepath.Join(logsDir, "link.log")), false}, // a link out of the folder
		{file(logsDir), false},
		{file("relative.log"), false},
		{file("/etc/passwd"), false},
		{loki("http://loki.internal:3100", ""), true},
		{loki("http://loki.internal:3100", "LOKI_TOKEN"), true},
		{loki("http://elsewhere.example", "LOKI_TOKEN"), false}, // the token is for one server
		{loki("http://elsewhere.example", "ANYWHERE"), true},
		{loki("http://loki.internal:3100", "AWS_SECRET_ACCESS_KEY"), false},
		{loki("http://loki.internal:3100", "LOGMASTER_TOKEN"), false}, // the default is for when none are named
	} {
		if err := s.allowed(c.src); (err == nil) != c.ok {
			t.Errorf("%s %s (token %q): allowed %v, want %v: %v", c.src.Kind, c.src.URL, c.src.TokenEnv, err == nil, c.ok, err)
		}
	}
	// With nothing said at the start: /var/log, and variables named for it.
	s.FileDirs, s.TokenEnvs = nil, nil
	if s.allowed(file("/var/log/app.log")) != nil || s.allowed(file("/home/me/.ssh/id_rsa")) == nil ||
		s.allowed(loki("http://x", "LOGMASTER_LOKI")) != nil || s.allowed(loki("http://x", "HOME")) == nil {
		t.Error("the defaults are not /var/log and LOGMASTER_…")
	}
	// What a source read when it was stored it may go on reading, with
	// other things about it changed; reading something else is asked anew.
	id, _ := st.SaveSource(store.Source{Name: "old", Kind: "file", URL: "/srv/app.log", MinLevel: "error", PollSeconds: 30})
	kept := store.Source{ID: id, Name: "renamed", Kind: "file", URL: "/srv/app.log"}
	if err := s.allowed(kept); err != nil {
		t.Errorf("a stored source may no longer read what it read: %v", err)
	}
	kept.URL = "/srv/other.log"
	if s.allowed(kept) == nil {
		t.Error("a stored source was pointed elsewhere unasked")
	}

	// The list of sources opens a file as a poll does: a link put in its
	// place since, out of the folder, is not followed for its size.
	s.FileDirs = []string{logsDir}
	s.Engine.FileDirs = s.FileDirs
	real := filepath.Join(logsDir, "real.log")
	os.WriteFile(real, []byte("0123456789"), 0o600)
	lid, _ := st.SaveSource(store.Source{Name: "linked", Kind: "file", URL: real, MinLevel: "error", PollSeconds: 30, Enabled: true})
	lsrc, _ := st.Source(lid)
	st.SetCursor(lsrc, "1")
	big := filepath.Join(other, "big")
	os.WriteFile(big, make([]byte, 100<<20), 0o600)
	os.Remove(real)
	os.Symlink(big, real)
	lr := httptest.NewRequest("GET", "/sources", nil)
	lr.Host = "localhost"
	lw := httptest.NewRecorder()
	s.Handler().ServeHTTP(lw, lr)
	if lw.Code != 200 || strings.Contains(lw.Body.String(), "MB unread") {
		t.Errorf("the list of sources tells the size of a file outside the folder: %d", lw.Code)
	}

	// And through the form: saving and testing alike.
	h := s.Handler()
	post := func(path string) string {
		form := url.Values{"name": {"x"}, "kind": {"file"}, "url": {"/etc/shadow"}, "min_level": {"error"}, "poll_seconds": {"30"}}
		r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		r.Host = "127.0.0.1:8377"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Header().Get("Location") + w.Body.String()
	}
	if out := post("/sources"); !strings.Contains(out, "allow-file-dir") {
		t.Errorf("saving a source of /etc/shadow: %s", out)
	}
	if out := post("/sources/test"); !strings.Contains(out, "allow-file-dir") {
		t.Errorf("testing a source of /etc/shadow was not refused")
	}
	if all, _ := st.Sources(); len(all) != 2 { // the two stored above, and none from the forms
		t.Errorf("%d sources are stored", len(all))
	}
}

// The client answers to the names it is known by, and to no other.
func TestKnownHost(t *testing.T) {
	s, st, _ := newServer(t)
	s.Hosts = []string{"logs.tailnet.example"}
	h := s.Handler()
	get := func(host string) int {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	own, _ := os.Hostname()
	for host, want := range map[string]int{"127.0.0.1:8377": 200, "localhost:8377": 200, "[::1]:8377": 200, "100.64.0.1:20030": 200,
		"logs.tailnet.example": 200, "LOGS.tailnet.example:443": 200, own + ":8377": 200,
		"evil.example:8377": 403, "127.0.0.1.evil.example": 403, "": 403} {
		if got := get(host); got != want {
			t.Errorf("asked as %q: %d, want %d", host, got, want)
		}
	}
	st.SetSetting(engine.KeyPublicURL, "https://logmaster.example/base")
	if get("logmaster.example") != 200 {
		t.Error("the name of its own address in the settings is not known")
	}
}

// The setup goes out as a file and is taken in by another logmaster:
// with no secret in it, and nothing that sends by itself turned on.
func TestSetupAsAFile(t *testing.T) {
	s, st, _ := newServer(t)
	s.FileDirs = []string{"/srv/logs"}
	st.SetSettings(map[string]string{engine.KeyAutoMode: "on", engine.KeyNotifyURL: "https://hooks.example/secret", engine.KeyTriageDaily: "77", engine.KeyTaskTemplate: "Fix {{title}}"})
	st.SetSettings(map[string]string{engine.KeyAnalysisEvery: "7", engine.KeyAnalysisDays: "90", engine.KeyAnalysisLists: "manual", engine.KeyAnalysisCombine: "1", engine.KeyAnalysisRaise: "1"})
	st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://loki:3100", Query: `{app="api"}`, TokenEnv: "LOGMASTER_LOKI", MinLevel: "warn", PollSeconds: 45, Enabled: true, Auto: true, Repo: "api", Ignore: "healthz", MaxBehindHours: 6})
	st.SaveSource(store.Source{Name: "files", Kind: "file", URL: "/srv/logs/app.log", MinLevel: "error", PollSeconds: 30, Enabled: true})
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/settings/export", nil)
	r.Host = "localhost"
	s.Handler().ServeHTTP(w, r)
	file := w.Body.Bytes()
	if w.Code != 200 || bytes.Contains(file, []byte("hooks.example")) || bytes.Contains(file, []byte("auto_mode")) {
		t.Fatalf("the setup file: %d\n%s", w.Code, file)
	}
	var parsed SetupFile
	if json.Unmarshal(file, &parsed) != nil || len(parsed.Sources) != 2 || parsed.Settings[engine.KeyTriageDaily] != "77" {
		t.Fatalf("the setup file is read as %+v", parsed)
	}
	// When an analysis runs by itself, and what it may do, is not in the
	// file, and is not taken from one that says it.
	for k := range engine.ScheduleDefaults {
		if _, ok := parsed.Settings[k]; ok {
			t.Errorf("%s is in the setup file", k)
		}
		parsed.Settings[k] = st.Setting(k, "")
	}
	file, _ = json.Marshal(parsed)

	// A password in an address is not stored from a form, and one stored
	// before that was refused does not go into a file.
	hform := url.Values{"name": {"withpw"}, "kind": {"loki"}, "url": {"http://me:hunter2@loki:3100"}, "min_level": {"error"}, "poll_seconds": {"30"}}
	pr := httptest.NewRequest("POST", "/sources", strings.NewReader(hform.Encode()))
	pr.Host = "localhost"
	pr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	pr.Header.Set("Sec-Fetch-Site", "same-origin")
	pw := httptest.NewRecorder()
	s.Handler().ServeHTTP(pw, pr)
	if loc := pw.Header().Get("Location"); !strings.Contains(loc, "err=") || strings.Contains(loc, "hunter2") {
		t.Fatalf("a source with a password in its address: %s", loc)
	}
	oldID, _ := st.SaveSource(store.Source{Name: "from-before", Kind: "loki", URL: "http://me:hunter2@loki:3100", MinLevel: "error", PollSeconds: 30})
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code == 200 || strings.Contains(w.Body.String(), "hunter2") {
		t.Fatalf("with a password in a stored address, the export gave: %d %s", w.Code, w.Body.String())
	}
	st.DeleteSource(oldID)
	// So with a token after a ? in the address: not stored from a form,
	// and one stored before is not written to a file.
	for _, address := range []string{"http://loki:3100/?token=hunter2", "http://loki:3100/#hunter2", "https://loki.example/#", "https://loki.example/?"} {
		hform.Set("url", address)
		hform.Set("query", `{app="api"}`)
		pr = httptest.NewRequest("POST", "/sources", strings.NewReader(hform.Encode()))
		pr.Host = "localhost"
		pr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		pr.Header.Set("Sec-Fetch-Site", "same-origin")
		pw = httptest.NewRecorder()
		s.Handler().ServeHTTP(pw, pr)
		if loc := pw.Header().Get("Location"); !strings.Contains(loc, "err=") || strings.Contains(loc, "hunter2") {
			t.Fatalf("a source with a token in its address: %s", loc)
		}
		oldID, _ = st.SaveSource(store.Source{Name: "from-before", Kind: "loki", URL: address, MinLevel: "error", PollSeconds: 30})
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code == 200 || address == "" || strings.Contains(w.Body.String(), "hunter2") {
			t.Fatalf("with a token in a stored address, the export gave: %d %s", w.Code, w.Body.String())
		}
		st.DeleteSource(oldID)
	}

	into, st2, _ := newServer(t)
	into.FileDirs = []string{"/srv/logs"}
	st2.SetSetting(engine.KeyAutoMode, "off")
	st2.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://old:3100", MinLevel: "error", PollSeconds: 30})
	h := into.Handler()
	take := func(body []byte) string {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, _ := mw.CreateFormFile("file", "setup.json")
		part.Write(body)
		mw.Close()
		r := httptest.NewRequest("POST", "/settings/import", &buf)
		r.Host = "localhost"
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusOK { // shown, and confirmed
			w = confirm(h, w.Body.String())
		}
		loc, _ := url.QueryUnescape(w.Header().Get("Location"))
		return loc
	}
	// One source the web client may not set up here: none of it is taken in.
	bad := bytes.Replace(file, []byte("/srv/logs/app.log"), []byte("/etc/shadow"), 1)
	if loc := take(bad); !strings.Contains(loc, "err=") || !strings.Contains(loc, "allow-file-dir") {
		t.Fatalf("a setup with a file from elsewhere: %s", loc)
	}
	if all, _ := st2.Sources(); len(all) != 1 || st2.SettingInt(engine.KeyTriageDaily, 200) != 200 {
		t.Fatal("a refused setup changed something")
	}
	if loc := take([]byte(`{"rules":[]}`)); !strings.Contains(loc, "err=") {
		t.Fatalf("a file that is no setup: %s", loc)
	}
	// A source of a file that says nothing of how often: five minutes.
	if loc := take([]byte(`{"logmaster_setup":1,"sources":[{"name":"unsaid","kind":"loki","url":"http://loki:3100","query":"{app=\"api\"}","min_level":"error"}]}`)); !strings.Contains(loc, "msg=") {
		t.Fatal(loc)
	}
	for _, x := range func() []store.Source { a, _ := st2.Sources(); return a }() {
		if x.Name == "unsaid" {
			if x.PollSeconds != 300 {
				t.Fatalf("with none said in the file, it is read every %d seconds", x.PollSeconds)
			}
			st2.DeleteSource(x.ID)
		}
	}
	if loc := take(file); !strings.Contains(loc, "msg=") || !strings.Contains(loc, "1 sources added, 1 updated") {
		t.Fatalf("the setup: %s", loc)
	}
	all, _ := st2.Sources()
	if len(all) != 2 {
		t.Fatalf("%d sources", len(all))
	}
	for _, src := range all {
		if src.Auto {
			t.Errorf("the source %s was allowed auto mode by a file", src.Name)
		}
		if src.Name == "prod" && (src.URL != "http://loki:3100" || src.PollSeconds != 45 || src.MaxBehindHours != 6 || src.Ignore != "healthz") {
			t.Errorf("prod is %+v", src)
		}
	}
	if st2.Setting(engine.KeyAutoMode, "") != "off" || st2.Setting(engine.KeyNotifyURL, "") != "" || st2.SettingInt(engine.KeyTriageDaily, 0) != 77 || st2.Setting(engine.KeyTaskTemplate, "") != "Fix {{title}}" {
		t.Error("the settings taken in are not those of the file, or more than those")
	}
	for k := range engine.ScheduleDefaults {
		if v := st2.Setting(k, ""); v != "" {
			t.Errorf("a file set %s to %q", k, v)
		}
	}
}

// One goes through the error list an error at a time, and the log page
// sets a JSON line out and searches a stretch back from now.
func TestNextInTheListAndTheLogPage(t *testing.T) {
	s, st, eng := newServer(t)
	logFile := filepath.Join(t.TempDir(), "app.log")
	now := time.Now().Format("2006-01-02T15:04:05")
	os.WriteFile(logFile, []byte(`{"time":"`+now+`","level":"error","msg":"json broke","order":12}`+"\n"), 0o600)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: logFile, MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR beta broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR gamma broke", Service: "api"}})
	eng.Tick(context.Background())
	h := s.Handler()
	do := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	list, _, _ := st.Find(store.Filter{States: views[0].States}, 10, 0)
	if len(list) != 3 {
		t.Fatalf("%d errors wait", len(list))
	}
	page := func(i int) string { return "/incident/" + strconv.FormatInt(list[i].ID, 10) }
	if body := do("GET", page(0), nil).Body.String(); !strings.Contains(body, `name="then" value="next"`) || !strings.Contains(body, "Auto mode") || !strings.Contains(body, "does not allow auto mode") {
		t.Fatal("the error page has no way to the next, or does not say why auto mode leaves the error")
	}
	// A form cut off on its way does nothing: the error is not approved
	// with what the program would have chosen in place of what was sent.
	cut := httptest.NewRequest("POST", page(0)+"/approve", io.MultiReader(strings.NewReader("then=next&repos=ap"), failing{}))
	cut.Host = "localhost"
	cut.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cut.Header.Set("Sec-Fetch-Site", "same-origin")
	cw := httptest.NewRecorder()
	h.ServeHTTP(cw, cut)
	if ds, _ := st.Dispatches(list[0].ID); len(ds) != 0 || !strings.Contains(cw.Header().Get("Location"), "err=") {
		t.Fatalf("a form cut off: %s, %d tasks made", cw.Header().Get("Location"), len(ds))
	}
	if loc := do("POST", page(0)+"/approve", url.Values{"task": {strings.Repeat("x", maxActionForm)}}).Header().Get("Location"); !strings.Contains(loc, "err=") {
		t.Fatalf("a form too large: %s", loc)
	}
	if ds, _ := st.Dispatches(list[0].ID); len(ds) != 0 {
		t.Fatal("a form too large made a task")
	}
	// Put away the second: on to the third. Then the third: round to the first.
	if loc := do("POST", page(1)+"/dismiss", url.Values{"then": {"next"}}).Header().Get("Location"); !strings.HasPrefix(loc, page(2)+"?") {
		t.Fatalf("after the second, to %s", loc)
	}
	if loc := do("POST", page(2)+"/reject", url.Values{"then": {"next"}, "reason": {"not ours"}}).Header().Get("Location"); !strings.HasPrefix(loc, page(0)+"?") {
		t.Fatalf("after the third, to %s", loc)
	}
	// A reject that is refused stays where it is.
	if loc := do("POST", page(0)+"/reject", url.Values{"then": {"next"}, "days": {"x"}}).Header().Get("Location"); !strings.HasPrefix(loc, page(0)+"?err=") {
		t.Fatalf("refused, to %s", loc)
	}
	if loc := do("POST", page(0)+"/dismiss", url.Values{"then": {"next"}}).Header().Get("Location"); !strings.HasPrefix(loc, "/?") {
		t.Fatalf("after the last, to %s", loc)
	}
	if loc := do("POST", page(0)+"/reopen", nil).Header().Get("Location"); !strings.HasPrefix(loc, page(0)) {
		t.Fatalf("with no word of the next, to %s", loc)
	}

	body := do("GET", "/logs?source="+strconv.FormatInt(id, 10)+"&span=15m&from=2001-01-01T00:00&to=2001-01-01T01:00", nil).Body.String()
	if !strings.Contains(body, "json broke") || !strings.Contains(body, "<details>") || !strings.Contains(body, "&#34;order&#34;: 12") {
		t.Fatalf("the log page with a stretch from now and a JSON line:\n%s", body[strings.Index(body, "<main"):])
	}
	if !strings.Contains(body, `name="span" value="24h"`) || !strings.Contains(body, `<option value="fatal"`) {
		t.Fatal("the log page lacks the stretches or the fatal level")
	}
	if w := do("GET", "/healthz", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("healthz: %d %s", w.Code, w.Body.String())
	}
	// A source is read at a click: not when its hour is up, but in the
	// next round. One that is off is not.
	fh, _ := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(`{"time":"` + now + `","level":"error","msg":"read at a click"}` + "\n")
	fh.Close()
	st.SaveSource(store.Source{ID: id, Name: "prod", Kind: "file", URL: logFile, MinLevel: "error", PollSeconds: 3600, Repo: "api", Enabled: true})
	read := "/sources/" + strconv.FormatInt(id, 10) + "/read"
	eng.Tick(context.Background()) // its first read, by itself
	for i := 0; i < 200 && st.StateCounts()[store.StateDismissed]+st.StateCounts()[store.StateProposed]+st.StateCounts()[store.StateNew] < 3; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	fh, _ = os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(`{"time":"` + now + `","level":"error","msg":"logged after the first read"}` + "\n")
	fh.Close()
	eng.Tick(context.Background())
	time.Sleep(100 * time.Millisecond)
	if found, _, _ := st.Find(store.Filter{States: []string{store.StateNew, store.StateProposed, store.StateOther}, Text: "after the first read"}, 5, 0); len(found) != 0 {
		t.Fatal("the source was read again before its time, unasked")
	}
	if body := do("GET", "/sources", nil).Body.String(); !strings.Contains(body, `action="`+read+`"`) {
		t.Fatal("the list of sources has no way to read one now")
	}
	if loc := do("POST", read, nil).Header().Get("Location"); !strings.Contains(loc, "msg=") {
		t.Fatalf("read now: %s", loc)
	}
	eng.Tick(context.Background())
	for i := 0; ; i++ {
		if found, _, _ := st.Find(store.Filter{States: []string{store.StateNew, store.StateProposed, store.StateOther}, Text: "after the first read"}, 5, 0); len(found) == 1 {
			break
		} else if i > 300 {
			t.Fatal("asked to be read now, the source was not")
		}
		time.Sleep(10 * time.Millisecond)
	}
	st.SaveSource(store.Source{ID: id, Name: "prod", Kind: "file", URL: logFile, MinLevel: "error", PollSeconds: 3600, Repo: "api", Enabled: false})
	if loc := do("POST", read, nil).Header().Get("Location"); !strings.Contains(loc, "err=") {
		t.Fatalf("a source that is off was read: %s", loc)
	}
	// How often a source is read, with the field emptied, left out, and
	// with the least said: five minutes, five minutes, five seconds. Less
	// than that, or no number, is refused and not made into another.
	for name, form := range map[string]url.Values{
		"emptied": {"poll_seconds": {""}}, "left-out": {}, "least": {"poll_seconds": {"5"}}, "less": {"poll_seconds": {"1"}}, "words": {"poll_seconds": {"often"}}} {
		form.Set("name", name)
		form.Set("kind", "loki")
		form.Set("url", "http://loki:3100")
		form.Set("min_level", "error")
		form.Set("query", `{app="api"}`)
		want := "msg="
		if name == "less" || name == "words" {
			want = "err=poll"
		}
		if loc := do("POST", "/sources", form).Header().Get("Location"); !strings.Contains(loc, want) {
			t.Fatalf("%s: %s", name, loc)
		}
	}
	every := map[string]int{}
	all, _ := st.Sources()
	for _, x := range all {
		every[x.Name] = x.PollSeconds
	}
	if every["emptied"] != 300 || every["left-out"] != 300 || every["least"] != 5 || len(every) != 4 {
		t.Fatalf("read every: %v", every)
	}
	if body := do("GET", "/sources/new", nil).Body.String(); !strings.Contains(body, `name="poll_seconds" min="5" value="300"`) {
		t.Fatal("a new source is not read every five minutes until the user says otherwise")
	}
	if body := do("GET", "/sources/new", nil).Body.String(); strings.Contains(body, `name="auto" value="1" checked`) {
		t.Fatal("a new source is allowed auto mode before anyone has said so")
	}
}

// failing is a body that breaks off.
type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// Adding to the rule triage suggests can go on to the next error, as
// rejecting can; one that is refused stays where it is.
func TestAddToRuleAndNext(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR beta broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR gamma broke", Service: "api"}})
	incs, err := st.Incidents([]string{store.StateNew}, 10, 0)
	if err != nil || len(incs) != 3 {
		t.Fatalf("%d errors, %v", len(incs), err)
	}
	if err := st.Reject(incs[0].ID, "noise", false, 0); err != nil {
		t.Fatal(err)
	}
	rules, _ := st.Rules(0)
	for _, inc := range incs[1:] {
		if err := st.Triaged(inc.ID, inc.Gen, store.StateProposed, "operational", "t", "r", "", "", rules[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	h := s.Handler()
	do := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	page := func(i int) string { return "/incident/" + strconv.FormatInt(incs[i].ID, 10) }
	if body := do("GET", page(1), nil).Body.String(); !strings.Contains(body, "Same issue: add to existing rule") || !strings.Contains(body, "Add &amp; next") || !strings.Contains(body, "Do not fix &amp; next") {
		t.Fatal("the error page does not offer both, or not the next")
	}
	next := url.Values{"rule": {strconv.FormatInt(rules[0].ID, 10)}, "then": {"next"}}
	if loc := do("POST", page(1)+"/merge", url.Values{"rule": {"999"}, "then": {"next"}}).Header().Get("Location"); !strings.HasPrefix(loc, page(1)+"?err=") {
		t.Fatalf("refused, to %s", loc)
	}
	if loc := do("POST", page(1)+"/merge", next).Header().Get("Location"); !strings.HasPrefix(loc, page(2)+"?") {
		t.Fatalf("after the first, to %s", loc)
	}
	if inc, _ := st.Incident(incs[1].ID); inc.State != store.StateSuppressed || inc.RuleID != rules[0].ID {
		t.Fatalf("added, the error is %+v", inc)
	}
	if loc := do("POST", page(2)+"/merge", next).Header().Get("Location"); !strings.HasPrefix(loc, "/?") {
		t.Fatalf("after the last, to %s", loc)
	}
}
