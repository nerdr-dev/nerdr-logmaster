package nerdr

import "strings"

// Finding is what the agent of a fix says when nothing in the code is to
// be changed: that the error is no bug, or that a person is to do
// something about it, and why.
type Finding struct {
	Manual bool   // a person has to do something; else it is not a bug
	Cause  string // in the agent's words
}

// What a tab's status line starts with when it is a finding. A task asks
// for these words, so they are not to be changed: tasks under way have them.
const (
	NotABug      = "Not a bug:"
	ManualAction = "Manual action:"
)

// FindingOf reads a tab's status line as a finding. Any other line, or
// one that gives no cause, is none.
func FindingOf(status string) (Finding, bool) {
	status = strings.TrimSpace(status)
	for _, start := range []string{NotABug, ManualAction} {
		if len(status) > len(start) && strings.EqualFold(status[:len(start)], start) {
			if cause := strings.TrimSpace(status[len(start):]); cause != "" {
				return Finding{Manual: start == ManualAction, Cause: cause}, true
			}
		}
	}
	return Finding{}, false
}

// foundStart is what the status line of a task starts with when its client
// says that nothing in the code is to be changed; "" when it does not.
func (t task) foundStart() string {
	switch strings.ToLower(t.status.State) {
	case "not_a_bug":
		return NotABug
	case "manual_action":
		return ManualAction
	}
	return ""
}

// line is what the client of a task file says of it, as the status line
// of a nerdr tab would have it. Only its state makes it a finding: a note
// with any other has the state before it, and is not read as one, however
// it starts. A state that is not known has words of ours before it: it may
// be written as a finding is, or become so when its spaces are tidied.
func (t task) line() string {
	note, start := strings.TrimSpace(t.status.Note), t.foundStart()
	if start == "" {
		if note == "" {
			return ""
		}
		state := strings.TrimSpace(t.status.State)
		switch strings.ToLower(state) {
		case "", "taken", "open", "failed", "closed":
			return state + ": " + note
		}
		return "Unknown state " + state + ": " + note
	}
	if note == "" {
		note = "the client gave no cause"
	}
	return start + " " + note
}
