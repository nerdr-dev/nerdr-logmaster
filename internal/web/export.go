package web

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// exported are the lists that can be saved as a file, by their keys, with
// the name of the file: those of issues it was decided not to fix.
var exported = map[string]string{"other": "logmaster-not-a-code-bug", "suppressed": "logmaster-do-not-fix-issues"}

// IssueFile is a list of issues as a file, to be read elsewhere. It is not
// taken in by another logmaster: what holds errors back there is the rules,
// which have a file of their own.
type IssueFile struct {
	Issues int         `json:"logmaster_issues"`
	Made   string      `json:"made"`
	List   string      `json:"list"`
	Items  []FileIssue `json:"issues"`
}

// FileIssue has no samples of the logs. The message is what they were
// grouped by, though, which can be all of a plain line; it and what agents
// and people wrote are as they are stored.
type FileIssue struct {
	ID          int64  `json:"id"`
	Title       string `json:"title,omitempty"`
	Message     string `json:"message"`
	Source      string `json:"source"`
	Service     string `json:"service,omitempty"`
	Level       string `json:"level"`
	Verdict     string `json:"verdict,omitempty"`
	Triage      string `json:"triage_reason,omitempty"` // what triage said; a finding since can have changed the verdict
	Finding     string `json:"finding,omitempty"`       // of the agent that was to fix it, when it found nothing to fix
	RuleTitle   string `json:"rule,omitempty"`          // the do-not-fix rule that covers it
	RuleReason  string `json:"rule_reason,omitempty"`   // and why it is not to be fixed
	Count       int64  `json:"count"`
	Combined    int64  `json:"combined,omitempty"` // how many others with the same cause it stands for
	FirstSeen   string `json:"first_seen"`
	LastSeen    string `json:"last_seen"`
	Fingerprint string `json:"fingerprint"`
}

// issuesExport gives a list as a file: all of its pages, with the filter
// and the order it is shown with.
func (s *Server) issuesExport(w http.ResponseWriter, r *http.Request) {
	view, f, _ := listOf(r.URL.Query(), "")
	name := exported[view.Key]
	if name == "" {
		http.Error(w, "This list cannot be exported.", http.StatusNotFound)
		return
	}
	var file IssueFile
	err := s.Store.View(func(x store.Snapshot) (err error) {
		file, err = issueFile(x, view, f)
		return err
	})
	if err != nil {
		exportFailed(w, err)
		return
	}
	download(w, name, file)
}

// issueFile makes a file of the issues of a list that f picks.
func issueFile(from store.Snapshot, view listView, f store.Filter) (file IssueFile, err error) {
	incs, _, err := from.Find(f, -1, 0) // no limit
	if err != nil {
		return file, err
	}
	all, err := from.Rules(0)
	if err != nil {
		return file, err
	}
	rules := map[int64]store.Rule{}
	for _, x := range all {
		rules[x.ID] = x
	}
	at := func(t int64) string { return time.Unix(t, 0).UTC().Format(time.RFC3339) }
	file = IssueFile{Issues: 1, Made: at(time.Now().Unix()), List: view.Label, Items: []FileIssue{}}
	for some := range slices.Chunk(incs, 500) { // a query takes only so many numbers
		ids := make([]int64, len(some))
		for i, inc := range some {
			ids[i] = inc.ID
		}
		latest, err := from.LatestDispatches(ids)
		if err != nil {
			return file, err
		}
		for _, inc := range some {
			x := FileIssue{ID: inc.ID, Title: inc.Title, Message: inc.Template, Source: inc.SourceName, Service: inc.Service, Level: inc.Level,
				Verdict: inc.Verdict, Triage: inc.Reason, Count: inc.Count, Combined: inc.Joined,
				FirstSeen: at(inc.FirstSeen), LastSeen: at(inc.LastSeen), Fingerprint: inc.Fingerprint}
			if d := latest[inc.ID]; d.State == store.DispatchNoFix {
				x.Finding = d.Status
			}
			if rule, ok := rules[inc.RuleID]; ok && inc.State == store.StateSuppressed {
				x.RuleTitle, x.RuleReason = rule.Title, rule.Reason
			}
			file.Items = append(file.Items, x)
		}
	}
	return file, nil
}

// writeFile writes v as indented JSON. The issues of a file are written one
// at a time: each repeats the reason of its rule, and all of them as one
// text can be far larger than what they were made from.
func writeFile(w io.Writer, v any) error {
	switch v := v.(type) {
	case SetupFile:
		issues := v.Issues
		v.Issues = nil // left out, as the last of its fields
		if len(issues) == 0 {
			return writeJSON(w, "", "", v)
		}
		if err := writeJSON(w, "", "\n}", v); err != nil {
			return err
		}
		return writeList(w, `,
  "issues": `, "  ", issues, func(x IssueFile) error { return writeIssues(w, "    ", x) }, "\n}")
	case IssueFile:
		return writeIssues(w, "", v)
	}
	return writeJSON(w, "", "", v)
}

func writeIssues(w io.Writer, indent string, file IssueFile) error {
	items := file.Items
	file.Items = nil // written as null, the last of its fields
	if err := writeJSON(w, indent, "null\n"+indent+"}", file); err != nil {
		return err
	}
	return writeList(w, "", indent+"  ", items, func(x FileIssue) error { return writeJSON(w, indent+"    ", "", x) }, "\n"+indent+"}")
}

// writeList writes a list with each of its elements written by each,
// between before and after.
func writeList[T any](w io.Writer, before, indent string, list []T, each func(T) error, after string) error {
	if len(list) == 0 {
		_, err := io.WriteString(w, before+"[]"+after)
		return err
	}
	next := before + "[\n" + indent + "  "
	for _, x := range list {
		if _, err := io.WriteString(w, next); err != nil {
			return err
		}
		if err := each(x); err != nil {
			return err
		}
		next = ",\n" + indent + "  "
	}
	_, err := io.WriteString(w, "\n"+indent+"]"+after)
	return err
}

// writeJSON writes v without the end it has, for more to be written there.
func writeJSON(w io.Writer, indent, end string, v any) error {
	b, err := json.MarshalIndent(v, indent, "  ")
	if err == nil {
		_, err = w.Write(bytes.TrimSuffix(b, []byte(end)))
	}
	return err
}
