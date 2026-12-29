package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandledByHandComesBackWithWhatWasDone(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Now().Unix()
	now = func() int64 { return clock }
	defer func() { now = func() int64 { return time.Now().Unix() } }()
	id, _ := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error"})
	src, _ := st.Source(id)
	seen := func(at int64) Incident {
		t.Helper()
		if err := st.RecordPoll(src, []Occurrence{{Fingerprint: "f", Level: "error", Template: "cert expired", Count: 1, First: at, Last: at}}, nil, 0); err != nil {
			t.Fatal(err)
		}
		inc, err := st.Incident(1)
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}
	told := func() (kinds []string) {
		t.Helper()
		if err := st.NoticeWaitingErrors(true); err != nil {
			t.Fatal(err)
		}
		ns, err := st.Notices(10)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range ns {
			kinds = append(kinds, n.Kind)
			st.DropNotice(n.ID)
		}
		return kinds
	}

	inc := seen(clock)
	if err := st.Handle(inc.ID, "x"); err != ErrState {
		t.Fatalf("handled before it was judged: %v", err)
	}
	if err := st.Triaged(inc.ID, inc.Gen, StateManual, "operational", "Certificate expired", "r", "", "", 0); err != nil {
		t.Fatal(err)
	}
	if k := told(); len(k) != 1 || k[0] != NoticeManual {
		t.Fatalf("told of %v", k)
	}
	seen(clock)
	if k := told(); len(k) != 0 {
		t.Fatalf("told again, of %v", k)
	}
	if err := st.Handle(inc.ID, " Renewed it, password=hunter2secret "); err != nil {
		t.Fatal(err)
	}
	// A line from before it was handled, read late, is what was handled.
	if inc = seen(clock - 30); inc.State != StateHandled || len(told()) != 0 {
		t.Fatalf("an older line: %+v", inc)
	}
	clock += 60
	if inc = seen(clock); inc.State != StateManual || inc.Title != "Certificate expired" || inc.Regression {
		t.Fatalf("not back: %+v", inc)
	}
	if k := told(); len(k) != 1 || k[0] != NoticeManualBack {
		t.Fatalf("told of %v", k)
	}
	if err := st.Handle(inc.ID, "Automated the renewal"); err != nil {
		t.Fatal(err)
	}
	all, err := st.Resolutions(inc.ID)
	if err != nil || len(all) != 2 || all[0].Note != "Automated the renewal" || !strings.HasPrefix(all[1].Note, "Renewed it") || strings.Contains(all[1].Note, "hunter2") {
		t.Fatalf("%+v, %v", all, err)
	}
	if last, err := st.LatestResolutions([]int64{inc.ID, 99}); err != nil || len(last) != 1 || last[inc.ID].Note != "Automated the renewal" {
		t.Fatalf("%+v, %v", last, err)
	}

	// Reopened and put away, it is kept however old it gets.
	if err := st.ToManual(inc.ID); err != nil {
		t.Fatal(err)
	}
	if k := told(); len(k) != 0 {
		t.Fatalf("told the one who moved it, of %v", k)
	}
	if err := st.Dismiss(inc.ID); err != nil {
		t.Fatal(err)
	}
	clock += 100 * 86400
	if gone, err := st.Prune(1); err != nil || gone != 0 {
		t.Fatalf("%d deleted, %v", gone, err)
	}
	if err := st.DeleteSource(src.ID); err != nil {
		t.Fatal(err)
	}
	if all, _ := st.Resolutions(inc.ID); len(all) != 0 {
		t.Fatalf("left behind: %+v", all)
	}
}

// One called fixed that was handled by hand comes back as such, and not as
// a regression; and auto mode does not take it from there.
func TestFixedMovedToHandled(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clock := time.Now().Unix()
	now = func() int64 { return clock }
	defer func() { now = func() int64 { return time.Now().Unix() } }()
	id, _ := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error"})
	src, _ := st.Source(id)
	seen := func() Incident {
		t.Helper()
		if err := st.RecordPoll(src, []Occurrence{{Fingerprint: "f", Level: "error", Template: "disk full", Count: 1, First: clock, Last: clock}}, nil, time.Hour); err != nil {
			t.Fatal(err)
		}
		inc, err := st.Incident(1)
		if err != nil {
			t.Fatal(err)
		}
		return inc
	}
	inc := seen()
	if err := st.Triaged(inc.ID, inc.Gen, StateProposed, "code_bug", "Disk full", "r", "", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := st.Handle(inc.ID, "x"); err != ErrState {
		t.Fatalf("handled while it needs review: %v", err)
	}
	if err := st.Resolve(inc.ID); err != nil {
		t.Fatal(err)
	}
	old, _ := st.Incident(inc.ID)
	if err := st.HandleSeen(inc.ID, old.Gen, "Cleared the disk"); err != nil {
		t.Fatal(err)
	}
	if err := st.HandleSeen(inc.ID, old.Gen, "again"); err != ErrState {
		t.Fatalf("handled twice from one page: %v", err)
	}
	clock += 2 * 3600 // past the rollout cooldown
	if inc = seen(); inc.State != StateManual || inc.Regression {
		t.Fatalf("back as %+v", inc)
	}
	if done, err := st.Resolutions(inc.ID); err != nil || len(done) != 1 || done[0].Note != "Cleared the disk" {
		t.Fatalf("%+v, %v", done, err)
	}
	if err := st.SetState(inc.ID, StateProposed, StateManual); err != nil {
		t.Fatal(err)
	}
	var held bool
	if err := st.db.QueryRow(`SELECT held FROM incidents WHERE id=?`, inc.ID).Scan(&held); err != nil || !held {
		t.Fatalf("left to auto mode: held %v, %v", held, err)
	}
}

// Lines from between the fix and the move, read after it, bring it back;
// those from before the fix, or while it was rolled out, do not.
func TestFixedMovedToHandledReadLate(t *testing.T) {
	b := newJoinBed(t)
	id := b.see("a", "error", 1).ID
	b.st.db.Exec(`UPDATE incidents SET state=?`, StateProposed)
	fixed := b.clock + 100
	b.clock = fixed
	if err := b.st.Resolve(id); err != nil {
		t.Fatal(err)
	}
	b.clock = fixed + 3*3600
	if err := b.st.Handle(id, "Cleared the disk"); err != nil {
		t.Fatal(err)
	}
	b.clock += 60
	for _, c := range []struct {
		at   int64
		want string
	}{{fixed - 50, StateHandled}, {fixed + 1800, StateHandled}, {fixed + 2*3600, StateManual}} {
		if err := b.st.RecordPoll(b.src, []Occurrence{{Fingerprint: "a", Level: "error", Template: "broken a", Count: 1, First: c.at, Last: c.at}}, nil, time.Hour); err != nil {
			t.Fatal(err)
		}
		if got := b.get(id); got.State != c.want || got.Regression {
			t.Errorf("a line from %d s after the fix: %s, regression %v", c.at-fixed, got.State, got.Regression)
		}
	}
	// Handled anew, when it was once fixed counts no more.
	if err := b.st.Handle(id, "Bought a larger one"); err != nil {
		t.Fatal(err)
	}
	b.st.RecordPoll(b.src, []Occurrence{{Fingerprint: "a", Level: "error", Template: "broken a", Count: 1, First: b.clock - 30, Last: b.clock - 30}}, nil, time.Hour)
	if got := b.get(id); got.State != StateHandled {
		t.Errorf("an older line brought it back: %s", got.State)
	}
}

// One who chose to hear of what needs review hears of what needs manual
// action too: before version 5 the unsure ones were among those.
func TestNoticesChosenBeforeManual(t *testing.T) {
	for was, want := range map[string]string{"waiting,merged": "waiting,merged,manual,manual_back", "merged": "merged", "": "",
		"waiting,manual,manual_back": "waiting,manual,manual_back"} {
		path := filepath.Join(t.TempDir(), "t.db")
		st, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		st.SetSetting("notify_events", was)
		st.db.Exec(`PRAGMA user_version=4`)
		st.Close()
		if st, err = Open(path); err != nil {
			t.Fatal(err)
		}
		if got := st.Setting("notify_events", "-"); got != want {
			t.Errorf("%q became %q", was, got)
		}
		st.Close()
	}
}
