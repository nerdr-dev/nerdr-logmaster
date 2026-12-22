package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// With a folder of task files as what takes the tasks, an approved error
// is written there, is under way from then on, and is fixed when the
// client that took it says its pull request is merged; one it gave up
// comes back to be decided.
func TestTasksToAFolder(t *testing.T) {
	e, _, _, src := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sw := nerdr.NewSwitch(ctx, "/no/such/nerdr")
	e.Nerdr = sw
	go func() { // as the program does: what the receiver tells is taken
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-sw.Events():
				e.HandleEvent(ctx, ev)
			}
		}
	}()
	// under is the error's task once the folder has told that it is there.
	under := func(id int64) store.Dispatch {
		t.Helper()
		for i := 0; ; i++ {
			ds, _ := e.Store.Dispatches(id)
			if len(ds) == 1 && ds[0].State == store.DispatchOpen {
				return ds[0]
			}
			if i > 200 {
				t.Fatalf("the task is not under way: %+v", ds)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	dir := filepath.Join(t.TempDir(), "tasks")
	nerdr.MakeTaskDir(dir) // as when it is chosen under Settings
	if err := e.SaveSettings(map[string]string{KeyReceiver: "files", KeyTaskDir: dir}); err != nil {
		t.Fatal(err)
	}
	if !e.NerdrSet() || e.ReceiverName() != "task folder" || e.NerdrFolder() != nerdr.FilesPrefix+dir {
		t.Fatalf("the receiver is %q, %q", e.ReceiverName(), e.NerdrFolder())
	}
	inc := proposed(t, e, src)
	if err := e.Approve(inc.ID, "user", "", ""); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	d := under(inc.ID)
	if d.Folder != nerdr.FilesPrefix+dir {
		t.Fatalf("the task is for %q", d.Folder)
	}
	ds := []store.Dispatch{d}
	name := nerdr.TaskID(ds[0].Branch)
	if body, err := os.ReadFile(filepath.Join(dir, name+".task.json")); err != nil || !strings.Contains(string(body), `"api"`) || !strings.Contains(string(body), ds[0].Branch) {
		t.Fatalf("the task file: %s, %v", body, err)
	}
	// What a page shows is of the folder: its name, and no review promised.
	if seen := e.ReposSeen(ctx, inc, src); seen.To != "task folder" || !seen.CanSend || seen.Folder != nerdr.FilesPrefix+dir {
		t.Fatalf("seen: %+v", seen)
	}
	// With the task's file damaged it is not known what became of it:
	// the task stays under way, and is not to be sent again.
	file := filepath.Join(dir, name+".task.json")
	whole, _ := os.ReadFile(file)
	os.WriteFile(file, nil, 0o600)
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if still, _ := e.Store.Dispatches(inc.ID); still[0].State != store.DispatchOpen {
		t.Fatalf("with its file damaged, the task is %s", still[0].State)
	}
	os.WriteFile(file, whole, 0o600)
	// So with the folder gone, moved or not mounted just now: no empty
	// one is made in its place, and the task stays under way.
	os.Rename(dir, dir+".moved")
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	e.Tick(ctx)
	if still, _ := e.Store.Dispatches(inc.ID); still[0].State != store.DispatchOpen {
		t.Fatalf("with the folder moved, the task is %s", still[0].State)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("an empty folder was made where the tasks' folder was")
	}
	// Nor when the settings are saved as they were, for something else.
	if err := e.SaveSettings(map[string]string{KeyRetainDays: "30"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("saving the settings made an empty folder where the tasks' folder was")
	}
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if still, _ := e.Store.Dispatches(inc.ID); still[0].State != store.DispatchOpen {
		t.Fatalf("after the settings were saved, the task is %s", still[0].State)
	}
	os.Rename(dir+".moved", dir)
	// What takes the tasks is not changed with one under way.
	if err := e.SaveSettings(map[string]string{KeyReceiver: "none"}); err != ErrNerdrBusy {
		t.Fatalf("changed with a task under way: %v", err)
	}
	os.WriteFile(filepath.Join(dir, name+".status.json"), []byte(`{"state":"open","prs":[{"url":"https://example.test/pr/9","state":"merged"}]}`), 0o600)
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"}) // as the folder tells, every so often
	if got, _ := e.Store.Incident(inc.ID); got.State != store.StateMerged {
		t.Fatalf("with its pull request merged, the error is %s", got.State)
	}

	// One the client gave up.
	other := proposed2(t, e, src)
	e.Approve(other.ID, "user", "", "")
	e.Tick(ctx)
	ds = []store.Dispatch{under(other.ID)}
	os.WriteFile(filepath.Join(dir, nerdr.TaskID(ds[0].Branch)+".status.json"), []byte(`{"state":"failed"}`), 0o600)
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if ds, _ = e.Store.Dispatches(other.ID); ds[0].State != store.DispatchClosed {
		t.Fatalf("given up, the task is %s", ds[0].State)
	}
	// And one given up before it was ever seen here as taken: that is
	// its answer at once, not no answer after ten minutes.
	e.Store.UpdateDispatch(ds[0].ID, store.DispatchUpdate{State: str(store.DispatchRequested)})
	os.WriteFile(filepath.Join(dir, nerdr.TaskID(ds[0].Branch)+".status.json"), []byte(`{"state":"failed","note":"could not build"}`), 0o600)
	e.Tick(ctx)
	if ds, _ = e.Store.Dispatches(other.ID); ds[0].State != store.DispatchFailed || !strings.Contains(ds[0].Error, "failed: could not build") {
		t.Fatalf("given up before it was seen as taken, the task is %s: %s", ds[0].State, ds[0].Error)
	}
	// With nothing under way it can be changed, to none.
	if err := e.SaveSettings(map[string]string{KeyReceiver: "none"}); err != nil || e.NerdrSet() {
		t.Fatalf("to none: %v, set %v", err, e.NerdrSet())
	}
}

// A task approved for two repos is not done by a merge in one while the
// branch is not there in the other: what became of the fix there is not
// known.
func TestNotDoneWithARepoMissing(t *testing.T) {
	e, _, nd, src := setup(t)
	ctx := context.Background()
	inc := proposed(t, e, src)
	if err := e.Approve(inc.ID, "user", "", "api, web"); err != nil {
		t.Fatal(err)
	}
	e.Tick(ctx)
	ds, _ := e.Store.Dispatches(inc.ID)
	nd.tabs = []nerdr.Tab{{ID: "t1", Branches: []nerdr.Branch{{Repo: "api", Branch: ds[0].Branch, PRURL: "https://example.test/1", PRState: "merged"}}}}
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if ds, _ = e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchOpen {
		t.Fatalf("with the branch in one repo of two, the task is %s", ds[0].State)
	}
	nd.tabs[0].Branches = append(nd.tabs[0].Branches, nerdr.Branch{Repo: "web", Branch: ds[0].Branch})
	e.HandleEvent(ctx, nerdr.Event{Event: "lost"})
	if ds, _ = e.Store.Dispatches(inc.ID); ds[0].State != store.DispatchDone {
		t.Fatalf("with the branch in both, the task is %s", ds[0].State)
	}
}
