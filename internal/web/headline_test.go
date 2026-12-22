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

func TestHeadline(t *testing.T) {
	for _, c := range []struct{ title, message, want string }{
		{"Nil order in `Orders.total`", "x", "Nil order in <code>Orders.total</code>"},
		{"", "ERROR order <id> not found", `order &lt;id&gt; not found`},
		{"", `Unhandled exception java.lang.IllegalStateException: no cart\n\tat com.acme.Cart.get(Cart.java:<n>)`, "Unhandled exception IllegalStateException: no cart"},
		{"", "TypeError: x is undefined at total(/app/a.js:<n>)", "TypeError: x is undefined"},
		{"", "Errors were found at startup", "Errors were found at startup"},
		{"", "error", "error"},
		{"", "Error while reading the cart", "Error while reading the cart"},
		{"", "[error] cart: gone", "cart: gone"},
		{"<script>`<b>`", "", "&lt;script&gt;<code>&lt;b&gt;</code>"},
		{"", `open C:\name failed`, `open C:\name failed`},
	} {
		if got := string(headline(c.title, c.message)); got != c.want {
			t.Errorf("%q, %q:\n got %s\nwant %s", c.title, c.message, got, c.want)
		}
	}
	long := headOf(strings.Repeat("støy frå tenesta ", 30))
	if n := len([]rune(long)); n > maxHeadline+1 || n < maxHeadline/2 || !strings.HasSuffix(long, "…") || strings.Contains(long, " …") {
		t.Errorf("%d letters: %s", n, long)
	}
}

// An error kept from before the messages of samples were: they are read
// from its lines, and one that was cut only when it fits.
func TestSaysOfOldSamples(t *testing.T) {
	for _, line := range []string{
		`2026-12-22T10:00:00Z ERROR order 48121 of "Acme Corp" not found` + "\n  at x",
		`{"level":"error","msg":"order 48121 of \"Acme Corp\" not found","stack":"x"}`,
	} {
		en := logs.Entry{Line: line}
		logs.Parse(&en)
		_, template := logs.Fingerprint(&en)
		if got := says(template, []store.Sample{{Text: line}}); got != `order 48121 of "Acme Corp" not found` {
			t.Errorf("%q says %q", template, got)
		}
		if got := says(template, []store.Sample{{Text: `{"msg":"order 4` + "\n… (cut)\n" + `"}`}}); got != "order … of … not found" {
			t.Errorf("%q with its line cut says %q", template, got)
		}
	}
}

// The list says what an error said the last time: also when the first of
// its kind said something else, when its line was cut, and when another
// message stands inside the line. What is marked there makes the row and
// the page stand out too.
func TestErrorsSayTheLatest(t *testing.T) {
	s, st, eng := newServer(t)
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error", PollSeconds: 3600})
	src, _ := st.Source(id)
	at := time.Now().Add(-time.Minute)
	see := func(line string) {
		t.Helper()
		at = at.Add(time.Second)
		if err := eng.Ingest(src, []logs.Entry{{Time: at, Line: line, Service: "api"}}); err != nil {
			t.Fatal(err)
		}
	}
	trace := "\n\tat com.acme.Client.call(Client.java:10)\n\tat com.acme.Api.handle(Api.java:20)"
	see("ERROR Timeout: billing 12" + trace)
	see("ERROR Timeout: checkout 34" + trace)
	see(`{"level":"error","context":{"msg":"order 12 failed"},"msg":"order\u002034 failed","detail":"` + strings.Repeat("x ", 6000) + `"}`)
	st.SetSetting(engine.KeyHighlight, "34 failed")

	incs, err := st.Incidents([]string{store.StateNew}, 10, 0)
	if err != nil || len(incs) != 2 {
		t.Fatalf("%d errors, %v", len(incs), err)
	}
	h := s.Handler()
	get := func(path string) string {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Body.String()
	}
	list := get("/?view=waiting")
	for _, want := range []string{">Timeout: checkout 34</a>", ">order <mark>34 failed</mark></a>", `row-error hit"`} {
		if strings.Count(list, want) != 1 {
			t.Errorf("the list has %q %d times", want, strings.Count(list, want))
		}
	}
	if strings.Contains(list, "billing 12") || strings.Contains(list, "order 12") {
		t.Error("the list says what is not the latest, or not the error's own")
	}
	// What the list shows is found, and counted, by searching for it.
	for q, want := range map[string]int{"checkout": 1, "CHECKOUT 34": 1, "34 failed": 1, "order 12": 0, "checkout_34": 0} {
		_, total, err := st.Find(store.Filter{States: []string{store.StateNew}, Text: q}, 1, 0)
		found := get("/?view=waiting&q=" + url.QueryEscape(q))
		if n := strings.Count(found, `class="headline"`); err != nil || n != want || total != want {
			t.Errorf("a search for %q finds %d, of %d, %v", q, n, total, err)
		}
	}
	for _, inc := range incs {
		page := get("/incident/" + strconv.FormatInt(inc.ID, 10))
		head, _, _ := strings.Cut(page, "<div class=\"grid\">")
		if strings.Contains(head, "<mark>") != strings.Contains(head, "chip hit") {
			t.Errorf("%s: its page marks the text and has no chip, or the other way", inc.Template)
		}
	}
}

// Every page names the tab's icon, and it is there.
func TestTabIcon(t *testing.T) {
	s, _, _ := newServer(t)
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "localhost"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if !strings.Contains(get("/").Body.String(), `<link rel="icon" type="image/svg+xml" href="/static/favicon.svg">`) {
		t.Error("the page names no icon")
	}
	if w := get("/static/favicon.svg"); w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml" {
		t.Errorf("the icon: %d, %s", w.Code, w.Header().Get("Content-Type"))
	}
}
