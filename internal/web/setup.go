package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// A setup file says where logs are read from, which token is sent there,
// and what the agents are told. So it is taken in in two steps: what it
// would change is shown, and stored when that is confirmed. And what a
// person has let a source do does not follow it to another place: a source
// that is new, or reads elsewhere, is off until it is turned on here, which
// no file does, and one that is changed in what it reads or sends, by its
// own texts or by those of the settings it goes by, loses its auto mode.

// maxSetup is how large a setup file may be.
const maxSetup = 4 << 20

// change is one thing a setup file would change.
type change struct{ What, Was, Is string }

// sourceChange is what it would change of a source.
type sourceChange struct {
	Name         string
	New          bool
	Off, AutoOff bool // it is saved disabled; its auto mode is turned off
	Changes      []change
}

// setupPlan is what taking in a setup file comes to.
type setupPlan struct {
	values         map[string]string
	sources        []store.Source
	seen           store.Setup
	Settings       []change
	Sources        []sourceChange
	Same           int      // sources in the file that are as they are here
	AutoSources    []string // those that keep auto mode, which the settings are for too
	Added, Changed int
}

// setupMark signs what a page showed, for it to send back: the file, and
// what it was laid over. With another of either it is another.
func (s *Server) setupMark(p setupPlan, file SetupFile) string {
	h := hmac.New(sha256.New, s.key[:])
	json.NewEncoder(h).Encode([]any{file, p.seen}) // maps are written in the order of their keys
	return hex.EncodeToString(h.Sum(nil))
}

// planSetup checks all of a setup file and works out what it changes.
// Nothing is stored.
func (s *Server) planSetup(file SetupFile) (p setupPlan, err error) {
	defs := allSettings()
	was, err := s.Store.SettingsStrict(defs)
	if err != nil {
		return p, err
	}
	have, err := s.Store.Sources()
	if err != nil {
		return p, err
	}
	p.seen = store.Setup{Defaults: defs, Settings: was, Versions: map[int64]int64{}}
	byName := map[string]store.Source{}
	for _, x := range have {
		byName[x.Name] = x
		p.seen.Versions[x.ID] = x.Version
	}
	// The settings go the way a form's do: what is stored, with what
	// the file has laid over it, checked as a form is.
	form := url.Values{}
	for k, v := range was {
		form.Set(k, v)
	}
	for _, k := range portable {
		if v, ok := file.Settings[k]; ok {
			form.Set(k, v)
		}
	}
	form["notify_event"] = strings.Split(form.Get(engine.KeyNotifyEvents), ",")
	form["analysis_list"] = strings.Split(form.Get(engine.KeyAnalysisLists), ",")
	values, err := s.checkSettings(form)
	if err != nil {
		return p, fmt.Errorf("import aborted due to invalid settings: %w", err)
	}
	p.values = map[string]string{}
	for _, k := range portable {
		if _, ok := file.Settings[k]; ok && values[k] != was[k] {
			p.values[k] = values[k]
			p.Settings = append(p.Settings, change{k, was[k], values[k]})
		}
	}
	seen, autoOff, same := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, x := range file.Sources {
		src := store.Source{Name: strings.TrimSpace(x.Name), Kind: x.Kind, URL: strings.TrimSpace(x.URL), Query: x.Query, TokenEnv: x.TokenEnv, User: x.User, Tenant: x.Tenant,
			ServiceLabel: x.ServiceLabel, Repo: x.Repo, RepoLabel: x.RepoLabel, RepoMap: x.RepoMap, MinLevel: x.MinLevel, PollSeconds: x.PollSeconds, Enabled: x.Enabled,
			TaskTemplate: x.TaskTemplate, TriageGuide: x.TriageGuide, Ignore: x.Ignore, MaxBehindHours: x.MaxBehindHours}
		if src.PollSeconds == 0 { // none said in the file
			src.PollSeconds = defaultPollSeconds
		}
		old, known := byName[src.Name]
		if known {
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
			return p, fmt.Errorf("import aborted due to source %q: %w", src.Name, err)
		}
		seen[src.Name] = true
		c := sourceChange{Name: src.Name, New: !known}
		if !known || old.Kind != src.Kind || old.URL != src.URL || old.TokenEnv != src.TokenEnv || old.User != src.User || old.Tenant != src.Tenant {
			c.Off, src.Enabled = src.Enabled, false
		}
		// Turned off here, for that reason or another, it stays so: the
		// same file taken in twice is no word from anyone here.
		if known && !old.Enabled {
			src.Enabled = false
		}
		fields, sends := sourceChanges(old, src)
		if c.Changes = fields; known && len(fields) == 0 && !c.Off {
			same[src.Name] = true
			continue
		}
		if sends && src.Auto {
			c.AutoOff, src.Auto = true, false
			autoOff[src.Name] = true
		}
		if known {
			p.Changed++
		} else {
			p.Added++
		}
		p.sources, p.Sources = append(p.sources, src), append(p.Sources, c)
	}
	// The task template and the triage instructions of the settings are
	// those of the sources too: one that goes by them sends other than
	// was let, whether or not the file names it.
	_, task := p.values[engine.KeyTaskTemplate]
	_, guide := p.values[engine.KeyTriageGuide]
	for _, x := range have {
		if !x.Auto || autoOff[x.Name] {
			continue
		}
		if !guide && !(task && strings.TrimSpace(x.TaskTemplate) == "") {
			p.AutoSources = append(p.AutoSources, x.Name)
			continue
		}
		at := slices.IndexFunc(p.sources, func(src store.Source) bool { return src.ID == x.ID })
		if at < 0 {
			at = len(p.sources)
			p.sources, p.Sources = append(p.sources, x), append(p.Sources, sourceChange{Name: x.Name})
			p.Changed++
			delete(same, x.Name)
		}
		p.sources[at].Auto, p.Sources[at].AutoOff = false, true
	}
	p.Same = len(same)
	return p, nil
}

// sourceChanges lists what differs between a source and what a file makes
// of it. sends says that some of it is of what is read, how it is judged
// or what is sent where: all but how often and how far back it is read,
// and that it is turned off.
func sourceChanges(old, src store.Source) (out []change, sends bool) {
	yes := map[bool]string{true: "on", false: "off"}
	for _, f := range []struct {
		change
		harmless bool
	}{
		{change{"type", old.Kind, src.Kind}, false},
		{change{"URL or path", old.URL, src.URL}, false},
		{change{"token variable", old.TokenEnv, src.TokenEnv}, false},
		{change{"username", old.User, src.User}, false},
		{change{"tenant", old.Tenant, src.Tenant}, false},
		{change{"query", old.Query, src.Query}, false},
		{change{"service label", old.ServiceLabel, src.ServiceLabel}, false},
		{change{"default repos", old.Repo, src.Repo}, false},
		{change{"repo label", old.RepoLabel, src.RepoLabel}, false},
		{change{"service-to-repo map", old.RepoMap, src.RepoMap}, false},
		{change{"minimum level", old.MinLevel, src.MinLevel}, false},
		{change{"lines to ignore", old.Ignore, src.Ignore}, false},
		{change{"task template", old.TaskTemplate, src.TaskTemplate}, false},
		{change{"triage instructions", old.TriageGuide, src.TriageGuide}, false},
		{change{"enabled", yes[old.Enabled], yes[src.Enabled]}, !src.Enabled},
		{change{"poll interval (seconds)", strconv.Itoa(old.PollSeconds), strconv.Itoa(src.PollSeconds)}, true},
		{change{"max lookback (hours)", strconv.Itoa(old.MaxBehindHours), strconv.Itoa(src.MaxBehindHours)}, true},
	} {
		if f.Was == f.Is || (old.ID == 0 && f.Is == "") {
			continue
		}
		if old.ID == 0 { // a new one was nothing before
			f.Was = ""
		}
		out, sends = append(out, f.change), sends || !f.harmless
	}
	return out, sends
}

// setupImport shows what a setup file another logmaster gave would
// change. Nothing is stored until that is confirmed: see setupConfirm.
func (s *Server) setupImport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSetup+1<<16)
	upload, _, err := r.FormFile("file")
	if err != nil {
		back(w, r, "/settings", "", errors.New("choose a configuration file to import"))
		return
	}
	defer upload.Close()
	file, err := readSetup(io.LimitReader(upload, maxSetup))
	var plan setupPlan
	if err == nil {
		plan, err = s.planSetup(file)
	}
	if err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	if len(plan.Settings) == 0 && len(plan.Sources) == 0 {
		back(w, r, "/settings", "Nothing to import: the configuration here is already that of the file.", nil)
		return
	}
	body, err := json.Marshal(file)
	if err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	s.render(w, r, "setup", "settings", map[string]any{"Plan": plan, "Setup": string(body), "Mark": s.setupMark(plan, file)})
}

func readSetup(from io.Reader) (file SetupFile, err error) {
	if err := json.NewDecoder(from).Decode(&file); err != nil || file.Setup != 1 {
		return file, errors.New("could not parse file as a logmaster configuration file")
	}
	return file, nil
}

// setupConfirm stores a setup that was shown and confirmed, all of it or
// none, if what it was to be laid over is still what was shown. All of it
// is checked anew: the form is no more to be trusted than the file.
func (s *Server) setupConfirm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4*maxSetup) // written for a form it is longer
	if err := r.ParseForm(); err != nil {
		back(w, r, "/settings", "", errors.New("could not read the full form submission; nothing was imported"))
		return
	}
	file, err := readSetup(strings.NewReader(r.PostForm.Get("setup")))
	var plan setupPlan
	if err == nil {
		plan, err = s.planSetup(file)
	}
	if err == nil && !hmac.Equal([]byte(s.setupMark(plan, file)), []byte(r.PostForm.Get("mark"))) {
		err = store.ErrSetupChanged
	}
	if err == nil {
		err = s.Engine.ImportSetup(plan.values, plan.sources, plan.seen)
	}
	if err != nil {
		back(w, r, "/settings", "", err)
		return
	}
	msg := fmt.Sprintf("Configuration imported: %d settings changed, %d sources added, %d updated.", len(plan.Settings), plan.Added, plan.Changed)
	off, autoOff := 0, 0
	for _, c := range plan.Sources {
		if c.Off {
			off++
		}
		if c.AutoOff {
			autoOff++
		}
	}
	if off > 0 {
		msg += fmt.Sprintf(" %d new or moved sources are disabled: check where each reads from, then enable it.", off)
	}
	if autoOff > 0 {
		msg += fmt.Sprintf(" Auto mode was turned off for %d changed sources.", autoOff)
	}
	back(w, r, "/settings", msg, nil)
}
