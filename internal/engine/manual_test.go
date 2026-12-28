package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// What lies outside the code is for a person to do something about, unless
// there is nothing to do; what the agent is unsure of is for review. One
// handled by hand is not judged again when it comes back.
func TestVerdictsGoToTheirLists(t *testing.T) {
	for _, c := range []struct {
		res  triage.Result
		want string
	}{
		{triage.Result{Verdict: triage.CodeBug}, store.StateProposed},
		{triage.Result{Verdict: triage.Operational}, store.StateManual},
		{triage.Result{Verdict: triage.Operational, Passes: true}, store.StateOther},
		{triage.Result{Verdict: triage.Unknown}, store.StateProposed},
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
		if err := e.Store.Reject(one(t, e, store.StateProposed).ID, "noise", false, 0); err != nil {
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

// A new error triage takes for one handled by hand before goes where that
// one did, whatever its verdict; what people wrote is not shown to the agent.
func TestLikeOneHandledBefore(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	tr.fn = func(in triage.Input) triage.Result {
		if len(in.Handled) != 0 {
			t.Errorf("shown as handled before: %+v", in.Handled)
		}
		return triage.Result{Verdict: triage.Operational, Title: "Certificate expired", Reason: "it ran out"}
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR certificate expired")})
	e.Tick(ctx)
	first := one(t, e, store.StateManual)
	if err := e.Store.Handle(first.ID, "PRIVATE-NOTE"); err != nil {
		t.Fatal(err)
	}
	tr.fn = func(in triage.Input) triage.Result {
		if len(in.Handled) != 1 || in.Handled[0].ID != first.ID || in.Handled[0].Title != "Certificate expired" || strings.Contains(fmt.Sprintf("%+v", in), "PRIVATE-NOTE") {
			t.Errorf("shown as handled before: %+v", in.Handled)
			return triage.Result{Verdict: triage.Unknown}
		}
		return triage.Result{Verdict: triage.CodeBug, Like: in.Handled[0].ID}
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR tls handshake: certificate has expired")})
	e.Tick(ctx)
	inc := one(t, e, store.StateManual)
	if inc.SimilarID != first.ID {
		t.Fatalf("like %d, want %d", inc.SimilarID, first.ID)
	}
	if err := e.Store.SetState(inc.ID, store.StateProposed, store.StateManual); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	e.Tick(ctx)
	if one(t, e, store.StateProposed); len(nd.newTabs) != 0 {
		t.Error("auto mode sent it")
	}
	// A rejected error it resembles is still for a person to confirm.
	if err := e.Store.Reject(inc.ID, "noise", false, 0); err != nil {
		t.Fatal(err)
	}
	tr.fn = func(in triage.Input) triage.Result {
		return triage.Result{Verdict: triage.Operational, RuleID: in.Rules[0].ID, Like: in.Handled[0].ID}
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR the certificate is no longer valid")})
	e.Tick(ctx)
	if inc := one(t, e, store.StateProposed); inc.SimilarID != 0 || inc.SuggestedRuleID == 0 {
		t.Errorf("like a rejected one too: %+v", inc)
	}
}

// One handled by hand before that a person takes for something else while
// the agent judges is no ground for the answer: the error is judged again.
func TestLikeOneMovedMeanwhile(t *testing.T) {
	e, tr, _, src := setup(t)
	ctx := context.Background()
	tr.fn = func(triage.Input) triage.Result { return triage.Result{Verdict: triage.Operational} }
	e.Ingest(src, []logs.Entry{entry("api", "ERROR certificate expired")})
	e.Tick(ctx)
	first := one(t, e, store.StateManual)
	if err := e.Store.Handle(first.ID, "renewed"); err != nil {
		t.Fatal(err)
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR certificate expired")}) // seen again: back to be handled
	one(t, e, store.StateManual)
	runs := 0
	tr.fn = func(in triage.Input) triage.Result {
		if runs++; runs > 1 {
			if len(in.Handled) != 0 {
				t.Errorf("still shown as handled before: %+v", in.Handled)
			}
			return triage.Result{Verdict: triage.CodeBug, Title: "second"}
		}
		if len(in.Handled) != 1 {
			t.Fatalf("shown as handled before: %+v", in.Handled)
		}
		if err := e.Store.SetState(first.ID, store.StateProposed, store.StateManual); err != nil {
			t.Fatal(err)
		}
		return triage.Result{Verdict: triage.CodeBug, Like: first.ID}
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR tls handshake: certificate has expired")})
	for range 3 {
		e.Tick(ctx)
	}
	if manual, _ := e.Store.Incidents([]string{store.StateManual}, 10, 0); len(manual) != 0 {
		t.Fatalf("sent to be handled by hand: %+v", manual)
	}
	incs, _ := e.Store.Incidents([]string{store.StateProposed}, 10, 0)
	for _, inc := range incs {
		if inc.ID != first.ID && (inc.Title != "second" || inc.SimilarID != 0) {
			t.Errorf("%+v", inc)
		}
	}
	if len(incs) != 2 || runs != 2 {
		t.Errorf("%d to review after %d runs", len(incs), runs)
	}
}
