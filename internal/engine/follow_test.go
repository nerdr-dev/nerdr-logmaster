package engine

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// sentTo has an error approved and taken by a tab, with a pull request in
// each repo, in the states given.
func sentTo(t *testing.T, e *Engine, nd *fakeNerdr, src store.Source, repos string, states map[string]string) (store.Incident, func(map[string]string)) {
	t.Helper()
	inc := proposed(t, e, src)
	if err := e.Approve(inc.ID, "user", "", repos); err != nil {
		t.Fatal(err)
	}
	e.Tick(context.Background())
	ds, _ := e.Store.Dispatches(inc.ID)
	show := func(states map[string]string) {
		tab := nerdr.Tab{ID: "t1"}
		for repo, state := range states {
			tab.Branches = append(tab.Branches, nerdr.Branch{Repo: repo, Branch: ds[len(ds)-1].Branch, PRURL: "https://github.com/acme/" + repo + "/pull/7", PRState: state})
		}
		nd.tabs = []nerdr.Tab{tab}
		e.HandleEvent(context.Background(), nerdr.Event{Event: "tab", Tab: &tab})
	}
	show(states)
	return inc, show
}

// readTo has the logs of a source read up to a time from now.
func readTo(t *testing.T, e *Engine, id int64, in time.Duration, gap bool) {
	t.Helper()
	src, _ := e.Store.Source(id)
	next := src.Cursor + "x"
	to := int64(0)
	if in != 0 {
		to = time.Now().Add(in).Unix()
	}
	read := store.Read{To: to}
	if gap {
		read.GapTo = time.Now().Unix()
	}
	if err := e.Store.RecordRead(src, nil, &next, e.cooldown(), read); err != nil {
		t.Fatal(err)
	}
}

func TestMergedIsWatchedUntilQuiet(t *testing.T) {
	e, _, nd, src := setup(t)
	e.Store.SetSetting(KeyFixedWhen, store.FixedWhenQuiet)
	_, show := sentTo(t, e, nd, src, "", map[string]string{"api": "open"})
	show(map[string]string{"api": "merged"})
	inc := one(t, e, store.StateWatching)
	if inc.MergedAt == 0 {
		t.Fatal("no time of the merge")
	}
	still := func(why string) {
		t.Helper()
		e.confirmFixed()
		if got, _ := e.Store.Incident(inc.ID); got.State != store.StateWatching {
			t.Fatalf("%s: %s", why, got.State)
		}
	}
	still("nothing read")
	readTo(t, e, src.ID, 23*time.Hour, false)
	still("the cooldown is not over")
	readTo(t, e, src.ID, 24*time.Hour-5*time.Second, false)
	still("the last seconds are not read")
	readTo(t, e, src.ID, 0, false)
	still("read, with more left")
	readTo(t, e, src.ID, 24*time.Hour+5*time.Second, false)
	e.confirmFixed()
	one(t, e, store.StateMerged)
}

// inDB sets times in the last setup's database to some time ago.
func inDB(t *testing.T, q string, ago time.Duration) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+setupDB+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q, time.Now().Add(-ago).Unix()); err != nil {
		t.Fatal(err)
	}
}

// What was passed over may have had the error in it: it is waited for as
// much longer, and all over again when it is not known where it was read.
func TestWatchedPastAGap(t *testing.T) {
	start := func() (*Engine, store.Source, func() int64) {
		e, _, nd, src := setup(t)
		e.Store.SetSetting(KeyFixedWhen, store.FixedWhenQuiet)
		sentTo(t, e, nd, src, "", map[string]string{"api": "merged"})
		// Merged and last seen two days ago.
		inDB(t, `UPDATE incidents SET merged_at=?1, last_seen=?1`, 48*time.Hour)
		return e, src, func() int64 { // hours still to wait
			e.confirmFixed()
			got := one(t, e, store.StateWatching)
			return (e.QuietAt(got) - time.Now().Unix() + 1800) / 3600
		}
	}
	// Down from an hour after the merge, and then read from now.
	e, src, left := start()
	readTo(t, e, src.ID, -47*time.Hour, false)
	src, _ = e.Store.Source(src.ID)
	if err := e.Store.SetCursor(src, "now"); err != nil {
		t.Fatal(err)
	}
	readTo(t, e, src.ID, time.Second, false)
	if h := left(); h != 23 {
		t.Errorf("after a jump: %d hours left", h)
	}
	readTo(t, e, src.ID, 24*time.Hour, false)
	e.confirmFixed()
	one(t, e, store.StateMerged)

	// A log rotated costs what was not read of it, not the whole wait.
	e, src, _ = start()
	readTo(t, e, src.ID, -25*time.Hour, false)
	readTo(t, e, src.ID, -time.Minute, false)
	readTo(t, e, src.ID, time.Second, true)
	e.confirmFixed()
	one(t, e, store.StateMerged)

	// Read from another place: nothing is known of the time before.
	e, src, left = start()
	readTo(t, e, src.ID, -47*time.Hour, false)
	src, _ = e.Store.Source(src.ID)
	src.URL = "/elsewhere"
	if _, err := e.Store.SaveSource(src); err != nil {
		t.Fatal(err)
	}
	readTo(t, e, src.ID, time.Second, true)
	if h := left(); h != 24 {
		t.Errorf("after another address: %d hours left", h)
	}
}

// The same through the engine: a file rotated away while it was not read,
// a jump, and a first poll.
func TestPollTellsOfGaps(t *testing.T) {
	ctx := context.Background()
	for _, how := range []string{"read on", "rotated", "jump", "first"} {
		e, _, nd, src := setup(t)
		e.Store.SetSetting(KeyFixedWhen, store.FixedWhenQuiet)
		p := filepath.Join(t.TempDir(), "app.log")
		os.WriteFile(p, []byte("INFO started\n"), 0o644)
		src.URL = p
		if _, err := e.Store.SaveSource(src); err != nil {
			t.Fatal(err)
		}
		poll := func() {
			t.Helper()
			src, _ = e.Store.Source(src.ID)
			if err := e.Poll(ctx, src); err != nil {
				t.Fatal(err)
			}
		}
		if how != "first" {
			poll()
		}
		src, _ = e.Store.Source(src.ID)
		inc, _ := sentTo(t, e, nd, src, "", map[string]string{"api": "merged"})
		inDB(t, `UPDATE incidents SET merged_at=?1, last_seen=?1`, 48*time.Hour)
		inDB(t, `UPDATE sources SET read_to=?1 WHERE read_to>0`, 47*time.Hour)
		f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString("INFO the last line, which may be lost\n")
		f.Close()
		switch how {
		case "rotated":
			os.Remove(p)
			os.WriteFile(p, []byte("INFO new\n"), 0o644)
		case "jump":
			if err := e.JumpToNow(src.ID); err != nil {
				t.Fatal(err)
			}
		}
		poll()
		e.confirmFixed()
		want := store.StateWatching
		if how == "read on" {
			want = store.StateMerged
		}
		if got, _ := e.Store.Incident(inc.ID); got.State != want {
			t.Errorf("%s: %s", how, got.State)
		}
	}
}

func TestSeenWhileWatched(t *testing.T) {
	e, _, nd, src := setup(t)
	e.Store.SetSetting(KeyFixedWhen, store.FixedWhenQuiet)
	first, _ := sentTo(t, e, nd, src, "", map[string]string{"api": "merged"})
	samples, _ := e.Store.Samples(first.ID)
	seen := func(in time.Duration) {
		e.Ingest(src, []logs.Entry{{Time: time.Now().Add(in), Line: samples[0].Text, Service: "api"}})
	}
	// Before it is rolled out: watched on, and for longer.
	before := e.QuietAt(one(t, e, store.StateWatching))
	seen(time.Hour)
	if after := e.QuietAt(one(t, e, store.StateWatching)); after < before+3500 {
		t.Errorf("quiet at %d, was %d", after, before)
	}
	seen(25 * time.Hour)
	if inc := one(t, e, store.StateProposed); !inc.Regression {
		t.Error("not a regression")
	}
}

func TestWatchedIsFixedBySettingOrPerson(t *testing.T) {
	for _, person := range []bool{false, true} {
		e, _, nd, src := setup(t)
		e.Store.SetSetting(KeyFixedWhen, store.FixedWhenQuiet)
		sentTo(t, e, nd, src, "", map[string]string{"api": "merged"})
		inc := one(t, e, store.StateWatching)
		if person {
			if err := e.Store.Confirm(inc.ID, inc.MergedAt-1); err != store.ErrState {
				t.Fatalf("of another merge: %v", err)
			}
			if err := e.Store.Confirm(inc.ID, inc.MergedAt); err != nil {
				t.Fatal(err)
			}
		} else {
			e.Store.SetSetting(KeyFixedWhen, store.FixedAtMerge)
			e.confirmFixed()
		}
		if now := one(t, e, store.StateMerged); now.MergedAt != inc.MergedAt {
			t.Error("the time of the merge was changed")
		}
	}
}

func TestMergedAfterTheTabIsClosed(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, repos string
		at          map[string]string // as the tab was closed
		says        map[string]string // GitHub, after
		state       string
		follows     bool
	}{
		{"merged", "", map[string]string{"api": "open"}, map[string]string{"api": "merged"}, store.StateMerged, false},
		{"open", "", map[string]string{"api": "open"}, map[string]string{"api": "open"}, store.StateClosed, true},
		{"given up", "", map[string]string{"api": "open"}, map[string]string{"api": "closed"}, store.StateClosed, false},
		{"no answer", "", map[string]string{"api": "open"}, nil, store.StateClosed, true},
		{"one of two", "api, web", map[string]string{"api": "merged", "web": "open"}, map[string]string{"web": "open"}, store.StateClosed, true},
		{"both", "api, web", map[string]string{"api": "merged", "web": "open"}, map[string]string{"web": "merged"}, store.StateMerged, false},
		{"one unseen", "api, web", map[string]string{"api": "open"}, map[string]string{"api": "merged"}, store.StateClosed, false},
		{"other given up", "api, web", map[string]string{"api": "open", "web": "open"}, map[string]string{"api": "merged", "web": "closed"}, store.StateMerged, false},
	} {
		e, _, nd, src := setup(t)
		inc, _ := sentTo(t, e, nd, src, c.repos, c.at)
		asked := 0
		e.PullState = func(_ context.Context, url string) (string, error) {
			asked++
			for repo, state := range c.says {
				if url == "https://github.com/acme/"+repo+"/pull/7" {
					return state, nil
				}
			}
			return "", errors.New("no answer")
		}
		e.follow(ctx)
		if asked != 0 {
			t.Errorf("%s: asked while the tab is there", c.name)
		}
		e.HandleEvent(ctx, nerdr.Event{Event: "tab_closed", TabID: "t1"})
		one(t, e, store.StateClosed)
		e.follow(ctx)
		one(t, e, c.state)
		ds, _ := e.Store.Dispatches(inc.ID)
		if e.Follows(ds[0]) != c.follows {
			t.Errorf("%s: followed on: %v", c.name, !c.follows)
		}
		if c.name == "other given up" && ds[0].Error == "" {
			t.Error("the one closed is not told of")
		}
		n := asked
		e.follow(ctx)
		if asked != n {
			t.Errorf("%s: asked again at once", c.name)
		}
	}
}

// What a person has decided since stands, and so does a newer try.
func TestLateMergeLeavesWhatWasDecided(t *testing.T) {
	ctx := context.Background()
	for _, again := range []bool{false, true} {
		e, _, nd, src := setup(t)
		inc, _ := sentTo(t, e, nd, src, "", map[string]string{"api": "open"})
		e.HandleEvent(ctx, nerdr.Event{Event: "tab_closed", TabID: "t1"})
		want := store.StateDismissed
		e.PullState = func(context.Context, string) (string, error) {
			// Decided on while GitHub was asked.
			var err error
			if again {
				want = store.StateApproved
				err = e.Approve(inc.ID, "user", "", "")
			} else {
				err = e.Store.Dismiss(inc.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			return "merged", nil
		}
		e.follow(ctx)
		one(t, e, want)
	}
}

// In nerdr a branch with no pull request is a repo nothing was done in;
// a task folder has not said whether one is to come.
func TestSettled(t *testing.T) {
	d := store.Dispatch{Repo: "api,web", PRs: "api\thttps://github.com/acme/api/pull/7\topen\t"}
	for _, c := range []struct {
		folder, seen string
		want         bool
	}{{"/nerdr", "api,web", true}, {"/nerdr", "api", false}, {"/nerdr", "", false}, {nerdr.FilesPrefix + "/tasks", "api,web", false}} {
		d.Folder, d.Seen = c.folder, c.seen
		if settled(d) != c.want {
			t.Errorf("%+v", c)
		}
	}
}

// Loki far behind is read from as far back as the source is set to: what
// is read from there on counts, and only what is passed over does not.
func TestWatchedPastWhatIsTooFarBehind(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":{"resultType":"streams","result":[]}}`))
	}))
	defer srv.Close()
	e, _, nd, src := setup(t)
	e.Store.SetSetting(KeyFixedWhen, store.FixedWhenQuiet)
	sentTo(t, e, nd, src, "", map[string]string{"api": "merged"})
	src.Kind, src.URL, src.Query, src.MaxBehindHours = "loki", srv.URL, `{app="a"}`, 12
	if _, err := e.Store.SaveSource(src); err != nil {
		t.Fatal(err)
	}
	inDB(t, `UPDATE incidents SET merged_at=?1, last_seen=?1`, 26*time.Hour)
	inDB(t, `UPDATE sources SET read_to=?1, cursor=(?1||'000000000')`, 24*time.Hour)
	src, _ = e.Store.Source(src.ID)
	if err := e.Poll(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	e.confirmFixed()
	// Two hours read, twelve passed over, twelve read: ten to go.
	if left := e.QuietAt(one(t, e, store.StateWatching)) - time.Now().Unix(); left < 10*3600-60 || left > 10*3600+60 {
		t.Errorf("%d seconds left, want ten hours", left)
	}
}
