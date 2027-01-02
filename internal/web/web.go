// Package web is logmaster's web client: server-rendered pages for the
// error list, the logs, the do-not-fix list, the sources and the settings.
package web

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/source"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

//go:embed templates/*.html static/*
var files embed.FS

type Server struct {
	Engine *engine.Engine
	Store  *store.Store
	// FileDirs are the folders a file source may read in, TokenEnvs the
	// environment variables that may be sent as tokens, and Hosts the
	// names the client is reached by besides the machine's own: see
	// allowed and knownHost. nil is the default of each.
	FileDirs, TokenEnvs, Hosts []string
	pages                      map[string]*template.Template
	key                        [32]byte // of this run: signs what a setup page showed
}

var stateLabels = map[string]string{
	store.StateNew: "Waiting for triage", store.StateProposed: "Needs review", store.StateOther: "Not a code bug",
	store.StateSuppressed: "Do not fix", store.StateApproved: "Pending send", store.StateSent: "In progress",
	store.StateMerged: "Fixed", store.StateWatching: "Merged, watching", store.StateFailed: "Send failed", store.StateClosed: "Closed without fix",
	store.StateDismissed: "Dismissed", store.StateManual: "Needs manual action", store.StateHandled: "Handled manually", store.StateJoined: "Combined",
	store.DispatchPending: "Queued", store.DispatchRequested: "Requested", store.DispatchOpen: "Open",
	store.DispatchDone: "Merged", store.DispatchNoFix: "No code change needed",
}

var verdictLabels = map[string]string{
	triage.CodeBug: "Code bug", triage.Operational: "Operational", triage.NotAnError: "Expected behavior",
	triage.Unknown: "Unsure", "untriaged": "Untriaged", "": "",
}

var funcs = template.FuncMap{
	"ago": func(t int64) string {
		d := time.Since(time.Unix(t, 0))
		switch {
		case t == 0:
			return "never"
		case d < time.Minute:
			return "just now"
		case d < time.Hour:
			return fmt.Sprintf("%d min ago", int(d.Minutes()))
		case d < 48*time.Hour:
			return fmt.Sprintf("%d h ago", int(d.Hours()))
		}
		return fmt.Sprintf("%d d ago", int(d.Hours()/24))
	},
	"state":   func(s string) string { return stateLabels[s] },
	"verdict": func(s string) string { return verdictLabels[s] },
	// around gives the address of the logs of a source around a time.
	"around": func(sourceID, ts int64) template.URL {
		t := time.Unix(ts, 0)
		return template.URL("/logs?" + url.Values{"source": {strconv.FormatInt(sourceID, 10)},
			"from": {t.Add(-2 * time.Minute).Format(timeInput)}, "to": {t.Add(3 * time.Minute).Format(timeInput)}}.Encode())
	},
	"spark":     func(hours []int64) template.HTML { return spark(hours, "Hourly occurrences") },
	"sparkdays": func(days []int64) template.HTML { return spark(days, "Daily occurrences") },
	"canjoin":   store.CanJoin,
	"canlead":   store.CanLead,
	"hasany":    slices.Contains[[]string],
	// prs reads a dispatch's list of pull requests: repo, address, state, CI.
	"prs": func(list string) (out [][]string) {
		for _, l := range strings.Split(list, "\n") {
			if f := strings.Split(l, "\t"); len(f) == 4 {
				out = append(out, f)
			}
		}
		return out
	},
	"notice":   engine.NoticeLabel,
	"pretty":   pretty,
	"headline": headline, "pattern": pattern, "tidy": logs.Tidy,
	"logview": logView, "reshaped": reshaped,
	"has": func(list, item string) bool { return slices.Contains(strings.Split(list, ","), item) },
}

// spark draws how often an error was seen, an hour or a day a bar, the
// oldest first.
func spark(hours []int64, label string) template.HTML {
	top := slices.Max(append([]int64{1}, hours...))
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" viewBox="0 0 %d 32" preserveAspectRatio="none" role="img" aria-label="%s">`, len(hours)*4, label)
	for i, n := range hours {
		if n > 0 {
			h := max(2, int(n*30/top))
			fmt.Fprintf(&b, `<rect x="%d" y="%d" width="3" height="%d"><title>%d</title></rect>`, i*4, 32-h, h, n)
		}
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// Handler gives the web client's routes.
func (s *Server) Handler() http.Handler {
	s.pages = map[string]*template.Template{}
	rand.Read(s.key[:])
	for _, p := range []string{"incidents", "incident", "logs", "rules", "sources", "source", "settings", "setup", "triage", "analysis"} {
		s.pages[p] = template.Must(template.New("").Funcs(funcs).Funcs(layouts{}.funcs()).ParseFS(files, "templates/layout.html", "templates/"+p+".html"))
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(files))
	mux.HandleFunc("GET /{$}", s.incidents)
	mux.HandleFunc("GET /incident/{id}", s.incident)
	mux.HandleFunc("POST /incident/{id}/{action}", s.incidentAction)
	mux.HandleFunc("POST /incidents/bulk", s.bulk)
	mux.HandleFunc("GET /incidents/export", s.issuesExport)
	mux.HandleFunc("POST /rules/{id}/edit", s.ruleEdit)
	mux.HandleFunc("POST /sources/test", s.sourceTest)
	mux.HandleFunc("POST /settings/notice", s.noticeTest)
	mux.HandleFunc("POST /incidents/combine", s.combine)
	mux.HandleFunc("GET /analysis", s.analysisPage)
	mux.HandleFunc("POST /analysis", s.analysisStart)
	mux.HandleFunc("POST /analysis/{id}/stop", s.analysisStop)
	mux.HandleFunc("POST /analysis/{id}/findings/{n}/dig", s.findingDig)
	mux.HandleFunc("POST /analysis/{id}/findings/{n}/send", s.findingSend)
	mux.HandleFunc("POST /digs/{id}/stop", s.digStop)
	mux.HandleFunc("GET /logs", s.logs)
	mux.HandleFunc("GET /triage", s.triagePage)
	mux.HandleFunc("GET /rules", s.rules)
	mux.HandleFunc("POST /rules/{id}/delete", s.ruleDelete)
	mux.HandleFunc("GET /rules/export", s.rulesExport)
	mux.HandleFunc("POST /rules/import", s.rulesImport)
	mux.HandleFunc("GET /sources", s.sources)
	mux.HandleFunc("GET /sources/export", s.sourcesExport)
	mux.HandleFunc("GET /sources/{id}", s.sourceEdit)
	mux.HandleFunc("POST /sources", s.sourceSave)
	mux.HandleFunc("POST /sources/{id}/delete", s.sourceDelete)
	mux.HandleFunc("POST /sources/{id}/jump", s.sourceJump)
	mux.HandleFunc("POST /sources/{id}/read", s.sourceRead)
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /settings/export", s.setupExport)
	mux.HandleFunc("GET /settings/export/all", s.everythingExport)
	mux.HandleFunc("POST /settings/import", s.setupImport)
	mux.HandleFunc("POST /settings/import/confirm", s.setupConfirm)
	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("POST /settings", s.settingsSave)
	return noFrame(s.knownHost(sameOrigin(mux)))
}

// noFrame has no page shown inside another site's: a click there would be
// one made here, and pass for the user's own, sameOrigin and all.
func noFrame(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// sameOrigin refuses changes asked for by other sites' pages: the client
// has no login of its own, so a page elsewhere in the user's browser must
// not be able to approve an error.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" && r.Method != "HEAD" {
			site := r.Header.Get("Sec-Fetch-Site")
			origin := r.Header.Get("Origin")
			ok := site == "same-origin" || site == "none"
			if site == "" {
				u, err := url.Parse(origin)
				ok = origin == "" || (err == nil && u.Host == r.Host)
			}
			if !ok {
				http.Error(w, "Cross-origin requests are not allowed.", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type page struct {
	Nav       string
	Msg, Err  string
	NerdrSet  bool
	Receiver  string // what takes the tasks: "nerdr" or "task folder"
	NerdrOK   bool
	NerdrWhy  string
	TriageOK  bool
	TriageWhy string
	AutoMode  string
	Failing   int      // sources that are on and cannot be read
	Problems  []string // what is wrong with what takes the tasks, though it is reached
	Counts    map[string]int
	D         any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, nav string, data any) {
	p := page{Nav: nav, Msg: r.URL.Query().Get("msg"), Err: r.URL.Query().Get("err"), D: data,
		AutoMode: s.Store.Setting(engine.KeyAutoMode, store.DefaultAutoMode), Counts: s.Store.StateCounts()}
	p.Receiver = s.Engine.ReceiverName()
	if s.Engine.NerdrSet() {
		p.NerdrSet = true
		p.NerdrOK, p.NerdrWhy = s.Engine.Nerdr.Status()
		p.Problems = s.Engine.Problems()
	}
	if sources, err := s.Store.Sources(); err == nil {
		for _, src := range sources {
			if src.Enabled && src.LastError != "" {
				p.Failing++
			}
		}
	}
	p.TriageOK, p.TriageWhy = s.Engine.TriageOn()
	if p.TriageOK {
		if _, _, _, lastErr, at := s.Store.TriageStats(time.Now()); lastErr != "" && time.Since(time.Unix(at, 0)) < 15*time.Minute {
			p.TriageOK, p.TriageWhy = false, "last run failed: "+lastErr
		}
	}
	// A copy for this page alone: its times are all written one way, also
	// when another is chosen while it is being sent. What is in s.pages is
	// never run itself, as it could not be copied after that.
	t, err := s.pages[name].Clone()
	if err != nil {
		s.Engine.Log.Error("render", "page", name, "err", err)
		http.Error(w, "could not show the page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.Funcs(s.layouts().funcs()).ExecuteTemplate(w, "layout", p); err != nil {
		s.Engine.Log.Error("render", "page", name, "err", err)
	}
}

// fieldError is what is wrong with one field of a form, by its name.
type fieldError struct {
	field string
	err   error
}

func (e *fieldError) Error() string { return e.err.Error() }
func (e *fieldError) Unwrap() error { return e.err }

// at says that err is of the form's field; no error stays none.
func at(field string, err error) error {
	if err == nil {
		return nil
	}
	return &fieldError{field, err}
}

// fieldOf gives the field err is of, or "".
func fieldOf(err error) string {
	var f *fieldError
	if errors.As(err, &f) {
		return f.field
	}
	return ""
}

// back sends the browser to path with a message, or with err why not. A
// form sent by the page's script is told in JSON instead: where to go, or
// what is wrong and with which field, so that the page stays as it was
// filled in and says it there.
func back(w http.ResponseWriter, r *http.Request, path, msg string, err error) {
	script := r.Header.Get("X-Logmaster-Form") != ""
	if script && err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "field": fieldOf(err)})
		return
	}
	q := url.Values{}
	if err != nil {
		q.Set("err", err.Error())
	} else if msg != "" {
		q.Set("msg", msg)
	}
	if sep := "?"; len(q) > 0 {
		if strings.Contains(path, "?") {
			sep = "&"
		}
		path += sep + q.Encode()
	}
	if script {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"to": path})
		return
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func id(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

// ---- the error list ----

type listView = engine.List

var views = engine.Lists

// openView is every error that is not done with, whichever list it is in:
// what a highlighted text leads to. It is no list of its own, and has a tab
// only while it is in use.
var openView = listView{Key: "open", Label: "Open", States: []string{store.StateNew, store.StateProposed, store.StateFailed, store.StateClosed,
	store.StateManual, store.StateOther, store.StateApproved, store.StateSent, store.StateWatching}}

// listOf reads which list an address is of: the view, or with none said
// that of an error in state, what is asked of the list, and the filter as
// it is kept in addresses.
func listOf(q url.Values, state string) (view listView, f store.Filter, keep url.Values) {
	view = views[0]
	for _, v := range views {
		if slices.Contains(v.States, state) {
			view = v
		}
	}
	for _, v := range views {
		if v.Key == q.Get("view") {
			view = v
		}
	}
	if q.Get("view") == openView.Key {
		view = openView
	}
	f = store.Filter{States: view.States, Verdict: q.Get("verdict"), Text: q.Get("q"), Sort: q.Get("sort"),
		Has: strings.TrimSpace(strings.ToValidUTF8(q.Get("has"), ""))}
	// No text to highlight is longer, and it is looked for in every sample.
	if has := []rune(f.Has); len(has) > maxHighlightLen {
		f.Has = strings.TrimSpace(string(has[:maxHighlightLen]))
	}
	f.SourceID, _ = strconv.ParseInt(q.Get("source"), 10, 64)
	keep = url.Values{}
	for _, k := range []string{"q", "source", "verdict", "sort"} {
		if v := strings.TrimSpace(q.Get(k)); v != "" && (k != "source" || v != "0") {
			keep.Set(k, v)
		}
	}
	if f.Has != "" {
		keep.Set("has", f.Has)
	}
	return view, f, keep
}

// pageSize is how many errors a page of a list shows.
const pageSize = 100

func (s *Server) incidents(w http.ResponseWriter, r *http.Request) {
	type tab struct {
		Key, Label string
		N          int
		Active     bool
	}
	q := r.URL.Query()
	view, f, keep := listOf(q, "")
	counts := s.Store.StateCounts()
	var tabs []tab
	shown := views
	if view.Key == openView.Key || f.Has != "" { // also from another list, to get back
		shown = append([]listView{openView}, views...)
	}
	for _, v := range shown {
		n := 0
		for _, st := range v.States {
			n += counts[st]
		}
		tabs = append(tabs, tab{v.Key, v.Label, n, v.Key == view.Key})
	}
	// The filter goes with every link of the page: to another list, to
	// another page of this one, to an error, and back here after an action.
	filter := ""
	if len(keep) > 0 {
		filter = "&" + keep.Encode()
	}
	page, _ := strconv.Atoi(q.Get("page"))
	page = max(page, 1)
	incs, total, err := s.Store.Find(f, pageSize, (page-1)*pageSize)
	pages := max(1, (total+pageSize-1)/pageSize)
	if err == nil && page > pages { // the list grew shorter: its last page
		page = pages
		incs, total, err = s.Store.Find(f, pageSize, (page-1)*pageSize)
	}
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sources, _ := s.Store.Sources()
	d := map[string]any{"Tabs": tabs, "View": view.Key, "Incidents": incs, "NoSources": len(sources) == 0, "Sources": sources,
		"CanExport": exported[view.Key] != "" && total > 0,
		"Page":      page, "Pages": pages, "Prev": page - 1, "Next": page + 1, "Total": total,
		"F": f, "Filter": template.URL(filter), "Filtered": len(keep) > 0, "Here": "view=" + view.Key + filter + "&page=" + strconv.Itoa(page),
		// What a person can decide on can be decided on many at a time.
		"Bulk": view.Key == "errors" || view.Key == "manual" || view.Key == "waiting" || view.Key == "other"}
	// Where a fix is or was under way, its pull request is shown in the
	// list, or what its agent found when there was nothing to fix.
	var ids []int64
	if view.Key == "nerdr" || view.Key == "errors" || view.Key == "watching" || view.Key == "fixed" || view.Key == "manual" || view.Key == "other" || view.Key == openView.Key {
		for _, inc := range incs {
			ids = append(ids, inc.ID)
		}
	}
	latest := s.Store.LatestDispatches(ids)
	d["Dispatch"], d["From"] = latest, s.origins(slices.Collect(maps.Values(latest)))
	ids = nil
	if view.Key == "manual" || view.Key == "handled" { // what was done about it last
		for _, inc := range incs {
			ids = append(ids, inc.ID)
		}
	}
	if d["Done"], err = s.Store.LatestResolutions(ids); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	kept := s.samplesOf(incs)
	said := messages(incs, kept)
	d["Says"] = said
	d["Highlight"], d["Hits"] = s.highlights(incs, kept, said)
	// An error can be looked into from the list, and which were is seen in it.
	digs, err := s.Store.Digs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	dug := map[int64]store.Dug{}
	for _, inc := range incs {
		dug[inc.ID] = store.DigFor(digs, inc.ID)
	}
	_, _, why := s.Engine.DigAgent()
	d["Digs"], d["CanDig"] = dug, why == nil
	s.render(w, r, "incidents", "errors", d)
}

// genOf says what the error was when the page a form is of was made.
func genOf(r *http.Request) int64 {
	gen, err := strconv.ParseInt(r.FormValue("gen"), 10, 64)
	if err != nil || gen < 0 {
		return store.GenUnknown
	}
	return gen
}

// gensOf says it of each error in a list, given as "id:gen".
func gensOf(r *http.Request) map[int64]int64 {
	gens := map[int64]int64{}
	for _, v := range r.PostForm["gen"] {
		a, b, _ := strings.Cut(v, ":")
		id, err := strconv.ParseInt(a, 10, 64)
		// Below 0 are the store's own marks, which no page may set.
		if gen, gerr := strconv.ParseInt(b, 10, 64); err == nil && gerr == nil && gen >= 0 {
			gens[id] = gen
		}
	}
	return gens
}

// bulk does one thing to all the errors ticked in a list.
func (s *Server) bulk(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	here := "/?" + r.PostForm.Get("here")
	gens := gensOf(r)
	var ids []int64
	for _, v := range r.PostForm["id"] {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		back(w, r, here, "", errors.New("select at least one issue"))
		return
	}
	done, failed, what := 0, 0, ""
	var err error
	switch r.PostForm.Get("action") {
	case "reject":
		done, err = s.Store.RejectMany(ids, gens, r.PostForm.Get("reason"), false, 0)
		what = "added to the do-not-fix list"
	case "combine":
		lead, err := s.combineMost(ids, gens)
		back(w, r, here, fmt.Sprintf("%d issues combined into #%d, the one seen most.", len(ids), lead), err)
		return
	case "dismiss", "resolve", "retriage", "handled":
		note := ""
		if r.PostForm.Get("action") == "handled" {
			var nerr error
			if note, nerr = noteOf(r.PostForm.Get("note")); nerr != nil {
				back(w, r, here, "", at("note", nerr))
				return
			}
		}
		do := map[string]func(int64) error{
			"dismiss": func(id int64) error { return s.Store.DismissSeen(id, store.GenOf(gens, id)) },
			"resolve": func(id int64) error { return s.Store.ResolveSeen(id, store.GenOf(gens, id)) },
			"handled": func(id int64) error { return s.Store.HandleSeen(id, store.GenOf(gens, id), note) },
			"retriage": func(id int64) error {
				err := s.Store.SetStateSeen(id, store.GenOf(gens, id), store.StateNew, store.StateProposed, store.StateManual, store.StateOther)
				if err == nil {
					s.Store.ClearTriageWait(id)
				}
				return err
			}}[r.PostForm.Get("action")]
		what = map[string]string{"dismiss": "dismissed", "resolve": "marked as fixed", "retriage": "queued for retriage", "handled": "marked as handled"}[r.PostForm.Get("action")]
		for _, id := range ids {
			switch e := do(id); {
			case e == nil:
				done++
			case !errors.Is(e, store.ErrState):
				if failed++; err == nil {
					err = e
				}
			}
		}
	default:
		back(w, r, here, "", at("action", errors.New("choose an action to apply")))
		return
	}
	msg, err := bulkAnswer(r.PostForm.Get("action"), what, done, failed, len(ids), err)
	back(w, r, here, msg, err)
}

// bulkAnswer says what came of doing one thing to many errors. Each is
// done by itself, so when some failed, the answer is the error together
// with how many it was done to: those are done, and the user is to know.
func bulkAnswer(action, what string, done, failed, all int, err error) (string, error) {
	if what == "" {
		return "", err // nothing was tried
	}
	if failed > 0 {
		return "", fmt.Errorf("%d of %d issues %s; %d failed: %w", done, all, what, failed, err)
	}
	if err != nil {
		return "", err
	}
	switch {
	case done == all:
		return fmt.Sprintf("%d issues %s.", done, what), nil
	case action == "retriage":
		return fmt.Sprintf("%d of %d issues %s. The rest were skipped (only issues needing review or manual action, or marked not a code bug can be retriaged, and only if they have not changed since the list was opened).", done, all, what), nil
	}
	return fmt.Sprintf("%d of %d issues %s. The rest cannot perform this action in their current state.", done, all, what), nil
}

// maxNote is how long the note on what was done by hand may be.
const maxNote = 8000

// noteOf checks such a note.
func noteOf(text string) (string, error) {
	if text = strings.TrimSpace(text); utf8.RuneCountInString(text) > maxNote {
		return "", fmt.Errorf("the description can be at most %d characters", maxNote)
	}
	return text, nil
}

func (s *Server) incident(w http.ResponseWriter, r *http.Request) {
	inc, err := s.Store.Incident(id(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	src, _ := s.Store.Source(inc.SourceID)
	samples, _ := s.Store.Samples(inc.ID)
	dispatches, _ := s.Store.Dispatches(inc.ID)
	d := map[string]any{"I": inc, "Src": src, "Samples": samples, "Dispatches": dispatches, "From": s.origins(dispatches), "Hours": s.Store.Hours(inc.ID, 48),
		"To": s.Engine.ReceiverName()}
	if d["At"], err = s.placeOf(inc, r.URL.Query()); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	said := map[int64]string{inc.ID: says(inc.Template, samples)}
	d["Says"] = said[inc.ID]
	mark, hits := s.highlights([]store.Incident{inc}, map[int64][]store.Sample{inc.ID: samples}, said)
	d["Highlight"], d["Hits"] = mark, hits[inc.ID]
	if inc.State == store.StateWatching {
		d["QuietAt"] = s.Engine.QuietAt(inc)
	}
	if n := len(dispatches); n > 0 && inc.State == store.StateClosed {
		d["Follows"] = s.Engine.Follows(dispatches[n-1])
	}
	switch inc.State {
	case store.StateNew, store.StateProposed, store.StateManual, store.StateOther, store.StateFailed, store.StateClosed:
		d["Decidable"] = true
		// All of one receiver, read with it held still: what the page
		// says the task goes to is what the form is bound to.
		seen := s.Engine.ReposSeen(r.Context(), inc, src)
		d["Task"], d["To"], d["CanSend"] = seen.Task, seen.To, seen.CanSend
		d["Branch"] = engine.BranchFor(inc)
		d["TaskFor"], d["RepoMark"] = seen.TaskFor, seen.RepoMark
		d["Repos"], d["ReposFrom"], d["Known"], d["ReposSaid"], d["Folder"] = strings.Join(seen.Repos, ", "), seen.From, seen.Known, seen.Said, seen.Folder
		d["AutoMode"], d["AutoWhy"] = s.Engine.AutoWhy(inc, src)
		d["Agent"] = s.Store.Setting(engine.KeyNerdrAgent, "")
		d["Review"] = s.Store.Setting(engine.KeyNerdrReview, "0") == "1"
	}
	if inc.Joined > 0 {
		if d["Joined"], err = s.Store.JoinedTo(inc.ID); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	d["CanJoin"] = store.CanJoin(inc.State)
	if d["Resolutions"], err = s.Store.Resolutions(inc.ID); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// What was done about the one it was taken for, while that is why it is here.
	if inc.SimilarID != 0 && (inc.State == store.StateManual || inc.State == store.StateHandled) {
		if like, err := s.Store.Incident(inc.SimilarID); err == nil {
			d["Similar"] = like
			d["SimilarDone"], _ = s.Store.Resolutions(like.ID)
		}
	}
	if inc.SuggestedRuleID != 0 {
		if rule, err := s.Store.Rule(inc.SuggestedRuleID); err == nil && (rule.ExpiresAt == 0 || rule.ExpiresAt > time.Now().Unix()) {
			d["Suggested"] = rule
		}
	}
	if inc.RuleID != 0 {
		if rule, err := s.Store.Rule(inc.RuleID); err == nil {
			d["Rule"] = rule
		}
	}
	digs, err := s.Store.Digs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	dig := s.digViewOf(store.DigFor(digs, inc.ID))
	d["Dig"], d["DigFrom"] = dig, s.originOf(dig.Done.AnalysisID, dig.Done.Finding)
	s.render(w, r, "incident", "errors", d)
}

// maxActionForm is the most a form of an error's page may be: a task
// text, however long, is far less.
const maxActionForm = 4 << 20

func (s *Server) incidentAction(w http.ResponseWriter, r *http.Request) {
	n := id(r)
	here := fmt.Sprintf("/incident/%d", n)
	if q := r.URL.Query(); q.Has("view") { // the list it was opened from
		view, _, keep := listOf(q, "")
		here = incidentPath(n, listQuery(view, keep))
	}
	var err error
	msg := ""
	// The form is read first, and whole: one cut short would have the
	// error approved with nothing of what the page said, not the repos
	// chosen, not the task as it was changed, not the receiver it saw.
	r.Body = http.MaxBytesReader(w, r.Body, maxActionForm)
	if perr := r.ParseForm(); perr != nil {
		back(w, r, here, "", errors.New("could not read the full form submission; nothing was changed. It may be too large or was interrupted—please try again"))
		return
	}
	// "And the next": of which list is settled while the error is still in
	// it, and which error when it is done, as that may take others out too.
	var next func() string
	if r.FormValue("then") == "next" {
		next = s.nextAfter(n, r.URL.Query())
	}
	switch r.PathValue("action") {
	case "approve":
		// The page asks which repos: with the field emptied, or nothing
		// but commas in it, none is chosen, and not the one it had before.
		if asked, there := r.PostForm["repos"]; there {
			if repos, serr := engine.SplitRepos(strings.Join(asked, ",")); serr == nil && len(repos) == 0 {
				err = at("repos", errors.New("choose at least one repo to fix this in"))
				break
			}
		}
		// What it is called is made fit for a branch name; what nothing
		// is left of is not quietly called something else.
		branch := strings.TrimSpace(r.FormValue("branch"))
		if branch != "" && store.Slug(branch) == "" {
			err = at("branch", errors.New("use letters, digits and hyphens in the branch name"))
			break
		}
		if _, bound := r.Form["folder"]; bound { // the page says which nerdr its repos were of
			err = s.Engine.ApproveFor(n, genOf(r), "user", r.FormValue("task"), r.FormValue("repos"), branch, r.FormValue("folder"))
		} else {
			err = s.Engine.ApproveSeen(n, genOf(r), "user", r.FormValue("task"), r.FormValue("repos"))
		}
		var wrong *engine.RepoError
		if errors.As(err, &wrong) {
			err = at("repos", err)
		}
		if msg = "Approved and queued for nerdr."; s.Engine.ReceiverName() != "nerdr" {
			msg = "Approved and queued for the task folder."
		}
	case "takeback":
		err = s.Engine.TakeBack(n)
		msg = "Send cancelled. The issue is back in Needs review."
	case "reject":
		var expires int64
		if expires, err = expiry(r.FormValue("days"), true); err != nil {
			err = at("days", err)
			break
		}
		err = s.Store.RejectSeen(n, genOf(r), r.FormValue("reason"), r.FormValue("scope") == "all", expires)
		msg = "Added to the do-not-fix list."
	case "merge":
		ruleID, _ := strconv.ParseInt(r.FormValue("rule"), 10, 64)
		err = s.Store.AddToRuleSeen(n, genOf(r), ruleID)
		msg = "Added to the rule."
	case "retriage":
		if err = s.Store.SetStateSeen(n, genOf(r), store.StateNew, store.StateProposed, store.StateManual, store.StateOther); err == nil {
			s.Store.ClearTriageWait(n) // asked for by a person: not behind an earlier failure
		}
		msg = "Queued for retriage."
	case "dig":
		err = s.Engine.DigIssue(n)
		msg = "Digging deeper. The result is shown on this page."
	case "promote":
		err = s.Store.SetState(n, store.StateProposed, store.StateOther, store.StateManual)
		msg = "Moved to Needs review."
	case "manual":
		err = s.Store.ToManual(n)
		msg = "Moved to Needs manual action."
	case "handled":
		var note string
		if note, err = noteOf(r.FormValue("note")); err != nil {
			err = at("note", err)
			break
		}
		err = s.Store.HandleSeen(n, genOf(r), note)
		msg = "Marked as handled. If it is seen again, it returns to Needs manual action with your description."
	case "reopen":
		err = s.Store.Reopen(n)
		msg = "Reopened and queued for triage."
	case "resolve":
		err = s.Store.ResolveSeen(n, genOf(r))
		msg = "Marked as fixed. It will reopen as a regression if seen again after the rollout cooldown."
	case "confirm": // of the merge the page showed
		merged, _ := strconv.ParseInt(r.FormValue("merged"), 10, 64)
		err = s.Store.Confirm(n, merged)
		msg = "Marked as fixed. It will reopen as a regression if seen again after the rollout cooldown."
	case "combine": // this one into another
		lead, perr := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(r.FormValue("lead")), "#"), 10, 64)
		if perr != nil || lead <= 0 {
			err = at("lead", errors.New("enter the number of the issue to combine this one into"))
			break
		}
		// The other is named by its number, and the page showed nothing of it.
		gens := map[int64]int64{n: genOf(r), lead: store.GenAny}
		if err = at("lead", s.Store.JoinSeen(lead, []int64{n}, gens)); err == nil && next == nil {
			next = func() string { return fmt.Sprintf("/incident/%d", lead) }
		}
		msg = fmt.Sprintf("Combined into #%d.", lead)
	case "separate":
		_, err = s.Store.Part(n)
		msg = "Separated. It is back where it was before it was combined."
	case "dismiss":
		err = s.Store.DismissSeen(n, genOf(r))
		msg = "Dismissed. It will reopen if seen again."
	default:
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, store.ErrState) {
		err = errors.New("this issue's state has already changed, so this action is no longer valid")
	}
	if err == nil && next != nil {
		here = next()
		if r.FormValue("then") != "next" {
			// to the one it was combined into
		} else if strings.HasPrefix(here, "/incident/") {
			msg += " Showing the next issue."
		} else {
			msg += " That was the last issue in the list."
		}
	}
	back(w, r, here, msg, err)
}

// ---- logs ----

const timeInput = "2006-01-02T15:04"

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sources, _ := s.Store.Sources()
	now := time.Now()
	from, to := now.Add(-time.Hour), now.Add(time.Minute)
	if t, err := time.ParseInLocation(timeInput, q.Get("from"), time.Local); err == nil {
		from = t
	}
	if t, err := time.ParseInLocation(timeInput, q.Get("to"), time.Local); err == nil {
		to = t
	}
	// A stretch chosen at a click is that long back from now.
	for _, sp := range spans {
		if sp.Key == q.Get("span") {
			from, to = now.Add(-sp.D), now.Add(time.Minute)
		}
	}
	srcID, _ := strconv.ParseInt(q.Get("source"), 10, 64)
	d := map[string]any{"Spans": spans, "Sources": sources, "Source": srcID, "From": from.Format(timeInput), "To": to.Format(timeInput),
		"Contains": q.Get("text"), "Level": q.Get("level"), "Raw": q.Get("logql")}
	if srcID != 0 && !from.Before(to) {
		d["Error"] = "the end of the time range must be later than its start"
	} else if srcID != 0 {
		const limit = 500
		src, err := s.Store.Source(srcID)
		var entries []logs.Entry
		var cut bool
		// A Loki that is off is not asked at all: it may have come from
		// a setup file, and nobody here has said that it may be, nor
		// that its token may go there. A file is only read here.
		if err == nil && !src.Enabled && src.Kind == "loki" {
			err = errors.New("source is disabled; check where it reads from under Sources and enable it to search its logs")
		}
		if err == nil {
			entries, cut, err = s.Engine.Search(r.Context(), src, source.Query{From: from, To: to, Contains: q.Get("text"), Raw: q.Get("logql")}, q.Get("level"), limit)
		}
		if err != nil {
			d["Error"] = err.Error()
		}
		d["Entries"], d["Searched"], d["Cut"], d["IsLoki"] = entries, true, cut, src.Kind == "loki"
	}
	s.render(w, r, "logs", "logs", d)
}

// ---- rules ----

func (s *Server) rules(w http.ResponseWriter, r *http.Request) {
	rules, err := s.Store.Rules(0)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.render(w, r, "rules", "rules", map[string]any{"Rules": rules, "Now": time.Now().Unix()})
}

// expiry gives the time a rule runs out, in so many days from now; 0,
// never, for none given when that may be. A number that is none, or of
// more days than a rule can be given, is refused, not taken as another:
// a rule that runs out before it was meant to lets its errors through.
func expiry(days string, orNever bool) (int64, error) {
	days = strings.TrimSpace(days)
	if orNever && (days == "" || days == "0") {
		return 0, nil
	}
	n, err := strconv.Atoi(days)
	if err != nil || n <= 0 || n > store.MaxRetainDays {
		return 0, fmt.Errorf("expiration must be between 1 and %d days", store.MaxRetainDays)
	}
	return time.Now().Unix() + int64(n)*86400, nil
}

// triagePage shows what the triage agent works on, what waits for it and
// what it has said. It changes nothing.
func (s *Server) triagePage(w http.ResponseWriter, r *http.Request) {
	on, why := s.Engine.TriageOn()
	queue, total, failed, err := s.Engine.TriageQueue(25)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	waiting := make([]store.Incident, len(queue))
	for i, q := range queue {
		waiting[i] = q.Inc
	}
	runs, err := s.Store.TriageRuns(50)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	y, m, d := time.Now().Date()
	today, in, out, _, _ := s.Store.TriageStats(time.Date(y, m, d, 0, 0, 0, 0, time.Local))
	daily := s.Store.SettingInt(engine.KeyTriageDaily, 200)
	s.render(w, r, "triage", "triage", map[string]any{"On": on, "Why": why, "Blocked": s.Engine.TriageBlocked(), "Now": s.Engine.TriageNow(), "Queue": queue, "Says": messages(waiting, s.samplesOf(waiting)), "Waiting": total, "Failed": failed, "Runs50": runs,
		"Runs": today, "Daily": daily, "Spent": today >= daily, "Tokens": in + out,
		"Agent": strings.TrimSpace(s.Store.Setting(engine.KeyTriageAgent, triage.DefaultAgent) + " " + s.Store.Setting(engine.KeyTriageModel, ""))})
}

// rulesExport gives the do-not-fix list as a file, for another logmaster.
func (s *Server) rulesExport(w http.ResponseWriter, r *http.Request) {
	file, err := s.Store.ExportRules()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	download(w, "logmaster-do-not-fix", file)
}

// maxRuleFile is how large a file of rules may be.
const maxRuleFile = 32 << 20

// rulesImport takes in a file of rules another logmaster gave.
func (s *Server) rulesImport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRuleFile+1<<16)
	upload, _, err := r.FormFile("file")
	if err != nil {
		back(w, r, "/rules", "", errors.New("choose a rules file to import (max 32 MB)"))
		return
	}
	defer upload.Close()
	var file store.RuleFile
	dec := json.NewDecoder(io.LimitReader(upload, maxRuleFile))
	if err := dec.Decode(&file); err != nil {
		back(w, r, "/rules", "", errors.New("could not parse file as a logmaster rules file"))
		return
	}
	res, err := s.Store.ImportRules(file)
	if err != nil {
		back(w, r, "/rules", "", err)
		return
	}
	back(w, r, "/rules", importedRules(res), nil)
}

// importedRules says what came of taking in rules.
func importedRules(res store.Imported) string {
	msg := fmt.Sprintf("Imported %d rules.", res.Added)
	if res.Known > 0 {
		msg += fmt.Sprintf(" %d already existed.", res.Known)
	}
	if res.Expired > 0 {
		msg += fmt.Sprintf(" %d expired rules skipped.", res.Expired)
	}
	if res.Widened > 0 {
		msg += fmt.Sprintf(" %d matched no source name here and now apply to all sources.", res.Widened)
	}
	if res.Suppress > 0 {
		msg += fmt.Sprintf(" %d open issues are now suppressed.", res.Suppress)
	}
	return msg
}

func (s *Server) ruleEdit(w http.ResponseWriter, r *http.Request) {
	var expires int64
	keep := false
	switch r.FormValue("expiry") {
	case "never":
	case "days":
		var err error
		if expires, err = expiry(r.FormValue("days"), false); err != nil {
			back(w, r, "/rules", "", at("days", err))
			return
		}
	default: // as it is, read where it is changed
		keep = true
	}
	back(w, r, "/rules", "Rule updated.", s.Store.UpdateRule(id(r), r.FormValue("reason"), expires, keep))
}

func (s *Server) ruleDelete(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/rules", "Rule deleted. Affected issues have been queued for retriage.", s.Store.DeleteRule(id(r)))
}

// ---- sources ----

func (s *Server) sources(w http.ResponseWriter, r *http.Request) {
	type row struct {
		store.Source
		Behind string // how far its reading is behind, when that is more than it should be
	}
	sources, _ := s.Store.Sources()
	rows := make([]row, len(sources))
	for i, src := range sources {
		rows[i].Source = src
		if !src.Enabled || src.Cursor == "" {
			continue
		}
		// As a poll opens it: within the folder file sources are held to.
		lag, unread := source.Lag(source.Config{Kind: src.Kind, URL: src.URL, Dirs: s.Engine.FileDirs}, src.Cursor)
		// Behind is more than the wait between two reads explains.
		switch wait := time.Duration(2*max(src.PollSeconds, 5))*time.Second + 2*time.Minute; {
		case lag > wait && lag < 2*time.Hour:
			rows[i].Behind = fmt.Sprintf("%d min behind", int(lag.Minutes()))
		case lag > wait:
			rows[i].Behind = fmt.Sprintf("%d h behind", int(lag.Hours()))
		case unread > 64<<20:
			rows[i].Behind = fmt.Sprintf("%d MB unread", unread>>20)
		}
	}
	s.render(w, r, "sources", "sources", map[string]any{"Sources": rows})
}

// defaultPollSeconds is how often a new source is read until the user
// says otherwise: every five minutes. An error is seldom so urgent that
// it cannot wait that long, and each read asks the log server for all
// that was logged since the last.
const defaultPollSeconds = 300

func (s *Server) sourceEdit(w http.ResponseWriter, r *http.Request) {
	// Auto mode is for the user to allow, when the source is seen to
	// name the right repos: a new one sends nothing by itself.
	src := store.Source{Kind: "loki", MinLevel: "error", PollSeconds: defaultPollSeconds, Enabled: true}
	if r.PathValue("id") != "new" {
		var err error
		if src, err = s.Store.Source(id(r)); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	texts, err := s.Store.SettingsStrict(sourceSettings)
	if err != nil {
		http.Error(w, "could not read settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	repos, said := s.Engine.Repos(r.Context())
	s.render(w, r, "source", "sources", map[string]any{"S": src, "Seen": store.MarkOf(texts), "Repos": repos, "ReposSaid": said, "To": s.Engine.ReceiverName(), "UsesNerdr": s.Engine.UsesNerdr(), "CanSend": s.Engine.NerdrSet(),
		"DefaultTemplate": texts[engine.KeyTaskTemplate]})
}

// sourceSettings are the settings a source sends by: a page that lets it
// do so by itself is to be of them as they are.
var sourceSettings = map[string]string{engine.KeyTaskTemplate: engine.DefaultTaskTemplate, engine.KeyTriageGuide: ""}

// formSource reads the source of a form, and says what is wrong with it.
func formSource(r *http.Request) (store.Source, error) {
	f := func(k string) string { return strings.TrimSpace(r.FormValue(k)) }
	src := store.Source{Name: f("name"), Kind: f("kind"), URL: f("url"), Query: f("query"), TokenEnv: f("token_env"), User: f("auth_user"), Tenant: f("tenant"),
		ServiceLabel: f("service_label"), Repo: f("repo"), RepoLabel: f("repo_label"),
		RepoMap: strings.TrimSpace(strings.ReplaceAll(r.FormValue("repo_map"), "\r\n", "\n")), MinLevel: f("min_level"), Enabled: f("enabled") == "1", Auto: f("auto") == "1",
		TaskTemplate: strings.TrimSpace(strings.ReplaceAll(r.FormValue("task_template"), "\r\n", "\n")),
		TriageGuide:  strings.TrimSpace(strings.ReplaceAll(r.FormValue("triage_guide"), "\r\n", "\n")),
		Ignore:       strings.TrimSpace(strings.ReplaceAll(r.FormValue("ignore"), "\r\n", "\n"))}
	src.ID, _ = strconv.ParseInt(f("id"), 10, 64)
	// The source as the page had it: a test keeps it, and saving asks
	// that it is still so. None said is none that is.
	src.Version = -1
	if n, err := strconv.ParseInt(f("version"), 10, 64); err == nil {
		src.Version = n
	}
	// With none said, as often as a new source is: an emptied field is
	// not a wish for the most often there is.
	var badPoll, badBehind error
	if src.PollSeconds = defaultPollSeconds; f("poll_seconds") != "" {
		n, err := strconv.Atoi(f("poll_seconds"))
		if err != nil || n < 5 {
			badPoll = at("poll_seconds", errors.New("poll interval must be a whole number of seconds, 5 or more"))
		} else {
			src.PollSeconds = n
		}
	}
	if f("max_behind_hours") != "" {
		n, err := strconv.Atoi(f("max_behind_hours"))
		if err != nil {
			badBehind = at("max_behind_hours", errors.New("max lookback must be a whole number of hours"))
		}
		src.MaxBehindHours = n
	}
	err := checkSource(&src)
	if err == nil {
		err = badPoll
	}
	if err == nil {
		err = badBehind
	}
	return src, err
}

// maxGuide is how long what is said on how to judge may be: it goes with
// every error triaged.
const maxGuide = 8000

func checkGuide(text string) error {
	if n := utf8.RuneCountInString(text); n > maxGuide {
		return fmt.Errorf("triage instructions cannot exceed %d characters (now %d); they are sent with every issue", maxGuide, n)
	}
	return nil
}

// checkSource says what is wrong with a source, from a form or a file,
// and puts what it can right.
func checkSource(src *store.Source) error {
	src.PollSeconds = max(src.PollSeconds, 5)
	var err error
	switch {
	case src.Name == "":
		err = at("name", errors.New("enter a name for the source"))
	case src.MinLevel != "warn" && src.MinLevel != "error" && src.MinLevel != "fatal":
		err = at("min_level", errors.New("invalid log level"))
	case src.MaxBehindHours < 0 || src.MaxBehindHours > 24*365:
		err = at("max_behind_hours", errors.New("max lookback must be between 0 and 8760 hours (0 disables the limit)"))
	default:
		_, err = source.New(source.Config{Kind: src.Kind, URL: src.URL, Query: src.Query, TokenEnv: src.TokenEnv, User: src.User})
		err = at(sourceField(src), err)
		// A password in the address would be stored here, shown in the
		// lists and written to a setup file.
		if u, perr := url.Parse(src.URL); err == nil && src.Kind == "loki" && perr == nil && u.User != nil {
			err = at("url", errors.New("do not include a username or password in the URL; set the token environment variable and username fields below"))
		} else if err == nil && src.Kind == "loki" && perr == nil && !source.Bare(src.URL) {
			// Nor what stands after a ? or a #: a token may, and Loki
			// is not sent it anyway.
			err = at("url", errors.New("the Loki URL cannot contain ? or #; enter only the base URL, and put tokens in an environment variable"))
		}
	}
	if err == nil {
		var repos []string
		if repos, err = engine.SplitRepos(src.Repo); err == nil {
			src.Repo = strings.Join(repos, ", ")
			err = at("repo_map", engine.CheckRepoMap(src.RepoMap))
		} else {
			err = at("repo", err)
		}
	}
	if err == nil {
		err = at("triage_guide", checkGuide(src.TriageGuide))
	}
	if err == nil {
		err = at("ignore", engine.CheckIgnore(src.Ignore))
	}
	return err
}

// sourceField is the field of a form that keeps source.New from taking
// src: they are looked at in the order it does.
func sourceField(src *store.Source) string {
	u, err := url.Parse(src.URL)
	switch {
	case src.Kind == "file":
		return "url"
	case src.Kind != "loki":
		return "kind"
	case err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https"):
		return "url"
	case strings.TrimSpace(src.Query) == "":
		return "query"
	case strings.Contains(src.User, ":"):
		return "auth_user"
	}
	return "token_env"
}

// reposThere says which repo a source names that nerdr does not have,
// when nerdr says which it has. One the source named already is let be:
// nerdr may have lost it since, and the source is to be changed all the same.
func (s *Server) reposThere(r *http.Request, src store.Source) error {
	known, said := s.Engine.Repos(r.Context())
	if !said {
		return nil
	}
	old, _ := s.Store.Source(src.ID)
	before, _ := engine.SplitRepos(old.Repo)
	before = append(before, engine.MapRepos(old.RepoMap)...)
	named, _ := engine.SplitRepos(src.Repo)
	for field, repos := range map[string][]string{"repo": named, "repo_map": engine.MapRepos(src.RepoMap)} {
		for _, repo := range repos {
			if !slices.Contains(known, repo) && !slices.Contains(before, repo) {
				return at(field, fmt.Errorf("nerdr has no repo named %q; choose one it has", repo))
			}
		}
	}
	return nil
}

// sourceTest reads the last hour of the source in the form, saved or
// not, and shows what would be made of it. Nothing is stored or sent.
func (s *Server) sourceTest(w http.ResponseWriter, r *http.Request) {
	src, err := formSource(r)
	if err == nil {
		err = s.allowed(src) // the test reads too
	}
	repos, said := s.Engine.Repos(r.Context())
	d := map[string]any{"S": src, "Seen": r.FormValue("seen"), "Repos": repos, "ReposSaid": said, "Tried": true, "To": s.Engine.ReceiverName(), "UsesNerdr": s.Engine.UsesNerdr(), "CanSend": s.Engine.NerdrSet(),
		"DefaultTemplate": s.Store.Setting(engine.KeyTaskTemplate, engine.DefaultTaskTemplate)}
	if err == nil {
		var p engine.Preview
		if p, err = s.Engine.Try(r.Context(), src); err == nil {
			d["Preview"] = p
		}
	}
	if err != nil {
		d["TryError"], d["TryField"] = err.Error(), fieldOf(err)
	}
	s.render(w, r, "source", "sources", d)
}

func (s *Server) sourceSave(w http.ResponseWriter, r *http.Request) {
	src, err := formSource(r)
	here := "/sources/new"
	if src.ID != 0 {
		here = fmt.Sprintf("/sources/%d", src.ID)
	}
	if err == nil {
		err = s.allowed(src)
	}
	if err == nil {
		err = s.reposThere(r, src)
	}
	if err == nil {
		if err = s.Store.SaveSourceSeen(src, store.Seen{Defaults: sourceSettings, Mark: r.FormValue("seen")}); errors.Is(err, store.ErrStale) {
			err = errors.New("this source was changed or deleted since the page was opened; nothing was saved. Reload the page and make your change again")
		} else if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			err = at("name", fmt.Errorf("a source named %q already exists", src.Name))
		}
	}
	if err != nil {
		back(w, r, here, "", err)
		return
	}
	back(w, r, "/sources", "Source saved.", nil)
}

func (s *Server) sourceDelete(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/sources", "Source and its issues deleted.", s.Engine.DeleteSource(id(r)))
}

// ---- settings ----

var settingKeys = []string{engine.KeyTaskTemplate, engine.KeyNerdrAgent, engine.KeyNerdrModel, engine.KeyNerdrReview, engine.KeyAutoMode,
	engine.KeyAutoMaxOpen, engine.KeyAutoPerHour, engine.KeyTriageEnabled, engine.KeyTriageAgent, engine.KeyTriageModel, engine.KeyTriageGuide, engine.KeyTriageDaily, engine.KeyAnalysisAgent, engine.KeyAnalysisModel, engine.KeyDigAgent, engine.KeyDigModel, engine.KeyAnalysisEvery, engine.KeyAnalysisDays, engine.KeyAnalysisLists, engine.KeyAnalysisCombine, engine.KeyAnalysisRaise, engine.KeyFixedWhen, engine.KeyCooldownHours,
	engine.KeyAutoMinLevel, engine.KeyAutoMinCount, engine.KeyAutoGuessed, engine.KeyHighlight, engine.KeyDateFormat, engine.KeyTimeFormat, engine.KeyRetainDays, engine.KeyNotifyURL, engine.KeyNerdrFolder, engine.KeyReceiver, engine.KeyTaskDir, engine.KeyTaskLookup, engine.KeyNotifyFormat, engine.KeyNotifyEvents, engine.KeyPublicURL}

var settingDefaults = map[string]string{
	engine.KeyReceiver: "nerdr", engine.KeyTaskLookup: "0", engine.KeyAutoGuessed: "0",
	engine.KeyTaskTemplate: engine.DefaultTaskTemplate, engine.KeyNerdrReview: "0", engine.KeyAutoMode: store.DefaultAutoMode, engine.KeyAutoMaxOpen: "3",
	engine.KeyAutoPerHour: "3", engine.KeyTriageEnabled: "1", engine.KeyTriageAgent: triage.DefaultAgent, engine.KeyTriageDaily: "200",
	engine.KeyFixedWhen: store.FixedWhenQuiet, engine.KeyCooldownHours: "24", engine.KeyAutoMinLevel: store.DefaultAutoMinLevel, engine.KeyAutoMinCount: "1", engine.KeyRetainDays: "0",
	engine.KeyDateFormat: dateFormats[0].Key, engine.KeyTimeFormat: timeFormats[0].Key,
	engine.KeyNotifyFormat: "json", engine.KeyNotifyEvents: engine.DefaultNotifyEvents,
}

func init() { maps.Copy(settingDefaults, engine.ScheduleDefaults) }

// analysisEvery are the days between scheduled analyses to choose from.
var analysisEvery = []int{1, 7, 30}

// allSettings are the settings of the form, with what each is when not set.
func allSettings() map[string]string {
	defs := map[string]string{}
	for _, k := range settingKeys {
		defs[k] = settingDefaults[k]
	}
	return defs
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	// All at one time: a form with some as they were and some as another
	// tab just saved them would save that mix.
	v, err := s.Store.SettingsStrict(allSettings())
	if err != nil {
		http.Error(w, "could not read settings: "+err.Error(), http.StatusInternalServerError)
		return
	}
	y, m, d := time.Now().Date()
	runs, in, out, _, _ := s.Store.TriageStats(time.Date(y, m, d, 0, 0, 0, 0, time.Local))
	blocked := map[string]bool{}
	for _, a := range triage.Agents {
		blocked[a] = triage.Permitted(a, s.Engine.AllowTriageAgents) != nil
	}
	s.render(w, r, "settings", "settings", map[string]any{"V": v, "Seen": store.MarkOf(v), "Runs": runs, "In": in, "Out": out, "TriageAgents": triage.Agents, "WithTools": triage.WithTools, "Blocked": blocked,
		"NoticeKinds": engine.NoticeKinds, "Lists": engine.Lists, "AnalysisDays": analysisDays, "DateFormats": dateFormats, "TimeFormats": timeFormats, "FixedNerdrFolder": s.Engine.FixedNerdrFolder})
}

func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	values, err := s.checkSettings(r.PostForm)
	if err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	if err := s.Engine.SaveSettingsSeen(values, store.Seen{Defaults: allSettings(), Mark: r.PostForm.Get("seen")}); err != nil {
		if errors.Is(err, engine.ErrTaskDir) {
			err = at("task_dir", err)
		} else if errors.Is(err, engine.ErrNerdrBusy) {
			err = at("receiver", err)
		}
		back(w, r, "/settings", "", err)
		return
	}
	s.Engine.AwaitReceiver(r.Context())
	back(w, r, "/settings", "Settings saved.", nil)
}

// checkSettings reads the settings of a form and says what is wrong
// with them. Nothing is stored.
func (s *Server) checkSettings(form url.Values) (map[string]string, error) {
	// All of it is checked before any of it is stored: a form refused for
	// one field must not have turned auto mode on with another.
	values := map[string]string{}
	for _, k := range settingKeys {
		v := strings.TrimSpace(strings.ReplaceAll(form.Get(k), "\r\n", "\n"))
		switch k {
		case engine.KeyNerdrReview, engine.KeyTriageEnabled, engine.KeyAutoGuessed, engine.KeyAnalysisCombine, engine.KeyAnalysisRaise: // checkboxes: absent is off
			if v != "1" {
				v = "0"
			}
		case engine.KeyAutoMode:
			if v != "on" && v != "shadow" {
				v = "off"
			}
		case engine.KeyAutoMinCount, engine.KeyRetainDays:
			if v == "" { // a form from before these were there
				v = settingDefaults[k]
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return nil, at(k, fmt.Errorf("%q is not a valid non-negative number", v))
			}
			if k == engine.KeyRetainDays && n > store.MaxRetainDays {
				return nil, at(k, fmt.Errorf("retention cannot exceed %d days (use 0 to keep indefinitely)", store.MaxRetainDays))
			}
		case engine.KeyReceiver:
			if s.Engine.FixedNerdrFolder != "" {
				v = s.Store.Setting(k, "nerdr")
			} else if v != "files" && v != "none" {
				v = "nerdr"
			}
		case engine.KeyTaskLookup: // a checkbox: absent is off
			if s.Engine.FixedNerdrFolder != "" {
				v = s.Store.Setting(k, "0") // the form has no such box then: what is stored stays
			} else if v != "1" {
				v = "0"
			}
		case engine.KeyTaskDir:
			if s.Engine.FixedNerdrFolder != "" {
				v = s.Store.Setting(k, "")
			} else if form.Get(engine.KeyReceiver) != "files" {
				// not what is chosen: kept as it is
			} else if dir := engine.ExpandHome(v); v != "" && !filepath.IsAbs(dir) {
				return nil, at(k, errors.New("enter the full path to the task folder"))
			} else if v == "" {
				return nil, at(k, errors.New("enter the path to the task folder"))
			}
		case engine.KeyNerdrFolder:
			// It is tried now: a folder that is none would only show
			// later, as a nerdr that is never reached.
			// Only when it is nerdr the tasks go to: the form sends the
			// folder with it whatever is chosen, and one that is gone
			// must not stand in the way of choosing something else.
			if s.Engine.FixedNerdrFolder != "" {
				v = s.Store.Setting(k, "") // the form's field is off: what is stored stays
			} else if to := form.Get(engine.KeyReceiver); v != "" && to != "files" && to != "none" {
				dir := engine.ExpandHome(v)
				if info, err := os.Stat(dir); !filepath.IsAbs(dir) || err != nil || !info.IsDir() {
					return nil, at(k, errors.New("nerdr folder does not exist on this host; enter the full path nerdr was started in"))
				}
			}
		case engine.KeyAutoMinLevel:
			if v != "warn" && v != "fatal" {
				v = store.DefaultAutoMinLevel
			}
		case engine.KeyFixedWhen:
			if v != store.FixedAtMerge {
				v = store.FixedWhenQuiet
			}
		case engine.KeyDateFormat:
			v = formatOf(dateFormats, v).Key
		case engine.KeyTimeFormat:
			v = formatOf(timeFormats, v).Key
		case engine.KeyNotifyFormat:
			if v != "text" {
				v = "json"
			}
		case engine.KeyNotifyEvents: // a checkbox each
			var kinds []string
			for _, kind := range engine.NoticeKinds {
				if slices.Contains(form["notify_event"], kind) {
					kinds = append(kinds, kind)
				}
			}
			v = strings.Join(kinds, ",")
		case engine.KeyNotifyURL, engine.KeyPublicURL:
			// The address is not said back: a webhook's is often a secret,
			// and the message goes into the address of the next page.
			if u, err := url.Parse(v); v != "" && (err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https")) {
				what := map[string]string{engine.KeyNotifyURL: "webhook URL", engine.KeyPublicURL: "public URL"}[k]
				return nil, at(k, errors.New(what+" must be a valid http(s) URL"))
			}
		case engine.KeyAutoMaxOpen, engine.KeyAutoPerHour, engine.KeyTriageDaily, engine.KeyCooldownHours:
			if n, err := strconv.Atoi(v); err != nil || n < 0 {
				return nil, at(k, fmt.Errorf("%q is not a valid non-negative number", v))
			}
		case engine.KeyTriageAgent:
			if !slices.Contains(triage.Agents, v) {
				v = triage.DefaultAgent
			}
			// One stored already is let be, so that the rest can be
			// saved: it is not run either.
			if err := triage.Permitted(v, s.Engine.AllowTriageAgents); err != nil && v != s.Store.Setting(k, triage.DefaultAgent) {
				return nil, at(k, err)
			}
		case engine.KeyAnalysisAgent, engine.KeyDigAgent: // "": as triage, or as the analysis
			if v != "" && !slices.Contains(triage.Agents, v) {
				v = ""
			}
			if err := triage.Permitted(v, s.Engine.AllowTriageAgents); err != nil && v != s.Store.Setting(k, "") {
				return nil, at(k, err)
			}
		case engine.KeyAnalysisEvery:
			if n, err := strconv.Atoi(v); err != nil || !slices.Contains(analysisEvery, n) {
				v = "0"
			}
		case engine.KeyAnalysisDays:
			if n, err := strconv.Atoi(v); err != nil || !slices.Contains(analysisDays, n) {
				v = settingDefaults[k]
			}
		case engine.KeyAnalysisLists: // a checkbox each
			var lists []string
			for _, l := range engine.Lists {
				if slices.Contains(form["analysis_list"], l.Key) {
					lists = append(lists, l.Key)
				}
			}
			if v = strings.Join(lists, ","); v == "" && values[engine.KeyAnalysisEvery] != "0" {
				return nil, at(k, errors.New("choose at least one list to analyze"))
			}
		case engine.KeyTriageGuide:
			if err := checkGuide(v); err != nil {
				return nil, at(k, err)
			}
		case engine.KeyHighlight:
			if _, err := highlightTexts(v); err != nil {
				return nil, at(k, err)
			}
		case engine.KeyTaskTemplate:
			if v == "" {
				v = settingDefaults[k]
			}
		}
		values[k] = v
	}
	return values, nil
}

// noticeTest sends a notice that says nothing, to see that the webhook takes it.
func (s *Server) noticeTest(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/settings", "Test notification sent.", s.Engine.TestNotice(r.Context()))
}
