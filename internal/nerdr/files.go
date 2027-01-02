package nerdr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// FilesPrefix is how a folder of task files is named where a folder of
// nerdr's can be: "file:" and the folder's path.
const FilesPrefix = "file:"

// TaskFile is a task as it is written to the folder, for another client
// to take: a file "<id>.task.json". The client answers in a file beside
// it, "<id>.status.json", a StatusFile, which it writes anew as the work
// goes on.
type TaskFile struct {
	Format     int      `json:"logmaster_task"` // 1
	ID         string   `json:"id"`
	Branch     string   `json:"branch"` // the branch the fix is to be made on, in each repo
	Repos      []string `json:"repos"`
	Task       string   `json:"task"` // what the agent is to be told
	Agent      string   `json:"agent,omitempty"`
	Model      string   `json:"model,omitempty"`
	Created    string   `json:"created"` // RFC 3339
	StatusFile string   `json:"status_file"`
	// HowToReport tells an agent that reads the file itself what to write
	// in the status file: it does not have the documentation at hand.
	HowToReport string `json:"how_to_report"`
}

// StatusFile is what a client says of a task it took.
type StatusFile struct {
	// State is "taken" or "open" while it is worked on, "failed" or
	// "closed" when it was given up; "not_a_bug" or "manual_action" when
	// nothing in the code is to be changed, with the cause in Note.
	// Merged is said by the pull requests.
	State string       `json:"state"`
	Note  string       `json:"note,omitempty"`
	PRs   []StatusPull `json:"prs,omitempty"`
}

type StatusPull struct {
	Repo  string `json:"repo,omitempty"` // may be left out when the task has one repo
	URL   string `json:"url"`
	State string `json:"state"` // open, merged, closed
	CI    string `json:"ci,omitempty"`
}

// Files stands where a nerdr client does, and hands the tasks over as
// files in a folder instead. A task is a "tab" from when its file is
// written; what became of it is read from the status file beside it,
// and, when Lookup says so, asked of GitHub for the task's branch.
type Files struct {
	dir    string
	events chan Event
	wake   chan struct{} // a task was written: the state is to be read

	// Lookup says whether pull requests are looked up with gh; Pull does
	// it: nil for the gh command. They are looked up in Run, between
	// the readings of the state.
	Lookup func() bool
	// Pull says of a branch its pull request, that it has none, or, with
	// an error, that GitHub could not be asked.
	Pull func(ctx context.Context, repo, branch string) (pr StatusPull, found bool, err error)

	mu       sync.Mutex
	looked   map[string]lookedUp // repo + "\x00" + branch
	problems []string            // what was wrong in the folder when it was last read
}

// GaveUp says whether the client of the task of branch has said it
// failed or closed it, and which; with its note, when it gave one.
func (f *Files) GaveUp(branch string) (state string, gave bool) {
	tasks, err := f.read()
	if err != nil {
		return "", false
	}
	for _, t := range tasks {
		if t.Branch == branch && !t.unknown && t.givenUp() {
			state = strings.ToLower(t.status.State)
			if note := strings.TrimSpace(t.status.Note); note != "" {
				state += ": " + note
			}
			return state, true
		}
	}
	return "", false
}

// Problems gives what was wrong in the folder when it was last read: the
// task files that could not be read as tasks.
func (f *Files) Problems() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.problems...)
}

// archiveDir is the folder, in the folder of tasks, the files of ended
// tasks are put away in.
const archiveDir = "done"

// archive puts the files of the tasks of branches away, those that are
// still there: a client that lists the folder sees the tasks under way,
// and they are not read here for ever.
func (f *Files) archive(branches []string) error {
	made := false
	var first error
	for _, b := range branches {
		if !reBranch.MatchString(b) {
			continue
		}
		for _, end := range []string{".task.json", ".status.json"} {
			from := filepath.Join(f.dir, taskID(b)+end)
			// Gone is done. Any other answer, as a folder that cannot
			// be searched for a while, is not: it is tried again.
			if _, err := os.Lstat(from); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				if first == nil {
					first = err
				}
				continue
			}
			if !made {
				if err := os.MkdirAll(filepath.Join(f.dir, archiveDir), 0o700); err != nil {
					return err
				}
				made = true
			}
			if err := os.Rename(from, filepath.Join(f.dir, archiveDir, taskID(b)+end)); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

// lookedUp is what GitHub said of a branch when it last answered, and
// when it was last asked, answer or none.
type lookedUp struct {
	// answered is when the asking that gave the answer began: what a
	// client wrote after that, GitHub has not been asked of. at is when
	// it was last asked, answer or none.
	answered time.Time
	at       time.Time
	known    bool // it has answered: pull and found are what it said
	pull     StatusPull
	found    bool
}

// NewFiles makes one for the folder dir.
func NewFiles(dir string) *Files {
	return &Files{dir: dir, events: make(chan Event), wake: make(chan struct{}, 1), looked: map[string]lookedUp{}}
}

func (f *Files) Events() <-chan Event { return f.events }

// filesEvery is how often the folder is read for what became of the tasks.
var filesEvery = 20 * time.Second

// Run tells the reader of Events to read the state: at the start, when
// a task is written, and then again and again, since a folder says
// nothing when a client changes it.
func (f *Files) Run(ctx context.Context) {
	tell := func(ev string) bool {
		select {
		case <-ctx.Done():
			return false
		case f.events <- Event{Event: ev}:
			return true
		}
	}
	f.Refresh(ctx)
	if !tell(Connected) {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(filesEvery):
		case <-f.wake:
		}
		f.Refresh(ctx)
		if !tell("lost") {
			return
		}
	}
}

// Status says whether the folder is there. It is never made here: one
// that is gone, moved or not mounted just now, has the tasks in it, and
// an empty one in its place would say that all of them were given up.
// It is made when it is chosen, with MakeTaskDir.
func (f *Files) Status() (bool, string) {
	if info, err := os.Stat(f.dir); err != nil || !info.IsDir() {
		return false, "task folder " + f.dir + " does not exist"
	}
	return true, ""
}

// MakeTaskDir makes a folder for task files, for this user alone, when
// it is chosen as what takes the tasks.
func MakeTaskDir(dir string) error { return os.MkdirAll(dir, 0o700) }

func (f *Files) Call(ctx context.Context, op string, params map[string]any, out any) error {
	if ok, why := f.Status(); !ok {
		return errors.New(why)
	}
	switch op {
	case "new_tab":
		if err := f.write(params); err != nil {
			return err
		}
		// As nerdr tells of the tab it made: the task is there now.
		select {
		case f.wake <- struct{}{}:
		default:
		}
		return nil
	case "state":
		tabs, err := f.tabs(ctx)
		if err != nil {
			return err
		}
		*out.(*State) = State{Tabs: tabs}
		return nil
	case "archive":
		branches, _ := params["branches"].([]string)
		return f.archive(branches)
	case "review":
		return &AnswerError{Text: "task folders do not support automatic code reviews; the external client handles the task"}
	}
	// Which repos there are is not known here.
	return fmt.Errorf("task folder does not support %q", op)
}

// RepoName is a repository's name as a task may name it, and reBranch a
// task's branch as it is made when an error is approved (store.BranchName):
// words, the error's number, that of the attempt after the first, and a
// code. Those made before had only the numbers.
var (
	RepoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
	reBranch = regexp.MustCompile(`^(?:logmaster/inc-([0-9]+)-([0-9]+)|[a-z0-9]+(?:-[a-z0-9]+)*-([0-9]+)(?:-try([0-9]+))?(?:-(` + code + `))?)$`)
)

// wholeStatus says whether a status names each of its pull requests so
// that none is lost: with its address, how it stands, and its repo, one
// of the task's, which may be left out only when the task has one.
func wholeStatus(st StatusFile, repos []string) bool {
	// One pull request a repo: with two, one open and one merged, which
	// of them the fix is in is not said, and neither is taken for it.
	seen := map[string]bool{}
	for _, p := range st.PRs {
		// One with no repo said is of the task's one repo, as one that
		// names it is.
		in := p.Repo
		if in == "" && len(repos) == 1 {
			in = repos[0]
		}
		if seen[in] {
			return false
		}
		seen[in] = true
		of := p.Repo == "" && len(repos) == 1
		for _, r := range repos {
			of = of || p.Repo == r
		}
		if !of || strings.TrimSpace(p.URL) == "" || strings.TrimSpace(p.State) == "" {
			return false
		}
	}
	return true
}

// code is what ends a branch and tells it from any other of the same
// error's number, as one of an older copy of the database has: see
// store.BranchName.
const code = `[bcdfghjkmnpqrstvwxz][bcdfghjkmnpqrstvwxz2-9]{3}`

// taskID names a task by the numbers and the code in its branch: its
// files keep names a client can go by, whatever the branch is called, and
// no two tasks have the same.
func taskID(branch string) string {
	m := reBranch.FindStringSubmatch(branch)
	if m == nil {
		return strings.ReplaceAll(branch, "/", "-")
	}
	if m[1] != "" {
		return "logmaster-inc-" + m[1] + "-" + m[2]
	}
	attempt := m[4]
	if attempt == "" {
		attempt = "1"
	}
	id := "logmaster-inc-" + m[3] + "-" + attempt
	if m[5] != "" {
		id += "-" + m[5]
	}
	return id
}

// howToReport says how the status of a task is reported, each form of it
// with an example on a line of its own, which is a status as it is read.
func howToReport(statusFile string, repos []string) string {
	prs := func(state string) []StatusPull {
		var out []StatusPull
		for _, repo := range repos {
			out = append(out, StatusPull{Repo: repo, URL: "https://github.com/OWNER/REPO/pull/NUMBER", State: state})
		}
		return out
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Report your progress to logmaster as JSON in the file %s, in the same folder as this task file. Write the whole file anew each time. Do not move, change or delete this task file.\n", statusFile)
	type line struct {
		when string
		st   StatusFile
	}
	lines := []line{
		{"When you start", StatusFile{State: "taken"}},
		{"When a pull request is opened, with one entry for each repo that has one", StatusFile{State: "open", PRs: prs("open")}},
	}
	merged := "When it is merged (state stays open; only the pull request's state changes)"
	if len(repos) > 1 {
		// One merged and none said to be open is a task that is done:
		// the others are to be listed for as long as they are open.
		some := prs("open")
		some[0].State = "merged"
		lines = append(lines, line{"When one is merged and others are still open (state stays open; list every pull request each time, with the state it has)", StatusFile{State: "open", PRs: some}})
		merged = "When all of them are merged"
	}
	for _, l := range append(lines, []line{
		{merged, StatusFile{State: "open", PRs: prs("merged")}},
		{"When nothing has to be fixed", StatusFile{State: "not_a_bug", Note: "the cause, and why it is not a bug"}},
		{"When a person has to do something outside the code", StatusFile{State: "manual_action", Note: "the cause, and what has to be done"}},
		{"When you give up", StatusFile{State: "failed", Note: "what stopped you"}},
	}...) {
		example, _ := json.Marshal(l.st) // strings only: it cannot fail
		fmt.Fprintf(&b, "%s: %s\n", l.when, example)
	}
	if len(repos) > 1 {
		b.WriteString("The task counts as fixed when one pull request is merged and none is listed as open: open those of all repos that need a change before you report one as merged.\n")
	}
	b.WriteString("The state of a pull request is open, merged or closed. Use failed, not_a_bug and manual_action only when no pull request is open or merged. Leave secrets and personal data out of the note.")
	return b.String()
}

func (f *Files) write(p map[string]any) error {
	branch, _ := p["branch"].(string)
	task, _ := p["task"].(string)
	var repos []string
	switch r := p["repos"].(type) {
	case []string:
		repos = r
	case []any:
		for _, x := range r {
			if s, ok := x.(string); ok {
				repos = append(repos, s)
			}
		}
	}
	if branch == "" || len(repos) == 0 {
		return &AnswerError{Text: "task is missing a branch or repo"}
	}
	id := taskID(branch)
	t := TaskFile{Format: 1, ID: id, Branch: branch, Repos: repos, Task: task, Created: time.Now().UTC().Format(time.RFC3339), StatusFile: id + ".status.json"}
	t.HowToReport = howToReport(t.StatusFile, repos)
	t.Agent, _ = p["agent"].(string)
	t.Model, _ = p["model"].(string)
	body, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	// No more than is read again: a task written and never readable
	// would stand as damaged whatever its client did.
	if len(body)+1 > maxTaskFile {
		return &AnswerError{Text: fmt.Sprintf("task file is %d MB (max %d MB); shorten the task text", len(body)>>20, maxTaskFile>>20)}
	}
	// Whole or not at all: a client that watches the folder never reads
	// half a task. Through a file of a name no one can have made ready,
	// made anew and for this user alone: another that writes to the
	// folder cannot have it land elsewhere, or be read by more.
	tmp, err := os.CreateTemp(f.dir, ".task-*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(body, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(f.dir, id+".task.json"))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// task is a task of the folder with what its client has said of it.
type task struct {
	TaskFile
	status StatusFile
	// unknown: its file is there and cannot be read as the task, nor its
	// branch, in place of which is its id. What
	// became of it is not known: it is neither under way nor given up.
	unknown bool
	// saidAt is when its client last wrote its status.
	saidAt time.Time
	// unsaid: its status file is there and cannot be read whole. What
	// its client says is not known just now, and nothing is concluded.
	unsaid bool
}

// Unreadable is the status of a task whose file is there and cannot be
// read as the task.
const Unreadable = "unreadable"

// TaskID gives the id of the task of a branch, as its files are named.
func TaskID(branch string) string { return taskID(branch) }

// reTaskName is a task file's name, as they are written here.
var reTaskName = regexp.MustCompile(`^(logmaster-inc-[0-9]+-[0-9]+(?:-` + code + `)?)\.task\.json$`)

// maxTaskFile is the most that is read of a file of the folder.
const maxTaskFile = 8 << 20

// readFile reads a file of the folder: a file, and not a pipe put there
// under a task's name, which would hold the reading of the whole folder
// for one to write to it. It is opened without waiting, and what was
// opened is looked at.
func readFile(path string) ([]byte, error) {
	body, _, err := readFileAt(path)
	return body, err
}

// readAll reads what was opened; a variable for tests.
var readAll = io.ReadAll

// readFileAt is readFile with when the file was last written: what is
// read is no newer than that. One written over while it is read is read
// again, and is an error when it is each time.
func readFileAt(path string) ([]byte, time.Time, error) {
	fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil {
		return nil, time.Time{}, err
	} else if !info.Mode().IsRegular() {
		return nil, time.Time{}, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	for range 3 {
		if _, err := fh.Seek(0, io.SeekStart); err != nil {
			return nil, time.Time{}, err
		}
		body, err := readAll(io.LimitReader(fh, maxTaskFile))
		if err != nil {
			return nil, time.Time{}, err
		}
		after, err := fh.Stat()
		if err != nil {
			return nil, time.Time{}, err
		}
		if after.ModTime().Equal(info.ModTime()) && after.Size() == info.Size() {
			return body, info.ModTime(), nil
		}
		info = after
	}
	return nil, time.Time{}, fmt.Errorf("%s is being written", filepath.Base(path))
}

// read gives the tasks of the folder. A folder that cannot be read is
// an error. A task that cannot be is not a task less: it is given as one
// of which nothing is known, so that it is not taken as given up, and
// the others are followed as before. What was wrong is kept for Problems.
func (f *Files) read() ([]task, error) {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		// Said until it is read again: a folder that is there and
		// cannot be listed is reached, and nothing in it is followed.
		f.mu.Lock()
		f.problems = []string{"the task folder cannot be read: " + err.Error()}
		f.mu.Unlock()
		return nil, err
	}
	var out []task
	var problems []string
	defer func() {
		f.mu.Lock()
		f.problems = problems
		f.mu.Unlock()
	}()
	// damaged keeps the place of a task whose file cannot be read.
	damaged := func(name, why string) {
		problems = append(problems, "task file "+name+" "+why+"; fix or remove it once the task is finished")
		if m := reTaskName.FindStringSubmatch(name); m != nil {
			out = append(out, task{TaskFile: TaskFile{ID: m[1], Branch: m[1]}, unknown: true})
		}
	}
	for _, en := range entries {
		name := en.Name()
		// The tasks are those named as they are written here.
		if !strings.HasPrefix(name, "logmaster-") || !strings.HasSuffix(name, ".task.json") {
			continue
		}
		// A folder under a task's name is its file gone wrong, not no task.
		if en.IsDir() {
			damaged(name, "is a folder, not a file")
			continue
		}
		body, err := readFile(filepath.Join(f.dir, name))
		if errors.Is(err, os.ErrNotExist) {
			// Taken away since the folder was listed; but a link to
			// nothing is still there, and is the task's file gone wrong.
			if _, lerr := os.Lstat(filepath.Join(f.dir, name)); lerr == nil {
				damaged(name, "is a broken symlink")
			}
			continue
		} else if err != nil {
			damaged(name, "cannot be read")
			continue
		}
		var t task
		// They are written whole: one that cannot be read as a task is
		// damaged, and what became of its task is not known.
		// So is one that is not the task its name says: with another
		// branch it would be another task, and this one gone.
		ok := json.Unmarshal(body, &t.TaskFile) == nil && reBranch.MatchString(t.Branch) && t.ID == taskID(t.Branch) && name == t.ID+".task.json" && len(t.Repos) > 0
		for _, repo := range t.Repos {
			ok = ok && RepoName.MatchString(repo)
		}
		if !ok {
			damaged(name, "is corrupted")
			continue
		}
		body, said, err := readFileAt(filepath.Join(f.dir, strings.TrimSuffix(name, ".task.json")+".status.json"))
		t.saidAt = said
		switch {
		case err == nil:
			// All of it or none: one half written, or wrong in a part,
			// is read the next time it is whole, and says nothing until
			// then. A part of it could say merged of one pull request
			// and lose the other.
			var st StatusFile
			if json.Unmarshal(body, &st) == nil && wholeStatus(st, t.Repos) {
				t.status = st
			} else {
				// Not the same as no status: the client has said
				// something, a pull request opened perhaps, and it is
				// not known what. The task is not done on what else
				// is known.
				t.unsaid = true
				problems = append(problems, "status file for "+t.ID+" is incomplete or invalid; it will be retried once written")
			}
		case !errors.Is(err, os.ErrNotExist):
			// Nothing is known of what its client said: it stays under way.
			t.unsaid = true
			problems = append(problems, "status file for "+t.ID+" cannot be read")
		default:
			// Not there; but a link to nothing is, and is a status
			// that cannot be read, not none.
			if _, lerr := os.Lstat(filepath.Join(f.dir, strings.TrimSuffix(name, ".task.json")+".status.json")); lerr == nil {
				t.unsaid = true
				problems = append(problems, "status file for "+t.ID+" is a link to nothing")
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// mergedSaid gives the later of at and when the client wrote its
// status, if in it a pull request of the task is merged: the merge is
// no older than that writing, as far as is known here.
func (t task) mergedSaid(at time.Time) time.Time {
	for _, pr := range t.status.PRs {
		if strings.ToLower(pr.State) == "merged" && t.saidAt.After(at) {
			return t.saidAt
		}
	}
	return at
}

func (t task) givenUp() bool {
	s := strings.ToLower(t.status.State)
	return s == "failed" || s == "closed"
}

// said gives the pull request the client named for a repo of the task.
func (t task) said(repo string) (StatusPull, bool) {
	var pr StatusPull
	found := false
	for _, p := range t.status.PRs {
		if p.URL != "" && (p.Repo == repo || (p.Repo == "" && len(t.Repos) == 1)) {
			pr, found = p, true
		}
	}
	pr.State = strings.ToLower(pr.State)
	return pr, found
}

// samePull says whether two addresses are of the same pull request.
func samePull(a, b string) bool {
	return strings.TrimRight(strings.TrimSpace(a), "/") == strings.TrimRight(strings.TrimSpace(b), "/")
}

// tabs gives each task in the folder as nerdr gives a tab: with its
// branch in each repo and the pull request there, as the status file
// has it, or GitHub as it was last asked. A task its client gave up is
// not among them, as a tab that was closed is not.
func (f *Files) tabs(context.Context) ([]Tab, error) {
	tasks, err := f.read()
	if err != nil {
		return nil, err
	}
	var tabs []Tab
	for _, t := range tasks {
		if t.givenUp() {
			continue
		}
		if t.unknown {
			// There, and no more is said of it: with no branch it is
			// neither done nor found to be gone.
			tabs = append(tabs, Tab{ID: t.ID, Name: t.Branch, Status: Unreadable})
			continue
		}
		tab := Tab{ID: taskID(t.Branch), Name: t.Branch, Status: t.line()}
		unsettled := t.unsaid // GitHub is to say of a repo, and has not yet; or its client's word is not read
		// When GitHub last said a pull request of the task was merged.
		// What it said of another repo before that, that it has none or
		// a closed one, is to be said again: one may have been opened
		// since, and an asking that got no answer leaves the old word.
		// All of the task's answers as they are at one time: an answer
		// that comes while they are gone through is not weighed
		// against the others as they were before it.
		answers := map[string]lookedUp{}
		f.mu.Lock()
		for _, repo := range t.Repos {
			answers[repo] = f.looked[repo+"\x00"+t.Branch]
		}
		f.mu.Unlock()
		var mergedAt time.Time
		for _, repo := range t.Repos {
			was := answers[repo]
			if f.asks(repo) && was.known && was.found && strings.ToLower(was.pull.State) == "merged" && was.answered.After(mergedAt) {
				mergedAt = was.answered
			}
		}
		mergedAt = t.mergedSaid(mergedAt)
		for _, repo := range t.Repos {
			b := Branch{Repo: repo, Branch: t.Branch}
			pr, found := t.said(repo)
			if found {
				b.PRURL, b.PRState, b.CI = pr.URL, pr.State, pr.CI
			}
			// What GitHub said counts where the client has not said, and
			// where it said the pull request is open or closed: it may
			// be merged since.
			// Only while GitHub is asked for the repo: turned off, what
			// it said before is not kept up, and counts no more.
			if (!found || pr.State != "merged") && f.asks(repo) {
				was := answers[repo]
				// And only of the pull request the client named, when it
				// named one: another on the same branch, closed before
				// this one was opened, says nothing of this one.
				// Nor does GitHub's word that it is closed stand against
				// the client's, written after GitHub was asked, that it
				// is open: it was opened again. The client's stands, and
				// the task is not done, until GitHub is asked anew.
				reopened := found && pr.State == "open" && strings.ToLower(was.pull.State) == "closed" && t.saidAt.After(was.answered)
				if was.known && was.found && reopened {
					unsettled = true
				}
				// But an open one GitHub finds on the branch counts though
				// the client named another and said it closed: the new
				// one is where the fix is now, and the task is not done.
				// And is followed on, to its merge, while the client still
				// shows the old closed one.
				// A merged one only when GitHub was asked after the client
				// said its own closed: one merged before that is an older
				// one, not what came in its place.
				gh := strings.ToLower(was.pull.State)
				another := found && pr.State == "closed" && !samePull(pr.URL, was.pull.URL) && (gh == "open" || (gh == "merged" && !t.saidAt.After(was.answered)))
				if another {
					b.CI = "" // the checks of the closed one are not this one's
				}
				used := false // GitHub's answer is what is shown of the repo
				if was.known && was.found && !reopened && (!found || another || samePull(pr.URL, was.pull.URL)) {
					used = true
					b.PRURL, b.PRState = was.pull.URL, strings.ToLower(was.pull.State)
					if was.pull.CI != "" {
						b.CI = was.pull.CI
					}
				}
				if !was.known {
					unsettled = true
				}
				// A merge is as good old as new, when it is of the pull
				// request shown: one put aside, of another, confirms nothing.
				if was.known && was.answered.Before(mergedAt) && !(used && gh == "merged") {
					unsettled = true
				}
			}
			tab.Branches = append(tab.Branches, b)
		}
		// With a repo GitHub has not answered for, the task is not done
		// though a pull request of another is merged: the one not known
		// may be open. Merged is said when all of them are known.
		if unsettled {
			for i := range tab.Branches {
				if tab.Branches[i].PRState == "merged" {
					tab.Branches[i].PRState = "merged (other repos pending)"
				}
			}
		}
		// That there is nothing to fix ends the task: it is not said
		// before GitHub has been asked, since the client wrote it, of
		// each repo it is asked for. There may be a pull request.
		if t.foundStart() != "" && slices.ContainsFunc(t.Repos, func(repo string) bool {
			return f.asks(repo) && (!answers[repo].known || answers[repo].answered.Before(t.saidAt))
		}) {
			tab.Status = ""
		}
		tabs = append(tabs, tab)
	}
	return tabs, nil
}

// lookEvery is how long what GitHub said of a branch is taken to hold,
// lookFor how long one round of asking may take in all, and lookAge how
// old a task may be and still be asked for.
var (
	lookEvery = 2 * time.Minute
	lookFor   = time.Minute
	lookAge   = 60 * 24 * time.Hour
	// lookOldEvery is how often a task older than lookAge is asked for:
	// seldom, and still, since a fix may be merged late.
	lookOldEvery = 6 * time.Hour
	// lookRetry is how soon GitHub is asked again of a pull request its
	// client has written of since the last answer.
	lookRetry = 30 * time.Second
)

// asks says whether GitHub is asked for the pull requests of repo: when
// that is turned on, for a repo named as GitHub names it, owner/name.
func (f *Files) asks(repo string) bool {
	return f.Lookup != nil && f.Lookup() && strings.Count(repo, "/") == 1
}

// Refresh asks GitHub for the pull requests of the tasks that are still
// under way, when that is turned on: not of those given up, nor of a
// branch whose pull request is known to be merged or closed. Of tasks
// long past it asks seldom. It is done apart from the reading of the state, which
// never waits for GitHub, and a round of it ends in a minute: those
// never asked for go first, then those asked for longest ago, so that
// none waits for ever behind the rest. When GitHub does not answer,
// what it said last stands.
func (f *Files) Refresh(ctx context.Context) {
	if f.Lookup == nil || !f.Lookup() {
		return
	}
	tasks, err := f.read()
	if err != nil {
		return
	}
	type want struct {
		repo, branch string
		at           time.Time
	}
	var wants []want
	there := map[string]bool{} // the branches still followed
	defer func() {
		// What GitHub said of tasks no longer in the folder is forgotten.
		f.mu.Lock()
		for key := range f.looked {
			if !there[key] {
				delete(f.looked, key)
			}
		}
		f.mu.Unlock()
	}()
	for _, t := range tasks {
		if t.unknown || t.givenUp() {
			continue
		}
		every := lookEvery
		if created, err := time.Parse(time.RFC3339, t.Created); err == nil && time.Since(created) > lookAge {
			every = lookOldEvery
		}
		for _, repo := range t.Repos {
			there[repo+"\x00"+t.Branch] = true
		}
		for _, repo := range t.Repos {
			if !f.asks(repo) {
				continue
			}
			pr, found := t.said(repo)
			// Only merged is the end of it: one the client says is
			// closed may be opened again and merged with no more said.
			if found && pr.State == "merged" {
				continue
			}
			f.mu.Lock()
			was, seen := f.looked[repo+"\x00"+t.Branch]
			f.mu.Unlock()
			// Merged, it is asked for no more: unless the
			// client names another pull request than the one that was
			// answered for, which is then asked for anew.
			// One that was closed is asked for on: it may be opened
			// again and merged, or another merged on the branch.
			// (Or one it said closed: the merged one took its place.)
			settled := was.known && was.found && strings.ToLower(was.pull.State) == "merged" && (!found || (pr.State == "closed" && !t.saidAt.After(was.answered)) || samePull(pr.URL, was.pull.URL))
			// What the client wrote after GitHub was asked is asked of
			// at once: its word and GitHub's may differ until then.
			// (Not more often than lookRetry, should GitHub not answer.)
			// For this repo alone: the others of the task keep theirs.
			wait := every
			if (found || t.foundStart() != "") && t.saidAt.After(was.answered) {
				wait = min(wait, lookRetry)
			}
			// So with one whose answer is older than a merge in another
			// repo of the task: the task waits for it.
			for _, other := range t.Repos {
				f.mu.Lock()
				o := f.looked[other+"\x00"+t.Branch]
				f.mu.Unlock()
				if other != repo && o.known && o.found && strings.ToLower(o.pull.State) == "merged" && was.answered.Before(o.answered) {
					wait = min(wait, lookRetry)
				}
			}
			if was.answered.Before(t.mergedSaid(time.Time{})) {
				wait = min(wait, lookRetry)
			}
			if seen && (settled || time.Since(was.at) < wait) { // merged is merged, whatever is said after
				continue
			}
			wants = append(wants, want{repo, t.Branch, was.at})
		}
	}
	sort.SliceStable(wants, func(i, j int) bool { return wants[i].at.Before(wants[j].at) })
	ctx, cancel := context.WithTimeout(ctx, lookFor)
	defer cancel()
	ask := f.Pull
	if ask == nil {
		ask = ghPull
	}
	for _, w := range wants {
		if ctx.Err() != nil {
			return
		}
		// Each from when it was asked: a round may take a minute, and a
		// pull request be opened in a repo after it answered that it
		// has none and before another answers that its is merged.
		began := time.Now()
		pr, found, err := ask(ctx, w.repo, w.branch)
		key := w.repo + "\x00" + w.branch
		f.mu.Lock()
		was := f.looked[key]
		was.at = time.Now()
		if err == nil {
			// From when it began: what a client wrote while GitHub was
			// being asked is not answered for by it.
			was.known, was.pull, was.found, was.answered = true, pr, found, began
		}
		f.looked[key] = was
		f.mu.Unlock()
	}
}

// ghPull asks the gh command for the pull request of a branch.
func ghPull(ctx context.Context, repo, branch string) (StatusPull, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "pr", "list", "--repo", repo, "--head", branch, "--state", "all", "--limit", "1", "--json", "url,state").Output()
	if err != nil {
		return StatusPull{}, false, err
	}
	var prs []struct{ URL, State string }
	if err := json.Unmarshal(out, &prs); err != nil {
		return StatusPull{}, false, err
	}
	if len(prs) == 0 || prs[0].URL == "" {
		return StatusPull{}, false, nil
	}
	return StatusPull{Repo: repo, URL: prs[0].URL, State: strings.ToLower(prs[0].State)}, true, nil
}

var rePull = regexp.MustCompile(`^https://[A-Za-z0-9.-]+/[\w.-]+/[\w.-]+/pull/[0-9]+$`)

// IsPull says whether url is the address of a pull request, as GitHub has them.
func IsPull(url string) bool { return rePull.MatchString(url) }

// PullState asks the gh command for the state of the pull request at url:
// open, merged or closed.
func PullState(ctx context.Context, url string) (string, error) {
	if !IsPull(url) {
		return "", errors.New("not the address of a pull request on GitHub")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "pr", "view", url, "--json", "state").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return "", errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return "", err
	}
	var pr struct{ State string }
	if err := json.Unmarshal(out, &pr); err != nil {
		return "", err
	}
	switch state := strings.ToLower(pr.State); state {
	case "open", "merged", "closed":
		return state, nil
	}
	return "", errors.New("gh gave no known state")
}
