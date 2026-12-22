package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"logmaster/internal/engine"
	"logmaster/internal/source"
	"logmaster/internal/store"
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
	back(w, r, "/sources", "Poll triggered. New errors will appear shortly.", err)
}

// nextAfter gives the page of the error after n in the error list, for
// one who goes through the list an error at a time; the list when n was
// the last. It is asked before n is decided on, while n is in the list.
func (s *Server) nextAfter(n int64) string {
	incs, _, err := s.Store.Find(store.Filter{States: views[0].States}, 500, 0)
	if err != nil {
		return "/"
	}
	at := -1
	for i, inc := range incs {
		if inc.ID == n {
			at = i
		}
	}
	for i := 1; i <= len(incs); i++ {
		if next := incs[(at+i+len(incs))%len(incs)]; next.ID != n {
			return "/incident/" + strconv.FormatInt(next.ID, 10)
		}
	}
	return "/"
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
	engine.KeyAutoMaxOpen, engine.KeyAutoPerHour, engine.KeyTriageEnabled, engine.KeyTriageAgent, engine.KeyTriageModel, engine.KeyTriageGuide, engine.KeyTriageDaily, engine.KeyHighlight,
	engine.KeyCooldownHours, engine.KeyAutoMinLevel, engine.KeyAutoMinCount, engine.KeyRetainDays, engine.KeyNotifyFormat, engine.KeyNotifyEvents}

func (s *Server) setupExport(w http.ResponseWriter, r *http.Request) {
	file := SetupFile{Setup: 1, Made: time.Now().UTC().Format(time.RFC3339), Settings: map[string]string{}}
	for _, k := range portable {
		file.Settings[k] = s.Store.Setting(k, settingDefaults[k])
	}
	sources, err := s.Store.Sources()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	for _, x := range sources {
		// The file is to hold no secret, and an address may: one stored
		// before that was refused.
		if u, err := url.Parse(x.URL); x.Kind == "loki" && (err != nil || u.User != nil || !source.Bare(x.URL)) {
			http.Error(w, "Source "+x.Name+" may include credentials in its URL (a username, a password, or text after ? or #) and cannot be exported. Edit the source so its URL is only the base URL, with the token in an environment variable, then export again.", http.StatusConflict)
			return
		}
		file.Sources = append(file.Sources, SetupSource{Name: x.Name, Kind: x.Kind, URL: x.URL, Query: x.Query, TokenEnv: x.TokenEnv, User: x.User, Tenant: x.Tenant,
			ServiceLabel: x.ServiceLabel, Repo: x.Repo, RepoLabel: x.RepoLabel, RepoMap: x.RepoMap, MinLevel: x.MinLevel, PollSeconds: x.PollSeconds, Enabled: x.Enabled,
			TaskTemplate: x.TaskTemplate, TriageGuide: x.TriageGuide, Ignore: x.Ignore, MaxBehindHours: x.MaxBehindHours})
	}
	body, _ := json.MarshalIndent(file, "", "  ")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="logmaster-setup-`+time.Now().Format("2006-01-02")+`.json"`)
	w.Write(append(body, '\n'))
}

// setupImport takes in a setup another logmaster gave. All of it is
// checked before any of it is stored. A source of a name there is one
// of already is changed to what the file says; no source is allowed
// auto mode by a file, and auto mode itself stays as it is.
func (s *Server) setupImport(w http.ResponseWriter, r *http.Request) {
	const most = 4 << 20
	r.Body = http.MaxBytesReader(w, r.Body, most+1<<16)
	upload, _, err := r.FormFile("file")
	if err != nil {
		back(w, r, "/settings", "", errors.New("choose a configuration file to import"))
		return
	}
	defer upload.Close()
	var file SetupFile
	if err := json.NewDecoder(io.LimitReader(upload, most)).Decode(&file); err != nil || file.Setup != 1 {
		back(w, r, "/settings", "", errors.New("could not parse file as a logmaster configuration file"))
		return
	}
	// The settings go the way a form's do: what is stored, with what
	// the file has laid over it, checked as a form is.
	form := url.Values{}
	for _, k := range settingKeys {
		form.Set(k, s.Store.Setting(k, settingDefaults[k]))
	}
	for _, k := range portable {
		if v, ok := file.Settings[k]; ok {
			form.Set(k, v)
		}
	}
	form["notify_event"] = strings.Split(form.Get(engine.KeyNotifyEvents), ",")
	values, err := s.checkSettings(form)
	if err != nil {
		back(w, r, "/settings", "", fmt.Errorf("import aborted due to invalid settings: %w", err))
		return
	}
	have, err := s.Store.Sources()
	if err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	byName := map[string]store.Source{}
	for _, x := range have {
		byName[x.Name] = x
	}
	var sources []store.Source
	seen := map[string]bool{}
	for _, x := range file.Sources {
		src := store.Source{Name: strings.TrimSpace(x.Name), Kind: x.Kind, URL: strings.TrimSpace(x.URL), Query: x.Query, TokenEnv: x.TokenEnv, User: x.User, Tenant: x.Tenant,
			ServiceLabel: x.ServiceLabel, Repo: x.Repo, RepoLabel: x.RepoLabel, RepoMap: x.RepoMap, MinLevel: x.MinLevel, PollSeconds: x.PollSeconds, Enabled: x.Enabled,
			TaskTemplate: x.TaskTemplate, TriageGuide: x.TriageGuide, Ignore: x.Ignore, MaxBehindHours: x.MaxBehindHours}
		if src.PollSeconds == 0 { // none said in the file
			src.PollSeconds = defaultPollSeconds
		}
		if old, ok := byName[src.Name]; ok {
			src.ID, src.Auto = old.ID, old.Auto
		}
		err := checkSource(&src)
		if err == nil && seen[src.Name] {
			err = errors.New("duplicate source name in file")
		}
		if err == nil {
			err = s.allowed(src)
		}
		if err != nil {
			back(w, r, "/settings", "", fmt.Errorf("import aborted due to source %q: %w", src.Name, err))
			return
		}
		seen[src.Name] = true
		sources = append(sources, src)
	}
	if err := s.Engine.SaveSettings(values); err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	added, changed := 0, 0
	for _, src := range sources {
		if _, err := s.Store.SaveSource(src); err != nil {
			back(w, r, "/settings", "", fmt.Errorf("imported settings and %d sources, then failed saving source %q: %w", added+changed, src.Name, err))
			return
		}
		if src.ID == 0 {
			added++
		} else {
			changed++
		}
	}
	msg := fmt.Sprintf("Configuration imported: settings updated, %d sources added, %d updated.", added, changed)
	if added > 0 {
		msg += " Auto mode is disabled on newly added sources; enable it after verifying repo mappings."
	}
	back(w, r, "/settings", msg, nil)
}
