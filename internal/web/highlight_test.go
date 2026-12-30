package web

import (
	"database/sql"
	"html"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// An error with one of the texts in it stands out in the list and on its
// page, also when only the logged line has it; the others do not.
func TestHighlight(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: "ERROR Payment <b>declined</b>", Service: "api"},
		{Time: time.Now(), Line: `ERROR no such customer "ACME Corp"`, Service: "api"},
		{Time: time.Now(), Line: "ERROR disk is full", Service: "api"}})
	h := s.Handler()
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	if body := get("/?view=waiting"); strings.Contains(body, "<mark>") || strings.Contains(body, " hit") {
		t.Fatal("something stands out with nothing to look for")
	}
	form := url.Values{}
	for _, k := range settingKeys {
		form.Set(k, settingDefaults[k])
	}
	form.Set(engine.KeyReceiver, "none")
	form.Set(engine.KeyHighlight, "payment\r\n\r\n<B>\r\nPAYMENT\r\nacme corp\r\n.*")
	values, err := s.checkSettings(form)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.SaveSettings(values); err != nil {
		t.Fatal(err)
	}
	body := get("/?view=waiting")
	if n := strings.Count(body, `row-error hit"`); n != 2 {
		t.Errorf("%d rows stand out, want 2", n)
	}
	for _, want := range []string{"<mark>Payment</mark> <mark>&lt;b&gt;</mark>declined", `href="/?view=open&has=acme%20corp" title="Highlighted: contains this text. Show all open issues that do">acme corp<`} {
		if !strings.Contains(body, want) {
			t.Errorf("the list is without %s", want)
		}
	}
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	for _, inc := range incs {
		page := get("/incident/" + itoa(inc.ID))
		if has, want := strings.Contains(page, "Highlighted: contains"), !strings.Contains(inc.Template, "disk"); has != want {
			t.Errorf("%s: stands out on its page: %v", inc.Template, has)
		}
	}
	for _, bad := range []string{strings.Repeat("x", maxHighlightLen+1), manyLines(maxHighlights + 1)} {
		form.Set(engine.KeyHighlight, bad)
		if _, err := s.checkSettings(form); err == nil {
			t.Errorf("%d letters to look for were taken", len(bad))
		}
	}
}

// A highlighted text leads to every issue not done with that has it, in
// whichever list it is, and the way through them stays among those.
func TestHighlightLeadsToOpenIssues(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: `ERROR no such customer "BLÅBÆR & Co"`, Service: "waits"},
		{Time: time.Now(), Line: `ERROR blåbær & co cannot pay`, Service: "manual"},
		{Time: time.Now(), Line: `ERROR blåbær & co is dismissed`, Service: "dismissed"},
		{Time: time.Now(), Line: `ERROR disk is full`, Service: "unrelated"}})
	st.SetSetting(engine.KeyHighlight, "Blåbær & Co")
	ids := map[string]int64{}
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	for _, inc := range incs {
		ids[inc.Service] = inc.ID
	}
	if err := st.SetState(ids["manual"], store.StateManual, store.StateNew); err != nil {
		t.Fatal(err)
	}
	if err := st.Dismiss(ids["dismissed"]); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return w.Body.String()
	}
	_, link, _ := strings.Cut(get("/incident/"+itoa(ids["waits"])), `<a class="chip hit" href="`)
	link, _, _ = strings.Cut(link, `"`)
	link = html.UnescapeString(link)
	if !strings.HasPrefix(link, "/?view=open&has=") {
		t.Fatalf("the text on the page leads to %q", link)
	}
	body := get(link)
	for service, want := range map[string]bool{"waits": true, "manual": true, "dismissed": false, "unrelated": false} {
		if got := strings.Contains(body, "/incident/"+itoa(ids[service])+"?view=open"); got != want {
			t.Errorf("%s: in the list %v, want %v", service, got, want)
		}
	}
	for _, want := range []string{"<h1>Open</h1>", `name="has" value="Blåbær &amp; Co"`, `<span class="chip">Needs manual action</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the list is without %s", want)
		}
	}
	page := get("/incident/" + itoa(ids["waits"]) + "?" + strings.TrimPrefix(link, "/?"))
	if !strings.Contains(page, "/ 2</b>") || !strings.Contains(page, "/incident/"+itoa(ids["manual"])+"?") {
		t.Error("the next issue is not of the same list")
	}
	get("/?view=open&has=%ff")
}

// What stands out only in a message as it is read for the page, of a
// sample from before messages were kept, is found from its link too.
func TestHighlightLeadsToOldSamples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	_, _, eng := newServer(t)
	eng.Store = st
	s := &Server{Engine: eng, Store: st}
	if err := eng.Ingest(src, []logs.Entry{{Time: time.Now(), Line: `{"level":"error","msg":"order 48121 of \"Acme Corp\" not found"}`}}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE samples SET message=''`); err != nil {
		t.Fatal(err)
	}
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	if len(incs) != 1 {
		t.Fatalf("%d issues", len(incs))
	}
	for _, text := range []string{`of "acme corp"`, "order … of"} {
		st.SetSetting(engine.KeyHighlight, text)
		if _, hits := s.highlights(incs, s.samplesOf(incs), nil); len(hits) != 1 {
			t.Errorf("%s does not stand out", text)
		}
		f := store.Filter{States: openView.States, Has: text}
		if found, total, err := st.Find(f, 10, 0); err != nil || total != 1 || len(found) != 1 {
			t.Errorf("%s: found %d, %v", text, total, err)
		}
		if _, in, err := st.Around(f, incs[0].ID); err != nil || !in {
			t.Errorf("%s: not in its own list, %v", text, err)
		}
	}
}

// A text from an address is as long as one to highlight at most, by its
// letters, and the links of the page have it as it was looked for.
func TestHasIsCut(t *testing.T) {
	for _, n := range []int{maxHighlightLen, maxHighlightLen + 1, 100000} {
		_, f, keep := listOf(url.Values{"view": {"open"}, "has": {strings.Repeat("å", n)}}, "")
		if utf8.RuneCountInString(f.Has) != maxHighlightLen || !utf8.ValidString(f.Has) || keep.Get("has") != f.Has {
			t.Errorf("%d letters: %d are looked for, %d kept", n, utf8.RuneCountInString(f.Has), utf8.RuneCountInString(keep.Get("has")))
		}
	}
}

// The setting is read no further than to the first text too many, and a
// text said many times is one.
func TestHighlightTexts(t *testing.T) {
	if texts, err := highlightTexts(strings.Repeat("Same\nsame\n", 50000)); err != nil || len(texts) != 1 {
		t.Errorf("one text many times: %d, %v", len(texts), err)
	}
	if texts, err := highlightTexts(manyLines(maxHighlights)); err != nil || len(texts) != maxHighlights {
		t.Errorf("as many as there may be: %d, %v", len(texts), err)
	}
	began := time.Now()
	if _, err := highlightTexts(manyLines(100000)); err == nil || time.Since(began) > time.Second {
		t.Errorf("far too many: %v after %s", err, time.Since(began))
	}
}

// Rules made before triage are called by their whole message. Two that
// differ only past where a headline ends can still be told apart.
func TestRulesWithTheSameHeadline(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	long := "ERROR " + strings.Repeat("the same beginning ", 10)
	eng.Ingest(src, []logs.Entry{
		{Time: time.Now(), Line: long + "ends <one>", Service: "api"},
		{Time: time.Now(), Line: long + "ends <two>", Service: "api"},
		{Time: time.Now(), Line: "ERROR short", Service: "api"}})
	incs, _ := st.Incidents([]string{store.StateNew}, 10, 0)
	for _, inc := range incs {
		if err := st.Reject(inc.ID, "", false, 0); err != nil {
			t.Fatal(err)
		}
	}
	r := httptest.NewRequest("GET", "/rules", nil)
	r.Host = "localhost"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	body := w.Body.String()
	if len(incs) != 3 || !strings.Contains(body, "ends &lt;one&gt;</div>") || !strings.Contains(body, "ends &lt;two&gt;</div>") {
		t.Errorf("%d rules, and the list does not tell them apart", len(incs))
	}
	if strings.Count(body, "short") != 1 {
		t.Error("a message the headline has all of is said twice")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func manyLines(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("text " + strconv.Itoa(i) + "\n")
	}
	return b.String()
}
