package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	fpA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fpB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	fpC = "cccccccccccccccccccccccccccccccc"
)

// The do-not-fix list of one logmaster, taken in by another, holds back
// the same errors there: also those that waited when it was taken in. A
// file taken in twice makes nothing twice, and a bad one makes nothing.
func TestRulesFromOneToAnother(t *testing.T) {
	open := func(sources ...string) (*Store, []Source) {
		t.Helper()
		st, err := Open(filepath.Join(t.TempDir(), "t.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		var out []Source
		for _, name := range sources {
			id, _ := st.SaveSource(Source{Name: name, Kind: "file", URL: "/nowhere", Repo: "api", MinLevel: "error"})
			src, _ := st.Source(id)
			out = append(out, src)
		}
		return st, out
	}
	see := func(st *Store, src Source, fp string) Incident {
		t.Helper()
		at := time.Now().Unix()
		if err := st.RecordPoll(src, []Occurrence{{Fingerprint: fp, Service: "api", Level: "error", Template: "error " + fp[:3], Count: 1, First: at, Last: at}}, nil, 0); err != nil {
			t.Fatal(err)
		}
		incs, _, _ := st.Find(Filter{States: []string{StateNew, StateProposed, StateSuppressed}, Text: fp[:3], SourceID: src.ID}, 10, 0)
		if len(incs) != 1 {
			t.Fatalf("%s: %d errors", fp, len(incs))
		}
		return incs[0]
	}

	from, fromSources := open("prod", "staging")
	in := time.Now().Add(time.Hour).Unix()
	for i, c := range []struct {
		src     Source
		fp      string
		all     bool
		expires int64
	}{{fromSources[0], fpA, false, 0}, {fromSources[1], fpB, false, in}, {fromSources[0], fpC, true, 0}} {
		inc := see(from, c.src, c.fp)
		if err := from.Reject(inc.ID, "noise "+string(rune('a'+i)), c.all, c.expires); err != nil {
			t.Fatal(err)
		}
	}
	file, err := from.ExportRules()
	if err != nil || len(file.Rules) != 3 || file.Rules[0].Source != "prod" || file.Rules[1].Expires == "" || file.Rules[2].Source != "" ||
		len(file.Rules[0].Fingerprints) != 1 || file.Rules[0].Fingerprints[0] != fpA || file.Rules[0].Reason != "noise a" {
		t.Fatalf("exported %+v, %v", file, err)
	}

	// The other has a source named prod, none named staging, and the
	// first of the errors waiting.
	to, toSources := open("prod", "other")
	waiting := see(to, toSources[0], fpA)
	elsewhere := see(to, toSources[1], fpA)
	res, err := to.ImportRules(file)
	if err != nil || res.Added != 3 || res.Widened != 1 || res.Suppress != 1 || res.Known != 0 {
		t.Fatalf("taken in: %+v, %v", res, err)
	}
	if inc, _ := to.Incident(waiting.ID); inc.State != StateSuppressed {
		t.Fatalf("the error that waited is %s", inc.State)
	}
	if inc, _ := to.Incident(elsewhere.ID); inc.State == StateSuppressed {
		t.Fatal("a rule for one source holds back the error of another")
	}
	// What is seen later falls under them: for the source of the name,
	// and for every source where the rule's source is not here.
	if inc := see(to, toSources[1], fpB); inc.State != StateSuppressed {
		t.Fatalf("a rule for a source that is not here: the error is %s", inc.State)
	}
	if inc := see(to, toSources[1], fpC); inc.State != StateSuppressed {
		t.Fatalf("a rule for all sources: the error is %s", inc.State)
	}
	rules, _ := to.Rules(0)
	if len(rules) != 3 {
		t.Fatalf("%d rules", len(rules))
	}
	for _, r := range rules {
		if r.Template == "error bbb" && (r.ExpiresAt != in || r.SourceID != 0) {
			t.Fatalf("the rule that runs out: %+v", r)
		}
	}

	// Again, nothing is made twice.
	if res, err = to.ImportRules(file); err != nil || res.Added != 0 || res.Known != 3 {
		t.Fatalf("taken in again: %+v, %v", res, err)
	}
	// What can be in a rule here can be in a file: a long reason, of
	// letters of more than one byte, and many fingerprints.
	long, longSources := open("prod")
	inc := see(long, longSources[0], fpA)
	reason := strings.Repeat("støy frå helsesjekken ", 400)
	if err := long.Reject(inc.ID, reason, true, 0); err != nil {
		t.Fatal(err)
	}
	longFile, _ := long.ExportRules()
	for i := 0; i < 1500; i++ {
		longFile.Rules[0].Fingerprints = append(longFile.Rules[0].Fingerprints, fmt.Sprintf("%016x", i))
	}
	other, _ := open("prod")
	if res, err := other.ImportRules(longFile); err != nil || res.Added != 1 {
		t.Fatalf("a long rule: %+v, %v", res, err)
	}
	if rules, _ := other.Rules(0); len(rules) != 1 || rules[0].Reason != strings.TrimSpace(reason) || rules[0].Prints != 1501 {
		t.Fatalf("a long rule came in as %d rules", len(rules))
	}

	// What is covered here for a shorter time is not covered already: a
	// rule that runs out tomorrow does not stand in for one that never
	// does, nor for one that lasts longer; one that lasts as long does.
	short, shortSources := open("prod")
	tomorrow := time.Now().Add(24 * time.Hour)
	if err := short.Reject(see(short, shortSources[0], fpA).ID, "for now", true, tomorrow.Unix()); err != nil {
		t.Fatal(err)
	}
	rule := func(expires string) RuleFile {
		return RuleFile{Format: RuleFileFormat, Rules: []FileRule{{Title: "x", Fingerprints: []string{fpA}, Expires: expires}}}
	}
	if res, err := short.ImportRules(rule(tomorrow.Add(-time.Hour).UTC().Format(time.RFC3339))); err != nil || res.Added != 0 || res.Known != 1 {
		t.Fatalf("one that runs out sooner: %+v, %v", res, err)
	}
	if res, err := short.ImportRules(rule(tomorrow.Add(time.Hour).UTC().Format(time.RFC3339))); err != nil || res.Added != 1 {
		t.Fatalf("one that lasts longer: %+v, %v", res, err)
	}
	if res, err := short.ImportRules(rule("")); err != nil || res.Added != 1 {
		t.Fatalf("one that never runs out: %+v, %v", res, err)
	}
	if res, err := short.ImportRules(rule("")); err != nil || res.Added != 0 || res.Known != 1 {
		t.Fatalf("it again: %+v, %v", res, err)
	}

	// One that has run out is left, and a file with a rule that is none
	// makes nothing, not the good ones before it either.
	empty, _ := open("prod")
	old := RuleFile{Format: RuleFileFormat, Rules: []FileRule{{Title: "old", Fingerprints: []string{fpA}, Expires: "2001-01-01T00:00:00Z"}}}
	if res, err = empty.ImportRules(old); err != nil || res.Added != 0 || res.Expired != 1 {
		t.Fatalf("a rule that had run out: %+v, %v", res, err)
	}
	for what, bad := range map[string]RuleFile{
		"format":      {Format: 7, Rules: file.Rules},
		"fingerprint": {Format: RuleFileFormat, Rules: append(append([]FileRule{}, file.Rules...), FileRule{Title: "x", Fingerprints: []string{"'; DROP TABLE rules"}})},
		"none":        {Format: RuleFileFormat, Rules: append(append([]FileRule{}, file.Rules...), FileRule{Title: "x"})},
		"time":        {Format: RuleFileFormat, Rules: []FileRule{{Title: "x", Fingerprints: []string{fpA}, Expires: "soon"}}},
	} {
		if _, err := empty.ImportRules(bad); err == nil {
			t.Fatalf("a file with a bad %s was taken in", what)
		}
	}
	if rules, _ := empty.Rules(0); len(rules) != 0 {
		t.Fatalf("a refused file left %d rules", len(rules))
	}
}

// The messages of a rule's variants go with it to another logmaster.
func TestVariantsInRuleFile(t *testing.T) {
	from, err := Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	id, _ := from.SaveSource(Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error"})
	src, _ := from.Source(id)
	if err := from.RecordPoll(src, []Occurrence{
		{Fingerprint: fpA, Service: "api", Level: "error", Template: "billing timed out", Count: 1, First: 1, Last: 1},
		{Fingerprint: fpB, Service: "api", Level: "error", Template: "billing deadline exceeded", Count: 1, First: 1, Last: 1},
	}, nil, 0); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	incs, _ := from.Incidents([]string{StateNew}, 10, 0)
	for _, inc := range incs {
		ids[inc.Fingerprint] = inc.ID
	}
	if err := from.Reject(ids[fpA], "", false, 0); err != nil {
		t.Fatal(err)
	}
	rules, _ := from.Rules(0)
	if err := from.AddToRule(ids[fpB], rules[0].ID); err != nil {
		t.Fatal(err)
	}
	file, err := from.ExportRules()
	if err != nil || len(file.Rules) != 1 || len(file.Rules[0].Messages) != 1 || file.Rules[0].Messages[fpB] != "billing deadline exceeded" {
		t.Fatalf("exported %+v, %v", file, err)
	}
	to, err := Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer to.Close()
	if _, err := to.ImportRules(file); err != nil {
		t.Fatal(err)
	}
	if rules, err := to.Rules(0); err != nil || len(rules) != 1 || len(rules[0].Variants) != 1 || rules[0].Variants[0] != "billing deadline exceeded" {
		t.Fatalf("taken in: %+v, %v", rules, err)
	}
}
