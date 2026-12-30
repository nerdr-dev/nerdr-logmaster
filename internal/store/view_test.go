package store

import "testing"

// An error that is moved from one list to another while both are read is
// in one of them, with what else is read as it was then.
func TestViewIsOfOneTime(t *testing.T) {
	s, err := Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO incidents(source_id,fingerprint,template,state,first_seen,last_seen) VALUES(1,'aaaaaaaaaaaaaaaa','x',?,1,1)`, StateOther); err != nil {
		t.Fatal(err)
	}
	count := func(x interface {
		Find(Filter, int, int) ([]Incident, int, error)
	}, state string) int {
		t.Helper()
		_, n, err := x.Find(Filter{States: []string{state}}, -1, 0)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	err = s.View(func(x Snapshot) error {
		if n := count(x, StateOther); n != 1 {
			t.Errorf("%d in the first list", n)
		}
		if done, err := s.RejectMany([]int64{1}, map[int64]int64{1: 0}, "noise", true, 0); err != nil || done != 1 {
			t.Fatal(done, err) // it is not held up either
		}
		if n := count(x, StateSuppressed); n != 0 {
			t.Errorf("%d in the second list too", n)
		}
		rules, err := x.ExportRules()
		if len(rules.Rules) != 0 {
			t.Error("a rule made since is read")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if count(s, StateSuppressed) != 1 || count(s, StateOther) != 0 {
		t.Error("the error was not moved")
	}
}

// What cannot be read is said, and not left out.
func TestViewSaysWhatItCannotRead(t *testing.T) {
	s, err := Open(t.TempDir() + "/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`DROP TABLE dispatches`); err != nil {
		t.Fatal(err)
	}
	if err := s.View(func(x Snapshot) error { _, err := x.LatestDispatches([]int64{1}); return err }); err == nil {
		t.Error("dispatches that cannot be read are none")
	}
}
