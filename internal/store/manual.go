package store

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
)

// Resolution is what a person did, by hand, about an error.
type Resolution struct {
	ID         int64
	IncidentID int64
	At         int64
	Note       string // in their own words, secrets removed; "" when they said nothing
}

// Handle marks an incident that waits for something to be done by hand as
// done, and keeps what was done: it is shown when the error comes back.
func (s *Store) Handle(id int64, note string) error { return s.HandleSeen(id, GenAny, note) }

// HandleSeen is Handle of an incident as a page showed it, at gen.
func (s *Store) HandleSeen(id, gen int64, note string) error {
	note = strings.TrimSpace(logs.Redact(note))
	return s.tx(func(tx *sql.Tx) error {
		if err := asSeen(tx, id, gen); errors.Is(err, sql.ErrNoRows) {
			return ErrState
		} else if err != nil {
			return err
		}
		r, err := tx.Exec(`UPDATE incidents SET state=?, auto_would=0, suggested_rule_id=0, gen=gen+1 WHERE id=? AND state=?`, StateHandled, id, StateManual)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return ErrState
		}
		_, err = tx.Exec(`INSERT INTO resolutions(incident_id,at,note) VALUES(?,?,?)`, id, now(), note)
		return err
	})
}

// ToManual moves an incident to those that wait for something to be done
// by hand, for a person who says so: no notice tells them of it. It is
// held: the rule triage suggested, which kept auto mode from it, is
// forgotten here, and moved on to those that need review it is still for
// a person to say what becomes of it, until it is judged anew.
func (s *Store) ToManual(id int64) error {
	r, err := s.db.Exec(`UPDATE incidents SET state=?, auto_would=0, suggested_rule_id=0, notified=1, held=1, gen=gen+1 WHERE id=? AND state IN (?,?,?)`,
		StateManual, id, StateProposed, StateOther, StateHandled)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrState
	}
	return nil
}

// handledBefore is what an incident i that a new one may be the same as has
// to be: handled by hand, and not taken for anything else since. It takes
// StateHandled and StateManual.
const handledBefore = `i.state IN (?,?) AND EXISTS (SELECT 1 FROM resolutions r WHERE r.incident_id=i.id)`

// HandledBefore lists the errors of a source that a person has handled by
// hand and that are not taken for anything else since, the latest first:
// those a new error may be the same as. except is not among them.
func (s *Store) HandledBefore(sourceID, except int64) ([]Incident, error) {
	rows, err := s.db.Query(`SELECT `+incidentCols+incidentFrom+`WHERE i.source_id=? AND i.id<>? AND `+handledBefore+` ORDER BY i.id DESC`, sourceID, except, StateHandled, StateManual)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Incident
	for rows.Next() {
		x, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Resolutions gives what was done by hand about an incident, the latest first.
func (s *Store) Resolutions(incidentID int64) ([]Resolution, error) {
	return s.resolutions(`incident_id=? ORDER BY id DESC`, incidentID)
}

// LatestResolutions gives the last thing done by hand about each of ids
// that anything was done about.
func (s *Store) LatestResolutions(ids []int64) (map[int64]Resolution, error) {
	out := map[int64]Resolution{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	all, err := s.resolutions(`id IN (SELECT max(id) FROM resolutions WHERE incident_id IN (?`+strings.Repeat(",?", len(ids)-1)+`) GROUP BY incident_id)`, args...)
	for _, r := range all {
		out[r.IncidentID] = r
	}
	return out, err
}

func (s *Store) resolutions(where string, args ...any) ([]Resolution, error) {
	rows, err := s.db.Query(`SELECT id,incident_id,at,note FROM resolutions WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Resolution
	for rows.Next() {
		var r Resolution
		if err := rows.Scan(&r.ID, &r.IncidentID, &r.At, &r.Note); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
