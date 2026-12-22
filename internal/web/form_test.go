package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// reposNerdr is a nerdr that knows some repos and nothing else; nil does
// not say which.
type reposNerdr []string

func (n reposNerdr) Status() (bool, string) { return true, "" }
func (n reposNerdr) Call(_ context.Context, op string, _ map[string]any, out any) error {
	if op == "repos" {
		if n == nil {
			return nerdr.ErrNotConnected
		}
		var repos []nerdr.Repo
		for _, name := range n {
			repos = append(repos, nerdr.Repo{Name: name})
		}
		*out.(*[]nerdr.Repo) = repos
	}
	return nil
}

// A form sent by the page's script is told in JSON where to go, or what
// is wrong and with which field; nothing of a refused form is stored.
func TestFormsAreToldTheField(t *testing.T) {
	s, st, eng := newServer(t)
	eng.Nerdr = reposNerdr{"shop", "web"}
	h := s.Handler()
	send := func(path string, form url.Values) (code int, answer map[string]string) {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("X-Logmaster-Form", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body)
		}
		return w.Code, answer
	}
	good := map[string]string{"name": "prod", "kind": "loki", "url": "http://loki:3100", "query": `{app="a"}`, "min_level": "error", "repo": "shop", "repo_map": "web-* = web, shop"}
	source := func(field, value string) url.Values {
		form := url.Values{}
		for k, v := range good {
			form.Set(k, v)
		}
		if field != "" {
			form.Set(field, value)
		}
		return form
	}
	for _, c := range []struct{ change, value, field string }{
		{"name", "", "name"}, {"url", "loki:3100", "url"}, {"url", "http://u:p@loki", "url"}, {"url", "http://loki?x", "url"}, {"query", " ", "query"},
		{"kind", "tape", "kind"}, {"min_level", "loud", "min_level"}, {"poll_seconds", "often", "poll_seconds"}, {"max_behind_hours", "x", "max_behind_hours"},
		{"max_behind_hours", "-1", "max_behind_hours"}, {"auth_user", "a:b", "auth_user"}, {"auth_user", "me", "token_env"}, {"token_env", "HOME", "token_env"},
		{"repo", "sh op!", "repo"}, {"repo", "gone", "repo"}, {"repo_map", "web", "repo_map"}, {"repo_map", "x = gone", "repo_map"}, {"ignore", "/(/", "ignore"}, {"triage_guide", strings.Repeat("å", maxGuide+1), "triage_guide"},
	} {
		if code, a := send("/sources", source(c.change, c.value)); code != http.StatusUnprocessableEntity || a["field"] != c.field || a["error"] == "" {
			t.Errorf("%s %q: %d %v, want field %s", c.change, c.value, code, a, c.field)
		}
	}
	if all, _ := st.Sources(); len(all) != 0 {
		t.Fatalf("a refused form was stored: %+v", all)
	}
	if code, a := send("/sources", source("", "")); code != http.StatusOK || !strings.HasPrefix(a["to"], "/sources?msg=") {
		t.Fatalf("a good source: %d %v", code, a)
	}
	if _, a := send("/sources", source("", "")); a["field"] != "name" {
		t.Errorf("a name that is taken: %v", a)
	}
	// A repo the source named already does not stand in the way of other
	// changes when nerdr no longer has it.
	all, _ := st.Sources()
	eng.Nerdr = reposNerdr{"web"}
	form := source("min_level", "warn")
	form.Set("id", "1")
	asOpened := func() { // as the source's page has it
		src, _ := st.Source(1)
		form.Set("version", strconv.FormatInt(src.Version, 10))
	}
	asOpened()
	if _, a := send("/sources", form); a["to"] == "" || all[0].ID != 1 {
		t.Errorf("a source with a repo that is gone could not be changed: %v", a)
	}

	// Said to have none, nerdr has no new one either; not answering, it
	// does not say, and the name is taken as it is typed.
	form.Set("repo", "other")
	eng.Nerdr = reposNerdr{}
	if _, a := send("/sources", form); a["field"] != "repo" {
		t.Errorf("nerdr has no repos, and one was taken: %v", a)
	}
	eng.Nerdr = reposNerdr(nil)
	asOpened()
	if _, a := send("/sources", form); a["to"] == "" {
		t.Errorf("nerdr does not answer, and a name was refused: %v", a)
	}

	// What is said on how to judge is kept, and goes with the setup.
	form.Set("triage_guide", "Staging:\r\nnever a bug.")
	asOpened()
	send("/sources", form)
	if src, _ := st.Source(1); src.TriageGuide != "Staging:\nnever a bug." {
		t.Errorf("the source's triage instructions: %q", src.TriageGuide)
	}
	r := httptest.NewRequest("GET", "/settings/export", nil)
	r.Host = "localhost"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "never a bug.") || !strings.Contains(w.Body.String(), `"triage_guide": ""`) {
		t.Errorf("the setup is without the triage instructions: %s", w.Body)
	}

	settings := url.Values{}
	for _, k := range settingKeys {
		settings.Set(k, settingDefaults[k])
	}
	for k, v := range map[string]string{engine.KeyAutoMaxOpen: "many", engine.KeyTriageDaily: "-1", engine.KeyNotifyURL: "ntfy", engine.KeyPublicURL: "x", engine.KeyNerdrFolder: "/no/such", engine.KeyRetainDays: "99999999", engine.KeyTriageGuide: strings.Repeat("x", maxGuide+1)} {
		was := settings.Get(k)
		settings.Set(k, v)
		if _, a := send("/settings", settings); a["field"] != k {
			t.Errorf("setting %s to %s: %v", k, v, a)
		}
		settings.Set(k, was)
	}
}

// An error is approved only for repos nerdr has, and the page has them to
// choose from.
func TestApprovedForReposThere(t *testing.T) {
	s, st, eng := newServer(t)
	eng.Nerdr = reposNerdr{"shop", "web"}
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/x", MinLevel: "error", PollSeconds: 30, Repo: "web"})
	src, _ := st.Source(id)
	if err := st.RecordPoll(src, []store.Occurrence{{Fingerprint: "f", Level: "error", Template: "alpha broke", Count: 1, First: 1, Last: 1}}, nil, 0); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	do := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = "localhost"
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if method == "POST" {
			r.Header.Set("X-Logmaster-Form", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if body := do("GET", "/incident/1", "").Body.String(); !strings.Contains(body, `<option value="shop"></option><option value="web"></option></datalist>`) {
		t.Fatal("the page does not have nerdr's repos to choose from")
	}
	for _, repos := range []string{"", " ", ",", " , ,", "gone", "shop, gone", "a b!"} {
		if w := do("POST", "/incident/1/approve", "repos="+url.QueryEscape(repos)); !strings.Contains(w.Body.String(), `"field":"repos"`) {
			t.Errorf("approved for %q: %s", repos, w.Body)
		}
	}
	if w := do("POST", "/incident/1/reject", "days=x"); !strings.Contains(w.Body.String(), `"field":"days"`) {
		t.Errorf("rejected for x days: %s", w.Body)
	}
	eng.Nerdr = reposNerdr(nil) // when the names are typed
	for _, repos := range []string{"", ","} {
		if w := do("POST", "/incident/1/approve", "repos="+url.QueryEscape(repos)); !strings.Contains(w.Body.String(), `"field":"repos"`) {
			t.Errorf("approved for %q with nerdr not answering: %s", repos, w.Body)
		}
	}
	eng.Nerdr = reposNerdr{"shop", "web"}
	if ds, _ := st.Dispatches(1); len(ds) != 0 {
		t.Fatalf("a refused approval was stored: %+v", ds)
	}
	if w := do("POST", "/incident/1/approve", "repos=shop&branch=%2F%2F"); !strings.Contains(w.Body.String(), `"field":"branch"`) {
		t.Errorf("approved with a branch of no letters: %s", w.Body)
	}
	if body := do("GET", "/incident/1", "").Body.String(); !strings.Contains(body, `name="branch" value="alpha-broke"`) {
		t.Error("the page does not say what the branch will be called")
	}
	if w := do("POST", "/incident/1/approve", "repos=shop&branch=Mend+Alpha&folder="+url.QueryEscape(eng.ReposSeen(context.Background(), store.Incident{}, src).Folder)); !strings.Contains(w.Body.String(), `"to":`) {
		t.Fatalf("not approved: %s", w.Body)
	}
	if ds, _ := st.Dispatches(1); len(ds) != 1 || !strings.HasPrefix(ds[0].Branch, "mend-alpha-1-") {
		t.Fatalf("approved as %+v", ds)
	}
}
