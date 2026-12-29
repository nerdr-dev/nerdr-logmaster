package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/source"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// Health is whether the program does its work, for what watches it.
type Health struct {
	OK       bool     `json:"ok"`
	Wrong    []string `json:"wrong,omitempty"`
	Receiver string   `json:"receiver"` // "nerdr", "task folder" or "none"
	Waiting  int      `json:"waiting"`  // errors that wait for a person
	Untried  int      `json:"untriaged"`
}

// Health says whether the database is read, what takes the tasks is
// reached, the sources are read and triage runs.
func (e *Engine) Health() Health {
	h := Health{Receiver: "none"}
	wrong := func(format string, a ...any) { h.Wrong = append(h.Wrong, fmt.Sprintf(format, a...)) }
	sources, err := e.Store.Sources()
	if err != nil {
		wrong("database cannot be read: %v", err)
	}
	for _, src := range sources {
		if src.Enabled && src.LastError != "" {
			wrong("source %s cannot be read: %s", src.Name, src.LastError)
		}
	}
	if e.NerdrSet() {
		h.Receiver = e.ReceiverName()
		if ok, why := e.Nerdr.Status(); !ok {
			wrong("cannot reach %s: %s", h.Receiver, why)
		}
		h.Wrong = append(h.Wrong, e.Problems()...)
	}
	if on, _, err := e.triageOn(); err != nil {
		wrong("cannot read triage setting: %v", err)
	} else if err := e.triageBlocked(); on && err != nil {
		wrong("triage does not run: %v", err)
	} else if on {
		if _, _, _, lastErr, at := e.Store.TriageStats(time.Now()); lastErr != "" && time.Since(time.Unix(at, 0)) < 15*time.Minute {
			wrong("last triage run failed: %s", lastErr)
		}
	}
	counts := e.Store.StateCounts()
	h.Waiting, h.Untried = counts["proposed"]+counts["manual"], counts["new"]
	h.OK = len(h.Wrong) == 0
	return h
}

// Check is one thing the doctor looked at.
type Check struct {
	What string
	OK   bool
	Text string
}

// Doctor looks at what the program needs to do its work, as the user it
// runs as and with that user's PATH and environment, and says of each
// thing whether it is there. Nothing is sent and no agent is asked.
// nerdrBin is the nerdr command, sandbox the command triage is started
// through, if any.
func (e *Engine) Doctor(ctx context.Context, nerdrBin string, sandbox []string) []Check {
	var out []Check
	add := func(what string, ok bool, format string, a ...any) {
		out = append(out, Check{what, ok, fmt.Sprintf(format, a...)})
	}
	have := func(what, bin string) bool {
		path, err := exec.LookPath(bin)
		if err != nil {
			add(what, false, "%s not found in PATH (%s)", bin, os.Getenv("PATH"))
			return false
		}
		add(what, true, "%s", path)
		return true
	}
	// What takes the tasks.
	folder := e.receiver(func(key string) string { return e.Store.Setting(key, "") })
	switch dir, files := strings.CutPrefix(folder, nerdr.FilesPrefix); {
	case folder == "":
		add("task receiver", false, "none configured; configure nerdr or a task folder in Settings")
	case files:
		f := nerdr.NewFiles(dir)
		if ok, why := f.Status(); !ok {
			add("task folder", false, "%s", why)
		} else if tmp, err := os.CreateTemp(dir, ".doctor-*"); err != nil {
			add("task folder", false, "%s is not writable: %v", dir, err)
		} else {
			tmp.Close()
			os.Remove(tmp.Name())
			var st nerdr.State
			if err := f.Call(ctx, "state", nil, &st); err != nil {
				add("task folder", false, "%s cannot be read: %v", dir, err)
			} else if p := f.Problems(); len(p) > 0 {
				add("task folder", false, "%s", strings.Join(p, "; "))
			} else {
				add("task folder", true, "%s (%d active tasks)", dir, len(st.Tabs))
			}
		}
		if e.Store.Setting(KeyTaskLookup, "0") == "1" && have("gh CLI (for PR lookup)", "gh") {
			c, cancel := context.WithTimeout(ctx, 15*time.Second)
			if msg, err := exec.CommandContext(c, "gh", "auth", "status").CombinedOutput(); err != nil {
				add("gh auth", false, "%s", strings.TrimSpace(string(msg)))
			} else {
				add("gh auth", true, "signed in")
			}
			cancel()
		}
	default:
		if e.FixedNerdrFolder != "" {
			add("nerdr folder", true, "%s (set via -nerdr-folder; overrides Settings)", folder)
		}
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			add("nerdr folder", false, "%s is not a folder on this host", folder)
		} else if have("nerdr", nerdrBin) {
			c, cancel := context.WithTimeout(ctx, 10*time.Second)
			client := nerdr.New(nerdrBin, folder)
			go client.Run(c)
			go func() {
				for {
					select {
					case <-c.Done():
						return
					case <-client.Events():
					}
				}
			}()
			ok, why := false, ""
			for c.Err() == nil && !ok {
				if ok, why = client.Status(); !ok {
					time.Sleep(200 * time.Millisecond)
				}
			}
			cancel()
			// Not needed for anything else, and so no fault.
			if _, err := exec.LookPath("gh"); err != nil {
				add("gh CLI", true, "not found; a pull request merged after its tab is closed will not be noticed")
			}
			if ok {
				add("nerdr connection ("+folder+")", true, "connected")
			} else {
				add("nerdr connection ("+folder+")", false, "%s", why)
			}
		}
	}
	// Triage.
	switch on, why, err := e.triageOn(); {
	case err != nil:
		add("triage", false, "cannot read setting: %v", err)
	case !on:
		add("triage", true, "off (%s)", why)
	default:
		agent := e.Store.Setting(KeyTriageAgent, triage.DefaultAgent)
		have("triage agent ("+agent+")", agent)
		if err := e.triageBlocked(); err != nil {
			add("triage agent allowed", false, "%v", err)
		}
		if len(sandbox) > 0 {
			have("triage sandbox command", sandbox[0])
		}
		day := time.Now().Add(-24 * time.Hour)
		runs, _, _, _, _ := e.Store.TriageStats(day)
		if lastErr, at := e.Store.TriageFailedSince(day); lastErr != "" {
			add("triage (last 24h)", false, "%d runs; last failure at %s: %s", runs, fmtTime(at), lastErr)
		} else {
			add("triage (last 24h)", true, "%d runs, no failures", runs)
		}
	}
	// The analysis, when it is by another agent than triage.
	if other := e.Store.Setting(KeyAnalysisAgent, ""); e.Analyst != nil && other != "" {
		have("analysis agent ("+other+")", other)
		if _, _, err := e.AnalysisAgent(); err != nil {
			add("analysis agent allowed", false, "%v", err)
		}
	}
	// So with the closer look.
	if other := e.Store.Setting(KeyDigAgent, ""); e.Digger != nil && other != "" {
		have("dig deeper agent ("+other+")", other)
		if _, _, err := e.DigAgent(); err != nil {
			add("dig deeper agent allowed", false, "%v", err)
		}
	}
	// The sources.
	sources, err := e.Store.Sources()
	if err != nil {
		add("sources", false, "%v", err)
	}
	for _, src := range sources {
		what := "source " + src.Name
		switch {
		case !src.Enabled:
			add(what, true, "disabled")
		case src.Kind == "loki" && src.TokenEnv != "" && os.Getenv(src.TokenEnv) == "": // a file source uses none, whatever is left in the field
			add(what, false, "token environment variable %s is empty", src.TokenEnv)
		case src.Kind == "file":
			// As a poll opens it, within the folders file sources are held to.
			if err := (source.Config{Kind: "file", URL: src.URL, Dirs: e.FileDirs}).Readable(); err != nil {
				add(what, false, "%v", err)
			} else {
				add(what, true, "%s is readable", src.URL)
			}
		case src.LastError != "":
			add(what, false, "last poll at %s failed: %s", fmtTime(src.LastPollAt), src.LastError)
		case src.LastPollAt == 0:
			add(what, true, "not polled yet")
		default:
			add(what, true, "last polled %s", fmtTime(src.LastPollAt))
		}
	}
	if len(sources) == 0 {
		add("sources", false, "none configured; add one in the web UI")
	}
	return out
}
