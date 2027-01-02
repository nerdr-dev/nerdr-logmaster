package nerdr

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A task handed over as a file is there to be read, whole, and is a tab
// from then on; what its client says of it in the status file is what
// the tab says, and one the client gave up is no tab.
func TestTaskFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tasks")
	f := NewFiles(dir)
	ctx := context.Background()
	// The folder is made when it is chosen, never by what writes to it
	// or reads it: one that is not there is not an empty one.
	var gone State
	if ok, _ := f.Status(); ok || f.Call(ctx, "state", nil, &gone) == nil || f.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": "b", "task": "x"}, nil) == nil {
		t.Fatal("a folder that is not there was used")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("the folder was made by using it")
	}
	if err := MakeTaskDir(dir); err != nil {
		t.Fatal(err)
	}
	err := f.Call(ctx, "new_tab", map[string]any{"repos": []string{"api", "acme/web"}, "branch": "logmaster/inc-7-1", "task": "Fix it.", "agent": "claude"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "logmaster-inc-7-1.task.json"))
	var task TaskFile
	if err != nil || json.Unmarshal(body, &task) != nil || task.Format != 1 || task.Branch != "logmaster/inc-7-1" || len(task.Repos) != 2 ||
		task.Task != "Fix it." || task.Agent != "claude" || task.StatusFile != "logmaster-inc-7-1.status.json" {
		t.Fatalf("the task file: %s, %v", body, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*")); len(left) != 0 {
		t.Fatalf("left beside it: %v", left)
	}
	state := func() []Tab {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil {
			t.Fatal(err)
		}
		return st.Tabs
	}
	tabs := state()
	if len(tabs) != 1 || len(tabs[0].Branches) != 2 || tabs[0].Branches[0].Branch != "logmaster/inc-7-1" || tabs[0].Branches[0].PRURL != "" {
		t.Fatalf("with no status: %+v", tabs)
	}
	say := func(status string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, task.StatusFile), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	say(`{"state":"open","prs":[{"repo":"api","url":"https://example.test/pr/1","state":"MERGED","ci":"success"}]}`)
	if b := state()[0].Branches; b[0].PRState != "merged" || b[0].CI != "success" || b[1].PRURL != "" {
		t.Fatalf("with a pull request merged: %+v", b)
	}
	// GitHub is asked for a repo named as it names them, when that is
	// turned on: apart from the reading of the state, and not again at once.
	asked := 0
	f.Lookup = func() bool { return true }
	f.Pull = func(_ context.Context, repo, branch string) (StatusPull, bool, error) {
		asked++
		return StatusPull{URL: "https://example.test/" + repo + "/pull/2", State: "MERGED"}, repo == "acme/web" && branch == "logmaster/inc-7-1", nil
	}
	if state(); asked != 0 {
		t.Fatal("the reading of the state asked GitHub")
	}
	f.Refresh(ctx)
	if b := state()[0].Branches; b[1].PRState != "merged" || b[1].PRURL == "" || b[0].PRState != "merged" {
		t.Fatalf("with GitHub asked: %+v", b)
	}
	// Merged, it is not asked for again, however long after; nor is a
	// task that was given up, or one long past.
	f.mu.Lock()
	for k, was := range f.looked {
		was.at = was.at.Add(-time.Hour)
		f.looked[k] = was
	}
	f.mu.Unlock()
	if f.Refresh(ctx); asked != 1 {
		t.Fatalf("GitHub was asked %d times", asked)
	}
	say(`{"state":"failed","note":"could not build"}`)
	if tabs := state(); len(tabs) != 0 {
		t.Fatalf("given up, it is still %+v", tabs)
	}
	say(`{"state":"op`) // half written: read the next time, the task is still there
	if tabs := state(); len(tabs) != 1 {
		t.Fatalf("with a status half written: %+v", tabs)
	}
	// One that is wrong in a part says nothing, not the part before it.
	say(`{"state":"open","prs":[{"repo":"api","url":"https://example.test/pr/1","state":"merged"},{"repo":"acme/web","url":7,"state":"open"}]}`)
	f.Lookup = func() bool { return false }
	if b := state()[0].Branches; b[0].PRURL != "" || b[1].PRURL != "" {
		t.Fatalf("with a status wrong in a part: %+v", b)
	}
	// So with a pull request with no address, or of no one repo of two:
	// the merged one beside it is not all there is.
	for _, lacking := range []string{
		`{"repo":"acme/web","url":null,"state":"open"}`,
		`{"repo":"acme/web","state":"open"}`,
		`{"url":"https://example.test/pr/2","state":"open"}`,
		`{"repo":"other","url":"https://example.test/pr/2","state":"open"}`,
		`{"repo":"acme/web","url":"https://example.test/pr/2","state":null}`,
		`{"repo":"api","url":"https://example.test/pr/3","state":"open"}`, // a second of the same repo, after the merged one
	} {
		say(`{"state":"open","prs":[{"repo":"api","url":"https://example.test/pr/1","state":"merged"},` + lacking + `]}`)
		if b := state()[0].Branches; b[0].PRURL != "" || b[1].PRURL != "" {
			t.Fatalf("with %s in the status: %+v", lacking, b)
		}
	}
	// Two of one repo, the open one first: neither is taken for the fix.
	say(`{"state":"open","prs":[{"repo":"api","url":"https://example.test/pr/3","state":"open"},{"repo":"api","url":"https://example.test/pr/1","state":"merged"}]}`)
	if b := state()[0].Branches; b[0].PRURL != "" {
		t.Fatalf("with two pull requests of one repo: %+v", b)
	}
	// And with GitHub not asked any more, what it said before counts no
	// more; asked again, it does.
	say(`{"state":"open"}`)
	if b := state()[0].Branches; b[1].PRURL != "" {
		t.Fatalf("with the lookup turned off: %+v", b)
	}
	f.Lookup = func() bool { return true }
	if b := state()[0].Branches; b[1].PRState != "merged" {
		t.Fatalf("with the lookup turned on again: %+v", b)
	}
	if f.Refresh(ctx); asked != 1 {
		t.Fatalf("GitHub was asked of a task given up and taken back: %d times", asked)
	}
	// A task that cannot be read is not a task less, and does not stand
	// in the way of the others: it is there, with nothing known of it,
	// and what is wrong with it is said. So with one that is damaged:
	// empty, or no task. A file that is not named as the tasks are is no
	// task, whatever is in it.
	os.WriteFile(filepath.Join(dir, "notes.task.json"), []byte("not ours"), 0o600)
	for _, damaged := range []string{"", "{", `{"logmaster_task":1}`,
		`{"id":"logmaster-inc-9-1","branch":"logmaster/inc-7-1","repos":["api"]}`, // another task's branch
		`{"id":"logmaster-inc-9-1","branch":"logmaster/inc-9-1","repos":[]}`,
		`{"id":"logmaster-inc-9-1","branch":"logmaster/inc-9-1","repos":["api",""]}`,
		`{"id":"logmaster-inc-9-1","branch":"logmaster/inc-9-1","repos":["acme/bad repo"]}`, // no name a task is approved with
		`{"id":"logmaster-inc-9-1","branch":"logmaster-inc-9-1","repos":["api"]}`} {         // the same id, and not the branch
		os.WriteFile(filepath.Join(dir, "logmaster-inc-9-1.task.json"), []byte(damaged), 0o600)
		tabs := state()
		if len(tabs) != 2 || tabs[0].ID != "logmaster-inc-7-1" || len(tabs[0].Branches) != 2 || tabs[1].ID != "logmaster-inc-9-1" || len(tabs[1].Branches) != 0 {
			t.Fatalf("with a task file of %q, the state is %+v", damaged, tabs)
		}
		if p := f.Problems(); len(p) != 1 || !strings.Contains(p[0], "logmaster-inc-9-1.task.json") {
			t.Fatalf("with a task file of %q, what is wrong is said as %q", damaged, p)
		}
	}
	os.Remove(filepath.Join(dir, "logmaster-inc-9-1.task.json"))
	if tabs := state(); len(tabs) != 1 {
		t.Fatalf("readable again: %+v", tabs)
	}

	if p := f.Problems(); len(p) != 0 {
		t.Fatalf("with the file gone, there is still wrong: %q", p)
	}
	// The files of a task that is over are put away, out of what is read
	// and out of what a client lists; those of one under way stay.
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": "logmaster/inc-10-1", "task": "x"}, nil)
	os.WriteFile(filepath.Join(dir, "logmaster-inc-10-1.status.json"), []byte(`{"state":"open"}`), 0o600)
	if err := f.Call(ctx, "archive", map[string]any{"branches": []string{"logmaster/inc-10-1", "logmaster/inc-99-1", "../x"}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"logmaster-inc-10-1.task.json", "logmaster-inc-10-1.status.json"} {
		if _, err := os.Stat(filepath.Join(dir, "done", name)); err != nil {
			t.Fatalf("%s was not put away: %v", name, err)
		}
	}
	if tabs := state(); len(tabs) != 1 || tabs[0].ID != "logmaster-inc-7-1" {
		t.Fatalf("after the putting away: %+v", tabs)
	}

	// A folder with the letters of a pattern in its name is that folder.
	odd := NewFiles(filepath.Join(t.TempDir(), "tasks[1]*"))
	MakeTaskDir(filepath.Join(filepath.Dir(odd.dir), "tasks[1]*"))
	if err := odd.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": "logmaster/inc-8-1", "task": "x"}, nil); err != nil {
		t.Fatal(err)
	}
	var st State
	if err := odd.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
		t.Fatalf("in a folder named as a pattern: %+v, %v", st.Tabs, err)
	}
	// And the file a task is written through is made anew, for this user alone.
	if info, err := os.Stat(filepath.Join(dir, "logmaster-inc-7-1.task.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the task file is %v, %v", info.Mode(), err)
	}
	if err := f.Call(ctx, "new_tab", map[string]any{"branch": "x"}, nil); err == nil {
		t.Fatal("a task with no repo was written")
	}
	if err := f.Call(ctx, "repos", nil, nil); err == nil {
		t.Fatal("a folder answered which repos there are")
	}
}

// A task of two repos is not done while GitHub has not answered for one
// of them, though the other's pull request is merged; when GitHub stops
// answering, what it said last stands; and with little time a round,
// those that have waited longest are asked for first.
func TestLookupsThatDoNotAnswer(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	f.Lookup = func() bool { return true }
	answer := map[string]string{"acme/a": "merged"} // repo → state; none: GitHub does not answer
	var order []string
	f.Pull = func(_ context.Context, repo, _ string) (StatusPull, bool, error) {
		order = append(order, repo)
		state, ok := answer[repo]
		if !ok {
			return StatusPull{}, false, context.DeadlineExceeded
		}
		return StatusPull{URL: "https://example.test/" + repo, State: state}, state != "none", nil
	}
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/a", "acme/b"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	branches := func() []Branch {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatalf("%+v, %v", st, err)
		}
		return st.Tabs[0].Branches
	}
	age := func() { // past the time what GitHub said is taken to hold
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = was.at.Add(-time.Hour)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	f.Refresh(ctx)
	if b := branches(); b[0].PRState == "merged" || b[0].PRURL == "" {
		t.Fatalf("with the other repo not answered for, the first is %+v", b[0])
	}
	answer["acme/b"] = "open"
	age()
	f.Refresh(ctx)
	if b := branches(); b[0].PRState != "merged" || b[1].PRState != "open" {
		t.Fatalf("with both answered for: %+v", b)
	}
	delete(answer, "acme/b") // and then no answer: it was open, and is
	age()
	f.Refresh(ctx)
	if b := branches(); b[1].PRState != "open" {
		t.Fatalf("with no answer, what was open is %+v", b[1])
	}
	answer["acme/b"] = "none" // an answer that there is none is one
	age()
	f.Refresh(ctx)
	if b := branches(); b[1].PRURL != "" || b[0].PRState != "merged" {
		t.Fatalf("with none there: %+v", b)
	}

	// Time for one a round: each of three is asked for in turn.
	defer func(was time.Duration) { lookFor = was }(lookFor)
	g := NewFiles(t.TempDir())
	g.Lookup = f.Lookup
	order = nil
	g.Pull = func(c context.Context, repo, _ string) (StatusPull, bool, error) {
		order = append(order, repo)
		<-c.Done() // it takes all the time there is
		return StatusPull{}, false, c.Err()
	}
	g.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/x", "acme/y", "acme/z"}, "branch": "logmaster/inc-2-1", "task": "x"}, nil)
	lookFor = 20 * time.Millisecond
	for i := 0; i < 3; i++ {
		g.Refresh(ctx)
		g.mu.Lock()
		for k, was := range g.looked { // each is due again, the one asked for last the latest
			was.at = was.at.Add(-time.Hour)
			g.looked[k] = was
		}
		g.mu.Unlock()
	}
	if len(order) != 3 || order[0] == order[1] || order[1] == order[2] || order[0] == order[2] {
		t.Fatalf("asked for, a round each: %v", order)
	}
}

// With one repo, a pull request with no repo said and one that names it
// are two of the same repo; and a task long past is still asked for,
// seldom.
func TestOneRepoTwiceAndOldTasks(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	branch := func() Branch {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatalf("%+v, %v", st, err)
		}
		return st.Tabs[0].Branches[0]
	}
	open, merged := `{"url":"https://example.test/2","state":"open"}`, `{"repo":"acme/api","url":"https://example.test/1","state":"merged"}`
	for _, prs := range []string{open + "," + merged, merged + "," + open} {
		os.WriteFile(filepath.Join(dir, "logmaster-inc-1-1.status.json"), []byte(`{"state":"open","prs":[`+prs+`]}`), 0o600)
		if b := branch(); b.PRURL != "" {
			t.Fatalf("with %s: %+v", prs, b)
		}
	}
	os.Remove(filepath.Join(dir, "logmaster-inc-1-1.status.json"))

	// The task is made 61 days old.
	file := filepath.Join(dir, "logmaster-inc-1-1.task.json")
	body, _ := os.ReadFile(file)
	var task map[string]any
	json.Unmarshal(body, &task)
	task["created"] = time.Now().Add(-61 * 24 * time.Hour).UTC().Format(time.RFC3339)
	body, _ = json.Marshal(task)
	os.WriteFile(file, body, 0o600)
	asked, state := 0, "open"
	f.Lookup = func() bool { return true }
	f.Pull = func(context.Context, string, string) (StatusPull, bool, error) {
		asked++
		return StatusPull{URL: "https://example.test/9", State: state}, true, nil
	}
	age := func(d time.Duration) {
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = was.at.Add(-d)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	f.Refresh(ctx)
	if b := branch(); asked != 1 || b.PRState != "open" {
		t.Fatalf("an old task: asked %d times, %+v", asked, b)
	}
	age(time.Hour)
	if f.Refresh(ctx); asked != 1 {
		t.Fatalf("an old task was asked for again after an hour")
	}
	state = "merged"
	age(6 * time.Hour)
	f.Refresh(ctx)
	if b := branch(); asked != 2 || b.PRState != "merged" {
		t.Fatalf("a late merge of an old task: asked %d times, %+v", asked, b)
	}
}

// What GitHub said of one pull request says nothing of another the
// client names on the same branch: the first was closed, the second is
// open, and the task is not done.
func TestAnotherPullOnTheBranch(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api", "acme/web"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	answer := map[string]StatusPull{
		"acme/api": {URL: "https://example.test/api/pull/1", State: "closed"},
		"acme/web": {URL: "https://example.test/web/pull/5", State: "merged"},
	}
	asked := map[string]int{}
	f.Lookup = func() bool { return true }
	f.Pull = func(_ context.Context, repo, _ string) (StatusPull, bool, error) {
		asked[repo]++
		return answer[repo], true, nil
	}
	branches := func() []Branch {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatalf("%+v, %v", st, err)
		}
		return st.Tabs[0].Branches
	}
	age := func() {
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = was.at.Add(-time.Hour)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	// The first repo answered before the second said merged: a pull
	// request may have been opened in it between the two, so it is
	// asked again, soon, before the task is done.
	f.Refresh(ctx)
	if b := branches(); b[1].PRState == "merged" {
		t.Fatalf("done on an answer from before the merge, in the same round: %+v", b)
	}
	f.mu.Lock()
	for k, was := range f.looked {
		was.at = time.Now().Add(-time.Minute)
		f.looked[k] = was
	}
	f.mu.Unlock()
	f.Refresh(ctx)
	if b := branches(); asked["acme/api"] != 2 || asked["acme/web"] != 1 || b[0].PRState != "closed" || b[1].PRState != "merged" {
		t.Fatalf("as GitHub said, asked %v: %+v", asked, b)
	}
	// The client opens another in the first repo.
	os.WriteFile(filepath.Join(dir, "logmaster-inc-1-1.status.json"), []byte(`{"state":"open","prs":[{"repo":"acme/api","url":"https://example.test/api/pull/2","state":"open"}]}`), 0o600)
	if b := branches(); b[0].PRURL != "https://example.test/api/pull/2" || b[0].PRState != "open" {
		t.Fatalf("the pull request the client names was put aside for a closed one: %+v", b[0])
	}
	// While the client writes its status anew, half of it there: what
	// it says is not known, and the task is not done on what GitHub
	// said of the pull request before, with the other repo's merged.
	whole, _ := os.ReadFile(filepath.Join(dir, "logmaster-inc-1-1.status.json"))
	os.WriteFile(filepath.Join(dir, "logmaster-inc-1-1.status.json"), whole[:len(whole)/2], 0o600)
	for _, b := range branches() {
		if b.PRState == "merged" {
			t.Fatalf("with the status half written, a branch is said to be merged: %+v", b)
		}
	}
	if p := f.Problems(); len(p) != 1 {
		t.Fatalf("with the status half written: %q", p)
	}
	os.WriteFile(filepath.Join(dir, "logmaster-inc-1-1.status.json"), whole, 0o600)
	// A pipe under a task's name, and under a status' name, holds
	// nothing up: the other tasks are read.
	if syscall.Mkfifo(filepath.Join(dir, "logmaster-inc-2-1.task.json"), 0o600) == nil {
		f.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": "logmaster/inc-3-1", "task": "x"}, nil)
		syscall.Mkfifo(filepath.Join(dir, "logmaster-inc-3-1.status.json"), 0o600)
		done := make(chan []Tab, 1)
		go func() {
			var st State
			f.Call(ctx, "state", nil, &st)
			done <- st.Tabs
		}()
		select {
		case tabs := <-done:
			if len(tabs) != 3 || tabs[1].Status != Unreadable {
				t.Fatalf("with pipes in the folder: %+v", tabs)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a pipe in the folder held the reading of it")
		}
		os.Remove(filepath.Join(dir, "logmaster-inc-2-1.task.json"))
		os.Remove(filepath.Join(dir, "logmaster-inc-3-1.status.json"))
		os.Remove(filepath.Join(dir, "logmaster-inc-3-1.task.json"))
	}
	// And it is asked for anew, though the answer before was a closed one.
	age()
	answer["acme/api"] = StatusPull{URL: "https://example.test/api/pull/2/", State: "merged"}
	f.Refresh(ctx)
	if b := branches(); asked["acme/api"] != 3 || b[0].PRState != "merged" || asked["acme/web"] != 1 {
		t.Fatalf("asked %v; %+v", asked, b)
	}
	age()
	if f.Refresh(ctx); asked["acme/api"] != 3 {
		t.Fatalf("merged, it was asked for again: %v", asked)
	}

	// The other way round: the client said its pull request closed,
	// and GitHub finds another, open, on the branch. The task is not
	// done though the other repo's is merged.
	g := NewFiles(t.TempDir())
	g.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api", "acme/web"}, "branch": "logmaster/inc-9-1", "task": "x"}, nil)
	os.WriteFile(filepath.Join(g.dir, "logmaster-inc-9-1.status.json"), []byte(`{"state":"open","prs":[{"repo":"acme/api","url":"https://example.test/api/pull/1","state":"closed"}]}`), 0o600)
	os.Chtimes(filepath.Join(g.dir, "logmaster-inc-9-1.status.json"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	answer["acme/api"] = StatusPull{URL: "https://example.test/api/pull/2", State: "open"}
	g.Lookup, g.Pull = f.Lookup, f.Pull
	g.Refresh(ctx)
	g.mu.Lock()
	for k, was := range g.looked {
		was.at = time.Now().Add(-time.Hour)
		g.looked[k] = was
	}
	g.mu.Unlock()
	g.Refresh(ctx)
	var gs State
	g.Call(ctx, "state", nil, &gs)
	if b := gs.Tabs[0].Branches; b[0].PRState != "open" || b[0].PRURL != "https://example.test/api/pull/2" {
		t.Fatalf("an open pull request GitHub found was put aside for the closed one the client named: %+v", b)
	}

	// With one repo: the client's closed one, GitHub's other one open
	// and then merged, with no more said by the client. It is followed
	// to its merge, and then asked for no more.
	h := NewFiles(t.TempDir())
	h.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api"}, "branch": "logmaster/inc-8-1", "task": "x"}, nil)
	os.WriteFile(filepath.Join(h.dir, "logmaster-inc-8-1.status.json"), []byte(`{"state":"open","prs":[{"url":"https://example.test/api/pull/1","state":"closed","ci":"passing"}]}`), 0o600)
	os.Chtimes(filepath.Join(h.dir, "logmaster-inc-8-1.status.json"), time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	h.Lookup, h.Pull = f.Lookup, f.Pull
	one := func() Branch {
		t.Helper()
		h.mu.Lock()
		for k, was := range h.looked {
			was.at = time.Now().Add(-time.Hour)
			h.looked[k] = was
		}
		h.mu.Unlock()
		h.Refresh(ctx)
		var st State
		h.Call(ctx, "state", nil, &st)
		return st.Tabs[0].Branches[0]
	}
	if b := one(); b.PRState != "open" || b.PRURL != "https://example.test/api/pull/2" || b.CI != "" {
		t.Fatalf("the other one, open, and with no checks of the closed one's: %+v", b)
	}
	answer["acme/api"] = StatusPull{URL: "https://example.test/api/pull/2", State: "merged"}
	if b := one(); b.PRState != "merged" || b.PRURL != "https://example.test/api/pull/2" {
		t.Fatalf("the other one, merged: %+v", b)
	}
	was := asked["acme/api"]
	if one(); asked["acme/api"] != was {
		t.Fatal("merged, it was asked for again")
	}

	// A merged one GitHub named before the client said its own closed
	// is an older one, not what came in its place: the client's word
	// stands until GitHub has answered after it, also when the asking
	// fails, and GitHub is asked on.
	status8 := filepath.Join(h.dir, "logmaster-inc-8-1.status.json")
	os.WriteFile(status8, []byte(`{"state":"open","prs":[{"url":"https://example.test/api/pull/3","state":"closed"}]}`), 0o600)
	os.Chtimes(status8, time.Now().Add(time.Minute), time.Now().Add(time.Minute))
	fail := true
	pull := h.Pull
	h.Pull = func(c context.Context, repo, branch string) (StatusPull, bool, error) {
		if fail {
			asked[repo]++
			return StatusPull{}, false, context.DeadlineExceeded
		}
		return pull(c, repo, branch)
	}
	was = asked["acme/api"]
	if b := one(); b.PRState != "closed" || b.PRURL != "https://example.test/api/pull/3" || asked["acme/api"] != was+1 {
		t.Fatalf("on a merge from before the client's word: %+v, asked %d times more", b, asked["acme/api"]-was)
	}
	fail = false
	answer["acme/api"] = StatusPull{URL: "https://example.test/api/pull/4", State: "open"}
	if b := one(); b.PRState != "open" || b.PRURL != "https://example.test/api/pull/4" {
		t.Fatalf("the one opened after: %+v", b)
	}

	// A folder that is there and cannot be listed is what is wrong,
	// until it is read again.
	if os.Getuid() != 0 {
		os.Chmod(g.dir, 0o300)
		g.Call(ctx, "state", nil, &gs)
		if p := g.Problems(); len(p) != 1 || !strings.Contains(p[0], "cannot be read") {
			t.Fatalf("with a folder that cannot be listed: %q", p)
		}
		os.Chmod(g.dir, 0o700)
		if g.Call(ctx, "state", nil, &gs); len(g.Problems()) != 0 {
			t.Fatalf("with the folder read again: %q", g.Problems())
		}
		// Nor are its files archived, or taken for gone, meanwhile.
		os.Chmod(g.dir, 0o200)
		if err := g.archive([]string{"logmaster/inc-9-1"}); err == nil {
			t.Fatal("with a folder that cannot be searched, the files were taken for archived")
		}
		os.Chmod(g.dir, 0o700)
		if err := g.archive([]string{"logmaster/inc-9-1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(g.dir, archiveDir, "logmaster-inc-9-1.task.json")); err != nil {
			t.Fatalf("tried again, the file is not archived: %v", err)
		}
	}
}

// With no status file, a pull request GitHub says is closed is asked
// for on, and found merged later; and a folder, or a link to nothing,
// under a task's name is the task's file gone wrong, not no task.
func TestClosedThenMergedAndNoFile(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	state, asked := "closed", 0
	f.Lookup = func() bool { return true }
	f.Pull = func(context.Context, string, string) (StatusPull, bool, error) {
		asked++
		return StatusPull{URL: "https://example.test/1", State: state}, true, nil
	}
	tabs := func() []Tab {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil {
			t.Fatal(err)
		}
		return st.Tabs
	}
	age := func() {
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = was.at.Add(-time.Hour)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	f.Refresh(ctx)
	state = "merged"
	age()
	f.Refresh(ctx)
	if b := tabs()[0].Branches[0]; asked != 2 || b.PRState != "merged" {
		t.Fatalf("closed, then merged: asked %d times, %+v", asked, b)
	}
	// So with a status file in which the client says it is closed: the
	// same pull request, opened again and merged with no more said.
	g := NewFiles(t.TempDir())
	g.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/api"}, "branch": "logmaster/inc-2-1", "task": "x"}, nil)
	os.WriteFile(filepath.Join(g.dir, "logmaster-inc-2-1.status.json"), []byte(`{"state":"open","prs":[{"url":"https://example.test/1","state":"closed"}]}`), 0o600)
	g.Lookup, g.Pull = f.Lookup, f.Pull
	asked, state = 0, "merged"
	g.Refresh(ctx)
	var gs State
	g.Call(ctx, "state", nil, &gs)
	if b := gs.Tabs[0].Branches[0]; asked != 1 || b.PRState != "merged" {
		t.Fatalf("said to be closed, and merged since: asked %d times, %+v", asked, b)
	}
	for _, wrong := range []func(string){
		func(p string) { os.Mkdir(p, 0o700) },
		func(p string) { os.Symlink(filepath.Join(dir, "nothing-here"), p) },
	} {
		file := filepath.Join(dir, "logmaster-inc-1-1.task.json")
		os.Remove(file)
		wrong(file)
		got := tabs()
		if len(got) != 1 || got[0].ID != "logmaster-inc-1-1" || got[0].Status != Unreadable || len(f.Problems()) != 1 {
			t.Fatalf("the task is %+v, what is wrong %q", got, f.Problems())
		}
	}
}

// GitHub said a pull request was closed; the client then writes that
// the same one is open again, and that the other repo's is merged. The
// task is not done on GitHub's older word, and GitHub is asked anew.
func TestOpenedAgainAfterGitHubSaidClosed(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/a", "acme/b"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	answer := map[string]string{"acme/a": "closed", "acme/b": "open"}
	asked := map[string]int{}
	f.Lookup = func() bool { return true }
	f.Pull = func(_ context.Context, repo, _ string) (StatusPull, bool, error) {
		asked[repo]++
		return StatusPull{URL: "https://example.test/" + repo + "/pull/1", State: answer[repo]}, true, nil
	}
	branches := func() []Branch {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatalf("%+v, %v", st, err)
		}
		return st.Tabs[0].Branches
	}
	f.Refresh(ctx)
	status := filepath.Join(dir, "logmaster-inc-1-1.status.json")
	os.WriteFile(status, []byte(`{"state":"open","prs":[{"repo":"acme/a","url":"https://example.test/acme/a/pull/1","state":"open"},{"repo":"acme/b","url":"https://example.test/acme/b/pull/1","state":"merged"}]}`), 0o600)
	os.Chtimes(status, time.Now().Add(time.Minute), time.Now().Add(time.Minute)) // written after GitHub was asked
	b := branches()
	if b[0].PRState != "open" || b[1].PRState == "merged" {
		t.Fatalf("with the client's later word that it is open again: %+v", b)
	}
	// Asked anew soon, not when its time comes. When GitHub does not
	// answer then, its older word is no newer for having been asked:
	// the client's still stands, and the task is not done.
	soon := func() {
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = was.at.Add(-time.Minute)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	fail := true
	pull := f.Pull
	f.Pull = func(c context.Context, repo, branch string) (StatusPull, bool, error) {
		if fail {
			asked[repo]++
			return StatusPull{}, false, context.DeadlineExceeded
		}
		return pull(c, repo, branch)
	}
	soon()
	f.Refresh(ctx)
	if b = branches(); asked["acme/a"] != 2 || b[0].PRState != "open" || b[1].PRState == "merged" {
		t.Fatalf("after an asking that got no answer: asked %v, %+v", asked, b)
	}
	fail = false
	answer["acme/a"] = "open"
	soon()
	f.Refresh(ctx)
	if asked["acme/a"] != 3 {
		t.Fatalf("after the client's word, GitHub was asked %v", asked)
	}
	os.Chtimes(status, time.Now().Add(-time.Minute), time.Now().Add(-time.Minute))
	if b = branches(); b[0].PRState != "open" || b[1].PRState != "merged" {
		t.Fatalf("with GitHub asked anew: %+v", b)
	}
	// And when GitHub, asked after the client spoke, says closed, it is.
	answer["acme/a"] = "closed"
	f.mu.Lock()
	for k, was := range f.looked {
		was.at = was.at.Add(-time.Hour)
		f.looked[k] = was
	}
	f.mu.Unlock()
	f.Refresh(ctx)
	if b = branches(); b[0].PRState != "closed" {
		t.Fatalf("closed, by GitHub's later word: %+v", b)
	}
}

// A task too large to be read again is not written; and of a task's
// repos, one asked for again soon does not have the others asked for
// as soon.
func TestTooLargeATaskAndEachReposOwnTime(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	var refused *AnswerError
	err := f.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": "logmaster/inc-1-1", "task": strings.Repeat("x", maxTaskFile)}, nil)
	if !errors.As(err, &refused) {
		t.Fatalf("a task too large to be read again: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("files were written: %v", left)
	}

	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/a", "acme/b"}, "branch": "logmaster/inc-2-1", "task": "x"}, nil)
	asked := map[string]int{}
	f.Lookup = func() bool { return true }
	f.Pull = func(_ context.Context, repo, _ string) (StatusPull, bool, error) {
		asked[repo]++
		return StatusPull{URL: "https://example.test/" + repo, State: "open"}, true, nil
	}
	f.Refresh(ctx)
	// The client writes of the first repo's alone, after GitHub was asked.
	status := filepath.Join(dir, "logmaster-inc-2-1.status.json")
	os.WriteFile(status, []byte(`{"state":"open","prs":[{"repo":"acme/a","url":"https://example.test/acme/a","state":"open"}]}`), 0o600)
	os.Chtimes(status, time.Now().Add(time.Hour), time.Now().Add(time.Hour))
	f.mu.Lock()
	for k, was := range f.looked { // a minute on: past the soon, not past the usual
		was.at = was.at.Add(-time.Minute)
		f.looked[k] = was
	}
	f.mu.Unlock()
	f.Refresh(ctx)
	if asked["acme/a"] != 2 || asked["acme/b"] != 1 {
		t.Fatalf("asked: %v, want the first again and the second not", asked)
	}
}

// GitHub said the second repo had no pull request; one is opened
// since. Then the first is merged, and the asking for the second gets
// no answer: its old word does not end the task.
func TestOldAnswerDoesNotEndTheTask(t *testing.T) {
	f := NewFiles(t.TempDir())
	ctx := context.Background()
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/a", "acme/b"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	state := map[string]string{"acme/a": "open"}
	down := map[string]bool{}
	f.Lookup = func() bool { return true }
	f.Pull = func(_ context.Context, repo, _ string) (StatusPull, bool, error) {
		if down[repo] {
			return StatusPull{}, false, context.DeadlineExceeded
		}
		if state[repo] == "" {
			return StatusPull{}, false, nil
		}
		return StatusPull{URL: "https://example.test/" + repo, State: state[repo]}, true, nil
	}
	age := func() {
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = was.at.Add(-time.Hour)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	merged := func() bool {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatalf("%+v, %v", st, err)
		}
		for _, b := range st.Tabs[0].Branches {
			if b.PRState == "merged" {
				return true
			}
		}
		return false
	}
	f.Refresh(ctx)
	state["acme/a"], down["acme/b"] = "merged", true
	age()
	f.Refresh(ctx)
	if merged() {
		t.Fatal("the task is done on what GitHub said of the other repo before the merge")
	}
	// Asked again soon, before its usual time: a minute on is past
	// lookRetry and not past lookEvery.
	soon := func() {
		f.mu.Lock()
		for k, was := range f.looked {
			was.at = time.Now().Add(-time.Minute)
			f.looked[k] = was
		}
		f.mu.Unlock()
	}
	if lookRetry >= time.Minute || lookEvery <= time.Minute {
		t.Fatal("the test's minute is not between the two")
	}
	down["acme/b"] = false
	soon()
	f.Refresh(ctx)
	if !merged() {
		t.Fatal("with the other repo answered for after the merge, the task is not done")
	}

	// So when it is the client that says the first is merged, in a
	// status written after GitHub said the second had none.
	g := NewFiles(t.TempDir())
	g.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/a", "acme/b"}, "branch": "logmaster/inc-2-1", "task": "x"}, nil)
	g.Lookup, g.Pull = f.Lookup, f.Pull
	state["acme/a"], f = "open", g
	g.Refresh(ctx)
	status := filepath.Join(g.dir, "logmaster-inc-2-1.status.json")
	os.WriteFile(status, []byte(`{"state":"open","prs":[{"repo":"acme/a","url":"https://example.test/acme/a","state":"merged"}]}`), 0o600)
	os.Chtimes(status, time.Now().Add(time.Second), time.Now().Add(time.Second))
	down["acme/b"] = true
	soon()
	g.Refresh(ctx)
	if merged() {
		t.Fatal("the task is done on what GitHub said of the other repo before the client's merge")
	}
	down["acme/b"] = false
	soon()
	time.Sleep(1100 * time.Millisecond) // the asking is after the client's writing now
	g.Refresh(ctx)
	if !merged() {
		t.Fatal("with the other repo answered for after the client's merge, the task is not done")
	}
}

// GitHub said the first repo's pull request 1 merged. The client then
// writes that its 2 there is closed and the second repo's merged, and
// the asking for the first gets no answer: the old merge, of another
// pull request than the one shown, confirms nothing, and the task
// waits. And a status that is a link to nothing is a status not read.
func TestAMergePutAsideConfirmsNothing(t *testing.T) {
	f := NewFiles(t.TempDir())
	ctx := context.Background()
	f.Call(ctx, "new_tab", map[string]any{"repos": []string{"acme/a", "acme/b"}, "branch": "logmaster/inc-1-1", "task": "x"}, nil)
	down := false
	f.Lookup = func() bool { return true }
	f.Pull = func(_ context.Context, repo, _ string) (StatusPull, bool, error) {
		if repo == "acme/b" {
			return StatusPull{}, false, nil
		}
		if down {
			return StatusPull{}, false, context.DeadlineExceeded
		}
		return StatusPull{URL: "https://example.test/a/pull/1", State: "merged"}, true, nil
	}
	branches := func() []Branch {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil || len(st.Tabs) != 1 {
			t.Fatalf("%+v, %v", st, err)
		}
		return st.Tabs[0].Branches
	}
	f.Refresh(ctx)
	status := filepath.Join(f.dir, "logmaster-inc-1-1.status.json")
	os.WriteFile(status, []byte(`{"state":"open","prs":[{"repo":"acme/a","url":"https://example.test/a/pull/2","state":"closed"},{"repo":"acme/b","url":"https://example.test/b/pull/7","state":"merged"}]}`), 0o600)
	os.Chtimes(status, time.Now().Add(time.Minute), time.Now().Add(time.Minute))
	down = true
	f.mu.Lock()
	for k, was := range f.looked {
		was.at = time.Now().Add(-time.Hour)
		f.looked[k] = was
	}
	f.mu.Unlock()
	f.Refresh(ctx)
	if b := branches(); b[0].PRState != "closed" || b[1].PRState == "merged" {
		t.Fatalf("done on a merge put aside: %+v", b)
	}

	os.Remove(status)
	os.Symlink(filepath.Join(f.dir, "nothing-here"), status)
	if b := branches(); b[0].PRState == "merged" || len(f.Problems()) != 1 {
		t.Fatalf("with a status that is a link to nothing: %+v, %q", b, f.Problems())
	}
}

// A task's files go by the numbers in its branch, whatever it is called,
// and no two of the branches there can be give the same.
func TestTaskIDOfBranch(t *testing.T) {
	for branch, want := range map[string]string{
		"logmaster/inc-9-2":             "logmaster-inc-9-2",
		"handle-missing-address-9":      "logmaster-inc-9-1",
		"handle-missing-address-9-try2": "logmaster-inc-9-2",
		"handle-missing-9-k7qd":         "logmaster-inc-9-1-k7qd",
		"handle-missing-9-try2-k7qd":    "logmaster-inc-9-2-k7qd",
		"handle-404-9-try12-bcd2":       "logmaster-inc-9-12-bcd2",
		"http-500-in-api-9":             "logmaster-inc-9-1",
		"again-try2-9":                  "logmaster-inc-9-1",
		"error-7-9-try2":                "logmaster-inc-9-2",
	} {
		if got := TaskID(branch); got != want || !reBranch.MatchString(branch) {
			t.Errorf("%s: %s, want %s", branch, got, want)
		}
	}
	for _, branch := range []string{"../x-1", "x", "X-1", "a/b-1", "-1", "x-1\n"} {
		if reBranch.MatchString(branch) {
			t.Errorf("%q is taken for a task's branch", branch)
		}
	}
}

// Two tasks of the same error's number, one of them approved before the
// database was put back to an older copy, are two: neither's file nor
// status is the other's, and putting one away leaves the other.
func TestTasksOfOneNumberAreTwo(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	ctx := context.Background()
	const older, newer = "api-9-k7qd", "api-9-bcd2"
	add := func(branch string) {
		t.Helper()
		if err := f.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": branch, "task": branch}, nil); err != nil {
			t.Fatal(err)
		}
	}
	state := func() map[string]string {
		t.Helper()
		var st State
		if err := f.Call(ctx, "state", nil, &st); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, tab := range st.Tabs {
			for _, b := range tab.Branches {
				out[b.Branch] = b.PRState
			}
		}
		return out
	}
	add(older)
	os.WriteFile(filepath.Join(dir, TaskID(older)+".status.json"), []byte(`{"state":"open","prs":[{"url":"https://example.test/1","state":"merged"}]}`), 0o600)
	add(newer)
	if got := state(); len(got) != 2 || got[older] != "merged" || got[newer] != "" {
		t.Fatalf("the tasks are %v", got)
	}
	if err := f.Call(ctx, "archive", map[string]any{"branches": []string{newer}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := state(); len(got) != 1 || got[older] != "merged" {
		t.Fatalf("with the newer put away: %v", got)
	}
}

func TestIsPull(t *testing.T) {
	for url, want := range map[string]bool{
		"https://github.com/acme/api.x/pull/7": true, "https://git.acme.com/a/b/pull/12": true,
		"": false, "--web": false, "http://pr/7": false, "https://github.com/acme/api/pull/7/files": false,
		"https://github.com/acme/api/issues/7": false, "https://github.com/acme/api/pull/7\n--web": false,
	} {
		if IsPull(url) != want {
			t.Errorf("%q: %v", url, !want)
		}
	}
}

// A file written over while it is read is not given with the time from
// before that: GitHub's answer from between the two would pass as newer.
func TestReadWhileWritten(t *testing.T) {
	defer func() { readAll = io.ReadAll }()
	path := filepath.Join(t.TempDir(), "s.json")
	old, new := time.Now().Add(-time.Hour), time.Now().Add(-time.Minute)
	write := func(text string, at time.Time) {
		os.WriteFile(path, []byte(text), 0o600)
		os.Chtimes(path, at, at)
	}
	write("open", old)
	reads := 0
	readAll = func(r io.Reader) ([]byte, error) {
		if reads++; reads == 1 {
			write("manual", new)
		}
		return io.ReadAll(r)
	}
	if body, at, err := readFileAt(path); err != nil || string(body) != "manual" || !at.Equal(new) || reads != 2 {
		t.Errorf("%q of %v after %d reads, %v", body, at, reads, err)
	}
	readAll = func(r io.Reader) ([]byte, error) {
		reads++
		write("manual", new.Add(time.Duration(reads)*time.Second))
		return io.ReadAll(r)
	}
	if body, _, err := readFileAt(path); err == nil {
		t.Errorf("%q was given of a file written all the time", body)
	}
}

// A task file says how its status is reported, and each example in it is
// a status that is read, as what it is said to be.
func TestTaskFileSaysHowToReport(t *testing.T) {
	for _, c := range []struct {
		repos []string
		want  string
	}{
		{[]string{"api"}, ",open,merged,no bug,manual,given up"},
		{[]string{"api", "acme/web"}, "+,open+open,merged+open,merged+merged,no bug,manual,given up"},
	} {
		dir := t.TempDir()
		f := NewFiles(dir)
		ctx := context.Background()
		if err := f.Call(ctx, "new_tab", map[string]any{"repos": c.repos, "branch": "fix-it-7-k7qd", "task": "Fix it."}, nil); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(dir, "logmaster-inc-7-1-k7qd.task.json"))
		var task TaskFile
		if err != nil || json.Unmarshal(body, &task) != nil {
			t.Fatalf("the task file: %s, %v", body, err)
		}
		if task.Task != "Fix it." || !strings.Contains(task.HowToReport, task.StatusFile) {
			t.Fatalf("the task file: %s", body)
		}
		var got []string
		for _, line := range strings.Split(task.HowToReport, "\n") {
			_, example, ok := strings.Cut(line, ": {")
			if !ok {
				continue
			}
			if err := os.WriteFile(filepath.Join(dir, task.StatusFile), []byte("{"+example), 0o600); err != nil {
				t.Fatal(err)
			}
			var st State
			if err := f.Call(ctx, "state", nil, &st); err != nil {
				t.Fatal(err)
			}
			if p := f.Problems(); len(p) != 0 {
				t.Fatalf("%s: %v", line, p)
			}
			if len(st.Tabs) == 0 {
				got = append(got, "given up")
				continue
			}
			if found, ok := FindingOf(st.Tabs[0].Status); ok {
				got = append(got, map[bool]string{true: "manual", false: "no bug"}[found.Manual])
				continue
			}
			var states []string
			for _, b := range st.Tabs[0].Branches {
				states = append(states, b.PRState)
			}
			got = append(got, strings.Join(states, "+"))
		}
		if strings.Join(got, ",") != c.want {
			t.Fatalf("the examples are read as %q, want %q", strings.Join(got, ","), c.want)
		}
	}
}
