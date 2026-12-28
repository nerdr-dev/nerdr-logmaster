package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/source"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
)

// An error put away comes back when it is seen again, with no rule made;
// one marked as fixed comes back as a regression.
func TestPutAwayAndFixedByHand(t *testing.T) {
	e, _, _, src := setup(t)
	inc := proposed(t, e, src)
	if err := e.Store.Dismiss(inc.ID); err != nil {
		t.Fatal(err)
	}
	one(t, e, store.StateDismissed)
	if rules, _ := e.Store.Rules(0); len(rules) != 0 {
		t.Fatalf("putting an error away made a rule: %+v", rules)
	}
	again := entry("api", "ERROR boom")
	again.Time = time.Now().Add(time.Minute)
	e.Ingest(src, []logs.Entry{again})
	// It comes back to triage, with nothing of what it was called before.
	if inc = one(t, e, store.StateNew); inc.Regression || inc.Verdict != "" {
		t.Fatalf("one put away came back as %+v", inc)
	}
	e.Tick(context.Background())
	inc = one(t, e, store.StateProposed)

	if err := e.Store.Resolve(inc.ID); err != nil {
		t.Fatal(err)
	}
	one(t, e, store.StateMerged)
	e.Store.SetSetting(KeyCooldownHours, "0")
	again.Time = time.Now().Add(2 * time.Minute)
	e.Ingest(src, []logs.Entry{again})
	if inc = one(t, e, store.StateProposed); !inc.Regression {
		t.Fatal("one fixed by hand did not come back as a regression")
	}
	if err := e.Store.Dismiss(inc.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Dismiss(inc.ID); err != store.ErrState {
		t.Fatalf("put away twice: %v", err)
	}
}

// Auto mode leaves what is below its level, and what was seen too few
// times, to a person.
func TestAutoModeHasALowestLevelAndCount(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Auto, src.MinLevel = true, "warn"
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Ingest(src, []logs.Entry{entry("api", "WARN cache is slow")})
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 0 {
		t.Fatal("auto mode sent a warning")
	}
	e.Store.SetSetting(KeyAutoMinCount, "2")
	// The same error comes as an error: its level is that of the worst seen.
	e.Ingest(src, []logs.Entry{entry("api", "ERROR cache is slow")})
	e.Tick(ctx)
	if inc := one(t, e, store.StateApproved, store.StateSent); inc.Level != "error" || len(nd.newTabs) != 1 {
		t.Fatalf("level %s, %d tabs", inc.Level, len(nd.newTabs))
	}
	// And so it is when both come in one read, the warning first.
	e.Ingest(src, []logs.Entry{entry("api", "WARN disk is full"), entry("api", "ERROR disk is full")})
	if inc := one(t, e, store.StateNew); inc.Level != "error" {
		t.Fatalf("a warning and an error read together are %s", inc.Level)
	}
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 2 {
		t.Fatalf("%d tabs, want 2", len(nd.newTabs))
	}

	e.Ingest(src, []logs.Entry{entry("api", "ERROR seen only once")})
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 2 {
		t.Fatal("auto mode sent an error seen fewer times than it takes")
	}
}

// What a person is to know of goes to the webhook, once, with nothing of
// the logs in it; what auto mode takes is no one's to hear of.
func TestNotices(t *testing.T) {
	e, tr, _, src := setup(t)
	ctx := context.Background()
	var mu sync.Mutex
	var got []map[string]any
	fail := false
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			http.Error(w, "no", 500)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		json.Unmarshal(body, &m)
		got = append(got, m)
	}))
	defer hook.Close()
	e.Store.SetSetting(KeyNotifyURL, hook.URL)
	e.Store.SetSetting(KeyPublicURL, "http://lm.test/")
	tr.fn = func(in triage.Input) triage.Result {
		if strings.Contains(in.Template, "unsure") {
			return triage.Result{Verdict: triage.Unknown, Title: "SECRET-TITLE"}
		}
		return triage.Result{Verdict: triage.CodeBug, Title: "SECRET-TITLE"}
	}
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke"), entry("api", "ERROR beta unsure")})
	e.Tick(ctx)
	e.Tick(ctx)
	fail = true
	e.Deliver(ctx)
	if n, _ := e.Store.Notices(10); len(n) != 1 || n[0].Kind != store.NoticeWaiting {
		t.Fatalf("want the one notice kept when the webhook fails, got %+v", n)
	}
	fail = false
	e.Deliver(ctx)
	e.Tick(ctx)
	e.Deliver(ctx)
	if len(got) != 1 || got[0]["event"] != store.NoticeWaiting || got[0]["source"] != "prod" {
		t.Fatalf("notices: %v", got)
	}
	if text := got[0]["text"].(string); strings.Contains(text, "SECRET") || strings.Contains(text, "beta") || !strings.Contains(text, "http://lm.test/incident/") {
		t.Fatalf("the notice says %q", text)
	}

	// A source that cannot be read is told of once, and once when it can again.
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	next := "1"
	if err := e.Store.RecordPoll(src, nil, &next, 0); err != nil {
		t.Fatal(err)
	}
	e.Deliver(ctx)
	if len(got) != 3 || got[1]["event"] != store.NoticeSourceDown || got[2]["event"] != store.NoticeSourceUp {
		t.Fatalf("notices of the source: %v", got[1:])
	}

	// With no webhook nothing is kept to send later.
	e.Store.SetSetting(KeyNotifyURL, "")
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	e.Deliver(ctx)
	if n, _ := e.Store.Notices(10); len(n) != 0 {
		t.Fatalf("notices kept with no webhook: %+v", n)
	}
}

// Lines a source is told to pass over make no error, and the lines a
// stream logged before an error go with its sample, secrets removed.
func TestPassedOverAndTheLinesBefore(t *testing.T) {
	e, _, _, src := setup(t)
	src.Ignore = "Health Check\n/^ERROR probe \\d+/"
	if err := CheckIgnore(src.Ignore); err != nil {
		t.Fatal(err)
	}
	if CheckIgnore("/(/") == nil {
		t.Fatal("a bad pattern was taken")
	}
	e.Ingest(src, []logs.Entry{
		entry("api", "INFO request 17 started token=abcdef123456"),
		entry("api", "ERROR health check failed"),
		entry("api", "ERROR probe 9 timed out"),
		entry("web", "INFO another stream"),
		entry("api", "ERROR order 17 could not be saved"),
	})
	// What to pass over is tried on the line an entry begins with: a line
	// of the stack under an error does not drop it, and a pattern for a
	// whole line fits one that has a stack. So for a reading and a trial,
	// which both group by this.
	src.Ignore = "health check\n/^ERROR probe$/"
	got := e.group(src, []logs.Entry{
		entry("pay", "ERROR payment failed"),
		entry("pay", "    at health check (pay.go:7)"),
		entry("pay", "    at main (main.go:1)"),
		entry("pay", "ERROR probe"),
		entry("pay", "    at probe (probe.go:3)"),
		entry("pay", "    at main (main.go:1)"),
	})
	if len(got) != 1 || !strings.Contains(got[0].Sample, "payment failed") || !strings.Contains(got[0].Sample, "pay.go:7") {
		t.Fatalf("with a stack under them, kept %+v", got)
	}
	// A text copied from a JSON line as the log has it fits that line,
	// though it is written anew here, its keys in order and no spaces.
	src.Ignore = `"msg": "health check"`
	got = e.group(src, []logs.Entry{
		entry("pay", `{"msg": "health check", "level": "error", "err": "no answer"}`),
		entry("pay", `{"msg": "payment failed", "level": "error"}`),
	})
	if len(got) != 1 || !strings.Contains(got[0].Sample, "payment failed") {
		t.Fatalf("of two JSON lines, kept %+v", got)
	}
	// The sample is that of the latest time, with the lines before that
	// one, also when the log has an older one after it.
	src.Ignore = ""
	late, early := entry("pay", "ERROR order 5 lost"), entry("pay", "ERROR order 6 lost")
	early.Time = late.Time.Add(-10 * time.Minute)
	got = e.group(src, []logs.Entry{entry("pay", "INFO before the late one"), late, entry("pay", "INFO before the early one"), early})
	if len(got) != 1 || got[0].Count != 2 || !strings.Contains(got[0].Sample, "order 5") || strings.Contains(got[0].Context, "early") || got[0].Last != late.Time.Unix() {
		t.Fatalf("of two out of order, the sample is %+v", got)
	}
	// So within one second,
	late.Time = late.Time.Truncate(time.Second).Add(900 * time.Millisecond)
	early.Time = late.Time.Add(-800 * time.Millisecond)
	got = e.group(src, []logs.Entry{late, early})
	if len(got) != 1 || !strings.Contains(got[0].Sample, "order 5") {
		t.Fatalf("of two out of order in one second, the sample is %+v", got)
	}
	// and from one reading to the next: the first sample is the latest
	// by its time, and it is the oldest that give way to new ones.
	e.Ingest(src, []logs.Entry{late})
	for i := 1; i <= 6; i++ {
		early.Time = late.Time.Add(-time.Duration(i) * time.Minute)
		e.Ingest(src, []logs.Entry{early})
	}
	lost, _, _ := e.Store.Find(store.Filter{States: []string{store.StateNew}, Text: "lost"}, 10, 0)
	if kept, _ := e.Store.Samples(lost[0].ID); len(lost) != 1 || len(kept) != 5 || !strings.Contains(kept[0].Text, "order 5") {
		t.Fatalf("after older ones read later, the samples are %+v", kept)
	}
	e.Store.Dismiss(lost[0].ID)

	// A private key logged a line at a time is in no lines before an
	// error, in no error of its own and in nothing an agent is given:
	// not when all of it is read at one time, and not when its beginning
	// was read the time before. So also when its lines are logged as errors.
	for _, level := range []string{"", "ERROR "} {
		key := []logs.Entry{entry("kms", level+"-----BEGIN OPENSSH PRIVATE KEY-----"), entry("kms", level+"b3BlbnNzaC1rZXktdjEAAAAABG5vbmU"),
			entry("kms", level+"AAAEC3Hq8sEcReTkEyBoDy"), entry("kms", level+"-----END OPENSSH PRIVATE KEY-----"), entry("kms", "ERROR key 4 could not be loaded")}
		for from := 0; from < 4; from++ {
			for _, o := range e.group(src, key[from:]) {
				if all := o.Sample + o.Context + o.Template; strings.Contains(all, "b3Blbn") || strings.Contains(all, "SEcReT") {
					t.Fatalf("with %q, read from line %d of a key: %+v", level, from, o)
				}
			}
			if got = e.group(src, key[from:]); !strings.Contains(got[len(got)-1].Sample, "could not be loaded") {
				t.Fatalf("with %q, read from line %d of a key, the error after it is lost: %+v", level, from, got)
			}
		}
	}
	// A whole key in one entry, or one that is never ended, hides no
	// error the stream logs after it.
	for _, text := range []string{"ERROR bad key\n-----BEGIN PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmU\n-----END PRIVATE KEY-----",
		"ERROR bad key -----BEGIN PRIVATE KEY-----"} {
		got = e.group(src, []logs.Entry{entry("kms", text), entry("kms", "ERROR order 9 could not be saved"), entry("kms", "ERROR disk is full")})
		if len(got) != 3 || strings.Contains(got[0].Sample, "b3Blbn") {
			t.Fatalf("after %q: %+v", text, got)
		}
	}
	key := []logs.Entry{entry("kms", "-----BEGIN OPENSSH PRIVATE KEY-----"), entry("kms", "b3BlbnNzaC1rZXktdjEAAAAABG5vbmU"),
		entry("kms", "AAAEC3Hq8sEcReTkEyBoDy"), entry("kms", "-----END OPENSSH PRIVATE KEY-----"), entry("kms", "ERROR key 4 could not be loaded")}
	e.Ingest(src, key)
	keyed, _, _ := e.Store.Find(store.Filter{States: []string{store.StateNew}, Text: "could not be loaded"}, 10, 0)
	if task := e.BuildTask(keyed[0], src); strings.Contains(task, "SEcReT") || strings.Contains(task, "b3Blbn") {
		t.Fatalf("a task with a key in it:\n%s", task)
	}
	e.Store.Dismiss(keyed[0].ID)

	inc := one(t, e, store.StateNew)
	samples, _ := e.Store.Samples(inc.ID)
	if c := samples[0].Context; !strings.Contains(c, "request 17 started") || strings.Contains(c, "abcdef123456") || strings.Contains(c, "another stream") || strings.Contains(c, "health") {
		t.Fatalf("the lines before: %q", c)
	}
	src, _ = e.Store.Source(src.ID)
	if task := e.BuildTask(inc, src); !strings.Contains(task, "Logged just before sample 1") || strings.Index(task, "request 17 started") < strings.Index(task, "<<< LOGDATA-") {
		t.Fatalf("task:\n%s", task)
	}
	if h := e.Store.Hours(inc.ID, 48); h[47] != 1 {
		t.Fatalf("counts by the hour: %v", h)
	}
	if inc, _ = e.Store.Incident(inc.ID); inc.Recent != 1 {
		t.Fatalf("seen %d times the last day, want 1", inc.Recent)
	}
}

type searchSource struct{ entries []logs.Entry }

func (s searchSource) Poll(context.Context, string) ([]logs.Entry, string, error) {
	return nil, "", nil
}
func (s searchSource) Search(context.Context, source.Query) ([]logs.Entry, bool, error) {
	return s.entries, false, nil
}

// Trying a source says what it would give, and stores nothing.
func TestTryStoresNothing(t *testing.T) {
	e, _, _, src := setup(t)
	e.Open = func(store.Source) (source.Source, error) {
		return searchSource{[]logs.Entry{entry("checkout", "ERROR a 1 broke"), entry("checkout", "ERROR a 2 broke"), entry("checkout", "INFO fine"), entry("web", "ERROR b broke")}}, nil
	}
	src.RepoMap = "checkout = shop"
	p, err := e.Try(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if p.Read != 4 || p.Passed != 3 || len(p.Groups) != 2 || p.Groups[0].Count != 2 || p.Groups[0].Repos != "shop" || p.Groups[1].Repos != "api" {
		t.Fatalf("preview %+v", p)
	}
	if n := e.Store.StateCounts(); len(n) != 0 {
		t.Fatalf("trying a source stored errors: %v", n)
	}
}

// A new attempt is told of the ones before it.
func TestTaskNamesEarlierAttempts(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	if task := e.BuildTask(inc, src); strings.Contains(task, "before") {
		t.Fatalf("a first task speaks of earlier ones:\n%s", task)
	}
	e.Approve(inc.ID, "user", "", "")
	e.Tick(ctx)
	d, _ := e.Store.Dispatches(inc.ID)
	nd.tabs = []nerdr.Tab{{ID: "t1", Branches: []nerdr.Branch{{Repo: "api", Branch: d[0].Branch, PRURL: "http://pr/1", PRState: "merged"}}}}
	e.HandleEvent(ctx, nerdr.Event{Event: nerdr.Connected})
	e.Store.SetSetting(KeyCooldownHours, "0")
	late := entry("api", "ERROR boom")
	late.Time = time.Now().Add(time.Minute)
	e.Ingest(src, []logs.Entry{late})
	inc = one(t, e, store.StateProposed)
	task := e.BuildTask(inc, src)
	if !strings.Contains(task, "came back after a fix") || !strings.Contains(task, "http://pr/1") || strings.Index(task, "http://pr/1") > strings.Index(task, "<<< LOGDATA-") {
		t.Fatalf("task:\n%s", task)
	}
	if n, _ := e.Store.Notices(10); len(n) != 3 || n[0].Kind != store.NoticeWaiting || n[1].Kind != store.NoticeMerged || n[2].Kind != store.NoticeRegression {
		t.Fatalf("notices %+v", n)
	}
}

// With two repositories, a pull request closed with nothing merged is
// said when the other's merge makes the fix count as merged.
func TestOneOfTwoPullRequestsClosed(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	e.Approve(inc.ID, "user", "", "api, web")
	e.Tick(ctx)
	d, _ := e.Store.Dispatches(inc.ID)
	nd.tabs = []nerdr.Tab{{ID: "t1", Branches: []nerdr.Branch{
		{Repo: "api", Branch: d[0].Branch, PRURL: "http://pr/api", PRState: "merged"},
		{Repo: "web", Branch: d[0].Branch, PRURL: "http://pr/web", PRState: "closed"}}}}
	e.HandleEvent(ctx, nerdr.Event{Event: nerdr.Connected})
	d, _ = e.Store.Dispatches(inc.ID)
	if d[0].State != store.DispatchDone || !strings.Contains(d[0].Error, "web") || strings.Count(d[0].PRs, "\n") != 1 || !strings.Contains(d[0].PRs, "web\thttp://pr/web\tclosed") {
		t.Fatalf("dispatch %+v", d[0])
	}
}

// Many are rejected under one rule, and a rule given more time covers
// its errors again.
func TestRejectManyAndRuleGivenMoreTime(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke"), entry("api", "ERROR beta broke"), entry("api", "ERROR gamma broke")})
	e.Tick(ctx)
	incs := mustIncidents(t, e)
	done, err := e.Store.RejectMany([]int64{incs[0].ID, incs[1].ID, 999}, nil, "noise", false, time.Now().Add(time.Hour).Unix())
	if err != nil || done != 2 {
		t.Fatalf("rejected %d: %v", done, err)
	}
	rules, _ := e.Store.Rules(0)
	// A rule for each, which shows the error it is for: by that a new
	// variant of either is known for what it is.
	if len(rules) != 2 || rules[0].Prints != 1 || rules[0].Template == rules[1].Template || e.Store.StateCounts()[store.StateSuppressed] != 2 {
		t.Fatalf("rules %+v, counts %v", rules, e.Store.StateCounts())
	}
	for _, r := range rules {
		e.Store.SetRuleExpiry(r.ID, time.Now().Unix()-1)
	}
	e.Tick(ctx) // run out: its errors are triaged again
	if n := e.Store.StateCounts()[store.StateSuppressed]; n != 0 {
		t.Fatalf("%d errors still under a rule that ran out", n)
	}
	e.Tick(ctx)
	for _, r := range rules {
		if err := e.Store.UpdateRule(r.ID, "still noise", 0, false); err != nil {
			t.Fatal(err)
		}
	}
	if rule, _ := e.Store.Rule(rules[0].ID); rule.Reason != "still noise" || e.Store.StateCounts()[store.StateSuppressed] != 2 {
		t.Fatalf("rule %+v, counts %v", rule, e.Store.StateCounts())
	}
	// A change of the reason alone leaves when it runs out as it is: for
	// a rule in force, and for one that has run out, which stays so.
	for _, at := range []int64{time.Now().Add(time.Hour).Unix(), time.Now().Unix() - 1} {
		e.Store.SetRuleExpiry(rules[0].ID, at)
		if err := e.Store.UpdateRule(rules[0].ID, "noise, as before", 0, true); err != nil {
			t.Fatal(err)
		}
		if rule, _ := e.Store.Rule(rules[0].ID); rule.ExpiresAt != at || rule.Reason != "noise, as before" {
			t.Fatalf("the rule runs out at %d, want %d: %+v", rule.ExpiresAt, at, rule)
		}
	}
}

// The list is searched and ordered, and what is done with is deleted
// when it is old, if that is asked for.
func TestFindAndPrune(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	old := entry("api", "ERROR 100% of alpha broke")
	old.Time = time.Now().Add(-40 * 24 * time.Hour)
	e.Ingest(src, []logs.Entry{old, entry("web", "ERROR beta broke"), entry("web", "ERROR beta broke"), entry("web", "ERROR gamma_x broke")})
	e.Tick(ctx)
	states := []string{store.StateProposed}
	find := func(f store.Filter) []store.Incident {
		t.Helper()
		f.States = states
		incs, total, err := e.Store.Find(f, 10, 0)
		if err != nil || total != len(incs) {
			t.Fatalf("find %+v: %d of %d, %v", f, len(incs), total, err)
		}
		return incs
	}
	if got := find(store.Filter{Text: "% OF alpha"}); len(got) != 1 || got[0].Service != "api" {
		t.Fatalf("search for a text with a percent sign: %+v", got)
	}
	if got := find(store.Filter{Text: "a_x"}); len(got) != 1 {
		t.Fatalf("search for a text with an underscore found %d", len(got))
	}
	if got := find(store.Filter{Text: "WEB", Sort: "recent"}); len(got) != 2 || got[0].Recent != 2 {
		t.Fatalf("by service, most seen first: %+v", got)
	}
	if got := find(store.Filter{Verdict: triage.Unknown}); len(got) != 0 {
		t.Fatalf("by a verdict none has: %+v", got)
	}

	alpha := find(store.Filter{Text: "alpha"})[0]
	if gone, err := e.Store.Prune(30); err != nil || gone != 0 {
		t.Fatalf("an error that waits was deleted: %d, %v", gone, err)
	}
	e.Store.SetState(alpha.ID, store.StateOther, store.StateProposed)
	if gone, err := e.Store.Prune(0); err != nil || gone != 0 {
		t.Fatalf("deleted with no time set: %d, %v", gone, err)
	}
	if gone, err := e.Store.Prune(30); err != nil || gone != 1 {
		t.Fatalf("deleted %d, want 1: %v", gone, err)
	}
	if _, err := e.Store.Incident(alpha.ID); err == nil {
		t.Fatal("the old error is still there")
	}
	// One that was fixed is kept however old: it is what makes the error
	// a regression, which auto mode never takes, when it comes again.
	older := entry("api", "ERROR delta broke")
	older.Time = old.Time
	e.Ingest(src, []logs.Entry{older})
	e.Tick(ctx)
	delta := find(store.Filter{Text: "delta"})[0]
	e.Store.Resolve(delta.ID)
	if gone, err := e.Store.Prune(30); err != nil || gone != 0 {
		t.Fatalf("a fixed error was deleted: %d, %v", gone, err)
	}
	e.Store.SetSetting(KeyCooldownHours, "0")
	later := entry("api", "ERROR delta broke")
	later.Time = time.Now().Add(time.Minute)
	e.Ingest(src, []logs.Entry{later})
	if got := find(store.Filter{Text: "delta"}); len(got) != 1 || !got[0].Regression {
		t.Fatalf("back after the delete time as %+v", got)
	}
	if err := e.Store.Dismiss(delta.ID); err != nil {
		t.Fatal(err)
	}
	if c := e.Store.StateCounts(); c[store.StateDismissed] != 1 {
		t.Fatalf("counts %v", c)
	}
	if n := len(find(store.Filter{})); n != 2 {
		t.Fatalf("%d errors left in the list, want 2", n)
	}
}

// An error put away while triage held it up against a rule is no code bug
// for auto mode to send when it comes back, or is taken back by hand: it
// is triaged again.
func TestPutAwayWithARuleInSightIsTriagedAgain(t *testing.T) {
	for _, byHand := range []bool{false, true} {
		e, tr, nd, src := setup(t)
		ctx := context.Background()
		src.Auto = true
		e.Store.SaveSource(src)
		src, _ = e.Store.Source(src.ID)
		e.Store.SetSetting(KeyAutoMode, "on")
		tr.fn = func(triage.Input) triage.Result { return triage.Result{Verdict: triage.Unknown} }
		e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
		e.Tick(ctx)
		first := one(t, e, store.StateProposed)
		if err := e.Store.Reject(first.ID, "noise", false, 0); err != nil {
			t.Fatal(err)
		}
		rules, _ := e.Store.Rules(0)
		tr.fn = func(triage.Input) triage.Result { return triage.Result{Verdict: triage.CodeBug, RuleID: rules[0].ID} }
		e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha variant broke")})
		e.Tick(ctx)
		inc := one(t, e, store.StateProposed)
		if inc.SuggestedRuleID == 0 || len(nd.newTabs) != 0 {
			t.Fatalf("the variant: %+v, %d tabs", inc, len(nd.newTabs))
		}
		if err := e.Store.Dismiss(inc.ID); err != nil {
			t.Fatal(err)
		}
		calls := tr.calls
		if byHand {
			if err := e.Store.Reopen(inc.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			again := entry("api", "ERROR alpha variant broke")
			again.Time = time.Now().Add(time.Minute)
			e.Ingest(src, []logs.Entry{again})
		}
		if inc = one(t, e, store.StateNew); inc.Verdict != "" || len(nd.newTabs) != 0 {
			t.Fatalf("by hand %v: back as %+v, %d tabs", byHand, inc, len(nd.newTabs))
		}
		e.Tick(ctx)
		e.Tick(ctx)
		if inc = one(t, e, store.StateProposed); tr.calls != calls+1 || inc.SuggestedRuleID == 0 || len(nd.newTabs) != 0 {
			t.Fatalf("by hand %v: after triage %+v, %d runs, %d tabs", byHand, inc, tr.calls-calls, len(nd.newTabs))
		}
	}
}

// What auto mode approved while nerdr was away goes back to a person
// when the count or the level it asks for is raised past it.
func TestRaisedLimitRecallsAutoQueue(t *testing.T) {
	for _, key := range []string{KeyAutoMinCount, KeyAutoMinLevel} {
		e, _, nd, src := setup(t)
		ctx := context.Background()
		src.Auto = true
		e.Store.SaveSource(src)
		src, _ = e.Store.Source(src.ID)
		e.Store.SetSetting(KeyAutoMode, "on")
		nd.down = true
		e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
		e.Tick(ctx)
		one(t, e, store.StateApproved)
		e.Store.SetSetting(key, map[string]string{KeyAutoMinCount: "5", KeyAutoMinLevel: "fatal"}[key])
		nd.down = false
		e.Tick(ctx)
		e.Tick(ctx)
		if one(t, e, store.StateProposed); len(nd.newTabs) != 0 {
			t.Fatalf("%s raised: sent all the same", key)
		}
	}
}

// An error auto mode would take, were a repo named for it, waits for a
// person, who is told of it once.
func TestNoRepoForAutoModeIsToldOf(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Auto, src.Repo = true, ""
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	for i := 0; i < 3; i++ {
		e.Tick(ctx)
	}
	n, _ := e.Store.Notices(10)
	if len(n) != 1 || n[0].Kind != store.NoticeWaiting || len(nd.newTabs) != 0 {
		t.Fatalf("notices %+v, %d tabs", n, len(nd.newTabs))
	}
}

// A webhook that sends the notice elsewhere has not taken it: nothing
// goes on to where it points, and the notice stays to be sent again.
func TestNoticeFollowsNoRedirect(t *testing.T) {
	e, _, _, src := setup(t)
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/login", http.StatusFound)
	}))
	defer hook.Close()
	e.Store.SetSetting(KeyNotifyURL, hook.URL+"/hooks/TOKEN-s3cr3t")
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	e.Deliver(context.Background())
	if n, _ := e.Store.Notices(10); len(n) != 1 || reached {
		t.Fatalf("%d notices left, the other host reached: %v", len(n), reached)
	}
}

// Notices turned off while one is on its way are sent no more: the rest
// of the round does not go to the address as it was.
func TestNoticesStopWhenTurnedOffMidway(t *testing.T) {
	e, _, _, src := setup(t)
	posts := 0
	var hook *httptest.Server
	hook = httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if posts++; posts == 1 {
			e.Store.SetSetting(KeyNotifyURL, "") // turned off while the first is sent
		}
	}))
	defer hook.Close()
	e.Store.SetSetting(KeyNotifyURL, hook.URL)
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	next := "1"
	e.Store.RecordPoll(src, nil, &next, 0)
	if n, _ := e.Store.Notices(10); len(n) != 2 {
		t.Fatalf("%d notices queued, want 2", len(n))
	}
	e.Deliver(context.Background())
	if posts != 1 {
		t.Fatalf("%d notices sent to the address that was turned off, want 1", posts)
	}
}

// A webhook's address is often its secret: it is in no error.
func TestWebhookAddressIsInNoError(t *testing.T) {
	e, _, _, src := setup(t)
	hook := httptest.NewServer(http.NotFoundHandler())
	addr := hook.URL + "/hooks/TOKEN-s3cr3t"
	hook.Close() // no one answers there now
	e.Store.SetSetting(KeyNotifyURL, addr)
	err := e.TestNotice(context.Background())
	if err == nil || strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "/hooks/") {
		t.Fatalf("the error is %v", err)
	}
	// Nor is what the other end answers: an address it points on to that
	// cannot be read, with the secret in it, or a status text of its own.
	hook = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("say") != "" {
			w.WriteHeader(599) // no status text of Go's: the server's own stands
			return
		}
		w.Header().Set("Location", r.URL.Path+"%zz")
		w.WriteHeader(http.StatusFound)
	}))
	defer hook.Close()
	for _, addr := range []string{hook.URL + "/hooks/TOKEN-s3cr3t", hook.URL + "/hooks/TOKEN-s3cr3t?say=1"} {
		e.Store.SetSetting(KeyNotifyURL, addr)
		err = e.TestNotice(context.Background())
		if err == nil || strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "/hooks/") {
			t.Fatalf("the error is %v", err)
		}
	}
	// Notices queued since an address was saved are not cleared as if
	// there were none: a clearing that comes late leaves them.
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	before, _ := e.Store.Notices(10)
	e.Store.DropNotices(KeyNotifyURL)
	if n, _ := e.Store.Notices(10); len(before) == 0 || len(n) != len(before) {
		t.Fatalf("%d notices before a late clearing, %d after", len(before), len(n))
	}
	e.Store.SetSetting(KeyNotifyURL, "http://bad host/TOKEN-s3cr3t")
	if err = e.TestNotice(context.Background()); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("the error is %v", err)
	}
}

// The last 24 hours are this hour and the 23 before it, no more.
func TestRecentIsADayByWholeHours(t *testing.T) {
	e, _, _, src := setup(t)
	at := func(d time.Duration) logs.Entry {
		en := entry("api", "ERROR boom")
		en.Time = time.Now().Add(d)
		return en
	}
	e.Ingest(src, []logs.Entry{at(-24 * time.Hour), at(-25 * time.Hour), at(-23 * time.Hour), at(0), at(2 * time.Hour)})
	inc := one(t, e, store.StateNew)
	day := int64(0)
	for _, n := range e.Store.Hours(inc.ID, 24) {
		day += n
	}
	if inc.Recent != 2 || day != 2 {
		t.Fatalf("the last day: %d in the list, %d by the hour, want 2", inc.Recent, day)
	}
}

// A verdict is for the error as it waited when the agent was asked: one
// put away and taken back while the agent worked waits for a new one.
func TestVerdictForAnEarlierWaitIsDropped(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	e.Triager = triagerFunc(func(triage.Input) (triage.Result, error) {
		if calls++; calls == 1 {
			close(started)
			<-release
		}
		return triage.Result{Verdict: triage.CodeBug}, nil
	})
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	inc := one(t, e, store.StateNew)
	done := make(chan struct{})
	go func() { e.Tick(ctx); close(done) }()
	<-started
	if err := e.Store.Dismiss(inc.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.Reopen(inc.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-done
	if inc = one(t, e, store.StateNew); inc.Verdict != "" || len(nd.newTabs) != 0 {
		t.Fatalf("the old answer was taken: %+v, %d tabs", inc, len(nd.newTabs))
	}
	e.Tick(ctx)
	if one(t, e, store.StateApproved, store.StateSent); calls != 2 {
		t.Fatalf("%d triage runs, want 2", calls)
	}
}

// Shadow mode's mark goes when auto mode would no longer take the error.
func TestShadowMarkFollowsTheLimits(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "shadow")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	e.Tick(ctx)
	e.Tick(ctx)
	if !one(t, e, store.StateProposed).AutoWould {
		t.Fatal("not marked")
	}
	e.Store.SetSetting(KeyAutoMinCount, "5")
	e.Tick(ctx)
	if one(t, e, store.StateProposed).AutoWould {
		t.Fatal("still marked with the count raised past it")
	}
	e.Store.SetSetting(KeyAutoMinCount, "1")
	e.Tick(ctx)
	if !one(t, e, store.StateProposed).AutoWould {
		t.Fatal("not marked again with the count back")
	}
	// Nor when nothing names a repo for it any more: it could not be sent.
	src.Repo = ""
	e.Store.SaveSource(src)
	e.Tick(ctx)
	if one(t, e, store.StateProposed).AutoWould {
		t.Fatal("still marked with no repo named")
	}
	// A mark worked out from the source as it was before the save is refused.
	inc := one(t, e, store.StateProposed)
	e.Store.MarkAutoWould(inc.ID, src.Version)
	if one(t, e, store.StateProposed).AutoWould {
		t.Fatal("marked by the source as it was before it was saved")
	}
}

// One that nothing names a repo for is told of also while auto mode has
// no room for more, behind one it could have sent.
func TestNoRepoIsToldOfBehindAFullQueue(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Auto, src.Repo, src.RepoMap = true, "", "api = backend"
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Store.SetSetting(KeyAutoMaxOpen, "0")
	first := entry("api", "ERROR alpha broke")
	first.Time = time.Now().Add(-time.Minute)
	e.Ingest(src, []logs.Entry{first, entry("web", "ERROR beta broke")})
	e.Tick(ctx)
	e.Tick(ctx)
	n, _ := e.Store.Notices(10)
	if len(n) != 1 || n[0].Kind != store.NoticeWaiting || len(nd.newTabs) != 0 {
		t.Fatalf("notices %+v, %d tabs", n, len(nd.newTabs))
	}
	if inc, _ := e.Store.Incident(n[0].IncidentID); inc.Service != "web" {
		t.Fatalf("told of %+v", inc)
	}
}

// That a source failed is remembered over a save of it: it is told of
// once, and once when it is read again.
func TestSourceSavedWhileDown(t *testing.T) {
	e, _, _, src := setup(t)
	e.Store.PollFailed(src, io.ErrUnexpectedEOF)
	e.Store.SaveSource(src) // the user mends it
	src, _ = e.Store.Source(src.ID)
	// Saved, it is not known to be well: it shows no error, and no read
	// that went well either, and is read again at once.
	if src.LastError != "" || src.LastPollAt != 0 {
		t.Fatalf("a saved source shows %q, last read at %d", src.LastError, src.LastPollAt)
	}
	e.Store.PollFailed(src, io.ErrUnexpectedEOF) // not mended yet
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	next := "1"
	if err := e.Store.RecordPoll(src, nil, &next, 0); err != nil {
		t.Fatal(err)
	}
	n, _ := e.Store.Notices(10)
	if len(n) != 2 || n[0].Kind != store.NoticeSourceDown || n[1].Kind != store.NoticeSourceUp {
		t.Fatalf("notices %+v", n)
	}
}

// Deleting an old error that is done with does not free what its fix
// spent of the hour's sends.
func TestPruneFreesNoQuota(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Store.SetSetting(KeyAutoPerHour, "1")
	old := entry("api", "ERROR alpha broke") // read late, from a backlog
	old.Time = time.Now().Add(-40 * 24 * time.Hour)
	e.Ingest(src, []logs.Entry{old})
	e.Tick(ctx)
	e.Tick(ctx)
	inc := one(t, e, store.StateSent, store.StateApproved)
	d, _ := e.Store.Dispatches(inc.ID)
	e.HandleEvent(ctx, nerdr.Event{Event: "tab_opened", Tab: &nerdr.Tab{ID: "t1", Branches: []nerdr.Branch{{Repo: "api", Branch: d[0].Branch}}}})
	e.HandleEvent(ctx, nerdr.Event{Event: "tab_closed", TabID: "t1"})
	if err := e.Store.Reject(inc.ID, "noise", false, 0); err != nil {
		t.Fatal(err)
	}
	if gone, err := e.Store.Prune(30); err != nil || gone != 1 {
		t.Fatalf("deleted %d: %v", gone, err)
	}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR beta broke")})
	e.Tick(ctx)
	e.Tick(ctx)
	if len(nd.newTabs) != 1 {
		t.Fatalf("%d tabs asked for within the hour, want 1", len(nd.newTabs))
	}
}

// With no nerdr set up auto mode can take nothing, and a code bug it
// would have taken is told of as waiting.
func TestNoNerdrMeansAllWaitsForAPerson(t *testing.T) {
	e, _, _, src := setup(t)
	ctx := context.Background()
	e.Nerdr = nil
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	e.Tick(ctx)
	e.Tick(ctx)
	one(t, e, store.StateProposed)
	if n, _ := e.Store.Notices(10); len(n) != 1 || n[0].Kind != store.NoticeWaiting {
		t.Fatalf("notices %+v", n)
	}
}

// With nothing in the source naming a repo, an error is fixed in the repo
// of its service's own name, when nerdr knows one by just that name; what
// the source says comes first, and a name nerdr does not know is none.
func TestRepoByServiceName(t *testing.T) {
	e, _, fake, src := setup(t)
	fake.repos = []string{"checkout", "api"}
	inc := store.Incident{Service: "checkout"}
	if repos, from := e.ReposFor(inc, src); len(repos) != 1 || repos[0] != "api" || !strings.Contains(from, "default") {
		t.Fatalf("with a default: %v from %q", repos, from)
	}
	src.Repo = ""
	if repos, from := e.ReposFor(inc, src); len(repos) != 1 || repos[0] != "checkout" || !strings.Contains(from, "service") {
		t.Fatalf("by the service's name: %v from %q", repos, from)
	}
	for _, service := range []string{"billing", "", "check out"} {
		if repos, _ := e.ReposFor(store.Incident{Service: service}, src); len(repos) != 0 {
			t.Fatalf("service %q got %v", service, repos)
		}
	}
}

// The repos nerdr knows are those of the nerdr reached now: with another
// folder, one that has none, a service's name finds no repo of the folder
// there was, though they were asked for a moment ago.
func TestReposAreOfTheFolderReached(t *testing.T) {
	e, _, fake, src := setup(t)
	src.Repo = ""
	fake.folder, fake.repos = "/a", []string{"checkout"}
	inc := store.Incident{Service: "checkout"}
	if repos, _ := e.ReposFor(inc, src); len(repos) != 1 {
		t.Fatalf("in the first folder: %v", repos)
	}
	fake.folder, fake.repos = "/b", nil
	if repos, _ := e.ReposFor(inc, src); len(repos) != 0 {
		t.Fatalf("in a folder with no repos, still %v", repos)
	}
	// Nor when the new one cannot be asked.
	fake.folder, fake.repos = "/a", []string{"checkout"}
	e.ReposFor(inc, src)
	fake.folder, fake.down = "/c", true
	if repos, _ := e.ReposFor(inc, src); len(repos) != 0 {
		t.Fatalf("with the new folder's nerdr down, still %v", repos)
	}
}

// A private key read in three parts, its lines with a level before them,
// is in nothing made of the readings: the middle part has neither its
// beginning nor its end.
func TestKeyOverThreeReadings(t *testing.T) {
	e, _, _, src := setup(t)
	for i, part := range [][]logs.Entry{
		{entry("kms", "INFO starting"), entry("kms", "INFO -----BEGIN OPENSSH PRIVATE KEY-----")},
		{entry("kms", "INFO b3BlbnNzaC1rZXktdjEAAAAABG5vbmU"), entry("kms", "ERROR AAAEC3Hq8sEcReTkEyBoDyAAAA")},
		{entry("kms", "INFO c2Vjb25kUGFydE9mVGhlS2V5"), entry("kms", "INFO -----END OPENSSH PRIVATE KEY-----"), entry("kms", "ERROR key 4 could not be loaded")},
	} {
		for _, o := range e.group(src, part) {
			if all := o.Sample + o.Context + o.Template; strings.Contains(all, "b3Blbn") || strings.Contains(all, "SEcReT") || strings.Contains(all, "c2Vjb2") {
				t.Fatalf("reading %d: %+v", i+1, o)
			}
		}
	}
	// A trial of the source is no reading: it leaves no key begun.
	e.groupFrom(src, []logs.Entry{entry("kms", "INFO -----BEGIN PRIVATE KEY-----")}, map[string]bool{})
	if got := e.group(src, []logs.Entry{entry("kms", "ERROR AAAEC3Hq8sEcReTkEyBoDyAAAA could not be read")}); len(got) != 1 {
		t.Fatalf("after a trial with a key begun, a reading gave %+v", got)
	}
}

// What waits for the agent is listed in the order it takes it: the latest
// seen first, though it was found long ago, and what it failed on last.
func TestTriageQueueIsTheAgentsOrder(t *testing.T) {
	e, tr, _, src := setup(t)
	old := entry("api", "ERROR alpha broke")
	old.Time = time.Now().Add(-2 * time.Hour)
	e.Ingest(src, []logs.Entry{old})
	mid := entry("api", "ERROR beta broke")
	mid.Time = time.Now().Add(-time.Minute)
	e.Ingest(src, []logs.Entry{mid})
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")}) // the old one, seen again last
	queue, total, failed, err := e.TriageQueue(10)
	if err != nil || total != 2 || failed != 0 || len(queue) != 2 || !strings.Contains(queue[0].Inc.Template, "alpha") {
		t.Fatalf("the queue: %+v, %d, %v", queue, total, err)
	}
	// One the agent fails on goes last, with when it is tried again.
	tr.fn = func(in triage.Input) triage.Result { return triage.Result{Verdict: triage.CodeBug, Title: "x"} }
	tr.err = map[string]error{"alpha": errors.New("no answer")}
	e.Tick(context.Background())
	queue, total, failed, _ = e.TriageQueue(10)
	if total != 1 || failed != 1 || len(queue) != 1 || queue[0].Tries != 1 || queue[0].RetryAt == 0 {
		t.Fatalf("after a failure: %+v, %d waiting, %d failed", queue, total, failed)
	}
	if queue, _, _, _ = e.TriageQueue(0); len(queue) != 0 {
		t.Fatal("more are listed than asked for")
	}
}

// The last line of a key may be a few letters after a level: with the
// key known to be open it is of the key, whether its end is read with it
// or the time after. And nothing is kept of streams that are in no key.
func TestKeyWithAShortLastLine(t *testing.T) {
	e, _, _, src := setup(t)
	leaks := func(parts ...[]logs.Entry) {
		t.Helper()
		for i, part := range parts {
			for _, o := range e.group(src, part) {
				if all := o.Sample + o.Context + o.Template; strings.Contains(all, "QUJDRA") {
					t.Fatalf("reading %d: %+v", i+1, o)
				}
			}
		}
	}
	begin, tail, end := entry("kms", "INFO -----BEGIN PRIVATE KEY-----"), entry("kms", "ERROR QUJDRA=="), entry("kms", "INFO -----END PRIVATE KEY-----")
	after := entry("kms", "ERROR key 4 could not be loaded")
	leaks([]logs.Entry{begin, tail, end, after})
	leaks([]logs.Entry{begin, tail}, []logs.Entry{end, after})
	leaks([]logs.Entry{begin}, []logs.Entry{tail}, []logs.Entry{end, after})
	// A line of words is no key data, and ends it: the error is kept.
	if got := e.group(src, []logs.Entry{begin, entry("kms", "ERROR disk is full")}); len(got) != 1 {
		t.Fatalf("an error after a key that was never ended: %+v", got)
	}
	for i := 0; i < 50; i++ {
		e.group(src, []logs.Entry{entry(fmt.Sprintf("pod-%d", i), "ERROR something broke")})
	}
	e.mu.Lock()
	kept := len(e.keyIn)
	e.mu.Unlock()
	if kept != 0 {
		t.Fatalf("%d sources kept for streams that are in no key", kept)
	}
}

// What was approved for the nerdr of one folder is not sent to that of
// another, and the folder is not changed while anything is under way.
func TestTaskIsOfItsFolder(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	nd.folder = "/a"
	inc := proposed(t, e, src)
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := e.SaveSettings(map[string]string{KeyNerdrFolder: "/b"}); !errors.Is(err, ErrNerdrBusy) || e.Store.Setting(KeyNerdrFolder, "") != "" {
		t.Fatalf("the folder was changed with a task waiting: %v", err)
	}
	if err := e.SaveSettings(map[string]string{KeyAutoMaxOpen: "4"}); err != nil {
		t.Fatalf("another setting was refused: %v", err)
	}
	nd.folder = "/b" // changed all the same, as by a start with another folder
	e.Tick(ctx)
	ds, _ := e.Store.Dispatches(inc.ID)
	if len(nd.newTabs) != 0 || len(ds) != 1 || ds[0].State != store.DispatchFailed || ds[0].Folder != "/a" || !strings.Contains(ds[0].Error, "different receiver") {
		t.Fatalf("%d tabs asked for, the task is %+v", len(nd.newTabs), ds)
	}
	// With nothing under way the folder can be changed.
	if err := e.SaveSettings(map[string]string{KeyNerdrFolder: "/b"}); err != nil {
		t.Fatal(err)
	}
}

// A source's trial says of a repo nerdr does not know that it does not,
// also when nerdr knows none at all; with nerdr not answering it says
// nothing of it.
func TestTryTellsOfUnknownRepos(t *testing.T) {
	e, _, nd, src := setup(t)
	e.Open = func(store.Source) (source.Source, error) {
		return searchSource{[]logs.Entry{entry("web", "ERROR b broke")}}, nil
	}
	nd.repos = []string{} // it has none, and says so
	p, err := e.Try(context.Background(), src)
	if err != nil || len(p.Groups) != 1 || len(p.Groups[0].Unknown) != 1 {
		t.Fatalf("with nerdr knowing no repos: %+v, %v", p, err)
	}
	nd.repos = []string{"api"}
	if p, _ = e.Try(context.Background(), src); len(p.Groups[0].Unknown) != 0 {
		t.Fatalf("with the repo known: %+v", p)
	}
	nd.down = true
	if p, _ = e.Try(context.Background(), src); len(p.Groups[0].Unknown) != 0 {
		t.Fatalf("with nerdr not answering: %+v", p)
	}
	// A folder of task files knows of no repos, and has none unknown.
	nd.down, nd.folder = false, nerdr.FilesPrefix+"/tasks"
	if p, _ = e.Try(context.Background(), src); p.Groups[0].Repos != "api" || len(p.Groups[0].Unknown) != 0 {
		t.Fatalf("with a task folder: %+v", p)
	}
}

// Shadow mode's mark goes from an error when the repo its service's name
// gave is no longer one nerdr knows.
func TestShadowMarkGoesWithTheRepo(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Repo, src.Auto = "", true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	nd.folder, nd.repos = "/a", []string{"api"}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
	e.Tick(ctx)
	e.Store.SetSetting(KeyAutoMode, "shadow")
	e.Tick(ctx)
	if inc := one(t, e, store.StateProposed); !inc.AutoWould {
		t.Fatalf("not marked: %+v", inc)
	}
	nd.folder, nd.repos = "/b", nil
	e.Tick(ctx)
	if inc := one(t, e, store.StateProposed); inc.AutoWould {
		t.Fatal("still marked with its repo gone")
	}
}

// The short last line of a key is of the key in a structured line too,
// where it stands as the message: with the end read with it or after.
func TestKeyTailInAStructuredLine(t *testing.T) {
	e, _, _, src := setup(t)
	begin, end := entry("kms", "INFO -----BEGIN PRIVATE KEY-----"), entry("kms", "INFO -----END PRIVATE KEY-----")
	after := entry("kms", "ERROR key 4 could not be loaded")
	for _, tail := range []string{`{"level":"info","msg":"QUJDRA=="}`, `level=info msg="QUJDRA=="`, `ts=2026-01-01T00:00:00Z level=error msg=QUJDRA==`} {
		for _, parts := range [][][]logs.Entry{
			{{begin, entry("kms", tail), end, after}},
			{{begin, entry("kms", tail)}, {end, after}},
			{{begin}, {entry("kms", tail), end, after}},
		} {
			for i, part := range parts {
				got := e.group(src, part)
				for _, o := range got {
					if all := o.Sample + o.Context + o.Template; strings.Contains(all, "QUJDRA") {
						t.Fatalf("%s, reading %d of %d: %+v", tail, i+1, len(parts), o)
					}
				}
				if i == len(parts)-1 && (len(got) != 1 || !strings.Contains(got[0].Sample, "could not be loaded")) {
					t.Fatalf("%s: the error after the key: %+v", tail, got)
				}
			}
		}
	}
}

// One who approves by what a page showed of one nerdr's repos approves
// nothing when another nerdr is reached; an approval not yet sent can be
// taken back, by whoever made it, and one nerdr is asked for cannot.
func TestApprovalIsForTheFolderSeen(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	nd.folder = "/a"
	inc := proposed(t, e, src)
	nd.folder = "/b"
	if err := e.ApproveFor(inc.ID, store.GenAny, "user", "", "", "", "/a"); !errors.Is(err, ErrFolderChanged) {
		t.Fatalf("approved for a folder that is not reached: %v", err)
	}
	if ds, _ := e.Store.Dispatches(inc.ID); len(ds) != 0 {
		t.Fatalf("a task was made: %+v", ds)
	}
	nd.down = true // nerdr cannot be reached: what is approved waits
	if err := e.ApproveFor(inc.ID, store.GenAny, "user", "", "", "", "/b"); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	if err := e.SaveSettings(map[string]string{KeyNerdrFolder: "/c"}); !errors.Is(err, ErrNerdrBusy) {
		t.Fatalf("the folder was changed with a task waiting: %v", err)
	}
	if err := e.TakeBack(inc.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.Store.Incident(inc.ID); got.State != store.StateProposed {
		t.Fatalf("taken back, the error is %s", got.State)
	}
	if err := e.SaveSettings(map[string]string{KeyNerdrFolder: "/c"}); err != nil {
		t.Fatalf("with it taken back the folder cannot be changed: %v", err)
	}
	// Once nerdr is asked, it is not taken back.
	nd.down = false
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	if err := e.TakeBack(inc.ID); !errors.Is(err, store.ErrState) || len(nd.newTabs) != 1 {
		t.Fatalf("taken back after nerdr was asked: %v, %d tabs", err, len(nd.newTabs))
	}
}

// Tasks from a logmaster that did not keep which nerdr a task was for:
// those with nerdr are of the first folder this one is given, once, and
// one not yet sent is to be approved again.
func TestTasksFromAnEarlierVersion(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	sent, waiting := proposed(t, e, src), proposed2(t, e, src)
	e.Approve(sent.ID, "user", "", "")
	e.Tick(ctx) // asked for, with no folder kept
	e.Approve(waiting.ID, "user", "", "")
	if err := e.Store.AdoptDispatches("/a"); err != nil {
		t.Fatal(err)
	}
	e.Store.AdoptDispatches("/b") // once only
	ds, _ := e.Store.Dispatches(sent.ID)
	if len(ds) != 1 || ds[0].Folder != "/a" {
		t.Fatalf("the task that was with nerdr: %+v", ds)
	}
	nd.folder = "/a"
	before := len(nd.newTabs)
	e.Tick(ctx)
	ds, _ = e.Store.Dispatches(waiting.ID)
	if len(ds) != 1 || ds[0].State != store.DispatchFailed || !strings.Contains(ds[0].Error, "approve again") || len(nd.newTabs) != before {
		t.Fatalf("the task that was not sent: %+v, %d tabs asked for", ds, len(nd.newTabs)-before)
	}
}

// proposed2 is proposed for a second, other error.
func proposed2(t *testing.T, e *Engine, src store.Source) store.Incident {
	t.Helper()
	e.Ingest(src, []logs.Entry{entry("api", "ERROR another thing broke")})
	e.Tick(context.Background())
	incs, _, _ := e.Store.Find(store.Filter{States: []string{store.StateProposed}, Text: "another thing"}, 10, 0)
	if len(incs) != 1 {
		t.Fatalf("%d errors", len(incs))
	}
	return incs[0]
}

// An approval a person took back is the person's to decide: auto mode,
// which would take the error, leaves it, also when nerdr is reached again.
func TestTakenBackIsNotAutoModes(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	inc := proposed(t, e, src)
	e.Store.SetSetting(KeyAutoMode, "on")
	nd.down = true
	e.Tick(ctx) // auto mode approves; nerdr cannot be asked
	if got, _ := e.Store.Incident(inc.ID); got.State != store.StateApproved {
		t.Fatalf("auto mode left it %s", got.State)
	}
	if err := e.TakeBack(inc.ID); err != nil {
		t.Fatal(err)
	}
	nd.down = false
	e.Tick(ctx)
	e.Tick(ctx)
	if got, _ := e.Store.Incident(inc.ID); got.State != store.StateProposed || len(nd.newTabs) != 0 {
		t.Fatalf("taken back, it is %s with %d tabs asked for", got.State, len(nd.newTabs))
	}
	// A person can still send it.
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	if e.Tick(ctx); len(nd.newTabs) != 1 {
		t.Fatalf("%d tabs after a person approved", len(nd.newTabs))
	}
}

// A line of fields with a part of a key in it is dropped whole: the
// fields beside the key go nowhere. And the ids such lines carry are not
// taken for a key: after one that is never ended, the errors are kept.
func TestKeyInALineOfFields(t *testing.T) {
	e, _, _, src := setup(t)
	after := entry("kms", "ERROR key 4 could not be loaded")
	for _, part := range [][]logs.Entry{
		{entry("kms", `{"msg":"-----END PRIVATE KEY-----","credential":"hemmeleg-verdi"}`), after},
		{entry("kms", `{"credential":"hemmeleg-verdi","msg":"-----BEGIN PRIVATE KEY-----"}`), entry("kms", `{"msg":"-----END PRIVATE KEY-----"}`), after},
		{entry("kms", `credential=hemmeleg-verdi msg="-----BEGIN PRIVATE KEY-----"`), entry("kms", `msg="-----END PRIVATE KEY-----" credential=hemmeleg-verdi`), after},
	} {
		got := e.group(src, part)
		if len(got) != 1 || strings.Contains(got[0].Sample+got[0].Context+got[0].Template, "hemmeleg") {
			t.Fatalf("%s: %+v", part[0].Line, got)
		}
	}
	lines := []logs.Entry{entry("db", `{"level":"info","msg":"-----BEGIN PRIVATE KEY-----"}`)}
	for i := 0; i < 3; i++ {
		lines = append(lines, entry("db", fmt.Sprintf(`{"level":"error","msg":"database connection %d failed","trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"}`, i)))
	}
	if got := e.group(src, lines); len(got) != 1 || got[0].Count != 3 {
		t.Fatalf("errors with a trace id after a key that was never ended: %+v", got)
	}
	// So in the readings after it.
	if got := e.group(src, lines[1:]); len(got) != 1 || got[0].Count != 3 {
		t.Fatalf("in the next reading: %+v", got)
	}
}

// What a page shows of an error's repos is of one nerdr, named with them.
func TestReposSeenNameTheirFolder(t *testing.T) {
	e, _, nd, src := setup(t)
	nd.folder, nd.repos = "/a", []string{"api"}
	seen := e.ReposSeen(context.Background(), store.Incident{Service: "x"}, src)
	if seen.Folder != "/a" || len(seen.Repos) != 1 || len(seen.Known) != 1 || seen.To != "nerdr" || !seen.CanSend || seen.Task == "" {
		t.Fatalf("%+v", seen)
	}
}
