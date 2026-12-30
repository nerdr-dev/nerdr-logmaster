package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/source"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
	"sync"
)

// searched is a source whose search gives the lines it holds.
type searched struct{ lines []logs.Entry }

func (s searched) Poll(context.Context, string) ([]logs.Entry, string, error) { return nil, "", nil }
func (s searched) Search(context.Context, source.Query) ([]logs.Entry, bool, error) {
	return s.lines, false, nil
}

// A private key logged over several lines is left out of the log page
// as it is of the errors.
func TestSearchLeavesPrivateKeysOut(t *testing.T) {
	e, _, _, src := setup(t)
	body := []string{"-----BEGIN RSA PRIVATE KEY-----", "MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o", "Zk3mQw9xLc7VbN2fTy5uHs8aPd4gJr6eKi1oXz0vBn3mCq7wSt9yUl2hFa5dGe8", "-----END RSA PRIVATE KEY-----"}
	lines := []logs.Entry{entry("api", "INFO loading the key")}
	for _, l := range body {
		lines = append(lines, entry("api", l))
	}
	lines = append(lines, entry("api", "ERROR boom"))
	e.Open = func(store.Source) (source.Source, error) { return searched{lines}, nil }
	out, _, err := e.Search(context.Background(), src, source.Query{}, "", 100)
	if err != nil {
		t.Fatal(err)
	}
	all := ""
	for _, en := range out {
		all += en.Line + "\n"
	}
	if strings.Contains(all, "MIIEow") || strings.Contains(all, "Zk3mQw") || !strings.Contains(all, "ERROR boom") || !strings.Contains(all, "loading the key") {
		t.Fatalf("the search shows:\n%s", all)
	}
}

// What the agent failed on waits its time over a restart, and a person
// asking for it anew does not wait.
func TestTriageWaitOverRestart(t *testing.T) {
	e, tr, _, src := setup(t)
	ctx := context.Background()
	tr.err = map[string]error{"boom": errors.New("the agent is down")}
	e.Ingest(src, []logs.Entry{entry("api", "ERROR boom")})
	e.Tick(ctx)
	inc := one(t, e, store.StateNew)
	if n, at := e.TriageRetry(inc.ID); n != 1 || at <= time.Now().Unix() {
		t.Fatalf("after a failure: %d tries, again at %d", n, at)
	}
	// Another program on the same database: as after a restart.
	again := &Engine{Store: e.Store, Log: e.Log, Triager: tr, Nerdr: e.Nerdr}
	calls := tr.calls
	again.Tick(ctx)
	if tr.calls != calls {
		t.Fatal("after a restart the error was tried again at once")
	}
	if q, _, failed, _ := again.TriageQueue(10); failed != 1 || len(q) != 1 || q[0].Tries != 1 {
		t.Fatalf("the queue after a restart: %+v, %d failed", q, failed)
	}
	e.Store.ClearTriageWait(inc.ID) // as when a person asks for it anew
	tr.err = nil
	again.Tick(ctx)
	if tr.calls != calls+1 {
		t.Fatal("asked for anew, it still waited")
	}
	one(t, e, store.StateProposed)
}

// What keeps auto mode from an error is said, by auto mode's own conditions.
func TestAutoWhy(t *testing.T) {
	e, _, _, src := setup(t)
	e.Store.SetSetting(KeyAutoMode, "off")
	inc := proposed(t, e, src)
	if mode, why := e.AutoWhy(inc, src); mode != "off" || why != nil {
		t.Fatalf("off: %s, %v", mode, why)
	}
	e.Store.SetSettings(map[string]string{KeyAutoMode: "shadow", KeyAutoMinCount: "5", KeyAutoMinLevel: "fatal", KeyAutoMaxOpen: "0"})
	mode, why := e.AutoWhy(inc, src)
	all := strings.Join(why, "\n")
	for _, want := range []string{"does not allow auto mode", "seen 1 of 5 required occurrences", "requires fatal", "0 of 0 max concurrent fixes"} {
		if !strings.Contains(all, want) {
			t.Fatalf("%s: %q is not said in:\n%s", mode, want, all)
		}
	}
	// With nothing in the way, nothing is said, and shadow mode marks it.
	e.Store.SetSettings(map[string]string{KeyAutoMinCount: "1", KeyAutoMinLevel: "error", KeyAutoMaxOpen: "3"})
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	if _, why := e.AutoWhy(inc, src); len(why) != 0 {
		t.Fatalf("with nothing in the way: %v", why)
	}
	e.Tick(context.Background())
	if inc, _ = e.Store.Incident(inc.ID); !inc.AutoWould {
		t.Fatal("auto mode's own conditions say otherwise: it is not marked")
	}
}

// A source far behind passes over what is older than it is set to read
// back, and can be moved to the present.
func TestBacklogIsPassedOver(t *testing.T) {
	loki := source.Config{Kind: "loki", URL: "http://loki"}
	old := strconv.FormatInt(time.Now().Add(-72*time.Hour).UnixNano(), 10)
	at, moved := source.NotBefore(loki, old, 6*time.Hour)
	ns, _ := strconv.ParseInt(at, 10, 64)
	if back := time.Since(time.Unix(0, ns)); !moved || back < 5*time.Hour || back > 7*time.Hour {
		t.Fatalf("moved %v, to %v back", moved, back)
	}
	recent := strconv.FormatInt(time.Now().Add(-time.Hour).UnixNano(), 10)
	for _, c := range []struct {
		cfg    source.Config
		cursor string
		limit  time.Duration
	}{{loki, recent, 6 * time.Hour}, {loki, old, 0}, {loki, "", 6 * time.Hour}, {source.Config{Kind: "file", URL: "/x"}, "10", 6 * time.Hour}} {
		if at, moved := source.NotBefore(c.cfg, c.cursor, c.limit); moved || at != c.cursor {
			t.Fatalf("%+v was moved to %q", c, at)
		}
	}

	e, _, _, _ := setup(t)
	file := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(file, []byte(time.Now().Format("2006-01-02T15:04:05")+" ERROR an old one\n"), 0o600)
	id, _ := e.Store.SaveSource(store.Source{Name: "file", Kind: "file", URL: file, MinLevel: "error", PollSeconds: 3600, Enabled: true})
	if err := e.JumpToNow(id); err != nil {
		t.Fatal(err)
	}
	src, _ := e.Store.Source(id)
	if err := e.Poll(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if n := e.Store.StateCounts()[store.StateNew]; n != 0 {
		t.Fatalf("after the jump, %d errors were made of what was passed over", n)
	}
	fh, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(time.Now().Format("2006-01-02T15:04:05") + " ERROR a new one\n")
	fh.Close()
	src, _ = e.Store.Source(id)
	e.Poll(context.Background(), src)
	if n := e.Store.StateCounts()[store.StateNew]; n != 1 {
		t.Fatalf("what came after the jump made %d errors", n)
	}
}

// The files of ended tasks are put away, and a damaged task file is
// told of while the others are followed.
func TestTaskFolderIsKeptTidy(t *testing.T) {
	e, _, _, src := setup(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	sw := nerdr.NewSwitch(ctx, "/no/such/nerdr")
	e.Nerdr = sw
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-sw.Events():
				e.HandleEvent(ctx, ev)
			}
		}
	}()
	dir := filepath.Join(t.TempDir(), "tasks")
	if err := e.SaveSettings(map[string]string{KeyReceiver: "files", KeyTaskDir: dir, KeyAutoMode: "off"}); err != nil {
		t.Fatal(err)
	}
	inc := proposed(t, e, src)
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	var d store.Dispatch
	for i := 0; ; i++ {
		if ds, _ := e.Store.Dispatches(inc.ID); len(ds) == 1 && ds[0].State == store.DispatchOpen {
			d = ds[0]
			break
		} else if i > 200 {
			t.Fatalf("the task is not under way: %+v", ds)
		}
		time.Sleep(10 * time.Millisecond)
	}
	name := nerdr.TaskID(d.Branch)
	// Another task's file, damaged: said, and this task goes on.
	os.WriteFile(filepath.Join(dir, "logmaster-inc-999-1.task.json"), []byte("{"), 0o600)
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if p := e.Problems(); len(p) != 1 || !strings.Contains(p[0], "logmaster-inc-999-1") {
		t.Fatalf("what is wrong: %q", p)
	}
	if h := e.Health(); h.OK || h.Receiver != "task folder" {
		t.Fatalf("the health with a damaged file: %+v", h)
	}
	os.WriteFile(filepath.Join(dir, name+".status.json"), []byte(`{"state":"open","prs":[{"url":"https://example.test/1","state":"merged"}]}`), 0o600)
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if ds, _ := e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchDone {
		t.Fatalf("beside a damaged file, the task is %s", ds[0].State)
	}
	os.Remove(filepath.Join(dir, "logmaster-inc-999-1.task.json"))
	// Under way, its files stay; ended, they are put away.
	e.archive()
	for _, end := range []string{".task.json", ".status.json"} {
		if _, err := os.Stat(filepath.Join(dir, "done", name+end)); err != nil {
			t.Fatalf("%s was not put away: %v", name+end, err)
		}
	}
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if ds, _ := e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchDone {
		t.Fatalf("with its files put away, the task is %s", ds[0].State)
	}
	if h := e.Health(); !h.OK {
		t.Fatalf("the health after: %+v", h)
	}
}

// polled is a source that gives lines when polled, and keeps where it
// was asked to read from.
type polled struct {
	mu   sync.Mutex
	from []string
	give []logs.Entry
	next string
}

func (p *polled) Poll(_ context.Context, cursor string) ([]logs.Entry, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.from = append(p.from, cursor)
	return p.give, p.next, nil
}
func (p *polled) Search(context.Context, source.Query) ([]logs.Entry, bool, error) {
	return p.give, false, nil
}

// A source far behind is read from as far back as it is set to, and
// what is read then is recorded, with the place it was read to.
func TestFarBehindIsStillRecorded(t *testing.T) {
	e, _, _, _ := setup(t)
	id, _ := e.Store.SaveSource(store.Source{Name: "loki", Kind: "loki", URL: "http://loki:3100", MinLevel: "error", PollSeconds: 3600, Enabled: true, MaxBehindHours: 6})
	old := strconv.FormatInt(time.Now().Add(-72*time.Hour).UnixNano(), 10)
	src, _ := e.Store.Source(id)
	if err := e.Store.SetCursor(src, old); err != nil {
		t.Fatal(err)
	}
	// Worked out for the source as it was: not written to it as it is now.
	if err := e.Store.SetCursor(src, "1"); !errors.Is(err, store.ErrStale) {
		t.Fatalf("a place for the source as it was, written to it changed: %v", err)
	}
	src, _ = e.Store.Source(id)
	next := strconv.FormatInt(time.Now().UnixNano(), 10)
	p := &polled{give: []logs.Entry{entry("api", "ERROR boom")}, next: next}
	e.Open = func(store.Source) (source.Source, error) { return p, nil }
	if err := e.Poll(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	from, _ := strconv.ParseInt(p.from[0], 10, 64)
	if back := time.Since(time.Unix(0, from)); back < 5*time.Hour || back > 7*time.Hour {
		t.Fatalf("it was read from %v back", back)
	}
	if after, _ := e.Store.Source(id); after.Cursor != next {
		t.Fatalf("the place read to was not kept: %q", after.Cursor)
	}
	if n := e.Store.StateCounts()[store.StateNew]; n != 1 {
		t.Fatalf("%d errors were made of what was read", n)
	}
}

// A file source held to a folder reads no file a link leads out to,
// also one put there after the source was set up.
func TestFileSourceStaysInItsFolder(t *testing.T) {
	e, _, _, _ := setup(t)
	dir, outside := t.TempDir(), t.TempDir()
	e.FileDirs = []string{dir}
	now := time.Now().Format("2006-01-02T15:04:05")
	os.WriteFile(filepath.Join(outside, "secret.log"), []byte(now+" ERROR a secret of another\n"), 0o600)
	file := filepath.Join(dir, "app.log")
	os.WriteFile(file, []byte(now+" ERROR ours\n"), 0o600)
	id, _ := e.Store.SaveSource(store.Source{Name: "held", Kind: "file", URL: file, MinLevel: "error", PollSeconds: 3600, Enabled: true})
	src, _ := e.Store.Source(id)
	if err := e.Poll(context.Background(), src); err != nil || e.Store.StateCounts()[store.StateNew] != 1 {
		t.Fatalf("its own file: %v, %v", err, e.Store.StateCounts())
	}
	os.Remove(file)
	os.Symlink(filepath.Join(outside, "secret.log"), file)
	src, _ = e.Store.Source(id)
	if err := e.Poll(context.Background(), src); err == nil {
		t.Fatal("a link out of the folder, put in the file's place, was read")
	}
	if _, _, err := e.Search(context.Background(), src, source.Query{From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour)}, "", 10); err == nil {
		t.Fatal("a link out of the folder was searched")
	}
	if n := e.Store.StateCounts()[store.StateNew]; n != 1 {
		t.Fatalf("%d errors: one was made of a file outside the folder", n)
	}
	// And a path that goes out by a link and "..": it is in no folder.
	os.Symlink(outside, filepath.Join(dir, "out"))
	if err := source.CheckFile(e.FileDirs, dir+"/out/../"+filepath.Base(outside)+"/secret.log"); err == nil {
		t.Fatal("a path with .. in it was taken to be in the folder")
	}
	if err := source.CheckFile(e.FileDirs, filepath.Join(dir, "out", "secret.log")); err == nil {
		t.Fatal("a path through a link out of the folder may be set up")
	}
}

// A task whose file was damaged before it was first seen is not given
// up on after ten minutes: it was taken, and its client may be at work.
func TestDamagedBeforeFirstSeen(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	e.Approve(inc.ID, "user", "", "")
	nd.down = true
	e.Tick(ctx)
	nd.down = false
	e.Tick(ctx) // asked for; the fake makes a tab, which is taken away again here
	ds, _ := e.Store.Dispatches(inc.ID)
	nd.tabs = []nerdr.Tab{{ID: nerdr.TaskID(ds[0].Branch), Name: ds[0].Branch, Status: nerdr.Unreadable}}
	e.Store.UpdateDispatch(ds[0].ID, store.DispatchUpdate{State: str(store.DispatchRequested), TabID: str("")})
	defer func(was time.Duration) { requestTimeout = was }(requestTimeout)
	requestTimeout = -time.Second
	e.Tick(ctx)
	if ds, _ = e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchRequested {
		t.Fatalf("with its file there and damaged, the task is %s: %s", ds[0].State, ds[0].Error)
	}
	nd.tabs = nil // and with no file at all it is given up on
	e.Tick(ctx)
	if ds, _ = e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchFailed {
		t.Fatalf("with no file, the task is %s", ds[0].State)
	}
}

// The files of ended tasks are put away also when the folder is no
// longer what takes the tasks, and when their errors are deleted.
func TestPutAwayAfterAChange(t *testing.T) {
	e, _, _, src := setup(t)
	dir := filepath.Join(t.TempDir(), "tasks")
	nerdr.MakeTaskDir(dir)
	folder := nerdr.FilesPrefix + dir
	write := func(name string) {
		os.WriteFile(filepath.Join(dir, name+".task.json"), []byte("{}"), 0o600)
	}
	away := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, "done", name+".task.json"))
		return err == nil
	}
	// One task ended, sent to the folder; what takes the tasks is nerdr now.
	inc := proposed(t, e, src)
	d, err := e.Store.Approve(inc.ID, store.Dispatch{Repo: "api", Task: "x", Actor: "user", Folder: folder}, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.Store.UpdateDispatch(d.ID, store.DispatchUpdate{State: str(store.DispatchFailed)})
	name := nerdr.TaskID(d.Branch)
	write(name)
	e.archive()
	if !away(name) {
		t.Fatal("with another receiver now, the files of the old one were left")
	}
	// The same again, and the source deleted before the files are put away.
	os.Rename(filepath.Join(dir, "done", name+".task.json"), filepath.Join(dir, name+".task.json"))
	if err := e.Store.DeleteSource(src.ID); err != nil {
		t.Fatal(err)
	}
	e.archive()
	if !away(name) {
		t.Fatal("with the source deleted, the files of its tasks were left")
	}
	if left, _ := e.Store.ToArchive(nerdr.FilesPrefix); len(left) != 0 {
		t.Fatalf("still to be put away: %v", left)
	}
}

// The hour's share is counted as auto mode counts it: an approval of
// yours takes of it too, and the page says so.
func TestAutoWhyCountsAsAutoModeDoes(t *testing.T) {
	e, _, _, src := setup(t)
	src.Auto = true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	e.Store.SetSettings(map[string]string{KeyAutoMode: "shadow", KeyAutoPerHour: "1", KeyAutoMaxOpen: "5"})
	e.Ingest(src, []logs.Entry{entry("api", "ERROR boom"), entry("api", "ERROR another thing broke")})
	e.Tick(context.Background())
	incs, _ := e.Store.Incidents([]string{store.StateProposed}, 10, 0)
	if len(incs) != 2 {
		t.Fatalf("%d errors", len(incs))
	}
	if _, why := e.AutoWhy(incs[0], src); len(why) != 0 {
		t.Fatalf("before: %v", why)
	}
	if err := e.Approve(incs[1].ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	_, why := e.AutoWhy(incs[0], src)
	if all := strings.Join(why, "\n"); !strings.Contains(all, "1 of 1 max hourly approvals") {
		t.Fatalf("after an approval of yours took the hour's share: %q", all)
	}
	// And auto mode itself says the same.
	e.Store.SetSetting(KeyAutoMode, "on")
	if err := e.approve(incs[0].ID, "auto", "", "", &store.Auto{MaxOpen: 5, PerHour: 1, SourceVersion: src.Version}); !errors.Is(err, store.ErrAutoFull) {
		t.Fatalf("auto mode approving it: %v", err)
	}
}

// A search that gives one line out of the middle of a key, as the
// message of a JSON line, shows none of it.
func TestSearchOfOneLineOfAKey(t *testing.T) {
	e, _, _, src := setup(t)
	part := "MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o"
	e.Open = func(store.Source) (source.Source, error) {
		return searched{[]logs.Entry{entry("api", `{"level":"info","msg":"`+part+`","request":"r-1"}`), entry("api", `{"level":"error","msg":"order 12 could not be saved"}`)}}, nil
	}
	out, _, err := e.Search(context.Background(), src, source.Query{}, "", 100)
	if err != nil || len(out) != 2 {
		t.Fatal(err, len(out))
	}
	if all := out[0].Line + out[1].Line; strings.Contains(all, "MIIEow") || !strings.Contains(all, "order 12") {
		t.Fatalf("the search shows: %s", all)
	}
}

// The lines of a key logged as the error of a JSON line each, with a
// fixed message before it, are of the key: when errors are made, and in
// a search that gives one of them alone.
func TestKeyInTheErrorField(t *testing.T) {
	for _, field := range []string{"error", "err", "stack", "stacktrace", "stack_trace", "exception", "exc_info", "traceback"} {
		keyInField(t, field)
	}
}

func keyInField(t *testing.T, field string) {
	e, _, _, src := setup(t)
	line := func(data string) logs.Entry {
		return entry("api", `{"level":"error","msg":"could not load the key","`+field+`":"`+data+`"}`)
	}
	lines := []logs.Entry{line("-----BEGIN RSA PRIVATE KEY-----"), line("MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o"), line("Zk3mQw9xLc7VbN2fTy5uHs8aPd4gJr6eKi1oXz0vBn3mCq7wSt9yUl2hFa5dGe8"), line("-----END RSA PRIVATE KEY-----"),
		entry("api", `{"level":"error","msg":"order 12 could not be saved","error":"timeout"}`)}
	if err := e.Ingest(src, lines); err != nil {
		t.Fatal(err)
	}
	incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
	for _, inc := range incs {
		samples, _ := e.Store.Samples(inc.ID)
		for _, sm := range samples {
			if all := inc.Template + sm.Text + sm.Context; strings.Contains(all, "MIIEow") || strings.Contains(all, "Zk3mQw") {
				t.Fatalf("%s: a line of the key was kept: %s", field, all)
			}
		}
	}
	if len(incs) == 0 {
		t.Fatal("the error after the key was lost with it")
	}
	e.Open = func(store.Source) (source.Source, error) { return searched{lines[1:2]}, nil }
	out, _, _ := e.Search(context.Background(), src, source.Query{}, "", 10)
	if len(out) != 1 || strings.Contains(out[0].Line, "MIIEow") {
		t.Fatalf("%s: a search of one line of it shows: %+v", field, out)
	}
}

// A field that is a long name in letters is no key, and one that may
// be a line of a key is left out with the event kept: its message and
// its level are what the error is.
func TestALongNameIsNoKey(t *testing.T) {
	e, _, _, src := setup(t)
	lines := []logs.Entry{
		entry("api", `{"level":"error","msg":"request failed","exception":"InvalidDataAccessApiUsageException"}`),
		entry("web", `{"level":"error","msg":"could not load the key","error":"MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o"}`)}
	e.Open = func(store.Source) (source.Source, error) { return searched{lines}, nil }
	out, _, _ := e.Search(context.Background(), src, source.Query{}, "error", 10)
	if len(out) != 2 || !strings.Contains(out[0].Line, "InvalidDataAccessApiUsageException") || strings.Contains(out[1].Line, "MIIEow") || !strings.Contains(out[1].Line, "could not load the key") {
		t.Fatalf("the search shows: %+v", out)
	}
	if err := e.Ingest(src, lines); err != nil {
		t.Fatal(err)
	}
	incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
	if len(incs) != 2 {
		t.Fatalf("%d errors were made of the two events", len(incs))
	}
	all := ""
	for _, inc := range incs {
		samples, _ := e.Store.Samples(inc.ID)
		all += inc.Template + "\n" + samples[0].Text + "\n"
	}
	if !strings.Contains(all, "InvalidDataAccessApiUsageException") || !strings.Contains(all, "request failed") || !strings.Contains(all, "could not load the key") || strings.Contains(all, "MIIEow") {
		t.Fatalf("kept of them:\n%s", all)
	}
}

// A line of a key with a slash in it, written in JSON as \/, is left
// out all the same, and the numbers of the line stay as they were.
func TestKeyLineWithAnEscapedSlash(t *testing.T) {
	e, _, _, src := setup(t)
	lines := []logs.Entry{entry("api", `{"level":"error","msg":"MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pW\/8eYb6sNvGt4hRj1o","order":12345678901234567890,"note":"a<b"}`)}
	e.Open = func(store.Source) (source.Source, error) { return searched{lines}, nil }
	out, _, _ := e.Search(context.Background(), src, source.Query{}, "", 10)
	if len(out) != 1 || strings.Contains(out[0].Line, "MIIEow") || strings.Contains(out[0].Line, "8eYb6s") || !strings.Contains(out[0].Line, "12345678901234567890") {
		t.Fatalf("the search shows: %+v", out)
	}
	if err := e.Ingest(src, lines); err != nil {
		t.Fatal(err)
	}
	for _, inc := range func() []store.Incident { i, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0); return i }() {
		samples, _ := e.Store.Samples(inc.ID)
		if all := inc.Template + samples[0].Text; strings.Contains(all, "MIIEow") || strings.Contains(all, "8eYb6s") {
			t.Fatalf("kept: %s", all)
		}
	}
}

// A line with two fields for its message, a fixed one and a line of a
// key, has the key found in the second.
func TestKeyInTheSecondMessageField(t *testing.T) {
	e, _, _, src := setup(t)
	part := "MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o"
	alone := []logs.Entry{entry("api", `{"level":"error","msg":"key load failed","message":"`+part+`"}`)}
	e.Open = func(store.Source) (source.Source, error) { return searched{alone}, nil }
	out, _, _ := e.Search(context.Background(), src, source.Query{}, "", 10)
	if len(out) != 1 || strings.Contains(out[0].Line, "MIIEow") || !strings.Contains(out[0].Line, "key load failed") {
		t.Fatalf("the search shows: %+v", out)
	}
	// And within a key that is open, such a line is of it.
	line := func(data string) logs.Entry {
		return entry("api", `{"level":"error","msg":"key load failed","message":"`+data+`"}`)
	}
	if err := e.Ingest(src, []logs.Entry{line("-----BEGIN RSA PRIVATE KEY-----"), line(part), line("Zk3mQw9xLc7VbN2fTy5uHs8aPd4gJr6eKi1oXz0vBn3mCq7wSt9yUl2hFa5dGe8"), line("-----END RSA PRIVATE KEY-----"), alone[0]}); err != nil {
		t.Fatal(err)
	}
	incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
	for _, inc := range incs {
		samples, _ := e.Store.Samples(inc.ID)
		for _, sm := range samples {
			if all := inc.Template + sm.Text + sm.Context; strings.Contains(all, "MIIEow") || strings.Contains(all, "Zk3mQw") {
				t.Fatalf("kept: %s", all)
			}
		}
	}
	if len(incs) == 0 {
		t.Fatal("the event with the key left out of it was lost")
	}
}

// A task approved and not yet sent, whose file is there and damaged,
// is not written over: the task waits, and the file stays as it is.
func TestDamagedFileOfAPendingTask(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	nd.down = true
	e.Approve(inc.ID, "user", "", "")
	e.Tick(ctx)
	ds, _ := e.Store.Dispatches(inc.ID)
	if ds[0].State != store.DispatchPending {
		t.Fatalf("with nothing reached, the task is %s", ds[0].State)
	}
	nd.down = false
	nd.tabs = []nerdr.Tab{{ID: nerdr.TaskID(ds[0].Branch), Name: ds[0].Branch, Status: nerdr.Unreadable}}
	e.Tick(ctx)
	if ds, _ = e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchPending || len(nd.newTabs) != 0 {
		t.Fatalf("with its file there and damaged, the task is %s and was sent %d times", ds[0].State, len(nd.newTabs))
	}
	nd.tabs = nil // put right by being taken away: it is sent
	e.Tick(ctx)
	if len(nd.newTabs) != 1 {
		t.Fatalf("with the file gone, the task was sent %d times", len(nd.newTabs))
	}
}

// A key logged a line at a time as the message of an error that is an
// object, with a fixed message beside it, is found there: the whole of
// it, and one line of it alone.
func TestKeyInANestedError(t *testing.T) {
	for _, in := range []string{"message", "msg", "stack", "deep"} {
		e, _, _, src := setup(t)
		part := "MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o"
		line := func(data string) logs.Entry {
			if in == "deep" { // an object in the object: error.message.msg
				return entry("api", `{"level":"error","msg":"key load failed","error":{"type":"KeyError","message":{"msg":"`+data+`"}},"n":3}`)
			}
			return entry("api", `{"level":"error","msg":"key load failed","error":{"type":"KeyError","`+in+`":"`+data+`"},"n":3}`)
		}
		e.Open = func(store.Source) (source.Source, error) { return searched{[]logs.Entry{line(part)}}, nil }
		out, _, _ := e.Search(context.Background(), src, source.Query{}, "", 10)
		if len(out) != 1 || strings.Contains(out[0].Line, "MIIEow") || !strings.Contains(out[0].Line, "key load failed") || !strings.Contains(out[0].Line, "KeyError") {
			t.Fatalf("%s: the search shows: %+v", in, out)
		}
		if err := e.Ingest(src, []logs.Entry{line("-----BEGIN RSA PRIVATE KEY-----"), line(part), line("Zk3mQw9xLc7VbN2fTy5uHs8aPd4gJr6eKi1oXz0vBn3mCq7wSt9yUl2hFa5dGe8"), line("-----END RSA PRIVATE KEY-----"),
			entry("api", `{"level":"error","msg":"order 12 could not be saved","error":{"message":"timeout"}}`)}); err != nil {
			t.Fatal(err)
		}
		incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
		for _, inc := range incs {
			samples, _ := e.Store.Samples(inc.ID)
			for _, sm := range samples {
				if all := inc.Template + sm.Text + sm.Context; strings.Contains(all, "MIIEow") || strings.Contains(all, "Zk3mQw") {
					t.Fatalf("%s: kept: %s", in, all)
				}
			}
		}
		if len(incs) == 0 {
			t.Fatalf("%s: the error after the key was lost with it", in)
		}
	}
}

// One line of a key after a logger's time and level, alone in a search
// or before an error in what was read, is left out.
func TestKeyLineAfterATimeAndALevel(t *testing.T) {
	e, _, _, src := setup(t)
	part := "2026-12-21T12:00:00Z INFO MIIEowIBAAKCAQEAx7Qy0f8mVh2n4Tq1u9zLrX3cJ5aK2pWd8eYb6sNvGt4hRj1o"
	e.Open = func(store.Source) (source.Source, error) { return searched{[]logs.Entry{entry("api", part)}}, nil }
	out, _, _ := e.Search(context.Background(), src, source.Query{}, "", 10)
	if len(out) != 1 || strings.Contains(out[0].Line, "MIIEow") {
		t.Fatalf("the search shows: %+v", out)
	}
	// Read without the key's beginning, it is not the context of the next error.
	if err := e.Ingest(src, []logs.Entry{entry("api", part), entry("api", "2026-12-21T12:00:01Z ERROR order 12 could not be saved"),
		entry("api", "2026-12-21T12:00:02Z ERROR payment of 3 items failed for the customer")}); err != nil {
		t.Fatal(err)
	}
	incs, _ := e.Store.Incidents([]string{store.StateNew}, 10, 0)
	if len(incs) != 2 {
		t.Fatalf("%d errors: a line of words after a time and a level was taken for a key, or the key for an error", len(incs))
	}
	for _, inc := range incs {
		samples, _ := e.Store.Samples(inc.ID)
		if all := samples[0].Text + samples[0].Context; strings.Contains(all, "MIIEow") {
			t.Fatalf("kept with an error: %s", all)
		}
	}
}

// Where nothing names a repo, triage chooses among nerdr's: a person has
// it filled in, and auto mode sends to it only when the settings let it.
func TestTriageChoosesRepo(t *testing.T) {
	e, tr, fake, src := setup(t)
	fake.repos = []string{"shop", "web"}
	src.Repo, src.Auto = "", true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	var given []string
	tr.fn = func(in triage.Input) triage.Result {
		given = in.Repos
		return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", Repo: "shop"}
	}
	e.Store.SetSetting(KeyAutoMode, "on")
	ctx := context.Background()
	e.Ingest(src, []logs.Entry{entry("checkout", "ERROR alpha broke")})
	e.Tick(ctx)
	e.Tick(ctx)
	inc := one(t, e, store.StateProposed)
	if len(given) != 2 {
		t.Fatalf("triage was given the repos %v", given)
	}
	if repos, from := e.ReposFor(inc, src); len(repos) != 1 || repos[0] != "shop" || from != fromTriage {
		t.Fatalf("repos %v from %q", repos, from)
	}
	if _, why := e.AutoWhy(inc, src); len(why) != 1 || !strings.Contains(why[0], "chosen by the triage agent") {
		t.Fatalf("why auto mode waits: %q", why)
	}
	// What the source says comes first, and triage is then not asked.
	named := src
	named.Repo = "web"
	if repos, _ := e.ReposFor(inc, named); repos[0] != "web" {
		t.Fatalf("with a default, %v", repos)
	}
	e.Store.SetSetting(KeyAutoGuessed, "1")
	e.Tick(ctx)
	if ds, _ := e.Store.Dispatches(inc.ID); len(ds) != 1 || ds[0].Repo != "shop" {
		t.Fatalf("allowed to, auto mode sent %+v", ds)
	}
}

// A repo triage chose and nerdr no longer has is none.
func TestTriagedRepoGone(t *testing.T) {
	e, _, fake, src := setup(t)
	src.Repo = ""
	fake.repos = []string{"web"}
	if repos, _ := e.ReposFor(store.Incident{Service: "x", TriageRepo: "shop"}, src); len(repos) != 0 {
		t.Fatalf("a repo nerdr has not: %v", repos)
	}
}

// An invalid answer is asked for once more, each run counted for itself,
// and not when the day's limit is reached, triage is turned off or the
// error is decided on meanwhile.
func TestInvalidAnswerIsAskedForAgain(t *testing.T) {
	bad := triage.Result{Verdict: triage.Unknown, Reason: "not valid", In: 5, Invalid: true}
	good := triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", In: 5}
	for name, c := range map[string]struct {
		limit   string
		between func(e *Engine, id int64) // done while the first run is on
		second  triage.Result
		fails   bool
		runs    int
		verdict string
	}{
		"good the second":  {limit: "9", second: good, runs: 2, verdict: triage.CodeBug},
		"bad both times":   {limit: "9", second: bad, runs: 2, verdict: triage.Unknown},
		"the second fails": {limit: "9", fails: true, runs: 2, verdict: triage.Unknown},
		"limit of one":     {limit: "1", second: good, runs: 1, verdict: triage.Unknown},
		"limit of two":     {limit: "2", second: good, runs: 2, verdict: triage.CodeBug},
		"turned off": {limit: "9", second: good, runs: 1, verdict: triage.Unknown,
			between: func(e *Engine, _ int64) { e.Store.SetSetting(KeyTriageEnabled, "0") }},
		"put away": {limit: "9", second: good, runs: 1, verdict: "",
			between: func(e *Engine, id int64) { e.Store.SetState(id, store.StateDismissed, store.StateNew) }},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _, src := setup(t)
			e.Store.SetSetting(KeyTriageDaily, c.limit)
			e.Ingest(src, []logs.Entry{entry("api", "ERROR alpha broke")})
			id := one(t, e, store.StateNew).ID
			var again []bool
			e.Triager = triagerFunc(func(in triage.Input) (triage.Result, error) {
				again = append(again, in.Again)
				if len(again) == 1 {
					if c.between != nil {
						c.between(e, id)
					}
					return bad, nil
				}
				if c.fails {
					return triage.Result{In: 5}, errors.New("broke")
				}
				return c.second, nil
			})
			e.triagePending(context.Background())
			if len(again) != c.runs || again[0] || (c.runs == 2 && !again[1]) {
				t.Fatalf("runs, as asked again: %v; want %d", again, c.runs)
			}
			if runs, in, _, _, _ := e.Store.TriageStats(time.Now().Add(-time.Hour)); runs != c.runs || in != int64(5*c.runs) {
				t.Fatalf("%d runs with %d tokens written down", runs, in)
			}
			if inc, _ := e.Store.Incident(id); inc.Verdict != c.verdict {
				t.Fatalf("judged %q, want %q", inc.Verdict, c.verdict)
			}
		})
	}
}

// What the user says on how to judge goes to the agent: that for all
// sources first, then that for the one the error is of.
func TestTriageGuide(t *testing.T) {
	e, tr, _, src := setup(t)
	var got []string
	tr.fn = func(in triage.Input) triage.Result {
		got = append(got, in.Guide)
		return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r"}
	}
	judge := func(line string) {
		e.Ingest(src, []logs.Entry{entry("api", line)})
		e.triagePending(context.Background())
	}
	judge("ERROR alpha broke")
	e.Store.SetSetting(KeyTriageGuide, "for all")
	src.TriageGuide = "for prod"
	if _, err := e.Store.SaveSource(src); err != nil {
		t.Fatal(err)
	}
	src, _ = e.Store.Source(src.ID)
	judge("ERROR beta failed")
	if len(got) != 2 || got[0] != "" || got[1] != "for all\n\nfor prod" {
		t.Fatalf("the agent was told %q", got)
	}
}

// A repo taken away from nerdr a moment ago is approved by no one, auto
// mode and what the source says included; the page says why, and a nerdr
// that does not answer stands in the way of nothing.
func TestRepoGoneIsNotApproved(t *testing.T) {
	for name, set := range map[string]func(*store.Source){
		"service name": func(s *store.Source) { s.Repo = "" },
		"default":      func(s *store.Source) { s.Repo = "checkout" },
		"map":          func(s *store.Source) { s.Repo, s.RepoMap = "", "check* = checkout" },
	} {
		for _, left := range [][]string{{"web"}, {}} {
			e, _, fake, src := setup(t)
			src.Auto = true
			set(&src)
			e.Store.SaveSource(src)
			src, _ = e.Store.Source(src.ID)
			fake.repos = []string{"checkout", "web"}
			e.Ingest(src, []logs.Entry{entry("checkout", "ERROR alpha broke")})
			e.triagePending(context.Background())
			inc := one(t, e, store.StateProposed)
			e.Store.SetSetting(KeyAutoMode, "on")
			if _, why := e.AutoWhy(inc, src); len(why) != 0 { // and what nerdr has is kept for a minute
				t.Fatalf("%s: auto mode waits: %q", name, why)
			}
			fake.repos = left
			var wrong *RepoError
			if err := e.approve(inc.ID, "auto", "", "", &store.Auto{MaxOpen: 3, PerHour: 3}); !errors.As(err, &wrong) {
				t.Errorf("%s, %v left: approved by auto mode: %v", name, left, err)
			}
			if err := e.Approve(inc.ID, "user", "", ""); !errors.As(err, &wrong) {
				t.Errorf("%s, %v left: approved by a person: %v", name, left, err)
			}
			e.autoSend()
			if ds, _ := e.Store.Dispatches(inc.ID); len(ds) != 0 {
				t.Errorf("%s, %v left: sent %+v", name, left, ds)
			}
			if _, why := e.AutoWhy(inc, src); len(why) != 1 {
				t.Errorf("%s, %v left: why auto mode waits: %q", name, left, why)
			}
			if name == "service name" {
				continue // it is no repo's until nerdr says so
			}
			fake.repos = nil
			if err := e.Approve(inc.ID, "user", "", "checkout"); err != nil {
				t.Errorf("%s: nerdr does not say, and it was refused: %v", name, err)
			}
		}
	}
}

// A task auto mode approved for a repo only triage named, still waiting
// for nerdr, goes back when that is no longer allowed: also right before
// it is sent. One for a repo the source maps to is sent all the same.
func TestGuessedQueueIsRecalled(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		for _, late := range []bool{false, true} {
			e, tr, fake, src := setup(t)
			src.Repo, src.Auto = "", true
			if mapped {
				src.RepoMap = "check* = shop"
			}
			e.Store.SaveSource(src)
			src, _ = e.Store.Source(src.ID)
			fake.repos = []string{"shop", "web"}
			tr.fn = func(triage.Input) triage.Result {
				return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", Repo: "shop"}
			}
			e.Store.SetSetting(KeyAutoMode, "on")
			e.Store.SetSetting(KeyAutoGuessed, "1")
			e.Ingest(src, []logs.Entry{entry("checkout", "ERROR alpha broke")})
			e.triagePending(context.Background())
			id := one(t, e, store.StateProposed).ID
			e.autoSend()
			ds, _ := e.Store.Dispatches(id)
			if len(ds) != 1 || ds[0].Guessed == mapped {
				t.Fatalf("mapped %v: approved %+v", mapped, ds)
			}
			e.Store.SetSetting(KeyAutoGuessed, "0")
			if !late { // else only the check right before it is sent is left
				e.autoSend()
			}
			e.dispatch(context.Background())
			want := 0
			if mapped {
				want = 1
			}
			if len(fake.newTabs) != want {
				t.Errorf("mapped %v, late %v: %d sent, want %d", mapped, late, len(fake.newTabs), want)
			}
			if !mapped {
				one(t, e, store.StateProposed)
			}
		}
	}
}

// A repo of the service's own name that nerdr got a moment ago comes
// before the one triage chose, for auto mode, the task and the page alike.
func TestNewRepoComesBeforeTheGuess(t *testing.T) {
	e, tr, fake, src := setup(t)
	src.Repo, src.Auto, src.TaskTemplate = "", true, "Fix it in {{repo}}."
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	fake.repos = []string{"shop"}
	tr.fn = func(triage.Input) triage.Result {
		return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", Repo: "shop"}
	}
	e.Ingest(src, []logs.Entry{entry("checkout", "ERROR alpha broke")})
	e.triagePending(context.Background())
	inc := one(t, e, store.StateProposed)
	warm := func() {
		fake.repos = []string{"shop"}
		if seen := e.ReposSeen(context.Background(), inc, src); len(seen.Repos) != 1 || seen.Repos[0] != "shop" {
			t.Fatalf("before: %+v", seen)
		}
		fake.repos = []string{"shop", "checkout"}
	}
	warm()
	if seen := e.ReposSeen(context.Background(), inc, src); seen.Repos[0] != "checkout" || !strings.HasPrefix(seen.Task, "Fix it in checkout.") {
		t.Fatalf("the page has %v and the task %.30q", seen.Repos, seen.Task)
	}
	warm()
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Store.SetSetting(KeyAutoGuessed, "1")
	e.autoSend()
	if ds, _ := e.Store.Dispatches(inc.ID); len(ds) != 1 || ds[0].Repo != "checkout" || ds[0].Guessed || !strings.HasPrefix(ds[0].Task, "Fix it in checkout.") {
		t.Fatalf("auto mode approved %+v", ds)
	}
}

// slowNerdr is a nerdr something happens during the asking of.
type slowNerdr struct {
	*fakeNerdr
	during func()
}

func (f *slowNerdr) Call(ctx context.Context, op string, p map[string]any, out any) error {
	if op == "repos" && f.during != nil {
		during := f.during
		f.during = nil
		during()
	}
	return f.fakeNerdr.Call(ctx, op, p, out)
}

// What happens while nerdr is asked for its repos counts: with triage
// turned off, or the error put away or deleted, nothing of it is sent to
// the agent.
func TestNothingIsSentAfterTheLookup(t *testing.T) {
	for name, during := range map[string]func(e *Engine, id int64){
		"turned off": func(e *Engine, _ int64) { e.Store.SetSetting(KeyTriageEnabled, "0") },
		"put away":   func(e *Engine, id int64) { e.Store.Dismiss(id) },
		"deleted": func(e *Engine, id int64) {
			inc, _ := e.Store.Incident(id)
			e.Store.DeleteSource(inc.SourceID)
		},
		"nothing": nil,
	} {
		e, _, fake, src := setup(t)
		fake.repos = []string{"shop"}
		nd := &slowNerdr{fakeNerdr: fake}
		e.Nerdr = nd
		e.Ingest(src, []logs.Entry{entry("x", "ERROR alpha broke")})
		id := one(t, e, store.StateNew).ID
		asked := false
		nd.during = func() {
			asked = true
			if during != nil {
				during(e, id)
			}
		}
		runs := 0
		e.Triager = triagerFunc(func(triage.Input) (triage.Result, error) {
			runs++
			return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r"}, nil
		})
		e.triagePending(context.Background())
		want := 0
		if during == nil {
			want = 1
		}
		if !asked || runs != want {
			t.Errorf("%s: nerdr asked %v, %d runs, want %d", name, asked, runs, want)
		}
		if waits, _ := e.Store.TriageWaits(); len(waits) != 0 {
			t.Errorf("%s: counted as a failure: %v", name, waits)
		}
	}
}

// Judged anew while nerdr is asked for its repos, an error is not sent by
// auto mode to the repo of the judgement before.
func TestAutoIsForTheJudgementItRead(t *testing.T) {
	e, tr, fake, src := setup(t)
	src.Repo, src.Auto = "", true
	e.Store.SaveSource(src)
	src, _ = e.Store.Source(src.ID)
	fake.repos = []string{"shop", "web"}
	nd := &slowNerdr{fakeNerdr: fake}
	e.Nerdr = nd
	repo := "shop"
	tr.fn = func(triage.Input) triage.Result {
		return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", Repo: repo}
	}
	e.Store.SetSetting(KeyAutoMode, "on")
	e.Store.SetSetting(KeyAutoGuessed, "1")
	e.Ingest(src, []logs.Entry{entry("checkout", "ERROR alpha broke")})
	e.triagePending(context.Background())
	inc := one(t, e, store.StateProposed)
	nd.during = func() {
		if err := e.Store.SetState(inc.ID, store.StateNew, store.StateProposed); err != nil {
			t.Fatal(err)
		}
		now, _ := e.Store.Incident(inc.ID)
		if err := e.Store.Triaged(inc.ID, now.Gen, store.StateProposed, triage.CodeBug, "t", "r", "web", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	limits := &store.Auto{MaxOpen: 5, PerHour: 5}
	if err := e.approve(inc.ID, "auto", "", "", limits); !errors.Is(err, store.ErrState) || nd.during != nil {
		t.Fatalf("approved on the judgement before: %v", err)
	}
	if err := e.approve(inc.ID, "auto", "", "", limits); err != nil {
		t.Fatal(err)
	}
	if ds, _ := e.Store.Dispatches(inc.ID); len(ds) != 1 || ds[0].Repo != "web" {
		t.Fatalf("approved %+v", ds)
	}
}

// The page has the task to write for other repos, where its template
// names them, and nothing of it when it does not.
func TestTaskForOtherRepos(t *testing.T) {
	e, _, fake, src := setup(t)
	fake.repos = []string{"shop", "web"}
	src.Repo, src.TaskTemplate = "shop", "Fix it in {{repo}}."
	e.Ingest(src, []logs.Entry{entry("x", "ERROR alpha broke on {{repo}}")})
	inc := one(t, e, store.StateNew)
	seen := e.ReposSeen(context.Background(), inc, src)
	if seen.RepoMark == "" || strings.Count(seen.TaskFor, seen.RepoMark) != 1 || strings.ReplaceAll(seen.TaskFor, seen.RepoMark, "shop") != seen.Task || !strings.HasPrefix(seen.Task, "Fix it in shop.") {
		t.Fatalf("mark %q, for others %.40q, the task %.40q", seen.RepoMark, seen.TaskFor, seen.Task)
	}
	src.TaskTemplate = "Fix it."
	if seen := e.ReposSeen(context.Background(), inc, src); seen.TaskFor != "" || !strings.HasPrefix(seen.Task, "Fix it.") {
		t.Fatalf("with no repo in it: %.40q, %.40q", seen.TaskFor, seen.Task)
	}
}

// failsOnce is a nerdr that does not answer the first time it is asked
// for its repos.
type failsOnce struct {
	*fakeNerdr
	asked int
}

func (f *failsOnce) Call(ctx context.Context, op string, p map[string]any, out any) error {
	if op == "repos" {
		if f.asked++; f.asked == 1 {
			return nerdr.ErrNotConnected
		}
	}
	return f.fakeNerdr.Call(ctx, op, p, out)
}

// Asked for its repos and not answering, nerdr is not asked again behind
// the back of the one who goes by it: what it says is never taken for
// silence.
func TestReposAreAskedForOnce(t *testing.T) {
	e, _, fake, _ := setup(t)
	fake.repos = []string{}
	nd := &failsOnce{fakeNerdr: fake}
	e.Nerdr = nd
	if known, said := e.reposNow(context.Background()); said || len(known) != 0 || nd.asked != 1 {
		t.Fatalf("not answered: %v, said %v, asked %d times", known, said, nd.asked)
	}
	if known, said := e.reposNow(context.Background()); !said || len(known) != 0 {
		t.Fatalf("answered with none: %v, said %v", known, said)
	}
	// And what it said last stands in when it does not answer.
	fake.repos = []string{"shop"}
	e.reposNow(context.Background())
	nd.asked = 0
	if known, said := e.reposNow(context.Background()); said || len(known) != 1 {
		t.Fatalf("not answered later: %v, said %v", known, said)
	}
}

// Back to wait for triage, whichever way, an error has no repo from the
// judgement that is gone.
func TestGuessGoesWithTheJudgement(t *testing.T) {
	for name, back := range map[string]func(e *Engine, id, rule int64) error{
		"suggested rule deleted": func(e *Engine, _, rule int64) error { return e.Store.DeleteRule(rule) },
		"rule it is under deleted": func(e *Engine, id, rule int64) error {
			return errors.Join(e.Store.AddToRule(id, rule), e.Store.DeleteRule(rule))
		},
		"retriage":          func(e *Engine, id, _ int64) error { return e.Store.SetState(id, store.StateNew, store.StateProposed) },
		"put away and back": func(e *Engine, id, _ int64) error { return errors.Join(e.Store.Dismiss(id), e.Store.Reopen(id)) },
	} {
		e, tr, fake, src := setup(t)
		src.Repo = ""
		e.Store.SaveSource(src)
		src, _ = e.Store.Source(src.ID)
		fake.repos = []string{"shop", "web"}
		var rule int64
		tr.fn = func(triage.Input) triage.Result {
			return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", Repo: "shop", RuleID: rule}
		}
		e.Ingest(src, []logs.Entry{entry("x", "ERROR beta failed")})
		if err := e.Store.Reject(one(t, e, store.StateNew).ID, "not ours", false, 0); err != nil {
			t.Fatal(err)
		}
		rules, _ := e.Store.Rules(src.ID)
		rule = rules[0].ID
		e.Ingest(src, []logs.Entry{entry("x", "ERROR alpha broke")})
		e.triagePending(context.Background())
		inc := one(t, e, store.StateProposed)
		if seen := e.ReposSeen(context.Background(), inc, src); len(seen.Repos) != 1 {
			t.Fatalf("%s: judged, the page has %v", name, seen.Repos)
		}
		if err := back(e, inc.ID, rule); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		inc, _ = e.Store.Incident(inc.ID)
		if seen := e.ReposSeen(context.Background(), inc, src); inc.State != store.StateNew || len(seen.Repos) != 0 {
			t.Errorf("%s: %s, and the page has %v", name, inc.State, seen.Repos)
		}
	}
}

// Of a long stack trace both ends are kept, the last cause with them.
func TestLongSampleKeepsItsCause(t *testing.T) {
	e, _, _, src := setup(t)
	text := "ERROR Request failed\n" + strings.Repeat("\tat org.lib.Wråp.call(Wrap.java:1)\n", 600) + "Caused by: java.lang.NullPointerException: address is null\n\tat com.acme.Zone.of(Zone.java:52)"
	e.Ingest(src, []logs.Entry{entry("x", text)})
	samples, _ := e.Store.Samples(one(t, e, store.StateNew).ID)
	s := samples[0].Text
	if !strings.HasPrefix(s, "ERROR Request failed\n") || !strings.HasSuffix(s, "Zone.java:52)") || !strings.Contains(s, "address is null") || !strings.Contains(s, "… (cut)") || len(s) > maxSample+20 || !utf8.ValidString(s) {
		t.Fatalf("%d bytes: %s", len(s), s)
	}
}

// The branch is called what the triage agent would, or the one who
// approves; with neither, after what went wrong. A second attempt has
// another name, and the folder of tasks finds each again.
func TestBranchIsCalledWhatItIsAbout(t *testing.T) {
	e, tr, nd, src := setup(t)
	ctx := context.Background()
	tr.fn = func(triage.Input) triage.Result {
		return triage.Result{Verdict: triage.CodeBug, Title: "Nil order", Reason: "r", Branch: "Handle/missing order"}
	}
	e.Ingest(src, []logs.Entry{entry("x", "ERROR alpha broke")})
	e.triagePending(ctx)
	inc := one(t, e, store.StateProposed)
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	nd.refuse = "no"
	e.Tick(ctx)
	inc = one(t, e, store.StateFailed)
	if err := e.ApproveFor(inc.ID, store.GenAny, "user", "", "", "guard orders", e.folderNow()); err != nil {
		t.Fatal(err)
	}
	var got []string
	ds, _ := e.Store.Dispatches(inc.ID)
	for _, d := range ds {
		got = append(got, d.Branch)
	}
	slices.Sort(got)
	if len(got) != 2 || !strings.HasPrefix(got[0], fmt.Sprintf("guard-orders-%d-try2-", inc.ID)) || !strings.HasPrefix(got[1], fmt.Sprintf("handle-missing-order-%d-", inc.ID)) {
		t.Fatalf("branches %v", got)
	}
	for _, c := range []struct {
		inc  store.Incident
		want string
	}{
		{store.Incident{TriageBranch: "日本", Title: "Nil order in Cart.total"}, "nil-order-in-cart-total"},
		{store.Incident{Template: "user <n> not found"}, "user-not-found"},
		{store.Incident{TriageBranch: "handle-missing-address-in-checkout"}, "handle-missing-address"},
		{store.Incident{}, "fix-error"},
	} {
		if got := BranchFor(c.inc); got != c.want {
			t.Errorf("%+v: %s", c.inc, got)
		}
	}
}

// A run that cannot be written down is not counted by the day's limit: no
// other is made until it is.
func TestRunNotWrittenDownStopsTriage(t *testing.T) {
	e, _, _, _ := setup(t)
	path := filepath.Join(t.TempDir(), "own.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.Store = st
	id, _ := st.SaveSource(store.Source{Name: "prod", Kind: "file", URL: "/x", MinLevel: "error", PollSeconds: 30, Enabled: true})
	src, _ := st.Source(id)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	st.SetSetting(KeyTriageDaily, "3")
	runs := 0
	e.Triager = triagerFunc(func(triage.Input) (triage.Result, error) {
		runs++
		return triage.Result{Verdict: triage.Unknown, Reason: "not valid", Invalid: true}, nil
	})
	exec(`CREATE TRIGGER full BEFORE INSERT ON triage_runs BEGIN SELECT RAISE(ABORT, 'database is full'); END`)
	e.Ingest(src, []logs.Entry{entry("x", "ERROR alpha broke")})
	e.triagePending(context.Background())
	e.Ingest(src, []logs.Entry{entry("x", "ERROR beta failed")})
	e.triagePending(context.Background())
	if runs != 1 {
		t.Fatalf("%d runs with none written down, want 1", runs)
	}
	// Written down at last it counts: two are left of three.
	exec(`DROP TRIGGER full`)
	e.triagePending(context.Background())
	e.Ingest(src, []logs.Entry{entry("x", "ERROR gamma fell")})
	e.triagePending(context.Background())
	if n, err := st.CountTriageRuns(time.Now().Add(-time.Hour)); runs != 3 || n != 3 || err != nil {
		t.Fatalf("%d runs, %d written down, %v; want 3", runs, n, err)
	}
	// Neither with a limit that is none, nor with the runs not to be read.
	st.SetSetting(KeyTriageDaily, "many")
	if !e.triageSpent() {
		t.Error("triage goes on with no limit to be read")
	}
	st.SetSetting(KeyTriageDaily, "100")
	if e.triageSpent() {
		t.Error("triage has stopped with the limit not reached")
	}
	exec(`ALTER TABLE triage_runs RENAME TO away`)
	if !e.triageSpent() {
		t.Error("triage goes on with its runs not to be counted")
	}
}

// A tab somebody else has in the same repo, called as the task's branch
// would be but for its code, is not taken for the task: it is sent, and
// their merged pull request fixes nothing here.
func TestAnotherTabIsNotTheTask(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	about := fmt.Sprintf("%s-%d", BranchFor(inc), inc.ID)
	for _, name := range []string{about, about + "-try2", fmt.Sprintf("logmaster/inc-%d-1", inc.ID)} {
		nd.tabs = append(nd.tabs, nerdr.Tab{ID: name, Branches: []nerdr.Branch{{Repo: "api", Branch: name, PRURL: "http://pr/1", PRState: "MERGED"}}})
	}
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	if len(nd.newTabs) != 1 || nd.newTabs[0]["branch"] != branchOf(e, inc, 1) {
		t.Fatalf("asked nerdr for %v", nd.newTabs)
	}
	if now, _ := e.Store.Incident(inc.ID); now.State == store.StateMerged {
		t.Fatal("fixed by a pull request of another's")
	}
}

// Repos are found by nerdr's own only with nerdr set up to take the
// tasks: with a folder of task files, or nothing, nobody is asked for
// them, the triage agent is not told to choose one, and one it chose
// while nerdr was there is not used.
func TestReposOfNerdrOnlyWithNerdr(t *testing.T) {
	for name, folder := range map[string]string{"nerdr": "/work", "a task folder": nerdr.FilesPrefix + "/tasks", "nothing": ""} {
		e, tr, fake, src := setup(t)
		src.Repo = ""
		e.Store.SaveSource(src)
		src, _ = e.Store.Source(src.ID)
		fake.repos = []string{"shop", "web"}
		nd := &folderNerdr{slowNerdr: slowNerdr{fakeNerdr: fake}, folder: folder}
		asked := false
		nd.during = func() { asked = true }
		e.Nerdr = nd
		var told []string
		tr.fn = func(in triage.Input) triage.Result {
			told = append(told, in.Repos...)
			return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r", Repo: "shop"}
		}
		e.Ingest(src, []logs.Entry{entry("web", "ERROR alpha broke"), entry("x", "ERROR beta failed")})
		e.triagePending(context.Background())
		with := name == "nerdr"
		if asked != with || (len(told) > 0) != with || e.UsesNerdr() != with {
			t.Errorf("%s: asked for repos %v, the agent told of %v", name, asked, told)
		}
		incs, _ := e.Store.Incidents([]string{store.StateProposed}, 10, 0)
		if len(incs) != 2 {
			t.Fatalf("%s: %d errors", name, len(incs))
		}
		for _, inc := range incs {
			seen := e.ReposSeen(context.Background(), inc, src)
			if (len(seen.Repos) > 0) != with || seen.Said != with {
				t.Errorf("%s: for %s the page has %v from %q, said %v", name, inc.Service, seen.Repos, seen.From, seen.Said)
			}
		}
	}
}

type folderNerdr struct {
	slowNerdr
	folder string
}

func (f *folderNerdr) Folder() string { return f.folder }
func (f *folderNerdr) Set() bool      { return f.folder != "" }

// With what takes the tasks changed while the agent is at it, a second
// try is with the repos of the new one, or none, and not of the old.
func TestSecondTryIsWithTheReposThereNow(t *testing.T) {
	for name, c := range map[string]struct {
		folder string
		want   []string
	}{
		"the same":      {"/work", []string{"shop"}},
		"another nerdr": {"/other", []string{"api", "web"}},
		"a task folder": {nerdr.FilesPrefix + "/tasks", nil},
		"nothing":       {"", nil},
	} {
		e, tr, fake, src := setup(t)
		src.Repo = ""
		e.Store.SaveSource(src)
		src, _ = e.Store.Source(src.ID)
		fake.repos = []string{"shop"}
		nd := &folderNerdr{slowNerdr: slowNerdr{fakeNerdr: fake}, folder: "/work"}
		e.Nerdr = nd
		var told [][]string
		tr.fn = func(in triage.Input) triage.Result {
			if told = append(told, in.Repos); len(told) == 1 {
				if nd.folder = c.folder; name != "the same" {
					fake.repos = []string{"api", "web"}
				}
				return triage.Result{Verdict: triage.Unknown, Reason: "not valid", Invalid: true}
			}
			return triage.Result{Verdict: triage.CodeBug, Title: "t", Reason: "r"}
		}
		e.Ingest(src, []logs.Entry{entry("x", "ERROR alpha broke")})
		e.triagePending(context.Background())
		if len(told) != 2 || !slices.Equal(told[0], []string{"shop"}) || !slices.Equal(told[1], c.want) {
			t.Errorf("%s: told of %v, want %v the second time", name, told, c.want)
		}
	}
}
