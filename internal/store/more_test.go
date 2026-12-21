package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A database of an earlier version is copied, whole, before it is
// changed; one of a later is not written to; a new one needs no copy.
func TestCopyBeforeUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := Open(path)
	if err != nil || st.BackedUp != "" {
		t.Fatalf("a new database: %v, copy %q", err, st.BackedUp)
	}
	id, _ := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/x", MinLevel: "error", PollSeconds: 30})
	st.db.Exec(`PRAGMA user_version=1`) // as an earlier program left it
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.BackedUp == "" {
		t.Fatal("no copy was made of a database of an earlier version")
	}
	old, err := sql.Open("sqlite", "file:"+st.BackedUp+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var name string
	var version int
	old.QueryRow(`SELECT name FROM sources WHERE id=?`, id).Scan(&name)
	old.QueryRow(`PRAGMA user_version`).Scan(&version)
	old.Close()
	if name != "prod" || version != 1 {
		t.Fatalf("the copy holds %q, of version %d", name, version)
	}
	st.Close()
	// Opened again, it is of this version: no copy more.
	if st, err = Open(path); err != nil || st.BackedUp != "" {
		t.Fatalf("opened again: %v, copy %q", err, st.BackedUp)
	}
	// A copy can be asked for while it is open, and not over another file.
	to := filepath.Join(t.TempDir(), "copy.db")
	if err := st.Backup(to); err != nil {
		t.Fatal(err)
	}
	if err := st.Backup(to); err == nil {
		t.Fatal("a copy was written over a file that was there")
	}
	st.db.Exec(`PRAGMA user_version=99`)
	st.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer version of logmaster") {
		t.Fatalf("a database of a later version was opened: %v", err)
	}
	if m, _ := filepath.Glob(path + ".before-*"); len(m) != 1 {
		t.Fatalf("copies: %v", m)
	}
	os.Remove(to)
}

// What the agent failed on is kept, and the gravest error is judged first.
func TestTriageWaitsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/x", MinLevel: "warn", PollSeconds: 30})
	src, _ := st.Source(id)
	at := time.Now().Unix()
	occ := func(fp, level string, n int64, ts int64) Occurrence {
		return Occurrence{Fingerprint: fp, Level: level, Template: fp, Sample: fp, Count: n, First: ts, Last: ts}
	}
	if err := st.RecordPoll(src, []Occurrence{
		occ(strings.Repeat("a", 16), "warn", 1, at),
		occ(strings.Repeat("b", 16), "error", 2, at-50),
		occ(strings.Repeat("c", 16), "error", 9, at-90),
		occ(strings.Repeat("d", 16), "fatal", 1, at-99),
	}, nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	order, err := st.TriageOrder(10, 0)
	if err != nil || len(order) != 4 {
		t.Fatalf("%v, %d", err, len(order))
	}
	got := ""
	for _, inc := range order {
		got += inc.Template[:1]
	}
	if got != "dcba" {
		t.Fatalf("judged in the order %s, want the gravest and most seen first: dcba", got)
	}
	wait := func(n int) time.Duration { return time.Duration(n) * time.Hour }
	st.TriageFailed(order[0].ID, wait)
	if n, _ := st.TriageFailed(order[0].ID, wait); n != 2 {
		t.Fatalf("failed %d times", n)
	}
	st.TriageFailed(order[1].ID, wait)
	st.ClearTriageWait(order[1].ID)
	st.Close()
	if st, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	waits, _ := st.TriageWaits()
	if w := waits[order[0].ID]; len(waits) != 1 || w.Tries != 2 || w.At < at+7000 {
		t.Fatalf("after a restart: %+v", waits)
	}
}

// A copy is made of a database that is there, and of nothing else: a
// name that is wrong makes neither a database nor a copy.
func TestBackupFile(t *testing.T) {
	dir := t.TempDir()
	missing, to := filepath.Join(dir, "typo.db"), filepath.Join(dir, "copy.db")
	if err := BackupFile(missing, to); err == nil {
		t.Fatal("a copy was made of a database that is not there")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("files were made: %v", left)
	}
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("not a database"), 0o600)
	if err := BackupFile(filepath.Join(dir, "notes.txt"), to); err == nil {
		t.Fatal("a copy was made of a file that is no database")
	}
	path := filepath.Join(dir, "t.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/x", MinLevel: "error", PollSeconds: 30})
	// While it is open, as the service has it.
	if err := BackupFile(path, to); err != nil {
		t.Fatal(err)
	}
	st.Close()
	got, err := Open(to)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	if all, _ := got.Sources(); len(all) != 1 || all[0].Name != "prod" {
		t.Fatalf("the copy holds %+v", all)
	}
}

// The last failed triage run of a time: not one from before it, and
// one that failed though a later run did not.
func TestTriageFailedSince(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "lm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	day := time.Now().Add(-24 * time.Hour)
	st.LogTriage(1, "m", 1, 1, "", "", "old failure")
	st.db.Exec(`UPDATE triage_runs SET at=?`, time.Now().Add(-72*time.Hour).Unix())
	if e, _ := st.TriageFailedSince(day); e != "" {
		t.Fatalf("a failure of three days ago is given for the last day: %s", e)
	}
	st.LogTriage(1, "m", 1, 1, "", "", "timed out")
	st.LogTriage(1, "m", 1, 1, "code_bug", "x", "")
	if e, at := st.TriageFailedSince(day); e != "timed out" || at == 0 {
		t.Fatalf("a failure followed by a run that went well: %q", e)
	}
}

// A copy is for its user alone from the first, and a name that is
// there is not written over.
func TestBackupIsPrivate(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "lm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	to := filepath.Join(dir, "copy.db")
	if err := st.Backup(to); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(to); err != nil || info.Mode().Perm() != 0o600 || info.Size() == 0 {
		t.Fatalf("the copy: %v, %v", info, err)
	}
	if err := st.Backup(to); err == nil {
		t.Fatal("a copy was written over one that was there")
	}
}
