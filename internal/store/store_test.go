package store

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

// An error that was once fixed is never deleted for its age, whatever
// became of it since: when it comes again it is still the regression it
// was, which auto mode does not take.
func TestPruneKeepsWhatWasOnceFixed(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Now().Unix()
	now = func() int64 { return clock }
	defer func() { now = func() int64 { return time.Now().Unix() } }()

	id, _ := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/nowhere", Repo: "api", MinLevel: "error", Auto: true})
	src, _ := st.Source(id)
	seen := func(fp string) Incident {
		t.Helper()
		if err := st.RecordPoll(src, []Occurrence{{Fingerprint: fp, Level: "error", Template: fp, Count: 1, First: clock, Last: clock}}, nil, 0); err != nil {
			t.Fatal(err)
		}
		incs, _, err := st.Find(Filter{States: []string{StateNew, StateProposed, StateDismissed, StateMerged, StateOther}, Text: fp}, 10, 0)
		if err != nil || len(incs) != 1 {
			t.Fatalf("%s: %d errors, %v", fp, len(incs), err)
		}
		return incs[0]
	}
	judge := func(inc Incident) {
		t.Helper()
		if err := st.Triaged(inc.ID, inc.Gen, StateProposed, "code_bug", "", "", "", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	// One fixed, back as a regression and put away; one only put away.
	fixed := seen("fixed-once")
	judge(fixed)
	if err := st.Resolve(fixed.ID); err != nil {
		t.Fatal(err)
	}
	clock += 60
	if fixed = seen("fixed-once"); !fixed.Regression || fixed.State != StateProposed {
		t.Fatalf("not back as a regression: %+v", fixed)
	}
	plain := seen("never-fixed")
	judge(plain)
	for _, inc := range []Incident{fixed, plain} {
		if err := st.Dismiss(inc.ID); err != nil {
			t.Fatal(err)
		}
	}

	// What was put away stays so for an older line read late, and comes
	// back for one of the same second it was put away in.
	again := seen("again")
	judge(again)
	if err := st.Dismiss(again.ID); err != nil {
		t.Fatal(err)
	}
	clock -= 30
	if again = seen("again"); again.State != StateDismissed || again.Count != 2 {
		t.Fatalf("an older line: %+v", again)
	}
	clock += 30
	if again = seen("again"); again.State != StateNew {
		t.Fatalf("a line of the same second: %+v", again)
	}
	judge(again)

	clock += 60 * 86400
	if gone, err := st.Prune(30); err != nil || gone != 1 {
		t.Fatalf("deleted %d, want the one never fixed: %v", gone, err)
	}
	if fixed = seen("fixed-once"); !fixed.Regression || fixed.State != StateNew {
		t.Fatalf("back as %+v", fixed)
	}
	judge(fixed)
	if plain = seen("never-fixed"); plain.Regression {
		t.Fatal("a new error is a regression")
	}
	judge(plain)
	can, err := st.AutoCandidates(false, 10, Incident{})
	if err != nil || len(can) != 2 || can[0].ID != again.ID || can[1].ID != plain.ID {
		t.Fatalf("auto mode may take %+v, %v", can, err)
	}

	// A number of days past what can be set is no time at all, and
	// nothing is deleted on it, however old; the most that can be set is.
	if err := st.Dismiss(plain.ID); err != nil {
		t.Fatal(err)
	}
	clock += int64(MaxRetainDays+2) * 86400
	for _, days := range []int{MaxRetainDays + 1, math.MaxInt} {
		if gone, err := st.Prune(days); err != nil || gone != 0 {
			t.Fatalf("with %d days, deleted %d: %v", days, gone, err)
		}
	}
	// By the setting, it is as the setting stands: none, or no number, deletes nothing.
	for _, v := range []string{"", "0", "many", "36501"} {
		st.SetSetting("retain_days", v)
		if gone, err := st.PruneBy("retain_days"); err != nil || gone != 0 {
			t.Fatalf("with retain_days %q, deleted %d: %v", v, gone, err)
		}
	}
	st.SetSetting("retain_days", "36500")
	if gone, err := st.PruneBy("retain_days"); err != nil || gone != 1 {
		t.Fatalf("with the most days that can be set, deleted %d: %v", gone, err)
	}
}
