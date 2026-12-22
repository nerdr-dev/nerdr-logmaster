package web

import (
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
	for _, want := range []string{"<mark>Payment</mark> <mark>&lt;b&gt;</mark>declined", `title="Highlighted: contains this text">acme corp<`} {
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
