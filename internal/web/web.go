// Package web is loggmaster's web client: server-rendered pages for the
// error list, the logs, the do-not-fix list, the sources and the settings.
package web

import (
	"embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"loggmaster/internal/engine"
	"loggmaster/internal/logs"
	"loggmaster/internal/source"
	"loggmaster/internal/store"
	"loggmaster/internal/triage"
)

//go:embed templates/*.html static/*
var files embed.FS

type Server struct {
	Engine *engine.Engine
	Store  *store.Store
	pages  map[string]*template.Template
}

var stateLabels = map[string]string{
	store.StateNew: "Waiting for triage", store.StateProposed: "Waiting for you", store.StateOther: "Not a code bug",
	store.StateSuppressed: "Do not fix", store.StateApproved: "On its way to nerdr", store.StateSent: "With nerdr",
	store.StateMerged: "Fix merged", store.StateFailed: "Sending failed", store.StateClosed: "Tab closed with no fix",
	store.DispatchPending: "Waiting for nerdr", store.DispatchRequested: "Tab asked for", store.DispatchOpen: "Tab open",
	store.DispatchDone: "Merged",
}

var verdictLabels = map[string]string{
	triage.CodeBug: "Code bug", triage.Operational: "Operational", triage.NotAnError: "Not an error",
	triage.Unknown: "Unsure", "untriaged": "Not triaged", "": "",
}

var funcs = template.FuncMap{
	"ts": func(t int64) string {
		if t == 0 {
			return "–"
		}
		return time.Unix(t, 0).Format("2006-01-02 15:04")
	},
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
	"clock":   func(t time.Time) string { return t.Format("01-02 15:04:05") },
}

// Handler gives the web client's routes.
func (s *Server) Handler() http.Handler {
	s.pages = map[string]*template.Template{}
	for _, p := range []string{"incidents", "incident", "logs", "rules", "sources", "source", "settings"} {
		s.pages[p] = template.Must(template.New("").Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/"+p+".html"))
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(files))
	mux.HandleFunc("GET /{$}", s.incidents)
	mux.HandleFunc("GET /incident/{id}", s.incident)
	mux.HandleFunc("POST /incident/{id}/{action}", s.incidentAction)
	mux.HandleFunc("GET /logs", s.logs)
	mux.HandleFunc("GET /rules", s.rules)
	mux.HandleFunc("POST /rules/{id}/delete", s.ruleDelete)
	mux.HandleFunc("GET /sources", s.sources)
	mux.HandleFunc("GET /sources/{id}", s.sourceEdit)
	mux.HandleFunc("POST /sources", s.sourceSave)
	mux.HandleFunc("POST /sources/{id}/delete", s.sourceDelete)
	mux.HandleFunc("GET /settings", s.settings)
	mux.HandleFunc("POST /settings", s.settingsSave)
	return sameOrigin(mux)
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
				http.Error(w, "The request came from another site and is refused.", http.StatusForbidden)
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
	NerdrOK   bool
	NerdrWhy  string
	TriageOK  bool
	TriageWhy string
	AutoMode  string
	Counts    map[string]int
	D         any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name, nav string, data any) {
	p := page{Nav: nav, Msg: r.URL.Query().Get("msg"), Err: r.URL.Query().Get("err"), D: data,
		AutoMode: s.Store.Setting(engine.KeyAutoMode, store.DefaultAutoMode), Counts: s.Store.StateCounts()}
	if s.Engine.Nerdr != nil {
		p.NerdrSet = true
		p.NerdrOK, p.NerdrWhy = s.Engine.Nerdr.Status()
	}
	p.TriageOK, p.TriageWhy = s.Engine.TriageOn()
	if p.TriageOK {
		if _, _, _, lastErr, at := s.Store.TriageStats(time.Now()); lastErr != "" && time.Since(time.Unix(at, 0)) < 15*time.Minute {
			p.TriageOK, p.TriageWhy = false, "the last run failed: "+lastErr
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[name].ExecuteTemplate(w, "layout", p); err != nil {
		s.Engine.Log.Error("render", "page", name, "err", err)
	}
}

// back sends the browser to path with a message, or with err why not.
func back(w http.ResponseWriter, r *http.Request, path, msg string, err error) {
	q := url.Values{}
	if err != nil {
		q.Set("err", err.Error())
	} else if msg != "" {
		q.Set("msg", msg)
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func id(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

// ---- the error list ----

var views = []struct {
	Key, Label string
	States     []string
}{
	{"errors", "Error list", []string{store.StateProposed, store.StateFailed, store.StateClosed}},
	{"waiting", "Waiting for triage", []string{store.StateNew}},
	{"nerdr", "With nerdr", []string{store.StateApproved, store.StateSent}},
	{"fixed", "Fixed", []string{store.StateMerged}},
	{"other", "Not a code bug", []string{store.StateOther}},
	{"suppressed", "Do not fix", []string{store.StateSuppressed}},
}

// pageSize is how many errors a page of a list shows.
const pageSize = 100

func (s *Server) incidents(w http.ResponseWriter, r *http.Request) {
	type tab struct {
		Key, Label string
		N          int
		Active     bool
	}
	view := views[0]
	for _, v := range views {
		if v.Key == r.URL.Query().Get("view") {
			view = v
		}
	}
	counts := s.Store.StateCounts()
	var tabs []tab
	for _, v := range views {
		n := 0
		for _, st := range v.States {
			n += counts[st]
		}
		tabs = append(tabs, tab{v.Key, v.Label, n, v.Key == view.Key})
	}
	total := 0
	for _, st := range view.States {
		total += counts[st]
	}
	pages := max(1, (total+pageSize-1)/pageSize)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), pages)
	incs, err := s.Store.Incidents(view.States, pageSize, (page-1)*pageSize)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	sources, _ := s.Store.Sources()
	s.render(w, r, "incidents", "errors", map[string]any{"Tabs": tabs, "View": view.Key, "Incidents": incs, "NoSources": len(sources) == 0,
		"Page": page, "Pages": pages, "Prev": page - 1, "Next": page + 1})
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
	d := map[string]any{"I": inc, "Src": src, "Samples": samples, "Dispatches": dispatches}
	switch inc.State {
	case store.StateNew, store.StateProposed, store.StateOther, store.StateFailed, store.StateClosed:
		d["Decidable"] = true
		d["Task"] = s.Engine.BuildTask(inc, src)
		repos, from := engine.ReposFor(inc, src)
		d["Repos"], d["ReposFrom"], d["Known"] = strings.Join(repos, ", "), from, s.Engine.Repos(r.Context())
		d["Agent"] = s.Store.Setting(engine.KeyNerdrAgent, "")
		d["Review"] = s.Store.Setting(engine.KeyNerdrReview, "0") == "1"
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
	s.render(w, r, "incident", "errors", d)
}

func (s *Server) incidentAction(w http.ResponseWriter, r *http.Request) {
	n := id(r)
	here := fmt.Sprintf("/incident/%d", n)
	var err error
	msg := ""
	switch r.PathValue("action") {
	case "approve":
		err = s.Engine.Approve(n, "user", r.FormValue("task"), r.FormValue("repos"))
		msg = "Approved. The error is sent to nerdr."
	case "reject":
		reason := strings.TrimSpace(r.FormValue("reason"))
		if reason == "" {
			err = errors.New("say why the error is not to be fixed: the reason is what the agent and you read later")
			break
		}
		var expires int64
		if days, _ := strconv.Atoi(r.FormValue("days")); days > 0 {
			expires = time.Now().Add(time.Duration(days) * 24 * time.Hour).Unix()
		}
		err = s.Store.Reject(n, reason, r.FormValue("scope") == "all", expires)
		msg = "Rejected. The error is now in the do-not-fix list."
	case "merge":
		ruleID, _ := strconv.ParseInt(r.FormValue("rule"), 10, 64)
		err = s.Store.AddToRule(n, ruleID)
		msg = "Added to the rule."
	case "retriage":
		err = s.Store.SetState(n, store.StateNew, store.StateProposed, store.StateOther)
		msg = "The error is triaged again."
	case "promote":
		err = s.Store.SetState(n, store.StateProposed, store.StateOther)
		msg = "Moved to the error list."
	default:
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, store.ErrState) {
		err = errors.New("the error has changed state already, so this cannot be done now")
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
	srcID, _ := strconv.ParseInt(q.Get("source"), 10, 64)
	d := map[string]any{"Sources": sources, "Source": srcID, "From": from.Format(timeInput), "To": to.Format(timeInput),
		"Contains": q.Get("text"), "Level": q.Get("level"), "Raw": q.Get("logql")}
	if srcID != 0 {
		const limit = 500
		src, err := s.Store.Source(srcID)
		var entries []logs.Entry
		var cut bool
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

func (s *Server) ruleDelete(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/rules", "The rule is deleted. The errors it covered are triaged again.", s.Store.DeleteRule(id(r)))
}

// ---- sources ----

func (s *Server) sources(w http.ResponseWriter, r *http.Request) {
	sources, _ := s.Store.Sources()
	s.render(w, r, "sources", "sources", map[string]any{"Sources": sources})
}

func (s *Server) sourceEdit(w http.ResponseWriter, r *http.Request) {
	src := store.Source{Kind: "loki", MinLevel: "error", PollSeconds: 30, Enabled: true, Auto: true}
	if r.PathValue("id") != "new" {
		var err error
		if src, err = s.Store.Source(id(r)); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	s.render(w, r, "source", "sources", map[string]any{"S": src, "Repos": s.Engine.Repos(r.Context()),
		"DefaultTemplate": s.Store.Setting(engine.KeyTaskTemplate, engine.DefaultTaskTemplate)})
}

func (s *Server) sourceSave(w http.ResponseWriter, r *http.Request) {
	f := func(k string) string { return strings.TrimSpace(r.FormValue(k)) }
	src := store.Source{Name: f("name"), Kind: f("kind"), URL: f("url"), Query: f("query"), TokenEnv: f("token_env"), Tenant: f("tenant"),
		ServiceLabel: f("service_label"), Repo: f("repo"), RepoLabel: f("repo_label"),
		RepoMap: strings.TrimSpace(strings.ReplaceAll(r.FormValue("repo_map"), "\r\n", "\n")), MinLevel: f("min_level"), Enabled: f("enabled") == "1", Auto: f("auto") == "1",
		TaskTemplate: strings.TrimSpace(strings.ReplaceAll(r.FormValue("task_template"), "\r\n", "\n"))}
	src.ID, _ = strconv.ParseInt(f("id"), 10, 64)
	src.PollSeconds, _ = strconv.Atoi(f("poll_seconds"))
	src.PollSeconds = max(src.PollSeconds, 5)
	here := "/sources/new"
	if src.ID != 0 {
		here = fmt.Sprintf("/sources/%d", src.ID)
	}
	var err error
	switch {
	case src.Name == "":
		err = errors.New("the source needs a name")
	case src.MinLevel != "warn" && src.MinLevel != "error" && src.MinLevel != "fatal":
		err = errors.New("unknown level")
	default:
		_, err = source.New(source.Config{Kind: src.Kind, URL: src.URL, Query: src.Query})
	}
	if err == nil {
		var repos []string
		if repos, err = engine.SplitRepos(src.Repo); err == nil {
			src.Repo = strings.Join(repos, ", ")
			err = engine.CheckRepoMap(src.RepoMap)
		}
	}
	if err == nil {
		if _, err = s.Store.SaveSource(src); err != nil && strings.Contains(err.Error(), "UNIQUE") {
			err = fmt.Errorf("there is a source named %q already", src.Name)
		}
	}
	if err != nil {
		back(w, r, here, "", err)
		return
	}
	back(w, r, "/sources", "The source is saved.", nil)
}

func (s *Server) sourceDelete(w http.ResponseWriter, r *http.Request) {
	back(w, r, "/sources", "The source and its errors are deleted.", s.Store.DeleteSource(id(r)))
}

// ---- settings ----

var settingKeys = []string{engine.KeyTaskTemplate, engine.KeyNerdrAgent, engine.KeyNerdrModel, engine.KeyNerdrReview, engine.KeyAutoMode,
	engine.KeyAutoMaxOpen, engine.KeyAutoPerHour, engine.KeyTriageEnabled, engine.KeyTriageAgent, engine.KeyTriageModel, engine.KeyTriageDaily, engine.KeyCooldownHours}

var settingDefaults = map[string]string{
	engine.KeyTaskTemplate: engine.DefaultTaskTemplate, engine.KeyNerdrReview: "0", engine.KeyAutoMode: store.DefaultAutoMode, engine.KeyAutoMaxOpen: "3",
	engine.KeyAutoPerHour: "3", engine.KeyTriageEnabled: "1", engine.KeyTriageAgent: triage.DefaultAgent, engine.KeyTriageDaily: "200",
	engine.KeyCooldownHours: "24",
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	v := map[string]string{}
	for _, k := range settingKeys {
		v[k] = s.Store.Setting(k, settingDefaults[k])
	}
	y, m, d := time.Now().Date()
	runs, in, out, _, _ := s.Store.TriageStats(time.Date(y, m, d, 0, 0, 0, 0, time.Local))
	s.render(w, r, "settings", "settings", map[string]any{"V": v, "Runs": runs, "In": in, "Out": out, "TriageAgents": triage.Agents, "WithTools": triage.WithTools})
}

func (s *Server) settingsSave(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	// All of it is checked before any of it is stored: a form refused for
	// one field must not have turned auto mode on with another.
	values := map[string]string{}
	for _, k := range settingKeys {
		v := strings.TrimSpace(strings.ReplaceAll(r.PostForm.Get(k), "\r\n", "\n"))
		switch k {
		case engine.KeyNerdrReview, engine.KeyTriageEnabled: // checkboxes: absent is off
			if v != "1" {
				v = "0"
			}
		case engine.KeyAutoMode:
			if v != "on" && v != "shadow" {
				v = "off"
			}
		case engine.KeyAutoMaxOpen, engine.KeyAutoPerHour, engine.KeyTriageDaily, engine.KeyCooldownHours:
			if n, err := strconv.Atoi(v); err != nil || n < 0 {
				back(w, r, "/settings", "", fmt.Errorf("%q is not a number", v))
				return
			}
		case engine.KeyTriageAgent:
			if !slices.Contains(triage.Agents, v) {
				v = triage.DefaultAgent
			}
		case engine.KeyTaskTemplate:
			if v == "" {
				v = settingDefaults[k]
			}
		}
		values[k] = v
	}
	if err := s.Store.SetSettings(values); err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	back(w, r, "/settings", "The settings are saved.", nil)
}
