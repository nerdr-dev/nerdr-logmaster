package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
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

// maxSetup is how large what is taken in of a setup file may be. The file
// itself may be far larger, as one of everything has the issues too: those
// are passed over as it is read.
const (
	maxSetup     = 4<<20 + maxRuleFile
	maxSetupFile = 2 << 30
)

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
	rules          *store.RuleFile // nil when the file has none
	Rules          store.Imported  // what comes of taking them in
	NewRules       []store.FileRule
}

// setupMark signs what a page showed, for it to send back: the file, and
// what it was laid over, and the rules that come of it. With another of any it is
// another.
func (s *Server) setupMark(p setupPlan, file SetupFile) string {
	h := hmac.New(sha256.New, s.key[:])
	json.NewEncoder(h).Encode([]any{file, p.seen, p.NewRules}) // maps are written in the order of their keys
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
	if p.rules = file.Rules; p.rules != nil {
		if p.Rules, p.NewRules, err = s.Store.PreviewRules(p.sources, *p.rules); err != nil {
			return p, fmt.Errorf("import aborted due to the rules: %w", err)
		}
	}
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

// setupPage is the page a setup file is taken in from, to go back to: that
// of the sources has a form for it too.
func setupPage(r *http.Request) string {
	if r.FormValue("from") == "sources" {
		return "/sources"
	}
	return "/settings"
}

// setupImport shows what a setup file another logmaster gave would
// change. Nothing is stored until that is confirmed: see setupConfirm.
func (s *Server) setupImport(w http.ResponseWriter, r *http.Request) {
	// A form of another kind would be read into memory, all of it, by the
	// first look at any of its fields: only this one goes to disk.
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "multipart/form-data" {
		back(w, r, "/settings", "", errors.New("choose a configuration file to import"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSetupFile+1<<16)
	upload, _, err := r.FormFile("file")
	if err != nil {
		back(w, r, setupPage(r), "", errors.New("choose a configuration file to import"))
		return
	}
	defer upload.Close()
	file, err := readSetup(upload, 2*maxSetup) // it is indented
	var plan setupPlan
	if err == nil {
		plan, err = s.planSetup(file)
	}
	if err != nil {
		back(w, r, setupPage(r), "", err)
		return
	}
	if len(plan.Settings) == 0 && len(plan.Sources) == 0 && plan.Rules.Added == 0 {
		back(w, r, setupPage(r), "Nothing to import: the configuration here is already that of the file.", nil)
		return
	}
	body, err := json.Marshal(file)
	if err == nil && len(body) > maxSetup {
		err = errSetupSize
	}
	if err != nil {
		back(w, r, setupPage(r), "", err)
		return
	}
	s.render(w, r, "setup", strings.TrimPrefix(setupPage(r), "/"), map[string]any{"FromSources": setupPage(r) == "/sources", "Plan": plan, "Setup": string(body), "Mark": s.setupMark(plan, file)})
}

var errSetupSize = errors.New("the settings, sources, and rules in the file are too large to import (max 36 MB)")

// upTo reads no further than to, which can be moved.
type upTo struct {
	from   io.Reader
	at, to int64
}

func (r *upTo) Read(p []byte) (int, error) {
	if r.at >= r.to {
		return 0, errSetupSize
	}
	n, err := r.from.Read(p[:min(int64(len(p)), r.to-r.at)])
	r.at += int64(n)
	return n, err
}

// maxSetupDepth is how deep lists and objects may be in each other in the
// issues of a file: each is kept in mind until it ends.
const maxSetupDepth = 100

// maxSources is how many sources a setup file may have.
const maxSources = 10000

// errEntry is what is wrong with one entry of a setup file.
type errEntry struct{ error }

// readSetup reads a setup file, of which all but the issues may be limit
// long. The issues are only there to be read by others: they are passed
// over a piece at a time, however many they are. Sources and rules are
// read one at a time, and the first that cannot be one ends it: empty ones
// take far more room here than in the file.
func readSetup(from io.Reader, limit int64) (file SetupFile, err error) {
	in := &upTo{from: from, to: limit}
	// How much is of the issues. The decoder reads ahead of what it gives,
	// so it is by its place in the file that the rest is counted.
	var skipped int64
	dec := json.NewDecoder(in)
	value := func(v any) error {
		if err := dec.Decode(v); err != nil {
			return err
		}
		if dec.InputOffset()-skipped > limit {
			return errSetupSize
		}
		return nil
	}
	var other json.RawMessage // what is not known is passed over
	err = object(dec, func(key string) error {
		switch key {
		case "logmaster_setup":
			return value(&file.Setup)
		case "made":
			return value(&file.Made)
		case "settings":
			return value(&file.Settings)
		case "sources":
			file.Sources = nil
			return list(dec, func() error {
				if len(file.Sources) == maxSources {
					return errEntry{fmt.Errorf("the file has more than %d sources", maxSources)}
				}
				var x SetupSource
				err := value(&x)
				file.Sources = append(file.Sources, x)
				return err
			})
		case "rules":
			rules := store.RuleFile{}
			err := object(dec, func(key string) error {
				switch key {
				case "logmaster_rules":
					return value(&rules.Format)
				case "rules":
					rules.Rules = nil
					return list(dec, func() error {
						var x struct {
							store.FileRule
							Fingerprints fingerprints `json:"fingerprints"` // in place of those of FileRule
						}
						err := value(&x)
						x.FileRule.Fingerprints = x.Fingerprints
						if err == nil {
							err = x.Check()
						} else if !errors.Is(err, store.ErrFingerprint) {
							return err
						}
						if err != nil {
							return errEntry{fmt.Errorf("import aborted due to the rules: rule %d %w", len(rules.Rules)+1, err)}
						}
						rules.Rules = append(rules.Rules, x.FileRule)
						return nil
					})
				}
				return value(&other)
			})
			if file.Rules = &rules; err == errNull {
				file.Rules, err = nil, nil
			}
			return err
		case "issues":
			start := dec.InputOffset()
			for depth := 0; ; {
				in.to = dec.InputOffset() + limit // for each piece
				t, err := dec.Token()
				if err != nil {
					return err
				}
				if d, ok := t.(json.Delim); ok && (d == '{' || d == '[') {
					depth++
				} else if ok {
					depth--
				}
				if depth == 0 {
					break
				}
				if depth > maxSetupDepth {
					return errors.New("nested too deep")
				}
			}
			skipped += dec.InputOffset() - start
			in.to = skipped + limit
			return nil
		}
		return value(&other)
	})
	if errors.Is(err, errSetupSize) {
		return file, errSetupSize
	}
	if entry := (errEntry{}); errors.As(err, &entry) && file.Setup == 1 {
		return file, entry.error
	}
	if err != nil || file.Setup != 1 {
		return file, errors.New("could not parse file as a logmaster configuration file")
	}
	return file, nil
}

// fingerprints are read up to the first that is none.
type fingerprints []string

func (x *fingerprints) UnmarshalJSON(b []byte) error {
	*x = nil
	dec := json.NewDecoder(bytes.NewReader(b))
	return list(dec, func() error {
		var fp string
		if err := dec.Decode(&fp); err != nil {
			return err
		}
		if !store.IsFingerprint(fp) {
			return store.ErrFingerprint
		}
		*x = append(*x, fp)
		return nil
	})
}

// errNull is a null where an object could be.
var errNull = errors.New("null")

// object reads an object, with each to read the value of each key.
func object(dec *json.Decoder, each func(key string) error) error {
	switch t, err := dec.Token(); {
	case err != nil:
		return err
	case t == nil:
		return errNull
	case t != json.Delim('{'):
		return errors.New("no object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := t.(string)
		if err := each(key); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

// list reads a list, or a null for an empty one, with each to read an element.
func list(dec *json.Decoder, each func() error) error {
	switch t, err := dec.Token(); {
	case err != nil:
		return err
	case t == nil:
		return nil
	case t != json.Delim('['):
		return errors.New("no list")
	}
	for dec.More() {
		if err := each(); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

// setupConfirm stores a setup that was shown and confirmed, all of it or
// none, if what it was to be laid over is still what was shown. All of it
// is checked anew: the form is no more to be trusted than the file.
func (s *Server) setupConfirm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4*maxSetup) // written for a form it is longer
	if err := r.ParseForm(); err != nil {
		back(w, r, setupPage(r), "", errors.New("could not read the full form submission; nothing was imported"))
		return
	}
	file, err := readSetup(strings.NewReader(r.PostForm.Get("setup")), maxSetup)
	var plan setupPlan
	if err == nil {
		plan, err = s.planSetup(file)
	}
	if err == nil && !hmac.Equal([]byte(s.setupMark(plan, file)), []byte(r.PostForm.Get("mark"))) {
		err = store.ErrSetupChanged
	}
	if err == nil {
		err = s.Engine.ImportSetup(plan.values, plan.sources, plan.rules, plan.NewRules, plan.seen)
	}
	if err != nil {
		back(w, r, setupPage(r), "", err)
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
	if plan.rules != nil {
		msg += " " + importedRules(plan.Rules)
	}
	back(w, r, setupPage(r), msg, nil)
}
