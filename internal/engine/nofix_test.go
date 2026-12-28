package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// approvedTo approves the one error there is and gives its attempt, as nerdr
// was asked for it.
func approvedTo(t *testing.T, e *Engine, id int64) store.Dispatch {
	t.Helper()
	if err := e.Approve(id, "user", "", "api"); err != nil {
		t.Fatal(err)
	}
	e.dispatch(context.Background())
	ds, _ := e.Store.Dispatches(id)
	return ds[len(ds)-1]
}

// tabSays has nerdr tell of the tab of d with a status line.
func tabSays(e *Engine, d store.Dispatch, status, prState string) {
	b := nerdr.Branch{Repo: "api", Branch: d.Branch, PRState: prState}
	if prState != "" {
		b.PRURL = "https://example.test/pull/1"
	}
	e.HandleEvent(context.Background(), nerdr.Event{Event: "tab", Tab: &nerdr.Tab{ID: "t1", Status: status, Branches: []nerdr.Branch{b},
		Agents: []nerdr.Agent{{ID: "t1", State: "done"}}}})
}

func TestFindingFromNerdr(t *testing.T) {
	for name, c := range map[string]struct{ status, pr, state, verdict, kept string }{
		"not a bug":     {"Not a bug: the card was declined, password=hunter2", "", store.StateOther, triage.NotAnError, "the card was declined"},
		"other case":    {"not a BUG:  expected", "", store.StateOther, triage.NotAnError, "expected"},
		"manual":        {"Manual action: renew the certificate", "", store.StateManual, triage.Operational, "renew the certificate"},
		"closed pr":     {"Not a bug: expected", "closed", store.StateOther, triage.NotAnError, "expected"},
		"open pr":       {"Not a bug: expected", "open", store.StateSent, triage.CodeBug, "Not a bug: expected"},
		"merged pr":     {"Not a bug: expected", "merged", store.StateMerged, triage.CodeBug, "Not a bug: expected"},
		"no cause":      {"Not a bug:", "", store.StateSent, triage.CodeBug, "Not a bug:"},
		"only progress": {"Looking for the cause", "", store.StateSent, triage.CodeBug, "Looking for the cause"},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, nd, src := setup(t)
			e.Store.SetSetting(KeyNerdrReview, "1")
			d := approvedTo(t, e, proposed(t, e, src).ID)
			tabSays(e, d, c.status, c.pr)
			inc := one(t, e, c.state)
			ds, _ := e.Store.Dispatches(inc.ID)
			if inc.Verdict != c.verdict || !strings.Contains(ds[0].Status, c.kept) || strings.Contains(ds[0].Status, "hunter2") {
				t.Fatalf("verdict %q, status %q", inc.Verdict, ds[0].Status)
			}
			ended := c.state == store.StateOther || c.state == store.StateManual
			if ended != (ds[0].State == store.DispatchNoFix) {
				t.Fatalf("attempt is %s", ds[0].State)
			}
			if ended && nd.reviews != 0 {
				t.Error("asked for a review of nothing")
			}
			if !ended {
				return
			}
			// The tab goes, and the error is where it was put.
			e.HandleEvent(context.Background(), nerdr.Event{Event: "tab_closed", TabID: "t1"})
			one(t, e, c.state)
		})
	}
}

// Told of by the state it was given, and known to the next attempt, with
// the agent's words among the data.
func TestFindingIsToldOf(t *testing.T) {
	e, _, _, src := setup(t)
	inc := proposed(t, e, src)
	first := approvedTo(t, e, inc.ID)
	if !strings.Contains(first.Task, `nerdr status "Not a bug:`) {
		t.Fatal("the agent is not asked for its finding")
	}
	e.Store.DropNotices(KeyNotifyURL)
	tabSays(e, first, "Manual action: renew the certificate", "")
	if err := e.Store.NoticeWaitingErrors(false); err != nil {
		t.Fatal(err)
	}
	if ns, _ := e.Store.Notices(10); len(ns) != 1 || ns[0].Kind != store.NoticeManual {
		t.Fatalf("notices: %+v", ns)
	}
	head, data, _ := strings.Cut(approvedTo(t, e, inc.ID).Task, "<<< LOGDATA-")
	if !strings.Contains(head, "no code change was needed") || strings.Contains(head, "renew the") || !strings.Contains(data, "Finding of attempt 1: renew the certificate") {
		t.Fatalf("the next attempt does not know: %s\n%s", head, data)
	}
	// An old picture of the first tab does not end the second attempt.
	tabSays(e, first, "Manual action: renew the certificate", "")
	one(t, e, store.StateSent, store.StateApproved)
}

// A tab closed without a finding leaves its last words.
func TestLastStatusIsKept(t *testing.T) {
	e, _, _, src := setup(t)
	d := approvedTo(t, e, proposed(t, e, src).ID)
	tabSays(e, d, "This is no bug, I think", "")
	tabSays(e, d, "", "")
	e.HandleEvent(context.Background(), nerdr.Event{Event: "tab_closed", TabID: "t1"})
	inc := one(t, e, store.StateClosed)
	if ds, _ := e.Store.Dispatches(inc.ID); ds[0].Status != "This is no bug, I think" {
		t.Fatalf("%q", ds[0].Status)
	}
}

func TestFindingFromTaskFolder(t *testing.T) {
	for state, want := range map[string]string{"not_a_bug": store.StateOther, "manual_action": store.StateManual} {
		e, _, _, src := setup(t)
		ctx, dir := context.Background(), t.TempDir()
		f := nerdr.NewFiles(dir)
		e.Nerdr = f
		d := approvedTo(t, e, proposed(t, e, src).ID)
		os.WriteFile(filepath.Join(dir, nerdr.TaskID(d.Branch)+".status.json"), []byte(`{"state":"`+state+`","note":"expected"}`), 0o600)
		e.reconcile(ctx)
		inc := one(t, e, want)
		if ds, _ := e.Store.Dispatches(inc.ID); ds[0].Status != "expected" || ds[0].State != store.DispatchNoFix {
			t.Fatalf("%+v", ds[0])
		}
	}
}

// A client's own words for a state are no finding, however they are spaced:
// they would end the task before GitHub has said whether there is a pull
// request.
func TestUnknownStateIsNoFinding(t *testing.T) {
	e, _, _, src := setup(t)
	ctx, dir := context.Background(), t.TempDir()
	f := nerdr.NewFiles(dir)
	f.Lookup = func() bool { return true }
	f.Pull = func(context.Context, string, string) (nerdr.StatusPull, bool, error) {
		return nerdr.StatusPull{}, false, errors.New("no answer")
	}
	e.Nerdr = f
	d := approvedTo(t, e, proposed(t, e, src).ID)
	for _, state := range []string{"Manual action", "Manual  action", " manual   action: renew", "Not  a  bug"} {
		os.WriteFile(filepath.Join(dir, nerdr.TaskID(d.Branch)+".status.json"), []byte(`{"state":"`+state+`","note":"later"}`), 0o600)
		e.reconcile(ctx)
		inc := one(t, e, store.StateSent)
		if ds, _ := e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchOpen || !strings.Contains(ds[0].Status, "later") {
			t.Fatalf("%q: %+v", state, ds[0])
		}
	}
}

// With a repo missing from what is told of the tab, there may be a pull
// request in it: nothing is ended.
func TestFindingWaitsForEveryRepo(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	if err := e.Approve(inc.ID, "user", "", "api, web"); err != nil {
		t.Fatal(err)
	}
	e.dispatch(ctx)
	ds, _ := e.Store.Dispatches(inc.ID)
	tell := func(bs ...nerdr.Branch) {
		e.HandleEvent(ctx, nerdr.Event{Event: "tab", Tab: &nerdr.Tab{ID: "t1", Status: "Not a bug: expected", Branches: bs}})
	}
	api, web := nerdr.Branch{Repo: "api", Branch: ds[0].Branch}, nerdr.Branch{Repo: "web", Branch: ds[0].Branch}
	open := web
	open.PRURL, open.PRState = "https://example.test/pull/1", "open"
	tell(api)
	one(t, e, store.StateSent)
	tell(api, open)
	one(t, e, store.StateSent)
	if ds, _ = e.Store.Dispatches(inc.ID); ds[0].PRURL != open.PRURL {
		t.Fatalf("the pull request is lost: %+v", ds[0])
	}
	tell(api, web)
	one(t, e, store.StateOther)
}
