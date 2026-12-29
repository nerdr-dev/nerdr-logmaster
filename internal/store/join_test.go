package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type joinBed struct {
	*testing.T
	st    *Store
	src   Source
	clock int64
}

func newJoinBed(t *testing.T) *joinBed {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	b := &joinBed{T: t, st: st, clock: 1_800_000_000}
	now = func() int64 { return b.clock }
	t.Cleanup(func() { st.Close(); now = func() int64 { return time.Now().Unix() } })
	id, _ := st.SaveSource(Source{Name: "prod", Kind: "file", URL: "/nowhere", MinLevel: "error"})
	b.src, _ = st.Source(id)
	return b
}

// see has the error f seen n times now, and gives it.
func (b *joinBed) see(f, level string, n int64) Incident {
	b.Helper()
	if err := b.st.RecordPoll(b.src, []Occurrence{{Fingerprint: f, Level: level, Template: "broken " + f, Sample: "sample " + f, Count: n, First: b.clock, Last: b.clock,
		Hours: map[int64]int64{b.clock / 3600 * 3600: n}}}, nil, 0); err != nil {
		b.Fatal(err)
	}
	var id int64
	b.st.db.QueryRow(`SELECT id FROM incidents WHERE fingerprint=? AND source_id=?`, f, b.src.ID).Scan(&id)
	return b.get(id)
}

func (b *joinBed) get(id int64) Incident {
	b.Helper()
	inc, err := b.st.Incident(id)
	if err != nil {
		b.Fatal(err)
	}
	return inc
}

// counted says how often an incident was seen, by its three counts.
func (b *joinBed) counted(id int64) [3]int64 {
	out := [3]int64{b.get(id).Count}
	b.st.db.QueryRow(`SELECT coalesce(sum(n),0) FROM incident_hours WHERE incident_id=?`, id).Scan(&out[1])
	b.st.db.QueryRow(`SELECT coalesce(sum(n),0) FROM incident_days WHERE incident_id=?`, id).Scan(&out[2])
	return out
}

func (b *joinBed) want(id, n int64) {
	b.Helper()
	if got := b.counted(id); got != [3]int64{n, n, n} {
		b.Errorf("#%d is counted %v, want %d", id, got, n)
	}
}

func TestJoinCountsAsOneAndPartsAgain(t *testing.T) {
	b := newJoinBed(t)
	a, x, y := b.see("a", "error", 10), b.see("x", "fatal", 3), b.see("y", "error", 2)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(b.st.Triaged(x.ID, x.Gen, StateManual, "operational", "X", "r", "", "", 0))
	must(b.st.Join(x.ID, []int64{y.ID}))
	b.want(x.ID, 5)
	// x hands y over when it is itself joined.
	must(b.st.Join(a.ID, []int64{x.ID, x.ID, a.ID}))
	b.want(a.ID, 15)
	b.want(x.ID, 3)
	if a = b.get(a.ID); a.Level != "fatal" || a.Joined != 2 || !b.st.Held(a.ID) {
		t.Errorf("the one that stands for them: %+v", a)
	}
	b.clock += 7200
	b.see("y", "error", 4)
	b.want(a.ID, 19)
	b.want(y.ID, 6)
	if samples, _ := b.st.Samples(a.ID); len(samples) != 1 {
		t.Errorf("%d samples: those of the others are not its own", len(samples))
	}
	if lead, err := b.st.Part(x.ID); err != nil || lead != a.ID {
		t.Fatal(lead, err)
	}
	b.want(a.ID, 16)
	if x = b.get(x.ID); x.State != StateManual || x.JoinedTo != 0 || !b.st.Held(x.ID) {
		t.Errorf("parted: %+v", x)
	}
	if _, err := b.st.Part(y.ID); err != nil {
		t.Fatal(err)
	}
	b.want(a.ID, 10)
	if _, err := b.st.Part(y.ID); !errors.Is(err, ErrState) {
		t.Errorf("parted twice: %v", err)
	}
}

func TestJoinRefusesWhatItCannotHold(t *testing.T) {
	b := newJoinBed(t)
	a, x, y := b.see("a", "error", 1), b.see("x", "error", 1), b.see("y", "error", 1)
	other, _ := b.st.SaveSource(Source{Name: "other", Kind: "file", URL: "/elsewhere", MinLevel: "error"})
	first := b.src
	b.src, _ = b.st.Source(other)
	z := b.see("z", "error", 1)
	b.src = first
	if err := b.st.Resolve(y.ID); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]struct {
		lead   int64
		others []int64
		want   error
	}{
		"itself":           {a.ID, []int64{a.ID}, ErrJoinSelf},
		"none":             {a.ID, nil, ErrJoinSelf},
		"another source's": {a.ID, []int64{x.ID, z.ID}, ErrJoinSource},
		"a fixed one":      {a.ID, []int64{x.ID, y.ID}, ErrJoinState},
		"into a fixed one": {y.ID, []int64{x.ID}, ErrJoinState},
	} {
		if err := b.st.Join(c.lead, c.others); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := b.st.Join(a.ID, []int64{x.ID, 999}); err == nil {
		t.Error("joined one that is not there")
	}
	if x = b.get(x.ID); x.State != StateNew { // all or none
		t.Errorf("x was joined with one that was refused: %+v", x)
	}
	b.want(a.ID, 1)
}

// One that another stands for brings that one back.
func TestJoinedSeenAgainBringsItsLeadBack(t *testing.T) {
	b := newJoinBed(t)
	a, x := b.see("a", "error", 1), b.see("x", "error", 1)
	if err := b.st.Join(a.ID, []int64{x.ID}); err != nil {
		t.Fatal(err)
	}
	if err := b.st.Resolve(a.ID); err != nil {
		t.Fatal(err)
	}
	b.clock += 60
	b.see("x", "error", 1)
	if a = b.get(a.ID); a.State != StateProposed || !a.Regression {
		t.Errorf("fixed, and the other seen: %+v", a)
	}
	if x = b.get(x.ID); x.State != StateJoined {
		t.Errorf("the other is %s", x.State)
	}
	// Rejected, both are under the rule, and stay so when parted.
	if err := b.st.Reject(a.ID, "no", false, 0); err != nil {
		t.Fatal(err)
	}
	if rules, _ := b.st.Rules(0); len(rules) != 1 || rules[0].Prints != 2 || !slices.Equal(rules[0].Variants, []string{"broken x"}) {
		t.Errorf("the rule: %+v", rules)
	}
	if _, err := b.st.Part(x.ID); err != nil {
		t.Fatal(err)
	}
	if x = b.get(x.ID); x.State != StateSuppressed || x.RuleID == 0 {
		t.Errorf("parted from a rejected one: %+v", x)
	}
}

// No error is left pointing at one that was deleted: it would be counted
// for nothing, and never shown.
func TestPruneTakesTheJoinedWithTheirLead(t *testing.T) {
	b := newJoinBed(t)
	a, x, c, y := b.see("a", "error", 1), b.see("x", "error", 1), b.see("c", "error", 1), b.see("y", "error", 1)
	// y was handled by hand once: it is kept, and c for its sake.
	b.st.ToManual(y.ID)
	b.st.db.Exec(`UPDATE incidents SET state=? WHERE id=?`, StateManual, y.ID)
	if err := b.st.Handle(y.ID, "did it"); err != nil {
		t.Fatal(err)
	}
	b.clock++
	b.see("y", "error", 1)
	for lead, id := range map[int64]int64{a.ID: x.ID, c.ID: y.ID} {
		if err := b.st.Join(lead, []int64{id}); err != nil {
			t.Fatal(err)
		}
		if err := b.st.Dismiss(lead); err != nil {
			t.Fatal(err)
		}
	}
	b.clock += 3 * 86400
	if gone, err := b.st.Prune(2); err != nil || gone != 2 {
		t.Fatalf("%d deleted, %v", gone, err)
	}
	for id, there := range map[int64]bool{a.ID: false, x.ID: false, c.ID: true, y.ID: true} {
		if _, err := b.st.Incident(id); (err == nil) != there {
			t.Errorf("#%d: %v", id, err)
		}
	}
	var days int
	b.st.db.QueryRow(`SELECT count(*) FROM incident_days WHERE incident_id IN (?,?)`, a.ID, x.ID).Scan(&days)
	if days != 0 {
		t.Errorf("%d days of deleted errors are left", days)
	}
}

func TestTrendsAndAnalyses(t *testing.T) {
	b := newJoinBed(t)
	often, once := b.see("often", "error", 1), b.see("once", "error", 50)
	for range 3 {
		b.clock += 86400
		b.see("often", "error", 2)
	}
	got, err := b.st.Trends([]string{StateNew}, 0, 7)
	if err != nil || len(got) != 2 || got[0].ID != often.ID || got[1].ID != once.ID {
		t.Fatalf("%+v, %v", got, err)
	}
	if !slices.Equal(got[0].Days, []int64{0, 0, 0, 1, 2, 2, 2}) || got[0].SeenDays != 4 || got[0].InPeriod != 7 {
		t.Errorf("often: %+v", got[0])
	}
	if got, _ = b.st.Trends([]string{StateNew}, 0, 2); len(got) != 1 {
		t.Errorf("in two days: %+v", got)
	}

	// A database from before the counts by the day starts with those by the
	// hour. Versions 6 and 7 had them no more than 5 did.
	for _, version := range []string{"5", "6", "7"} {
		b.st.db.Exec(`DELETE FROM incident_days`)
		b.st.db.Exec(`UPDATE incidents SET own_level='', own_first=0, own_last=0`)
		b.st.db.Exec(`PRAGMA user_version=` + version)
		var path string
		b.st.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path)
		b.st.Close()
		if b.st, err = Open(path); err != nil {
			t.Fatal(err)
		}
		b.want(often.ID, 7)
		var own int64
		if b.st.db.QueryRow(`SELECT own_last FROM incidents WHERE id=?`, often.ID).Scan(&own); own != b.get(often.ID).LastSeen || b.st.BackedUp == "" {
			t.Errorf("from version %s: own_last %d, copied to %q", version, own, b.st.BackedUp)
		}
		os.Remove(b.st.BackedUp) // the next is named by the same second
	}
	defer b.st.Close()

	id, err := b.st.AskAnalysis(b.src.ID, 7, []string{"errors", "manual"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.st.AskAnalysis(0, 7, []string{"errors"}, false); !errors.Is(err, ErrAnalysisBusy) {
		t.Errorf("a second one: %v", err)
	}
	a, err := b.st.BeginAnalysis("claude opus")
	if err != nil || a.ID != id || !slices.Equal(a.Views, []string{"errors", "manual"}) || a.State != AnalysisRunning {
		t.Fatalf("%+v, %v", a, err)
	}
	a.State, a.Findings = AnalysisDone, []Finding{{Kind: "persistent", Errors: []int64{often.ID}}}
	if err := b.st.EndAnalysis(a); err != nil {
		t.Fatal(err)
	}
	if a, err = b.st.Analysis(id); err != nil || a.State != AnalysisDone || len(a.Findings) != 1 || a.Findings[0].Errors[0] != often.ID {
		t.Errorf("%+v, %v", a, err)
	}
	// One stopped is not called done by the agent that ends after.
	id, _ = b.st.AskAnalysis(0, 7, []string{"errors"}, false)
	a, _ = b.st.BeginAnalysis("claude")
	if err := b.st.StopAnalysis(id, "stopped"); err != nil {
		t.Fatal(err)
	}
	a.State = AnalysisDone
	b.st.EndAnalysis(a)
	if a, _ = b.st.Analysis(id); a.State != AnalysisFailed || a.Error != "stopped" {
		t.Errorf("stopped: %+v", a)
	}
	// What was said of a source's errors goes with it, and nothing else:
	// not what was said of others, nor when it is deleted once more. One of
	// the ids has the other in it.
	ask := func(sources ...int64) int64 {
		t.Helper()
		id, err := b.st.AskAnalysis(0, 7, []string{"errors"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.st.BeginAnalysis("claude"); err != nil {
			t.Fatal(err)
		}
		if err := b.st.AnalysisOf(id, sources); err != nil {
			t.Fatal(err)
		}
		b.st.StopAnalysis(id, "stopped")
		if err := b.st.AnalysisOf(id, sources); !errors.Is(err, ErrState) {
			t.Errorf("one that ended is given errors: %v", err)
		}
		return id
	}
	both, other := ask(b.src.ID, 88), ask(b.src.ID*10+b.src.ID, 88)
	for range 2 {
		if err := b.st.DeleteSource(b.src.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := b.st.Analysis(both); err == nil {
			t.Error("one with errors of the source is left")
		}
		if _, err := b.st.Analysis(other); err != nil {
			t.Errorf("one with none of it: %v", err)
		}
	}
}

// Parted, or handed on, an error is as grave and as old as it is itself.
func TestPartGivesBackLevelAndTimes(t *testing.T) {
	b := newJoinBed(t)
	start := b.clock
	a := b.see("a", "warn", 1)
	b.clock += 86400
	x := b.see("x", "error", 1)
	b.clock += 5 * 86400
	y := b.see("y", "fatal", 1)
	is := func(what string, id int64, level string, first, last int64) {
		t.Helper()
		if inc := b.get(id); inc.Level != level || inc.FirstSeen != first || inc.LastSeen != last {
			t.Errorf("%s: %s, %d to %d; want %s, %d to %d", what, inc.Level, inc.FirstSeen, inc.LastSeen, level, first, last)
		}
	}
	for _, j := range [][2]int64{{x.ID, y.ID}, {a.ID, x.ID}} {
		if err := b.st.Join(j[0], []int64{j[1]}); err != nil {
			t.Fatal(err)
		}
	}
	is("a with both", a.ID, "fatal", start, start+6*86400)
	is("x, that handed y on", x.ID, "error", start+86400, start+86400)
	b.clock += 60
	b.see("x", "error", 1)
	b.st.Part(y.ID)
	is("a with x", a.ID, "error", start, b.clock)
	b.st.Part(x.ID)
	is("a alone", a.ID, "warn", start, start)
	is("x alone", x.ID, "error", start+86400, b.clock)
	if got, _ := b.st.Trends([]string{StateNew}, 0, 3); len(got) != 2 {
		t.Errorf("a is among those seen of late: %+v", got)
	}
}

// The trends are of one moment, also while errors are combined.
func TestTrendsWhileJoining(t *testing.T) {
	b := newJoinBed(t)
	a, x := b.see("a", "error", 5), b.see("x", "error", 3)
	stop, ended := make(chan bool), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				ended <- nil
				return
			default:
			}
			if err := b.st.Join(a.ID, []int64{x.ID}); err != nil {
				ended <- err
				return
			}
			if _, err := b.st.Part(x.ID); err != nil {
				ended <- err
				return
			}
		}
	}()
	for range 300 {
		got, err := b.st.Trends([]string{StateNew}, 0, 7)
		if err != nil {
			t.Fatal(err)
		}
		var sum int64
		for _, x := range got {
			if sum += x.InPeriod; x.InPeriod != x.Count {
				t.Fatalf("#%d: %d in the period, %d in all", x.ID, x.InPeriod, x.Count)
			}
		}
		if sum != 8 {
			t.Fatalf("%d in all", sum)
		}
	}
	close(stop)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

// A triage begun before errors were combined, or parted, is not of what
// they are now: it neither moves the error nor lets auto mode have it.
func TestOldTriageIsNotOfTheCombined(t *testing.T) {
	b := newJoinBed(t)
	a, x := b.see("a", "error", 1), b.see("x", "error", 1)
	late := func(what string, was Incident) {
		t.Helper()
		if err := b.st.Triaged(a.ID, was.Gen, StateProposed, "code_bug", "t", "r", "", "", 0); err != nil {
			t.Fatal(err)
		}
		if got := b.get(a.ID); got.State != StateNew || got.Verdict != "" || !b.st.Held(a.ID) {
			t.Errorf("%s: %+v", what, got)
		}
	}
	if err := b.st.Join(a.ID, []int64{x.ID}); err != nil {
		t.Fatal(err)
	}
	late("combined", a)
	was := b.get(a.ID)
	if _, err := b.st.Part(x.ID); err != nil {
		t.Fatal(err)
	}
	late("parted", was)
}

func (b *joinBed) joinFound(ids []int64, was map[int64]Incident) (lead int64, others []int64, err error) {
	err = b.st.tx(func(tx *sql.Tx) (err error) { lead, others, err = joinFound(tx, ids, was); return })
	return
}

func (b *joinBed) raise(was Incident, why string) (done bool, err error) {
	err = b.st.tx(func(tx *sql.Tx) (err error) { done, err = raise(tx, was, why); return })
	return
}

// With no person looking, only errors that wait for one are combined, and
// none that a person separated, or that would leave its list.
func TestJoinFound(t *testing.T) {
	b := newJoinBed(t)
	put := func(f, state string) int64 {
		t.Helper()
		id := b.see(f, "error", 1).ID
		if _, err := b.st.db.Exec(`UPDATE incidents SET state=?, notified=1 WHERE id=?`, state, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	read := func(ids ...int64) map[int64]Incident {
		was := map[int64]Incident{}
		for _, id := range ids {
			was[id], _ = b.st.Incident(id)
		}
		return was
	}
	is := func(what string, was map[int64]Incident, ids []int64, lead int64, others ...int64) {
		t.Helper()
		if was == nil {
			was = read(ids...)
		}
		l, o, err := b.joinFound(ids, was)
		if err != nil || l != lead || !slices.Equal(o, others) {
			t.Fatalf("%s: %d %v %v, want %d %v", what, l, o, err, lead, others)
		}
	}
	sent, other, fresh, gone := put("sent", StateSent), put("other", StateOther), put("fresh", StateNew), put("gone", StateDismissed)
	a, x, y, z := put("a", StateManual), put("x", StateProposed), put("y", StateFailed), put("z", StateManual)
	is("not waiting", nil, []int64{sent, other, fresh, gone, a, 999}, 0)
	is("in two lists", nil, []int64{a, x}, 0)
	is("not read", map[int64]Incident{}, []int64{x, y}, 0)
	// Moved by a person while the agent worked.
	was := read(x, y)
	if err := b.st.ToManual(x); err != nil {
		t.Fatal(err)
	}
	is("moved", was, []int64{y, x}, 0)
	b.st.SetState(x, StateProposed, StateManual)
	is("moved and back", was, []int64{y, x}, 0)

	// Sent, and the sending taken back: to be looked at by hand.
	was = read(x, y)
	if _, err := b.st.Approve(x, Dispatch{Repo: "api"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.st.TakeBack(x); err != nil || b.get(x).State != StateProposed {
		t.Fatal(err)
	}
	is("taken back", was, []int64{y, x}, 0)

	is("two lists", nil, []int64{other, a, x, a, y, z}, a, z)
	is("the rest", nil, []int64{a, x, y}, x, y)
	b.st.Part(y)
	is("separated", nil, []int64{x, y}, 0)
	// One that stands for others keeps them.
	n, m, k := put("n", StateManual), put("m", StateManual), put("k", StateManual)
	is("into the one with others", nil, []int64{n, a}, a, n)
	if err := b.st.Join(m, []int64{k}); err != nil {
		t.Fatal(err)
	}
	is("both have others", nil, []int64{a, m}, 0)
	// Combined by a person while the agent worked.
	q, r, u := put("q", StateManual), put("r", StateManual), put("u", StateManual)
	was = read(q, r)
	b.st.Join(q, []int64{u})
	is("combined meanwhile", was, []int64{r, q}, 0)
	// Of another source.
	id, _ := b.st.SaveSource(Source{Name: "test", Kind: "file", URL: "/elsewhere", MinLevel: "error"})
	b.src, _ = b.st.Source(id)
	is("two sources", nil, []int64{r, put("far", StateManual)}, 0)
}

// One no one was told of is told of as the one it is combined into,
// whichever of the two it is, and whatever auto mode would have done.
func TestJoinFoundTells(t *testing.T) {
	for _, first := range []bool{true, false} {
		b := newJoinBed(t)
		told, untold := b.see("a", "error", 1).ID, b.see("x", "error", 1).ID
		b.st.db.Exec(`UPDATE incidents SET state=?, verdict='code_bug', notified=(id=?)`, StateProposed, told)
		ids := []int64{told, untold}
		if first {
			slices.Reverse(ids)
		}
		lead, _, err := b.joinFound(ids, map[int64]Incident{told: b.get(told), untold: b.get(untold)})
		if err != nil || lead != ids[0] {
			t.Fatal(lead, err)
		}
		b.st.NoticeWaitingErrors(true)
		if n, _ := b.st.Notices(9); len(n) != 1 || n[0].IncidentID != lead || n[0].Kind != NoticeWaiting {
			t.Errorf("told of: %+v", n)
		}
	}
}

// A regression under another error keeps auto mode from it, also when it
// is triaged anew, until it is taken out or the two are fixed.
func TestCombinedRegressionIsKept(t *testing.T) {
	b := newJoinBed(t)
	b.src.Auto, b.src.Repo = true, "api"
	b.st.SaveSource(b.src)
	b.src, _ = b.st.Source(b.src.ID)
	a, x := b.see("a", "error", 1).ID, b.see("x", "error", 1).ID
	b.st.db.Exec(`UPDATE incidents SET state=?, verdict='code_bug'`, StateProposed)
	b.st.db.Exec(`UPDATE incidents SET regression=1 WHERE id=?`, x)
	if err := b.st.Join(a, []int64{x}); err != nil {
		t.Fatal(err)
	}
	auto := func(want int) {
		t.Helper()
		b.st.SetState(a, StateNew, StateProposed)
		if err := b.st.Triaged(a, b.get(a).Gen, StateProposed, "code_bug", "t", "r", "", "", 0); err != nil {
			t.Fatal(err)
		}
		if got, err := b.st.AutoCandidates(false, 9, Incident{}); err != nil || len(got) != want {
			t.Errorf("auto mode may take %d, %v", len(got), err)
		}
	}
	if auto(0); !b.get(a).Regression {
		t.Error("the mark is gone")
	}
	b.st.db.Exec(`UPDATE incidents SET state=? WHERE id=?`, StateMerged, a)
	if b.get(a).Regression {
		t.Error("fixed, and still a regression")
	}
	b.st.db.Exec(`UPDATE incidents SET state=? WHERE id=?`, StateProposed, a)
	b.st.Part(x)
	if auto(1); b.get(a).Regression || !b.get(x).Regression {
		t.Error("separated, the mark is not where it was")
	}
	// Fixed, then moved to those handled by hand: what the other did before
	// the fix counts no more, but is the other's still when separated.
	if err := b.st.Join(a, []int64{x}); err != nil || !b.get(a).Regression {
		t.Fatal("not a regression again", err)
	}
	if err := b.st.Resolve(a); err != nil {
		t.Fatal(err)
	}
	if err := b.st.Handle(a, "n"); err != nil || b.get(a).Regression {
		t.Fatal("handled, and a regression", err)
	}
	b.clock += 60
	b.see("x", "error", 1)
	if got := b.get(a); got.State != StateManual || got.Regression {
		t.Errorf("back as %s, regression %v", got.State, got.Regression)
	}
	if _, err := b.st.Part(x); err != nil || !b.get(x).Regression {
		t.Error("separated, the mark is lost", err)
	}
	if err := b.st.Join(a, []int64{x}); err != nil || !b.get(a).Regression {
		t.Error("combined anew, the mark does not count", err)
	}
}

func TestRaiseOnce(t *testing.T) {
	b := newJoinBed(t)
	id := b.see("a", "error", 1).ID
	set := func(state string) {
		b.st.db.Exec(`UPDATE incidents SET state=?, reason='noise', notified=1 WHERE id=?`, state, id)
	}
	for _, st := range []string{StateDismissed, StateSuppressed, StateManual} {
		set(st)
		if done, err := b.raise(b.get(id), "w"); done || err != nil || b.get(id).State != st {
			t.Errorf("%s: %v %v", st, done, err)
		}
	}
	// Triage judged it while the agent worked.
	b.st.db.Exec(`UPDATE incidents SET state=? WHERE id=?`, StateNew, id)
	new := b.get(id)
	if err := b.st.Triaged(id, new.Gen, StateOther, "operational", "t", "r", "", "", 0); err != nil || b.get(id).State != StateOther {
		t.Fatal(err)
	}
	if done, _ := b.raise(new, "w"); done {
		t.Error("a verdict the analysis did not see is overruled")
	}
	set(StateOther)
	was := b.get(id)
	b.st.db.Exec(`UPDATE incidents SET gen=gen+1`)
	if done, _ := b.raise(was, "w"); done {
		t.Error("brought back though it changed since")
	}
	if done, err := b.raise(b.get(id), "It grows."); !done || err != nil {
		t.Fatal(done, err)
	}
	if inc := b.get(id); inc.State != StateProposed || inc.Reason != "It grows.\n\nJudged before: noise" || !b.st.Held(id) {
		t.Errorf("%+v", inc)
	}
	b.st.NoticeWaitingErrors(true)
	if n, _ := b.st.Notices(9); len(n) != 1 {
		t.Errorf("told of: %+v", n)
	}
	set(StateOther)
	if done, _ := b.raise(b.get(id), "again"); done {
		t.Error("brought back twice")
	}
}

// What a page did not show is not decided with what it did.
func TestRejectOnlyWhatWasSeen(t *testing.T) {
	b := newJoinBed(t)
	b.see("r", "error", 1)
	a, x := b.see("a", "error", 1), b.see("x", "error", 1)
	rule := func() int64 {
		b.st.Reject(b.see("r", "error", 1).ID, "", false, 0)
		rules, _ := b.st.Rules(0)
		return rules[0].ID
	}()
	if err := b.st.Join(a.ID, []int64{x.ID}); err != nil {
		t.Fatal(err)
	}
	for _, gen := range []int64{a.Gen, GenUnknown} {
		if err := b.st.RejectSeen(a.ID, gen, "no", true, 0); !errors.Is(err, ErrState) {
			t.Errorf("rejected from an old page: %v", err)
		}
		if err := b.st.AddToRuleSeen(a.ID, gen, rule); !errors.Is(err, ErrState) {
			t.Errorf("put under the rule from an old page: %v", err)
		}
		if done, err := b.st.RejectMany([]int64{a.ID}, map[int64]int64{a.ID: gen}, "no", false, 0); done != 0 || err != nil {
			t.Errorf("rejected from an old list: %d %v", done, err)
		}
	}
	if done, _ := b.st.RejectMany([]int64{a.ID}, nil, "no", false, 0); done != 0 || b.get(a.ID).State != StateNew || b.get(x.ID).State != StateJoined {
		t.Error("rejected from a list that did not say")
	}
	if err := b.st.RejectSeen(a.ID, b.get(a.ID).Gen, "no", false, 0); err != nil || b.get(a.ID).State != StateSuppressed {
		t.Errorf("not rejected as it is: %v", err)
	}
}

// What an analysis does and the word of it are written together.
func TestActingIsWrittenWithTheResult(t *testing.T) {
	b := newJoinBed(t)
	x, y, z := b.see("x", "error", 1).ID, b.see("y", "error", 1).ID, b.see("z", "error", 1).ID
	b.st.db.Exec(`UPDATE incidents SET state=CASE id WHEN ? THEN ? ELSE ? END`, z, StateOther, StateProposed)
	id, _ := b.st.AskAnalysis(0, 7, []string{"errors"}, true)
	a, err := b.st.BeginAnalysis("claude")
	if err != nil {
		t.Fatal(err)
	}
	a.State = AnalysisDone
	a.Findings = []Finding{{Kind: FindingSameCause, Title: "one", Errors: []int64{x, y}}, {Kind: FindingMisplaced, Title: "two", Errors: []int64{z}}}
	may := Leave{Combine: true, Raise: true, Was: map[int64]Incident{x: b.get(x), y: b.get(y), z: b.get(z)}}
	if _, err := b.st.db.Exec(`CREATE TRIGGER fails BEFORE UPDATE OF findings ON analyses BEGIN SELECT RAISE(ABORT,'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := b.st.EndAnalysisActing(a, may); err == nil {
		t.Fatal("it did not fail")
	}
	if b.get(y).State != StateProposed || b.get(z).State != StateOther || a.Findings[0].Combined != nil || a.Findings[1].Raised != nil {
		t.Error("something was done that is not written down")
	}
	b.st.db.Exec(`DROP TRIGGER fails`)
	if err := b.st.EndAnalysisActing(a, may); err != nil {
		t.Fatal(err)
	}
	got, _ := b.st.Analysis(id)
	if b.get(y).State != StateJoined || b.get(z).State != StateProposed || got.Findings[0].Into != x || !slices.Equal(got.Findings[1].Raised, []int64{z}) {
		t.Errorf("%+v", got)
	}
}

// What auto mode approved and has not sent goes back when another error is
// combined into it: its task does not name that one.
func TestJoinRecallsAuto(t *testing.T) {
	b := newJoinBed(t)
	b.src.Auto, b.src.Repo = true, "api"
	b.st.SaveSource(b.src)
	b.src, _ = b.st.Source(b.src.ID)
	b.st.SetSetting(KeyAutoMode, "on")
	a, x := b.see("a", "error", 1).ID, b.see("x", "error", 1).ID
	b.st.db.Exec(`UPDATE incidents SET state=?, verdict='code_bug'`, StateProposed)
	d, err := b.st.Approve(a, Dispatch{Repo: "api", Actor: "auto"}, &Auto{SourceVersion: b.src.Version, Gen: b.get(a).Gen, MaxOpen: 9, PerHour: 9})
	if err != nil || b.get(a).State != StateApproved {
		t.Fatal(err)
	}
	if err := b.st.Join(a, []int64{x}); err != nil {
		t.Fatal(err)
	}
	if err := b.st.Request(d.ID, 9, 9); err == nil {
		t.Error("the old task is sent")
	}
	if left, _ := b.st.Dispatches(a); len(left) != 0 || b.get(a).State != StateProposed || !b.st.Held(a) {
		t.Errorf("%+v, %s", left, b.get(a).State)
	}
	if got, _ := b.st.AutoCandidates(false, 9, Incident{}); len(got) != 0 {
		t.Error("auto mode may take it again")
	}
}

// One parted from a group whose task auto mode has yet to send is not
// fixed with it: the task goes back. What a person approved stays.
func TestPartRecallsAuto(t *testing.T) {
	for _, actor := range []string{"auto", "user"} {
		b := newJoinBed(t)
		b.src.Auto, b.src.Repo = true, "api"
		b.st.SaveSource(b.src)
		b.src, _ = b.st.Source(b.src.ID)
		b.st.SetSetting(KeyAutoMode, "on")
		a, x := b.see("a", "error", 1).ID, b.see("x", "error", 1).ID
		if err := b.st.Join(a, []int64{x}); err != nil {
			t.Fatal(err)
		}
		// As after a new triage of the two.
		b.st.db.Exec(`UPDATE incidents SET state=?, verdict='code_bug', held=0 WHERE id=?`, StateProposed, a)
		var auto *Auto
		if actor == "auto" {
			auto = &Auto{SourceVersion: b.src.Version, Gen: b.get(a).Gen, MaxOpen: 9, PerHour: 9}
		}
		d, err := b.st.Approve(a, Dispatch{Repo: "api", Actor: actor}, auto)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.st.Part(x); err != nil {
			t.Fatal(err)
		}
		err = b.st.Request(d.ID, 9, 9)
		if actor == "user" {
			if err != nil {
				t.Errorf("what a person approved is not sent: %v", err)
			}
			continue
		}
		if err == nil {
			t.Error("the old task is sent")
		}
		if left, _ := b.st.Dispatches(a); len(left) != 0 || b.get(a).State != StateProposed || !b.st.Held(a) {
			t.Errorf("%+v, %s", left, b.get(a).State)
		}
	}
}

// Those that one stands for since the page was made are not moved with it.
func TestJoinOnlyWhatWasSeen(t *testing.T) {
	b := newJoinBed(t)
	a, x, y, z := b.see("a", "error", 1), b.see("x", "error", 1), b.see("y", "error", 1), b.see("z", "error", 1)
	gens := map[int64]int64{a.ID: a.Gen, x.ID: x.Gen, z.ID: z.Gen}
	if err := b.st.Join(x.ID, []int64{y.ID}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		lead   int64
		others []int64
		gens   map[int64]int64
	}{{a.ID, []int64{z.ID, x.ID}, gens}, {x.ID, []int64{z.ID}, gens}, {a.ID, []int64{x.ID}, nil}} {
		if err := b.st.JoinSeen(c.lead, c.others, c.gens); !errors.Is(err, ErrJoinState) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if b.get(z.ID).State != StateNew || b.get(x.ID).State != StateNew || b.get(y.ID).JoinedTo != x.ID {
		t.Error("some were moved")
	}
	b.want(a.ID, 1)
	gens[x.ID] = b.get(x.ID).Gen
	if err := b.st.JoinSeen(a.ID, []int64{z.ID, x.ID}, gens); err != nil {
		t.Fatal(err)
	}
	b.want(a.ID, 4)
}
