package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"logmaster/internal/logs"
	"logmaster/internal/nerdr"
	"logmaster/internal/source"
	"logmaster/internal/store"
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
	name := strings.ReplaceAll(d.Branch, "/", "-")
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
