package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

// What Join refuses, for a person to read.
var (
	ErrJoinSource = errors.New("issues can only be combined when they are from the same source")
	ErrJoinSelf   = errors.New("choose at least two different issues to combine")
	ErrJoinState  = errors.New("one of these issues can no longer be combined: its state has changed. Nothing was combined")
)

// CanJoin says whether an error in state can be put under another: one a
// person can decide on.
func CanJoin(state string) bool { return contains(decidable, state) }

// CanLead says whether an error in state can stand for others: one that
// waits, or that a fix is under way for. One that is done with cannot:
// the others would be done with unseen.
func CanLead(state string) bool {
	return CanJoin(state) || state == StateApproved || state == StateSent
}

// Join has the incident lead stand for others that have the same cause,
// all of them or none: they leave the lists, are counted with lead, and
// bring it back when they are seen after it is done with. Those that
// stood for some themselves hand them over. It is for a person to say:
// lead is held, as one moved by hand, and auto mode leaves it. A triage
// of it that is under way is of what it was, and is not taken.
//
// They must be of one source: whether a fix holds is known by how far
// that source has been read.
func (s *Store) Join(lead int64, others []int64) error {
	return s.tx(func(tx *sql.Tx) error { return join(tx, lead, others) })
}

// JoinSeen is Join of incidents as a page showed them, at gens. One that
// has come to stand for others since would bring those along unseen, so
// nothing is combined then.
func (s *Store) JoinSeen(lead int64, others []int64, gens map[int64]int64) error {
	return s.tx(func(tx *sql.Tx) error { return joinSeen(tx, lead, others, gens) })
}

func joinSeen(tx *sql.Tx, lead int64, others []int64, gens map[int64]int64) error {
	for _, id := range append([]int64{lead}, others...) {
		// One that is gone join names.
		if err := asSeen(tx, id, GenOf(gens, id)); errors.Is(err, ErrState) {
			return ErrJoinState
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return join(tx, lead, others)
}

// joinFound combines those of ids that can be with no person looking: they
// are as they were when the analysis read them (was), wait for a person,
// and are of one source. None leaves the list it is in, so that nothing a
// person put somewhere goes away from there, none that stands for others
// is put under another, and none that a person separated is combined.
// When no two are left, nothing is done.
func joinFound(tx *sql.Tx, ids []int64, was map[int64]Incident) (lead int64, others []int64, err error) {
	type found struct {
		id, source    int64
		manual, leads bool
		untold        bool
	}
	var all []found
	for _, id := range ids {
		x := found{id: id}
		var gen int64
		var state string
		var apart bool
		if err := tx.QueryRow(`SELECT i.source_id,i.state,i.gen,i.apart,i.notified=0,EXISTS(SELECT 1 FROM incidents j WHERE j.joined_to=i.id) FROM incidents i WHERE i.id=?`, id).
			Scan(&x.source, &state, &gen, &apart, &x.untold, &x.leads); errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return 0, nil, err
		}
		if w, there := was[id]; !there || w.Gen != gen || w.State != state || apart || slices.ContainsFunc(all, func(y found) bool { return y.id == id }) {
			continue
		}
		switch state {
		case StateManual:
			x.manual = true
		case StateProposed, StateFailed, StateClosed:
		default:
			continue
		}
		all = append(all, x)
	}
	// One that stands for others already goes before the rest.
	slices.SortStableFunc(all, func(x, y found) int {
		if x.leads == y.leads {
			return 0
		} else if x.leads {
			return -1
		}
		return 1
	})
	for _, l := range all {
		untold := l.untold
		for _, x := range all {
			if x.id != l.id && !x.leads && x.source == l.source && x.manual == l.manual {
				others, untold = append(others, x.id), untold || x.untold
			}
		}
		if len(others) == 0 {
			continue
		}
		if err := join(tx, l.id, others); err != nil {
			return 0, nil, err
		}
		if !untold {
			return l.id, others, nil
		}
		// A person who combines them knows of them. Here no one may: one
		// that was not told of, or that auto mode was to take, is told of
		// as the lead.
		kind := NoticeWaiting
		if l.manual {
			kind = NoticeManual
		}
		return l.id, others, notice(tx, kind, l.id, "")
	}
	return 0, nil, nil
}

// openBeside is what an incident i has to be for triage to put another, n,
// under it: open, judged, and of the same source. Whether they are fixed in
// the same repositories is for the engine to say. Neither is one that a person has separated, and n stands for
// none itself. One approved and not yet sent is left out: its task would
// be sent without n in it. Of one that was sent n is a new form: seen
// after the fix, it brings that one back.
const openBeside = `i.id<>n.id AND i.source_id=n.source_id AND i.apart=0 AND n.apart=0
	AND i.state IN ('` + StateProposed + `','` + StateManual + `','` + StateFailed + `','` + StateClosed + `','` + StateSent + `')
	AND NOT EXISTS (SELECT 1 FROM incidents j WHERE j.joined_to=n.id)`

// OpenBeside lists the open issues that the one with id may be another
// form of, the latest first.
func (s *Store) OpenBeside(id int64) ([]Incident, error) {
	return s.incidentsWhere(`EXISTS (SELECT 1 FROM incidents n WHERE n.id=? AND `+openBeside+`) ORDER BY i.id DESC`, id)
}

// TriagedSame is TriagedLike of an error that has the same cause as the
// open issue lead: it is judged, and put under that one. When lead, or the
// source, is no longer as it was read, nothing is written, and it is judged
// again. Unlike when a person combines them, lead is told of as it was, and
// stays with auto mode: a repeated error is to need no more of a person
// than one. But one that is not itself a bug auto mode could send does not
// go along unseen, nor add to the count lead is sent by: lead is held.
func (s *Store) TriagedSame(id, gen int64, state, verdict, title, reason, repo, branch string, similar int64, lead Incident, sourceVersion int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var held, notified int64
		if err := tx.QueryRow(`SELECT i.held,i.notified FROM incidents i, incidents n, sources s WHERE i.id=? AND i.gen=? AND n.id=? AND s.id=i.source_id AND s.version=? AND `+openBeside,
			lead.ID, lead.Gen, id, sourceVersion).Scan(&held, &notified); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if done, err := triaged(tx, id, gen, state, verdict, title, reason, repo, branch, 0, similar); err != nil || !done {
			return err
		}
		if err := join(tx, lead.ID, []int64{id}); err != nil {
			return err
		}
		if verdict != "code_bug" || similar != 0 {
			held = 1
		}
		_, err := tx.Exec(`UPDATE incidents SET held=?, notified=? WHERE id=?`, held, notified, lead.ID)
		return err
	})
}

// raise brings an error that triage set aside as no bug back for a person
// to look at, and says why, if it is as it was when the analysis read it.
// It is done once for each error: where a person then puts it, it stays.
// False when it was not done.
func raise(tx *sql.Tx, was Incident, why string) (bool, error) {
	// Triage may have put it there since: that verdict the analysis did not see.
	if was.State != StateOther {
		return false, nil
	}
	r, err := tx.Exec(`UPDATE incidents SET state=?, raised=1, held=1, notified=0, auto_would=0, suggested_rule_id=0, gen=gen+1,
		reason=?||CASE reason WHEN '' THEN '' ELSE char(10)||char(10)||'Judged before: '||reason END WHERE id=? AND gen=? AND state=? AND raised=0`, StateProposed, why, was.ID, was.Gen, StateOther)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

func join(tx *sql.Tx, lead int64, others []int64) error {
	var ids []int64
	for _, id := range others {
		if id != lead && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ErrJoinSelf
	}
	var source int64
	var state string
	if err := tx.QueryRow(`SELECT source_id,state FROM incidents WHERE id=?`, lead).Scan(&source, &state); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("there is no issue #%d", lead)
	} else if err != nil {
		return err
	}
	if !CanLead(state) {
		return ErrJoinState
	}
	// What auto mode approved and has not sent was approved without the
	// others, and its task does not name them: it is a person's again.
	if _, err := recallWhere(tx, `i.id=?`, lead); err != nil {
		return err
	}
	for _, id := range ids {
		var of int64
		var state string
		if err := tx.QueryRow(`SELECT source_id,state FROM incidents WHERE id=?`, id).Scan(&of, &state); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("there is no issue #%d", id)
		} else if err != nil {
			return err
		}
		if !CanJoin(state) {
			return ErrJoinState
		}
		if of != source {
			return ErrJoinSource
		}
		under, err := joinedIDs(tx, id)
		if err != nil {
			return err
		}
		for _, u := range under {
			if err := moveCounts(tx, id, u, -1); err != nil {
				return err
			}
			if err := moveCounts(tx, lead, u, 1); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE incidents SET joined_to=? WHERE id=?`, lead, u); err != nil {
				return err
			}
		}
		if err := moveCounts(tx, lead, id, 1); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE incidents SET joined_state=state, state=?, joined_to=?, auto_would=0, suggested_rule_id=0, gen=gen+1 WHERE id=?`, StateJoined, lead, id); err != nil {
			return err
		}
		// By itself again, with those it stood for handed over.
		if err := sumUp(tx, id); err != nil {
			return err
		}
	}
	if err := sumUp(tx, lead); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE incidents SET held=1, notified=1, auto_would=0, gen=gen+1 WHERE id=?`, lead)
	return err
}

// Part takes an incident out from under the one that stands for it: back
// to the state it was in, or under the rule that covers it by now. A
// person is to say what becomes of it, and auto mode leaves it.
func (s *Store) Part(id int64) (lead int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		var source int64
		var state, back, fingerprint string
		if err := tx.QueryRow(`SELECT source_id,state,joined_to,joined_state,fingerprint FROM incidents WHERE id=?`, id).Scan(&source, &state, &lead, &back, &fingerprint); err != nil {
			return err
		}
		if state != StateJoined {
			return ErrState
		}
		// What auto mode approved and has not sent asks for a fix of both.
		if _, err := recallWhere(tx, `i.id=?`, lead); err != nil {
			return err
		}
		if err := moveCounts(tx, lead, id, -1); err != nil {
			return err
		}
		rule := matchRule(tx, source, fingerprint)
		if rule != 0 {
			back = StateSuppressed
		}
		// The other's shadow mark may have been for the level or count it had.
		if _, err := tx.Exec(`UPDATE incidents SET auto_would=0, held=1, gen=gen+1 WHERE id=?`, lead); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE incidents SET state=?, joined_state='', joined_to=0, settled=0, rule_id=?, held=1, notified=1, apart=1, gen=gen+1 WHERE id=?`, back, rule, id); err != nil {
			return err
		}
		return sumUp(tx, lead)
	})
	return lead, err
}

// JoinedTo gives the incidents that lead stands for.
func (s *Store) JoinedTo(lead int64) ([]Incident, error) {
	return s.incidentsWhere(`i.joined_to=? ORDER BY i.count DESC, i.id`, lead)
}

func joinedIDs(tx *sql.Tx, lead int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT id FROM incidents WHERE joined_to=?`, lead)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// moveCounts adds the occurrences of one incident to another's, or with
// sign -1 takes them out again. sumUp is to follow.
func moveCounts(tx *sql.Tx, to, of, sign int64) error {
	if _, err := tx.Exec(`UPDATE incidents SET count=count+?*(SELECT count FROM incidents WHERE id=?) WHERE id=?`, sign, of, to); err != nil {
		return err
	}
	for table, at := range map[string]string{"incident_hours": "hour", "incident_days": "day"} {
		if _, err := tx.Exec(`INSERT INTO `+table+`(incident_id,`+at+`,n) SELECT ?,`+at+`,?*n FROM `+table+` WHERE incident_id=?
			ON CONFLICT(incident_id,`+at+`) DO UPDATE SET n=n+excluded.n`, to, sign, of); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE incident_id=? AND n<=0`, to); err != nil {
			return err
		}
	}
	return nil
}

// sumUp works out an incident's level, and when it was first and last
// seen, from its own and those of the ones it stands for now. While its
// fix is watched, last seen does not go back: gaps in the reading from
// before it are forgotten (see gap), and the wait must not count them as read.
func sumUp(tx *sql.Tx, id int64) error {
	_, err := tx.Exec(`UPDATE incidents SET (level,first_seen,last_seen)=(
		SELECT CASE max(CASE o.own_level WHEN 'fatal' THEN 3 WHEN 'error' THEN 2 WHEN 'warn' THEN 1 ELSE 0 END)
			WHEN 3 THEN 'fatal' WHEN 2 THEN 'error' WHEN 1 THEN 'warn' ELSE incidents.own_level END,
			min(o.own_first), max(max(o.own_last), CASE WHEN incidents.state=?2 THEN incidents.last_seen ELSE 0 END)
		FROM incidents o WHERE o.id=?1 OR o.joined_to=?1) WHERE id=?1`, id, StateWatching)
	return err
}
