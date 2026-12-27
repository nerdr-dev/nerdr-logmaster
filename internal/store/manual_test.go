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
