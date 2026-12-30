package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

func getPage(s *Server, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Host = "localhost"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// The lists of what is not to be fixed go out as files: all pages of the
// one asked for, with its filter, and none of the other lists.
func TestIssuesAsAFile(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/x.log", MinLevel: "error", PollSeconds: 30})
	src, _ := st.Source(id)
	var lines []logs.Entry
	word := func(i int) string { return string(rune('a'+i/26)) + string(rune('a'+i%26)) + "zz" }
	for i := range pageSize + 5 {
		lines = append(lines, logs.Entry{Time: time.Now(), Line: "ERROR " + word(i) + " broke", Service: "api"})
	}
	lines = append(lines, logs.Entry{Time: time.Now(), Line: "ERROR rejected thing", Service: "web"}, logs.Entry{Time: time.Now(), Line: "ERROR still open", Service: "web"})
	eng.Ingest(src, lines)
	all, _, err := st.Find(store.Filter{States: []string{store.StateNew, store.StateProposed}}, -1, 0)
	if err != nil || len(all) != pageSize+7 {
		t.Fatalf("%d issues, %v", len(all), err)
	}
	for _, inc := range all {
		switch {
		case strings.Contains(inc.Template, "rejected"):
			if _, err := st.RejectMany([]int64{inc.ID}, map[int64]int64{inc.ID: inc.Gen}, "known noise", false, 0); err != nil {
				t.Fatal(err)
			}
		case !strings.Contains(inc.Template, "still open"):
			if err := st.SetState(inc.ID, store.StateOther, inc.State); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(query string) (file IssueFile) {
		t.Helper()
		w := getPage(s, "/incidents/export?"+query)
		if w.Code != 200 || !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &file); err != nil {
			t.Fatal(err)
		}
		return file
	}
	if file := read("view=other"); len(file.Items) != pageSize+5 || file.List != "Not a code bug" || file.Items[0].Source != "prod" {
		t.Errorf("not a code bug: %d issues of %q", len(file.Items), file.List)
	}
	if file := read("view=other&q=" + word(3)); len(file.Items) != 1 {
		t.Errorf("filtered: %d issues", len(file.Items))
	}
	if file := read("view=suppressed"); len(file.Items) != 1 || file.Items[0].RuleReason != "known noise" || file.Items[0].Service != "web" {
		t.Errorf("do not fix: %+v", file.Items)
	}
	if file := read("view=suppressed&source=" + strconv.FormatInt(id+1, 10)); file.Items == nil || len(file.Items) != 0 {
		t.Errorf("of another source: %+v", file.Items)
	}
	if w := getPage(s, "/incidents/export?view=errors"); w.Code != 404 {
		t.Errorf("a list that is not exported: %d", w.Code)
	}
	for view, want := range map[string]bool{"other": true, "suppressed": true, "errors": false} {
		if got := strings.Contains(getPage(s, "/?view="+view).Body.String(), "/incidents/export?view="+view); got != want {
			t.Errorf("the list %s has a link to export it: %v", view, got)
		}
	}
	if body := getPage(s, "/?view=other&q=broke").Body.String(); !strings.Contains(body, `/incidents/export?view=other&amp;q=broke"`) {
		t.Error("the link does not keep the filter")
	}
}

// An error triage took for a bug, and the agent that was to fix it did not:
// what triage said is not given as the reason of the verdict it has now.
func TestExportedFinding(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/x.log", MinLevel: "error", PollSeconds: 30, Repo: "api"})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 1, 0)
	if err := st.Triaged(incs[0].ID, incs[0].Gen, store.StateProposed, "code_bug", "Alpha", "a nil map is written to", "api", "", 0); err != nil {
		t.Fatal(err)
	}
	d, err := st.Approve(incs[0].ID, store.Dispatch{Branch: "x", Repo: "api", Task: "t", Actor: "user"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, why := store.DispatchNoFix, "the card was declined"
	if err := st.UpdateDispatch(d.ID, store.DispatchUpdate{State: &state, Status: &why, NoFix: store.NoFix{State: store.StateOther, Verdict: "not_an_error"}}); err != nil {
		t.Fatal(err)
	}
	var file struct{ Issues []map[string]any }
	json.Unmarshal(getPage(s, "/incidents/export?view=other").Body.Bytes(), &file)
	if len(file.Issues) != 1 {
		t.Fatalf("%d issues", len(file.Issues))
	}
	x := file.Issues[0]
	if _, ok := x["reason"]; ok || x["verdict"] != "not_an_error" || x["triage_reason"] != "a nil map is written to" || x["finding"] != why {
		t.Errorf("exported as %v", x)
	}
}

// The sources go out alone too, and taken in they leave the settings as
// they are and lead back to the sources.
func TestSourcesAsAFile(t *testing.T) {
	s, st, _ := newServer(t)
	st.SetSetting(engine.KeyTriageDaily, "77")
	st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://loki:3100", Query: `{app="api"}`, MinLevel: "error", PollSeconds: 45, Enabled: true})
	if body := getPage(s, "/sources").Body.String(); !strings.Contains(body, `href="/sources/export"`) {
		t.Error("the sources have no link to export them")
	}
	w := getPage(s, "/sources/export")
	var file SetupFile
	if err := json.Unmarshal(w.Body.Bytes(), &file); err != nil || len(file.Settings) != 0 || len(file.Sources) != 1 {
		t.Fatalf("the sources: %v %s", err, w.Body.String())
	}

	into, st2, _ := newServer(t)
	h := into.Handler()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("from", "sources")
	part, _ := mw.CreateFormFile("file", "sources.json")
	part.Write(w.Body.Bytes())
	mw.Close()
	r := httptest.NewRequest("POST", "/settings/import", &buf)
	r.Host = "localhost"
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	shown := httptest.NewRecorder()
	h.ServeHTTP(shown, r)
	body := shown.Body.String()
	if shown.Code != 200 || !strings.Contains(body, `name="from" value="sources"`) {
		t.Fatalf("the import shows %d", shown.Code)
	}
	form := url.Values{"from": {"sources"}, "setup": {string(mustJSON(t, file))}, "mark": {between(body, `name="mark" value="`, `"`)}}
	r = httptest.NewRequest("POST", "/settings/import/confirm", strings.NewReader(form.Encode()))
	r.Host = "localhost"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	done := httptest.NewRecorder()
	h.ServeHTTP(done, r)
	if loc := done.Header().Get("Location"); !strings.HasPrefix(loc, "/sources?msg=") {
		t.Errorf("confirmed, it leads to %s", loc)
	}
	if all, _ := st2.Sources(); len(all) != 1 || all[0].Enabled || st2.SettingInt(engine.KeyTriageDaily, 200) != 200 {
		t.Errorf("taken in: %+v", all)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func between(s, from, to string) string {
	_, s, _ = strings.Cut(s, from)
	s, _, _ = strings.Cut(s, to)
	return s
}

// Everything goes out in one file. Taken in, the settings, sources and rules
// are stored when they are confirmed, the rules for the sources that came
// with them, and the issues are left out.
func TestEverythingAsAFile(t *testing.T) {
	s, st, eng := newServer(t)
	st.SetSetting(engine.KeyTriageDaily, "77")
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "loki", URL: "http://loki:3100", Query: `{app="api"}`, MinLevel: "error", PollSeconds: 45})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: "ERROR alpha broke", Service: "api"}, {Time: time.Now(), Line: "ERROR beta broke", Service: "api"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 9, 0)
	if _, err := st.RejectMany([]int64{incs[0].ID}, map[int64]int64{incs[0].ID: incs[0].Gen}, "known noise", false, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetState(incs[1].ID, store.StateOther, store.StateNew); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(getPage(s, "/settings").Body.String(), `href="/settings/export/all"`) {
		t.Error("the settings have no link to export everything")
	}
	w := getPage(s, "/settings/export/all")
	var file SetupFile
	if err := json.Unmarshal(w.Body.Bytes(), &file); err != nil || w.Code != 200 {
		t.Fatal(w.Code, err)
	}
	if file.Settings[engine.KeyTriageDaily] != "77" || len(file.Sources) != 1 || file.Rules == nil || len(file.Rules.Rules) != 1 ||
		len(file.Issues) != 2 || len(file.Issues[0].Items) != 1 || len(file.Issues[1].Items) != 1 {
		t.Fatalf("the file: %s", w.Body.String())
	}

	into, st2, _ := newServer(t)
	h := into.Handler()
	show := func() string {
		t.Helper()
		shown := uploadSetup(h, w.Body.Bytes())
		if shown.Code != 200 {
			return location(shown)
		}
		return shown.Body.String()
	}
	page := show()
	if !strings.Contains(page, "known noise") || !strings.Contains(page, "New source: prod") {
		t.Fatalf("what it changes is not shown: %s", page)
	}
	rules, _ := st2.Rules(0)
	sources, _ := st2.Sources()
	if len(rules) != 0 || len(sources) != 0 {
		t.Fatal("something was stored before it was confirmed")
	}
	// A rule made meanwhile that covers the same: what was shown no longer
	// holds, and none of it is stored.
	if _, err := st2.ImportRules(store.RuleFile{Format: store.RuleFileFormat, Rules: []store.FileRule{{Title: "x", Fingerprints: file.Rules.Rules[0].Fingerprints}}}); err != nil {
		t.Fatal(err)
	}
	if loc := location(confirm(h, page)); !strings.Contains(loc, "err=") {
		t.Errorf("confirmed after a change: %s", loc)
	}
	if sources, _ = st2.Sources(); len(sources) != 0 || st2.SettingInt(engine.KeyTriageDaily, 200) != 200 {
		t.Error("some of a refused import was stored")
	}
	rules, _ = st2.Rules(0)
	st2.DeleteRule(rules[0].ID)

	if loc := location(confirm(h, show())); !strings.Contains(loc, "msg=") || !strings.Contains(loc, "Imported 1 rules") {
		t.Fatalf("confirmed: %s", loc)
	}
	rules, _ = st2.Rules(0)
	sources, _ = st2.Sources()
	if len(sources) != 1 || len(rules) != 1 || rules[0].SourceID != sources[0].ID || rules[0].Reason != "known noise" || st2.SettingInt(engine.KeyTriageDaily, 0) != 77 {
		t.Errorf("taken in: %+v %+v", sources, rules)
	}
	if _, n, _ := st2.Find(store.Filter{States: []string{store.StateOther, store.StateSuppressed}}, 9, 0); n != 0 {
		t.Errorf("%d issues were taken in", n)
	}
	if loc := show(); !strings.Contains(loc, "Nothing to import") {
		t.Errorf("taken in twice: %s", loc)
	}
}

// Only the rules that were shown are stored: when others would be made by
// the time it is confirmed, as many as before, none of it is.
func TestOnlyTheRulesShownAreStored(t *testing.T) {
	s, st, _ := newServer(t)
	rule := func(title, fp, message string) store.FileRule {
		return store.FileRule{Title: title, Template: title, Reason: "r", Fingerprints: []string{fp}, Messages: map[string]string{fp: message}}
	}
	a, b := rule("rule A", "aaaaaaaaaaaaaaaa", "words of A"), rule("rule B", "bbbbbbbbbbbbbbbb", "words of B")
	take := func(r store.FileRule) {
		t.Helper()
		if _, err := st.ImportRules(store.RuleFile{Format: store.RuleFileFormat, Rules: []store.FileRule{r}}); err != nil {
			t.Fatal(err)
		}
	}
	take(a)
	file := SetupFile{Setup: 1, Settings: map[string]string{engine.KeyTriageDaily: "77"}, Rules: &store.RuleFile{Format: store.RuleFileFormat, Rules: []store.FileRule{a, b}}}
	h := s.Handler()
	page := uploadSetup(h, mustJSON(t, file)).Body.String()
	// What the triage agent is to read is shown, and of the new alone.
	if !strings.Contains(page, "words of B") || !strings.Contains(page, "bbbbbbbbbbbbbbbb") || strings.Contains(between(page, "New do-not-fix rules", "<form"), "words of A") {
		t.Fatalf("the rules shown: %s", page)
	}
	plan, err := s.planSetup(file)
	if err != nil {
		t.Fatal(err)
	}
	rules, _ := st.Rules(0)
	st.DeleteRule(rules[0].ID)
	take(b)
	if loc := location(confirm(h, page)); !strings.Contains(loc, "err=") {
		t.Errorf("confirmed with another rule new: %s", loc)
	}
	// So too when it changes after the page's mark was looked at.
	if err := st.ApplySetup(plan.values, plan.sources, plan.rules, plan.NewRules, plan.seen); !errors.Is(err, store.ErrSetupChanged) {
		t.Errorf("stored with another rule new: %v", err)
	}
	if rules, _ = st.Rules(0); len(rules) != 1 || rules[0].Title != "rule B" || st.SettingInt(engine.KeyTriageDaily, 200) != 200 {
		t.Errorf("some of it was stored: %+v", rules)
	}
}

// The issues of a file do not count towards how large it may be, wherever
// in it they are; the rest does.
func TestLargeSetupFile(t *testing.T) {
	const limit = 10000
	issues := `"issues":[` + strings.Repeat(`{"issues":[{"id":1,"title":"a \"b\" ]}"}]},`, 5000) + `{}]`
	for _, body := range []string{
		`{"logmaster_setup":1,` + issues + `,"settings":{"a":"b"}}`,
		`{` + issues + `,"settings":{"a":"b"},"logmaster_setup":1}`,
		`{"logmaster_setup":1,"settings":{"a":"b"},` + issues + `}`,
	} {
		if file, err := readSetup(strings.NewReader(body), limit); err != nil || file.Settings["a"] != "b" || file.Issues != nil {
			t.Errorf("%.60s: %v %+v", body, err, file)
		}
	}
	if _, err := readSetup(strings.NewReader(`{"logmaster_setup":1,"settings":{"a":"`+strings.Repeat("x", limit)+`"}}`), limit); err != errSetupSize {
		t.Errorf("settings too large: %v", err)
	}
	deep := strings.Repeat("[", maxSetupDepth+1) + strings.Repeat("]", maxSetupDepth+1)
	for _, bad := range []string{`{"logmaster_setup":1,"issues":` + deep + `}`, ``, `[]`, `{"logmaster_setup":1`, `{"logmaster_setup":1,"issues":[{]}`, `{"logmaster_setup":2}`} {
		if _, err := readSetup(strings.NewReader(bad), limit); err == nil {
			t.Errorf("%q was read", bad)
		}
	}
}

func uploadSetup(h http.Handler, body []byte) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", "all.json")
	part.Write(body)
	mw.Close()
	r := httptest.NewRequest("POST", "/settings/import", &buf)
	r.Host = "localhost"
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// What is not of the issues is counted alike, whatever was read ahead with
// them and however the file arrives.
func TestSetupSizeIsOfTheRest(t *testing.T) {
	const limit = 1024
	for _, issues := range []int{1, 510, 1500, 5000} {
		for _, size := range []int{1, 700, 512, 100000} {
			for fits, n := range map[bool]int{true: 900, false: 1200} {
				skip, keep := `"issues":["`+strings.Repeat("i", min(issues, 900))+`"`+strings.Repeat(`,"i"`, issues/4)+`]`, `"settings":{"a":"`+strings.Repeat("s", n)+`"}`
				for _, body := range []string{`{"logmaster_setup":1,` + skip + `,` + keep + `}`, `{"logmaster_setup":1,` + keep + `,` + skip + `}`} {
					file, err := readSetup(&pieces{strings.NewReader(body), size}, limit)
					if fits && (err != nil || len(file.Settings["a"]) != n) || !fits && err != errSetupSize {
						t.Errorf("%d of issues, %d of settings, %d at a time: %v", issues, n, size, err)
					}
				}
			}
		}
	}
}

// pieces gives at most size bytes at a time.
type pieces struct {
	from io.Reader
	size int
}

func (p *pieces) Read(b []byte) (int, error) { return p.from.Read(b[:min(len(b), p.size)]) }

// A form that is no upload is refused before any of it is read.
func TestImportReadsNoOtherForm(t *testing.T) {
	s, _, _ := newServer(t)
	body := strings.NewReader("from=sources&file=x")
	for _, kind := range []string{"application/x-www-form-urlencoded", "", "text/plain"} {
		r := httptest.NewRequest("POST", "/settings/import", body)
		r.Host = "localhost"
		r.Header.Set("Content-Type", kind)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if !strings.Contains(location(w), "err=") || body.Len() != int(body.Size()) {
			t.Errorf("%q: %s, %d of %d left", kind, location(w), body.Len(), body.Size())
		}
	}
}

// Sources and rules that are none, each short in the file and long in
// memory, are refused at the first, or when there are too many.
func TestEmptyEntriesInASetupFile(t *testing.T) {
	for body, want := range map[string]string{
		`{"logmaster_setup":1,"sources":[` + strings.Repeat("{},", maxSources) + `{}]}`:              "more than 10000 sources",
		`{"logmaster_setup":1,"rules":{"logmaster_rules":1,"rules":[{},` + strings.Repeat(" ", 9000): "rule 1 is missing",
		`{"logmaster_setup":1,"rules":{"logmaster_rules":1,"rules":[null,{}]}}`:                      "rule 1 is missing",
	} {
		from := strings.NewReader(body)
		if _, err := readSetup(from, maxSetup); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.70s: %v, want %q", body, err, want)
		}
	}
	file, err := readSetup(strings.NewReader(`{"logmaster_setup":1,"new":[1],"settings":null,"sources":null,"rules":null,"issues":null}`), maxSetup)
	if err != nil || file.Rules != nil || file.Sources != nil {
		t.Errorf("with nothing in it: %v %+v", err, file)
	}
}

// A long list of what are no fingerprints is left at the first.
func TestFingerprintsAreReadOneAtATime(t *testing.T) {
	var x fingerprints
	list := `["aaaaaaaaaaaaaaaa",` + strings.Repeat(`"",`, 100000) + `""]`
	if err := json.Unmarshal([]byte(list), &x); !errors.Is(err, store.ErrFingerprint) || len(x) != 1 {
		t.Errorf("%d were read: %v", len(x), err)
	}
	body := `{"logmaster_setup":1,"rules":{"logmaster_rules":1,"rules":[{"title":"x","fingerprints":` + list + `}]}}`
	if _, err := readSetup(strings.NewReader(body), maxSetup); err == nil || !strings.Contains(err.Error(), "rule 1 has an invalid fingerprint") {
		t.Error(err)
	}
	body = `{"logmaster_setup":1,"rules":{"logmaster_rules":1,"rules":[{"title":"x","fingerprints":["aaaaaaaaaaaaaaaa","bbbbbbbbbbbbbbbb"]}]}}`
	if file, err := readSetup(strings.NewReader(body), maxSetup); err != nil || len(file.Rules.Rules[0].Fingerprints) != 2 {
		t.Error(err, file.Rules)
	}
}

// Written a piece at a time, a file is as it would be written whole, and no
// piece is of more than one issue.
func TestFilesAreWrittenInPieces(t *testing.T) {
	long := strings.Repeat("why not so", 1000)
	some := IssueFile{Issues: 1, List: "a", Items: []FileIssue{{ID: 1, Title: "<null>\n}", RuleReason: long}, {ID: 2, RuleReason: long}, {ID: 3, RuleReason: long}}}
	none := IssueFile{Issues: 1, List: "b", Items: []FileIssue{}}
	setup := SetupFile{Setup: 1, Settings: map[string]string{"a": "b"}, Rules: &store.RuleFile{Format: 1}}
	with := setup
	with.Issues = []IssueFile{some, none}
	for i, v := range []any{some, none, setup, with, *setup.Rules} {
		whole, _ := json.MarshalIndent(v, "", "  ")
		var got largest
		if err := writeFile(&got, v); err != nil || got.String() != string(whole) {
			t.Errorf("%d: %v\n%.400s\nis not\n%.400s", i, err, got.String(), whole)
		}
		if got.piece > 2*len(long) {
			t.Errorf("%d: a piece of %d", i, got.piece)
		}
	}
}

// largest keeps what is written, and how long the longest piece of it was.
type largest struct {
	bytes.Buffer
	piece int
}

func (l *largest) Write(b []byte) (int, error) {
	l.piece = max(l.piece, len(b))
	return l.Buffer.Write(b)
}
