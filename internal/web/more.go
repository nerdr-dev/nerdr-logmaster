package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/source"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// DefaultFileDirs is where a file source may read when the program was
// started with no word on it, and DefaultTokenPrefix what the name of a
// token's environment variable begins with then.
var DefaultFileDirs = []string{"/var/log"}

const DefaultTokenPrefix = "LOGMASTER_"

// allowed says whether the web client may make src read what it names.
// The client has no login: without this, whoever reaches it could have
// the program read any file it can, or send any of its environment's
// variables to a server of their own as a token.
//
// A file is to be in one of FileDirs. The variable of a token is to be
// named in TokenEnvs, as NAME, or as NAME=host when it is for that
// server alone; "*" in either allows all. A source that reads what it
// read when it was stored is not asked again: that was allowed once.
func (s *Server) allowed(src store.Source) error {
	if old, err := s.Store.Source(src.ID); src.ID != 0 && err == nil && old.Kind == src.Kind && old.URL == src.URL && old.TokenEnv == src.TokenEnv {
		return nil
	}
	switch src.Kind {
	case "file":
		dirs := s.FileDirs
		if dirs == nil {
			dirs = DefaultFileDirs
		}
		return at("url", source.CheckFile(dirs, src.URL))
	case "loki":
		if src.TokenEnv == "" {
			return nil
		}
		host := ""
		if u, err := url.Parse(src.URL); err == nil {
			host = strings.ToLower(u.Host)
		}
		for _, entry := range s.TokenEnvs {
			name, to, bound := strings.Cut(entry, "=")
			if entry == "*" || (name == src.TokenEnv && (!bound || strings.ToLower(to) == host)) {
				return nil
			}
		}
		if s.TokenEnvs == nil && strings.HasPrefix(src.TokenEnv, DefaultTokenPrefix) {
			return nil
		}
		return at("token_env", fmt.Errorf("environment variable %s is not allowed for tokens: prefix it with %s or start logmaster with -allow-token-env %s=%s", src.TokenEnv, DefaultTokenPrefix, src.TokenEnv, host))
	}
	return nil
}

// knownHost refuses a request made to a name this program is not known
// by. A page of another site cannot read what the client answers, but
// one whose own name is made to point here could (DNS rebinding): it
// would be asked by its name. An address in numbers is always this
// machine's own; a name is to be localhost, the machine's, one the
// program was started with, or that of its address in the settings.
func (s *Server) knownHost(next http.Handler) http.Handler {
	own, _ := os.Hostname()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		ok := host == "localhost" || net.ParseIP(host) != nil || (own != "" && host == strings.ToLower(own))
		for _, h := range s.Hosts {
			ok = ok || h == "*" || strings.ToLower(h) == host
		}
		if !ok {
			if u, err := url.Parse(s.Store.Setting(engine.KeyPublicURL, "")); err == nil && u.Hostname() != "" {
				ok = strings.ToLower(u.Hostname()) == host
			}
		}
		if !ok {
			http.Error(w, "Host "+host+" is not allowed. Access logmaster by IP address, or start it with -allow-host "+host, http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// healthz says, for what watches the program, whether it does its work:
// 200 when all is well, 503 with what is wrong when not.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	h := s.Engine.Health()
	w.Header().Set("Content-Type", "application/json")
	if !h.OK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(h)
}

// sourceJump moves a source's reading to the present.
func (s *Server) sourceJump(w http.ResponseWriter, r *http.Request) {
	err := s.Engine.JumpToNow(id(r))
	if errors.Is(err, store.ErrStale) {
		err = errors.New("source was modified or polled concurrently; please try again")
	}
	back(w, r, "/sources", "Skipped unread logs. Reading from now on.", err)
}

// sourceRead has a source read now, not when its time comes.
func (s *Server) sourceRead(w http.ResponseWriter, r *http.Request) {
	err := s.Store.ReadSoon(id(r))
	if errors.Is(err, store.ErrOff) {
		err = errors.New("source is disabled; enable it to read logs")
	}
	back(w, r, "/sources", "Poll triggered. New issues will appear shortly.", err)
}

// listQuery is what says in an address which list an error was opened from.
func listQuery(view listView, keep url.Values) string {
	q := "view=" + view.Key
	if len(keep) > 0 {
		q += "&" + keep.Encode()
	}
	return q
}

func incidentPath(n int64, query string) string {
	return "/incident/" + strconv.FormatInt(n, 10) + "?" + query
}

// place is where an error is in the list it was opened from.
type place struct {
	Label            string
	N, Total         int          // N is 0 for one that is not in the list, or no more
	Query            template.URL // the list, for the addresses of the page
	List, Prev, Next template.URL // "" with none before or after
}

// placeOf finds the errors before and after inc in the list q tells of.
// One that has left the list, as when it was just decided on, has the
// neighbors it had there.
func (s *Server) placeOf(inc store.Incident, q url.Values) (place, error) {
	view, f, keep := listOf(q, inc.State)
	ids, in, err := s.Store.Around(f, inc.ID)
	if err != nil {
		return place{}, err
	}
	query := listQuery(view, keep)
	p := place{Label: view.Label, Total: len(ids), Query: template.URL(query), List: template.URL("/?" + query)}
	at := slices.Index(ids, inc.ID)
	if at < 0 { // deleted just now
		return p, nil
	}
	if in {
		p.N = at + 1
	} else {
		p.Total--
	}
	if page := at/pageSize + 1; page > 1 {
		p.List += template.URL("&page=" + strconv.Itoa(page))
	}
	if at > 0 {
		p.Prev = template.URL(incidentPath(ids[at-1], query))
	}
	if at+1 < len(ids) {
		p.Next = template.URL(incidentPath(ids[at+1], query))
	}
	return p, nil
}

// nextAfter gives what finds the page of the error after n in the list q
// tells of, for one who goes through it an error at a time, from the last
// on to the first; the list itself when no other is left. It is asked
// before n is decided on, for the list n is in then, and what it gives is
// called after: a rule for all sources takes more than n out of the list.
func (s *Server) nextAfter(n int64, q url.Values) func() string {
	inc, _ := s.Store.Incident(n)
	view, f, keep := listOf(q, inc.State)
	query := listQuery(view, keep)
	return func() string {
		ids, _, err := s.Store.Around(f, n)
		if at := slices.Index(ids, n); err == nil && at >= 0 && len(ids) > 1 {
			return incidentPath(ids[(at+1)%len(ids)], query)
		}
		return "/?" + query
	}
}

// pretty gives a log line that is one JSON object set out over lines,
// to be read; "" for any other line.
func pretty(line string) string {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") || strings.Contains(line, "\n") {
		return ""
	}
	var out bytes.Buffer
	if json.Indent(&out, []byte(line), "", "  ") != nil {
		return ""
	}
	return out.String()
}

// spans are the stretches of time the log page offers at a click.
var spans = []struct {
	Key, Label string
	D          time.Duration
}{{"15m", "15 min", 15 * time.Minute}, {"1h", "1 h", time.Hour}, {"6h", "6 h", 6 * time.Hour}, {"24h", "24 h", 24 * time.Hour}}

// ---- the setup, as a file ----

// SetupFile is the setup of a logmaster, to be taken in by another: its
// sources and the settings that are not of the one machine. No secret
// is in it: a token is named by its environment variable, and the
// webhook's address stays where it is.
type SetupFile struct {
	Setup    int               `json:"logmaster_setup"`
	Made     string            `json:"made"`
	Settings map[string]string `json:"settings"`
	Sources  []SetupSource     `json:"sources"`
	// Only in a file of everything. The issues are there to be read: they
	// are not taken in.
	Rules  *store.RuleFile `json:"rules,omitempty"`
	Issues []IssueFile     `json:"issues,omitempty"`
}

type SetupSource struct {
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	URL            string `json:"url"`
	Query          string `json:"query,omitempty"`
	TokenEnv       string `json:"token_env,omitempty"`
	User           string `json:"auth_user,omitempty"`
	Tenant         string `json:"tenant,omitempty"`
	ServiceLabel   string `json:"service_label,omitempty"`
	Repo           string `json:"repo,omitempty"`
	RepoLabel      string `json:"repo_label,omitempty"`
	RepoMap        string `json:"repo_map,omitempty"`
	MinLevel       string `json:"min_level"`
	PollSeconds    int    `json:"poll_seconds"`
	Enabled        bool   `json:"enabled"`
	TaskTemplate   string `json:"task_template,omitempty"`
	TriageGuide    string `json:"triage_guide,omitempty"`
	Ignore         string `json:"ignore,omitempty"`
	MaxBehindHours int    `json:"max_behind_hours,omitempty"`
}

// portable are the settings that go with a setup: not those of the one
// machine (what takes the tasks, its folders, the program's address),
// not the webhook's address, which is a secret, and not auto mode: a
// file taken in turns nothing on that sends work by itself.
var portable = []string{engine.KeyTaskTemplate, engine.KeyNerdrAgent, engine.KeyNerdrModel, engine.KeyNerdrReview,
	engine.KeyAutoMaxOpen, engine.KeyAutoPerHour, engine.KeyTriageEnabled, engine.KeyTriageAgent, engine.KeyTriageModel, engine.KeyTriageGuide, engine.KeyTriageDaily, engine.KeyAnalysisAgent, engine.KeyAnalysisModel, engine.KeyDigAgent, engine.KeyDigModel, engine.KeyHighlight,
	engine.KeyFixedWhen, engine.KeyCooldownHours, engine.KeyAutoMinLevel, engine.KeyAutoMinCount, engine.KeyDateFormat, engine.KeyTimeFormat, engine.KeyRetainDays, engine.KeyNotifyFormat, engine.KeyNotifyEvents}

// setupExport gives the settings and the sources as a file.
func (s *Server) setupExport(w http.ResponseWriter, r *http.Request) {
	s.exportSetup(w, "logmaster-setup", true, false)
}

// sourcesExport gives the sources alone, as a setup file that says
// nothing of the settings: taken in, it leaves those as they are.
func (s *Server) sourcesExport(w http.ResponseWriter, r *http.Request) {
	s.exportSetup(w, "logmaster-sources", false, false)
}

// everythingExport gives the setup with the do-not-fix rules, and the
// lists of issues that can be exported, in one file.
func (s *Server) everythingExport(w http.ResponseWriter, r *http.Request) {
	s.exportSetup(w, "logmaster-everything", true, true)
}

func (s *Server) exportSetup(w http.ResponseWriter, name string, withSettings, everything bool) {
	defaults := map[string]string{}
	for _, k := range portable {
		defaults[k] = settingDefaults[k]
	}
	// All as at one time: a rule names its source, and is for every source
	// where there is none of that name, and an issue is in one list only.
	var file SetupFile
	err := s.Store.View(func(from store.Snapshot) error {
		settings, err := from.Settings(defaults)
		if err != nil {
			return err
		}
		if !withSettings {
			settings = map[string]string{}
		}
		sources, err := from.Sources()
		if err != nil {
			return err
		}
		if file, err = setupFile(settings, sources); err != nil || !everything {
			return err
		}
		rules, err := from.ExportRules()
		if err != nil {
			return err
		}
		file.Rules = &rules
		for _, view := range views {
			if exported[view.Key] == "" {
				continue
			}
			issues, err := issueFile(from, view, store.Filter{States: view.States})
			if err != nil {
				return err
			}
			file.Issues = append(file.Issues, issues)
		}
		return nil
	})
	if err != nil {
		exportFailed(w, err)
		return
	}
	download(w, name, file)
}

// errSecret is a source that is not exported, for what its address may hold.
type errSecret struct{ source string }

func (e errSecret) Error() string {
	return "Source " + e.source + " may include credentials in its URL (a username, a password, or text after ? or #) and cannot be exported. Edit the source so its URL is only the base URL, with the token in an environment variable, then export again."
}

func exportFailed(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if errors.As(err, &errSecret{}) {
		code = http.StatusConflict
	}
	http.Error(w, err.Error(), code)
}

// setupFile makes a setup file of settings and sources.
func setupFile(settings map[string]string, sources []store.Source) (SetupFile, error) {
	file := SetupFile{Setup: 1, Made: time.Now().UTC().Format(time.RFC3339), Settings: settings}
	for _, x := range sources {
		// The file is to hold no secret, and an address may: one stored
		// before that was refused.
		if u, err := url.Parse(x.URL); x.Kind == "loki" && (err != nil || u.User != nil || !source.Bare(x.URL)) {
			return file, errSecret{x.Name}
		}
		file.Sources = append(file.Sources, SetupSource{Name: x.Name, Kind: x.Kind, URL: x.URL, Query: x.Query, TokenEnv: x.TokenEnv, User: x.User, Tenant: x.Tenant,
			ServiceLabel: x.ServiceLabel, Repo: x.Repo, RepoLabel: x.RepoLabel, RepoMap: x.RepoMap, MinLevel: x.MinLevel, PollSeconds: x.PollSeconds, Enabled: x.Enabled,
			TaskTemplate: x.TaskTemplate, TriageGuide: x.TriageGuide, Ignore: x.Ignore, MaxBehindHours: x.MaxBehindHours})
	}
	return file, nil
}

// download gives v as a JSON file to save, named by name and the date.
func download(w http.ResponseWriter, name string, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`-`+time.Now().Format("2006-01-02")+`.json"`)
	out := bufio.NewWriter(w)
	// What is written has only texts and numbers, which can all be
	// written: what fails is the way to the browser, and it sees that.
	if err := writeFile(out, v); err != nil {
		return
	}
	out.WriteByte('\n')
	out.Flush()
}
