package engine

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

const (
	followEvery = 10 * time.Minute    // how often a pull request is asked for
	followFor   = 30 * 24 * time.Hour // how long after its task was made
)

// pull is one pull request of a dispatch, as it is kept.
type pull struct{ repo, url, state, ci string }

func pullsOf(d store.Dispatch) (out []pull) {
	for _, line := range strings.Split(d.PRs, "\n") {
		if f := strings.Split(line, "\t"); len(f) == 4 {
			out = append(out, pull{f[0], f[1], f[2], f[3]})
		}
	}
	if len(out) == 0 && d.PRURL != "" {
		out = []pull{{d.Repo, d.PRURL, d.PRState, d.CI}}
	}
	return out
}

func (p pull) ended() bool {
	return strings.EqualFold(p.state, "merged") || strings.EqualFold(p.state, "closed")
}

// settled says whether it is known of every repository of a dispatch what
// was there as its tab was closed: a pull request, or in nerdr a branch
// with none. A task folder does not say of a repository with none whether
// one is still to come. With one not known, that the rest are merged does
// not make the fix done.
func settled(d store.Dispatch) bool {
	files := strings.HasPrefix(d.Folder, nerdr.FilesPrefix)
	seen, pulls := strings.Split(d.Seen, ","), pullsOf(d)
	for _, repo := range strings.Split(d.Repo, ",") {
		has := slices.ContainsFunc(pulls, func(p pull) bool { return p.repo == repo })
		if !has && (files || !slices.Contains(seen, repo)) {
			return false
		}
	}
	return true
}

// Follows says whether the pull request of a dispatch whose tab is closed
// is still asked for: until it is merged or closed, for followFor. Not
// when a merge would not settle what became of the fix: that is for a
// person to look at. Those
// of a task folder only when pull requests are to be looked up there.
func (e *Engine) Follows(d store.Dispatch) bool {
	if d.State != store.DispatchClosed || time.Since(time.Unix(d.CreatedAt, 0)) > followFor || !settled(d) {
		return false
	}
	if strings.HasPrefix(d.Folder, nerdr.FilesPrefix) && e.Store.Setting(KeyTaskLookup, "0") != "1" {
		return false
	}
	for _, p := range pullsOf(d) {
		if !p.ended() && nerdr.IsPull(p.url) {
			return true
		}
	}
	return false
}

// follow asks GitHub what became of the pull requests whose tab was
// closed before they were merged: nerdr says no more of them. Merged,
// the error goes on as if the tab had been there.
func (e *Engine) follow(ctx context.Context) {
	ds, err := e.Store.ClosedWithPull(time.Now().Add(-followFor).Unix())
	if err != nil {
		e.Log.Error("list closed tasks", "err", err)
		return
	}
	ask := e.PullState
	if ask == nil {
		ask = nerdr.PullState
	}
	asked := map[int64]time.Time{} // only of those still followed
	for _, d := range ds {
		if ctx.Err() != nil {
			return
		}
		if !e.Follows(d) {
			continue
		}
		if at := e.followed[d.ID]; time.Since(at) < followEvery {
			asked[d.ID] = at
			continue
		}
		asked[d.ID] = time.Now()
		pulls, open, merged := pullsOf(d), 0, 0
		var dropped []string
		for i := range pulls {
			p := &pulls[i]
			if !p.ended() && nerdr.IsPull(p.url) {
				state, err := ask(ctx, p.url)
				if err != nil {
					e.Log.Warn("could not look up a pull request whose tab is closed", "url", p.url, "err", err)
				} else {
					p.state = state
				}
			}
			switch {
			case strings.EqualFold(p.state, "merged"):
				merged++
			case p.ended():
				dropped = append(dropped, p.repo)
			default:
				open++
			}
		}
		// The one shown is an open one while there is one, then a merged.
		shown := pulls[0]
		for _, p := range pulls {
			if !p.ended() || (shown.ended() && strings.EqualFold(p.state, "merged")) {
				shown = p
			}
		}
		u := store.DispatchUpdate{OnlyIf: store.DispatchClosed, PRURL: &shown.url, PRState: &shown.state, CI: &shown.ci}
		if d.PRs != "" {
			lines := make([]string, len(pulls))
			for i, p := range pulls {
				lines[i] = strings.Join([]string{p.repo, p.url, p.state, p.ci}, "\t")
			}
			u.PRs = str(strings.Join(lines, "\n"))
		}
		if merged > 0 && open == 0 {
			u.State = str(store.DispatchDone)
			if len(dropped) > 0 && d.Error == "" {
				sort.Strings(dropped)
				u.Error = str(droppedText(dropped))
			}
		}
		if err := e.Store.UpdateDispatch(d.ID, u); err != nil {
			e.Log.Error("update dispatch", "err", err)
		}
	}
	e.followed = asked
}

func droppedText(repos []string) string {
	return "Pull request in " + strings.Join(repos, ", ") + " was closed without merging; the fix may be incomplete."
}

// confirmFixed calls fixed what was merged and has stayed away.
func (e *Engine) confirmFixed() {
	if err := e.Store.ConfirmFixed(e.cooldown()); err != nil {
		e.Log.Error("confirm fixes", "err", err)
	}
}

// QuietAt is when a watched error is called fixed if it stays away.
func (e *Engine) QuietAt(inc store.Incident) int64 {
	at, err := e.Store.QuietAt(inc, e.cooldown())
	if err != nil {
		e.Log.Error("read gaps", "err", err)
	}
	return at
}
