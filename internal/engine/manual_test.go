package engine

import (
	"context"
	"testing"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// What is no clear bug in the code goes to a person, unless there is
// nothing for them to do, and is not judged again when it comes back.
func TestVerdictsGoToTheirLists(t *testing.T) {
	for _, c := range []struct {
		res  triage.Result
		want string
	}{
		{triage.Result{Verdict: triage.CodeBug}, store.StateProposed},
		{triage.Result{Verdict: triage.Operational}, store.StateManual},
		{triage.Result{Verdict: triage.Operational, Passes: true}, store.StateOther},
		{triage.Result{Verdict: triage.Unknown}, store.StateManual},
		{triage.Result{Verdict: triage.NotAnError}, store.StateOther},
	} {
		e, tr, _, src := setup(t)
		tr.fn = func(triage.Input) triage.Result { return c.res }
		e.Ingest(src, []logs.Entry{entry("api", "ERROR it went wrong")})
		e.Tick(context.Background())
		inc := one(t, e, c.want)
		if c.want != store.StateManual {
			continue
		}
		if err := e.Store.Handle(inc.ID, "restarted it"); err != nil {
			t.Fatal(err)
		}
		e.Ingest(src, []logs.Entry{entry("api", "ERROR it went wrong")})
		e.Tick(context.Background())
		if one(t, e, store.StateManual); tr.calls != 1 {
			t.Errorf("%s: judged %d times", c.res.Verdict, tr.calls)
		}
	}
}

// Moved by hand, a code bug held up against a rule is not auto mode's to
// send, though the suggestion is gone: not when it is moved back, nor
// when it was handled and came again.
func TestMovedByHandIsNotAutoSent(t *testing.T) {
	for _, handled := range []bool{false, true} {
		e, tr, nd, src := setup(t)
		ctx := context.Background()
		src.Auto = true
		e.Store.SaveSource(src)
		src, _ = e.Store.Source(src.ID)
		tr.fn = func(triage.Input) triage.Result { return triage.Result{Verdict: triage.Unknown} }
		e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
		e.Tick(ctx)
		if err := e.Store.Reject(one(t, e, store.StateManual).ID, "noise", false, 0); err != nil {
			t.Fatal(err)
		}
		tr.fn = func(in triage.Input) triage.Result {
			return triage.Result{Verdict: triage.CodeBug, RuleID: in.Rules[0].ID}
		}
		e.Store.SetSetting(KeyAutoMode, "on")
		e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha variant broke")})
		e.Tick(ctx)
		inc := one(t, e, store.StateProposed)
		if err := e.Store.ToManual(inc.ID); err != nil {
			t.Fatal(err)
		}
		if handled {
			if err := e.Store.Handle(inc.ID, "done"); err != nil {
				t.Fatal(err)
			}
			e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha variant broke")})
		}
		if err := e.Store.SetState(inc.ID, store.StateProposed, store.StateManual); err != nil {
			t.Fatal(err)
		}
		e.Tick(ctx)
		e.Tick(ctx)
		if one(t, e, store.StateProposed); len(nd.newTabs) != 0 {
			t.Errorf("handled %v: sent with no one's approval", handled)
		}
		// Judged anew, with no rule in sight, it is auto mode's again.
		tr.fn = func(triage.Input) triage.Result { return triage.Result{Verdict: triage.CodeBug} }
		if err := e.Store.SetState(inc.ID, store.StateNew, store.StateProposed); err != nil {
			t.Fatal(err)
		}
		e.Tick(ctx)
		e.Tick(ctx)
		if len(nd.newTabs) != 1 {
			t.Errorf("handled %v: %d tabs after a new verdict", handled, len(nd.newTabs))
		}
	}
}
