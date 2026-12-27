package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestQuietAt(t *testing.T) {
	for name, c := range map[string]struct {
		from int64
		gaps []span
		want int64
	}{
		"none":                    {0, nil, 24},
		"before":                  {5, []span{{1, 5}}, 29},
		"over the start":          {5, []span{{1, 8}}, 32},
		"within":                  {0, []span{{2, 20}}, 42},
		"as the time is made up":  {0, []span{{2, 20}, {40, 41}}, 43},
		"after the time was up":   {0, []span{{24, 30}}, 24},
		"over the time it was up": {0, []span{{23, 30}}, 31},
	} {
		if got := quietAt(c.from, 24, c.gaps); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}

// hours is a watched error merged at hour 0, and a clock in hours.
func hours(t *testing.T) (st *Store, at func(int64), read func(Read, ...int64), quiet func() int64) {
	const start = int64(1_800_000_000)
	clock := start
	was := now
	now = func() int64 { return clock }
	t.Cleanup(func() { now = was })
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	id, err := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/x", MinLevel: "error"})
	if err != nil {
		t.Fatal(err)
	}
	read = func(r Read, seen ...int64) {
		t.Helper()
		src, _ := st.Source(id)
		next := src.Cursor + "x"
		var occs []Occurrence
		for _, h := range seen {
			occs = append(occs, Occurrence{Fingerprint: "f", Level: "error", Count: 1, First: start + h*3600, Last: start + h*3600})
		}
		r.To = start + r.To*3600
		if r.GapTo > 0 {
			r.GapTo = start + r.GapTo*3600
		}
		if err := st.RecordRead(src, occs, &next, 24*time.Hour, r); err != nil {
			t.Fatal(err)
		}
	}
	read(Read{}, 0)
	if _, err := st.db.Exec(`UPDATE incidents SET state=?, merged_at=?`, StateWatching, start); err != nil {
		t.Fatal(err)
	}
	return st, func(h int64) { clock = start + h*3600 }, read, func() int64 {
		t.Helper()
		incs, err := st.Incidents([]string{StateWatching}, 10, 0)
		if err != nil || len(incs) != 1 {
			t.Fatalf("%d watched, %v", len(incs), err)
		}
		q, err := st.QuietAt(incs[0], 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return (q - start) / 3600
	}
}

func jump(t *testing.T, st *Store) {
	t.Helper()
	srcs, _ := st.Sources()
	if err := st.SetCursor(srcs[0], srcs[0].Cursor+"j"); err != nil {
		t.Fatal(err)
	}
}

// Only what was not read after the error was last seen counts, whichever
// of the two is heard of first.
func TestGapBeforeAndAfterTheErrorIsSeen(t *testing.T) {
	st, at, read, quiet := hours(t)
	at(2)
	read(Read{To: 2})
	at(20)
	jump(t, st)
	if q := quiet(); q != 42 {
		t.Errorf("after the jump: %d", q)
	}
	read(Read{To: 20}, 1) // a line from before the gap, late
	if q := quiet(); q != 43 {
		t.Errorf("seen before the gap: %d, want 43", q)
	}
	at(42)
	read(Read{To: 42})
	st.ConfirmFixed(24 * time.Hour)
	quiet() // watched still

	_, at, read, quiet = hours(t)
	at(2)
	read(Read{To: 2})
	at(20)
	read(Read{To: 20, GapTo: 18}, 19)
	if q := quiet(); q != 43 {
		t.Errorf("seen after the gap: %d, want 43", q)
	}
}

func TestTwoJumpsAreOneGap(t *testing.T) {
	st, at, read, quiet := hours(t)
	at(10)
	read(Read{To: 10})
	at(12)
	jump(t, st)
	at(13)
	jump(t, st)
	if q := quiet(); q != 27 {
		t.Errorf("%d, want 27", q)
	}
	at(28)
	read(Read{To: 28})
	st.ConfirmFixed(24 * time.Hour)
	if n := st.StateCounts()[StateMerged]; n != 1 {
		t.Error("not confirmed")
	}
}

// What is read after a part passed over counts, however often it happens.
func TestGapEndsWhereTheReadingStarts(t *testing.T) {
	_, at, read, quiet := hours(t)
	read(Read{To: 2})
	at(26)
	read(Read{To: 26, GapTo: 14})
	if q := quiet(); q != 36 {
		t.Errorf("%d, want 36", q)
	}
}
