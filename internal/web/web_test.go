package web

import (
	"bytes"
	"context"
	"errors"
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
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

func TestRefusedSettingsChangeNothing(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := (&Server{Engine: eng, Store: st, Hosts: []string{"example.com"}, FileDirs: []string{"*"}, TokenEnvs: []string{"*"}}).Handler()
	post := func(form url.Values) *httptest.ResponseRecorder {
		form.Set("seen", seenOf(h, "/settings"))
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
	h := (&Server{Engine: eng, Store: st, Hosts: []string{"example.com"}, FileDirs: []string{"*"}, TokenEnvs: []string{"*"}}).Handler()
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

// The list is searched, many are put away at a time, a source is tried
// from its form, and every page of the client is still drawn.
func TestListSearchBulkAndSourceTest(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	logFile := filepath.Join(t.TempDir(), "app.log")
	now := time.Now().Format("2006-01-02T15:04:05")
	os.WriteFile(logFile, []byte(now+" INFO started\n"+now+" ERROR order 12 could not be saved\n"+now+" ERROR health check failed\n"), 0o600)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: logFile, MinLevel: "error", PollSeconds: 3600, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR beta broke", Service: "api"},
		{Time: time.Now(), Line: "ERROR gamma broke", Service: "web"}})
	eng.Tick(context.Background())
	h := (&Server{Engine: eng, Store: st, Hosts: []string{"example.com"}, FileDirs: []string{"*"}, TokenEnvs: []string{"*"}}).Handler()
	do := func(method, path string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	body := do("GET", "/?q=alpha&sort=recent", nil).Body.String()
	if !strings.Contains(body, "alpha broke") || strings.Contains(body, "beta broke") || !strings.Contains(body, "1 matching") {
		t.Fatalf("the search shows:\n%s", body)
	}
	if !strings.Contains(body, `href="/?view=waiting&amp;q=alpha&amp;sort=recent"`) && !strings.Contains(body, `href="/?view=waiting&q=alpha&sort=recent"`) {
		t.Fatalf("the links to the other lists lose the search:\n%s", body)
	}
	if body = do("GET", "/?q=0&source=0", nil).Body.String(); !strings.Contains(body, `view=waiting&amp;q=0"`) && !strings.Contains(body, `view=waiting&q=0"`) {
		t.Fatalf("a search for 0 is lost in the links:\n%s", body)
	}
	// A Loki sign-in that cannot work is refused when the source is saved, and a good one is read back.
	loki := url.Values{"name": {"cloud"}, "kind": {"loki"}, "url": {"http://loki.test"}, "query": {`{app="api"}`}, "min_level": {"error"}, "auth_user": {"123456"}}
	if w := do("POST", "/sources", loki); !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Fatal("a user name with no token variable was saved")
	}
	loki.Set("token_env", "LOKI_TOKEN")
	if w := do("POST", "/sources", loki); !strings.Contains(w.Header().Get("Location"), "msg=") {
		t.Fatalf("a good sign-in was refused: %s", w.Header().Get("Location"))
	}
	if all, _ := st.Sources(); len(all) != 2 || all[0].User != "123456" || all[0].TokenEnv != "LOKI_TOKEN" {
		t.Fatalf("sources %+v", all)
	}
	incs, _, _ := st.Find(store.Filter{States: []string{store.StateProposed}}, 10, 0)
	if len(incs) != 3 {
		t.Fatalf("%d errors, want 3", len(incs))
	}
	w := do("POST", "/incidents/bulk", url.Values{"here": {"view=errors&q=x"}, "action": {"dismiss"},
		"id": {strconv.FormatInt(incs[0].ID, 10), strconv.FormatInt(incs[1].ID, 10)}})
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "/?view=errors&q=x&msg=2+issues+dismissed") {
		t.Fatalf("after putting two away: %s", loc)
	}
	if c := st.StateCounts(); c[store.StateDismissed] != 2 || c[store.StateProposed] != 1 {
		t.Fatalf("counts %v", c)
	}

	// A number of days that is none leaves a rule as it was: it must not run out by it.
	if w := do("POST", "/incident/"+strconv.FormatInt(incs[2].ID, 10)+"/reject", url.Values{"reason": {"noise"}, "days": {"106752"}}); !strings.Contains(w.Header().Get("Location"), "err=") {
		t.Fatal("rejected for more days than there are")
	}
	do("POST", "/incident/"+strconv.FormatInt(incs[2].ID, 10)+"/reject", url.Values{"reason": {"noise"}, "days": {"10"}})
	rules, _ := st.Rules(0)
	if len(rules) != 1 || rules[0].ExpiresAt <= time.Now().Unix() {
		t.Fatalf("rules %+v", rules)
	}
	was := rules[0]
	for _, days := range []string{"106752", "x", "0", ""} {
		edit := "/rules/" + strconv.FormatInt(was.ID, 10) + "/edit"
		if w := do("POST", edit, url.Values{"reason": {"changed"}, "expiry": {"days"}, "days": {days}}); !strings.Contains(w.Header().Get("Location"), "err=") {
			t.Fatalf("a rule was given %q days", days)
		}
	}
	if now, _ := st.Rule(was.ID); now.ExpiresAt != was.ExpiresAt || now.Reason != "noise" {
		t.Fatalf("a refused change changed the rule: %+v", now)
	}
	// A rule needs no reason: made, by one or by many, or changed, it says that none was given.
	do("POST", "/rules/"+strconv.FormatInt(was.ID, 10)+"/edit", url.Values{"reason": {" "}, "expiry": {"keep"}})
	for _, inc := range incs[:2] { // put away above
		do("POST", "/incident/"+strconv.FormatInt(inc.ID, 10)+"/reopen", nil)
	}
	do("POST", "/incident/"+strconv.FormatInt(incs[0].ID, 10)+"/reject", nil)
	do("POST", "/incidents/bulk", url.Values{"action": {"reject"}, "id": {strconv.FormatInt(incs[1].ID, 10)}})
	for _, id := range []int64{incs[0].ID, incs[1].ID, incs[2].ID} {
		inc, _ := st.Incident(id)
		if rule, err := st.Rule(inc.RuleID); err != nil || rule.Reason != store.NoReason {
			t.Errorf("error %d, with no reason given: %+v, %v", id, rule, err)
		}
	}

	// The form as it stands is tried: not yet saved, with a line to pass over.
	form := url.Values{"name": {"new"}, "kind": {"file"}, "url": {logFile}, "min_level": {"error"}, "repo": {"api"},
		"service_label": {"shop"}, "ignore": {"health check"}, "enabled": {"1"}}
	body = do("POST", "/sources/test", form).Body.String()
	if !strings.Contains(body, "Read 3 lines") || !strings.Contains(body, "forming 1 issue.") || !strings.Contains(body, "could not be saved") ||
		!strings.Contains(body, `>health check</textarea>`) {
		t.Fatalf("the test of a source shows:\n%s", body)
	}
	if sources, _ := st.Sources(); len(sources) != 2 || st.StateCounts()[store.StateNew] != 0 {
		t.Fatal("trying a source stored something")
	}
	form.Set("ignore", "/(/")
	if body = do("POST", "/sources/test", form).Body.String(); !strings.Contains(body, "Could not read source") {
		t.Fatal("a bad pattern was not said")
	}

	for _, path := range []string{"/", "/?view=dismissed", "/?view=nerdr", "/incident/" + strconv.FormatInt(incs[0].ID, 10),
		"/incident/" + strconv.FormatInt(incs[2].ID, 10), "/rules", "/sources", "/sources/new", "/sources/" + strconv.FormatInt(id, 10), "/settings", "/logs"} {
		if w := do("GET", path, nil); w.Code != 200 || !strings.Contains(w.Body.String(), "</html>") {
			t.Fatalf("%s: %d, the page is not whole", path, w.Code)
		}
	}

	// What could not be done to some of those ticked is said, with why.
	if all, _, _ := st.Find(store.Filter{States: []string{store.StateDismissed, store.StateSuppressed}}, 10, 0); len(all) > 0 {
		w := do("POST", "/incidents/bulk", url.Values{"id": {strconv.FormatInt(all[0].ID, 10)}, "action": {"retriage"}})
		if loc, _ := url.QueryUnescape(w.Header().Get("Location")); !strings.Contains(loc, "0 of 1") || !strings.Contains(loc, "skipped") {
			t.Fatalf("judging again one that cannot be answers %q", loc)
		}
	} else {
		t.Fatal("no error put away or rejected to try it on")
	}

	// When some could not be done, the answer says how many were, with the error.
	if _, err := bulkAnswer("dismiss", "dismissed", 1, 1, 2, errors.New("disk full")); err == nil || !strings.Contains(err.Error(), "1 of 2 issues dismissed") || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("one done and one failed answers %v", err)
	}

	// The folder nerdr runs for is a setting: one that is no folder is
	// refused and nothing is saved, one that is a folder is kept.
	set := func(folder string) string {
		form := url.Values{} // the form as the page gives it, with the folder changed
		for _, k := range settingKeys {
			form.Set(k, st.Setting(k, settingDefaults[k]))
		}
		form.Set("nerdr_folder", folder)
		form.Set("seen", seenOf(h, "/settings"))
		return do("POST", "/settings", form).Header().Get("Location")
	}
	if loc := set("/no/such/folder/of/nerdr"); !strings.Contains(loc, "err=") || st.Setting(engine.KeyNerdrFolder, "") != "" {
		t.Fatalf("a folder that is none was taken: %s", loc)
	}
	dir := t.TempDir()
	if loc := set(dir); strings.Contains(loc, "err=") || st.Setting(engine.KeyNerdrFolder, "") != dir || eng.NerdrFolder() != dir {
		t.Fatalf("a folder was not taken: %s", loc)
	}
	if body = do("GET", "/settings", nil).Body.String(); !strings.Contains(body, `name="nerdr_folder" value="`+dir+`"`) {
		t.Fatal("the settings do not show the folder")
	}
	eng.FixedNerdrFolder = "/started/with"
	if set(""); st.Setting(engine.KeyNerdrFolder, "") != dir || eng.NerdrFolder() != "/started/with" {
		t.Fatal("the folder the program was started with did not stand")
	}
	eng.FixedNerdrFolder = ""

	// The do-not-fix list goes out as a file and comes in as one: what is
	// here already is said to be, and a file that is none is refused.
	out := do("GET", "/rules/export", nil)
	if out.Code != 200 || !strings.Contains(out.Header().Get("Content-Disposition"), "attachment") || !strings.Contains(out.Body.String(), `"logmaster_rules": 1`) {
		t.Fatalf("the export: %d %s", out.Code, out.Body.String())
	}
	upload := func(content string) string {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, _ := mw.CreateFormFile("file", "rules.json")
		part.Write([]byte(content))
		mw.Close()
		r := httptest.NewRequest("POST", "/rules/import", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		loc, _ := url.QueryUnescape(w.Header().Get("Location"))
		return loc
	}
	if loc := upload(out.Body.String()); !strings.Contains(loc, "msg=Imported 0 rules") || !strings.Contains(loc, "already existed") {
		t.Fatalf("the list taken in where it came from answers %q", loc)
	}
	if loc := upload("not a file of rules"); !strings.Contains(loc, "err=") {
		t.Fatalf("a file that is none answers %q", loc)
	}
	if body = do("GET", "/rules", nil).Body.String(); !strings.Contains(body, `href="/rules/export"`) || !strings.Contains(body, `action="/rules/import"`) {
		t.Fatal("the rules page gives no way to share the list")
	}

	// The triage page shows what waits for the agent and what it has
	// said, and has nothing to change anything with.
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR epsilon broke", Service: "api"}})
	st.LogTriage(incs[0].ID, "claude", 120, 30, "code_bug", "a nil map is written to", "")
	st.LogTriage(incs[0].ID, "claude", 0, 0, "", "", "the agent did not answer")
	body = do("GET", "/triage", nil).Body.String()
	for _, want := range []string{"epsilon broke", "queued", "the agent did not answer", "a nil map is written to", "Code bug", `href="/triage" class="on"`, "</html>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the triage page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<form") || strings.Contains(body, "<button") {
		t.Fatal("the triage page has something to change things with")
	}
	eng.Tick(context.Background())

	// The form that approves says which nerdr its repos were of.
	if body = do("GET", "/incident/"+strconv.FormatInt(incs[0].ID, 10), nil).Body.String(); strings.Contains(body, `/approve?`) && !strings.Contains(body, `name="folder"`) {
		t.Fatal("the approve form does not say which nerdr it is for")
	}

	// What takes the tasks is chosen under Settings: a folder of task
	// files needs its folder said, and is then what the tasks go to.
	choose := func(receiver, dir string) string {
		form := url.Values{}
		for _, k := range settingKeys {
			form.Set(k, st.Setting(k, settingDefaults[k]))
		}
		form.Set("receiver", receiver)
		form.Set("task_dir", dir)
		form.Set("seen", seenOf(h, "/settings"))
		return do("POST", "/settings", form).Header().Get("Location")
	}
	had := eng.Nerdr
	swCtx, swStop := context.WithCancel(context.Background())
	sw := nerdr.NewSwitch(swCtx, "/no/such/nerdr")
	go func() {
		for {
			select {
			case <-swCtx.Done():
				return
			case <-sw.Events():
			}
		}
	}()
	eng.Nerdr = sw
	defer func() { swStop(); eng.Nerdr = had }()
	if loc := choose("files", ""); !strings.Contains(loc, "err=") {
		t.Fatalf("a folder of task files with no folder was taken: %s", loc)
	}
	if loc := choose("files", "relative/folder"); !strings.Contains(loc, "err=") {
		t.Fatalf("a folder with no whole path was taken: %s", loc)
	}
	tasks := filepath.Join(t.TempDir(), "tasks")
	if loc := choose("files", tasks); strings.Contains(loc, "err=") || eng.NerdrFolder() != "file:"+tasks {
		t.Fatalf("a folder of task files was not taken: %s, %q", loc, eng.NerdrFolder())
	}
	if body = do("GET", "/settings", nil).Body.String(); !strings.Contains(body, `<option value="files" selected>`) || !strings.Contains(body, `name="task_dir" value="`+tasks+`"`) {
		t.Fatal("the settings do not show the folder of task files")
	}
	// The error page says what the task goes to, promises a review of
	// nerdr only, and offers nothing to send with when nothing takes it.
	page := func() string {
		open, _, _ := st.Find(store.Filter{States: []string{store.StateProposed}}, 1, 0)
		return do("GET", "/incident/"+strconv.FormatInt(open[0].ID, 10), nil).Body.String()
	}
	if body = page(); !strings.Contains(body, "Approve and send to task folder") || !strings.Contains(body, "Code review is not requested automatically") {
		t.Fatalf("with a task folder, the error page says:\n%s", body)
	}
	if loc := choose("none", ""); strings.Contains(loc, "err=") {
		t.Fatal(loc)
	}
	if body = page(); strings.Contains(body, `/approve?`) || !strings.Contains(body, "No task receiver is configured") {
		t.Fatal("with nothing to take the tasks, the error page still offers to send")
	}
	// A folder of nerdr's that is gone does not stand in the way of
	// choosing something else, and is refused when nerdr is chosen.
	st.SetSetting(engine.KeyNerdrFolder, "/gone/since")
	if loc := choose("files", tasks); strings.Contains(loc, "err=") {
		t.Fatalf("with nerdr's folder gone, a task folder was refused: %s", loc)
	}
	if loc := choose("nerdr", ""); !strings.Contains(loc, "err=") {
		t.Fatal("nerdr was chosen with a folder that is gone")
	}
	st.SetSetting(engine.KeyNerdrFolder, dir)
	if loc := choose("nerdr", ""); strings.Contains(loc, "err=") || eng.NerdrFolder() != dir {
		t.Fatalf("back to nerdr: %s, %q", loc, eng.NerdrFolder())
	}

	// Each source in the list says how it is changed, and the way leads to its form.
	if body = do("GET", "/sources", nil).Body.String(); !strings.Contains(body, `<a class="edit" href="/sources/`+strconv.FormatInt(id, 10)+`"`) {
		t.Fatalf("the list of sources gives no way to change one:\n%s", body)
	}
	if body = do("GET", "/sources/"+strconv.FormatInt(id, 10), nil).Body.String(); !strings.Contains(body, `name="id" value="`+strconv.FormatInt(id, 10)+`"`) {
		t.Fatal("a source's page is not the form that changes it")
	}

	// What a list offers to do with many fits the states of its errors:
	// one that waits for triage can be put away, not sent to triage again.
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR delta broke", Service: "api"}})
	body = do("GET", "/?view=waiting", nil).Body.String()
	if !strings.Contains(body, "delta broke") || !strings.Contains(body, `value="dismiss"`) || strings.Contains(body, `value="retriage"`) {
		t.Fatalf("the list of those waiting for triage offers:\n%s", body)
	}
	// Judged, it is in the error list, where it can be.
	eng.Tick(context.Background())
	if body = do("GET", "/", nil).Body.String(); !strings.Contains(body, "delta broke") || !strings.Contains(body, `value="retriage"`) {
		t.Fatal("the error list does not offer to triage again")
	}
}

// app.js keeps the list up to date by these parts of the page.
func TestListHasLiveParts(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := (&Server{Engine: eng, Store: st, Hosts: []string{"example.com"}}).Handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/?q=x", nil))
	for _, part := range []string{"nav", "status", "tabs", "export", "export-hint", "list"} {
		if n := strings.Count(w.Body.String(), `data-live="`+part+`"`); n != 1 {
			t.Errorf("part %q is in the page %d times, want once", part, n)
		}
	}
}
