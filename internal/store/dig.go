package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Dig is an agent's closer look at one error, or at those of one finding
// of an analysis. Its states are those of an analysis.
type Dig struct {
	ID                 int64
	At, Started, Ended int64
	Issues             []int64 // the errors it was asked for, the main one first: all of them are looked at
	AnalysisID         int64   // the analysis whose finding it is of; 0 for an error by itself
	Finding            int     // and which of its findings, from 0
	State              string
	Agent              string // and its model, as it was run
	In, Out            int64
	Found              DigFound
	Error              string
}

// DigFound is what a closer look came to.
type DigFound struct {
	Summary    string `json:"summary"`
	Cause      string `json:"cause"`
	Evidence   string `json:"evidence"`
	Action     string `json:"action"`
	Confidence string `json:"confidence"`
	Verdict    string `json:"verdict"`
}

// Busy says whether it waits or runs.
func (d Dig) Busy() bool { return d.State == AnalysisWaiting || d.State == AnalysisRunning }

// ErrDigBusy is given when the same is asked for again before it is done.
var ErrDigBusy = errors.New("a closer look at this is already queued or running")

// digsKept is how many of them are kept.
const digsKept = 200

const digCols = `id,at,started,ended,issues,analysis_id,finding,state,agent,input_tokens,output_tokens,found,error`

func scanDig(r scanner) (Dig, error) {
	var d Dig
	var issues, found string
	if err := r.Scan(&d.ID, &d.At, &d.Started, &d.Ended, &issues, &d.AnalysisID, &d.Finding, &d.State, &d.Agent, &d.In, &d.Out, &found, &d.Error); err != nil {
		return d, err
	}
	for _, v := range strings.Split(strings.Trim(issues, ","), ",") {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return d, err
		}
		d.Issues = append(d.Issues, n)
	}
	if found == "" {
		return d, nil
	}
	return d, json.Unmarshal([]byte(found), &d.Found)
}

// AskDig queues a closer look at errors, for a finding of an analysis or
// with analysisID 0 for themselves.
func (s *Store) AskDig(issues []int64, analysisID int64, finding int) (id int64, err error) {
	if len(issues) == 0 {
		return 0, errors.New("there are no issues to look into")
	}
	list := "," // with a comma on both sides of each, to be searched for one
	for _, n := range issues {
		list += strconv.FormatInt(n, 10) + ","
	}
	err = s.tx(func(tx *sql.Tx) error {
		// One deleted since the page was made is looked into no more.
		for _, n := range issues {
			var there int
			if err := tx.QueryRow(`SELECT count(*) FROM incidents WHERE id=?`, n).Scan(&there); err != nil {
				return err
			} else if there == 0 {
				return errors.New("there is no issue #" + strconv.FormatInt(n, 10))
			}
		}
		var busy int
		if err := tx.QueryRow(`SELECT count(*) FROM digs WHERE issues=? AND analysis_id=? AND finding=? AND state IN (?,?)`, list, analysisID, finding, AnalysisWaiting, AnalysisRunning).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return ErrDigBusy
		}
		r, err := tx.Exec(`INSERT INTO digs(at,issues,analysis_id,finding,state) VALUES(?,?,?,?,?)`, now(), list, analysisID, finding, AnalysisWaiting)
		if err != nil {
			return err
		}
		id, _ = r.LastInsertId()
		_, err = tx.Exec(`DELETE FROM digs WHERE id<=? AND state NOT IN (?,?)`, id-digsKept, AnalysisWaiting, AnalysisRunning)
		return err
	})
	return id, err
}

// BeginDig takes the one that has waited longest, to be run with agent;
// sql.ErrNoRows when none waits.
func (s *Store) BeginDig(agent string) (Dig, error) {
	return scanDig(s.db.QueryRow(`UPDATE digs SET state=?, started=?, agent=? WHERE id=(SELECT min(id) FROM digs WHERE state=?) RETURNING `+digCols, AnalysisRunning, now(), agent, AnalysisWaiting))
}

// EndDig writes what came of a run. One stopped or deleted meanwhile
// stays so, but for the tokens it used.
func (s *Store) EndDig(d Dig) error {
	found, err := json.Marshal(d.Found)
	if err != nil {
		return err
	}
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE digs SET input_tokens=?, output_tokens=? WHERE id=?`, d.In, d.Out, d.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE digs SET state=?, ended=?, found=?, error=? WHERE id=? AND state=?`, d.State, now(), string(found), d.Error, d.ID, AnalysisRunning)
		return err
	})
}

// StopDig ends one that waits or runs, and says why.
func (s *Store) StopDig(id int64, why string) error {
	r, err := s.db.Exec(`UPDATE digs SET state=?, ended=?, error=? WHERE id=? AND state IN (?,?)`, AnalysisFailed, now(), why, id, AnalysisWaiting, AnalysisRunning)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return errors.New("this closer look has already ended")
	}
	return nil
}

// InterruptDigs ends those that ran when the program last stopped.
func (s *Store) InterruptDigs() error {
	_, err := s.db.Exec(`UPDATE digs SET state=?, ended=?, error='logmaster was stopped while it ran' WHERE state=?`, AnalysisFailed, now(), AnalysisRunning)
	return err
}

func (s *Store) Dig(id int64) (Dig, error) {
	return scanDig(s.db.QueryRow(`SELECT `+digCols+` FROM digs WHERE id=?`, id))
}

// Digs lists them, the newest first.
func (s *Store) Digs() ([]Dig, error) {
	rows, err := s.db.Query(`SELECT ` + digCols + ` FROM digs ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dig
	for rows.Next() {
		d, err := scanDig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Dug is what there is to show of the closer looks at an error or finding.
type Dug struct {
	Active []Dig // all that wait or run, the newest first: each can be stopped
	Last   Dig   // the newest that has ended; zero when none has
	Done   Dig   // the newest that found something; zero when none did
}

// DigFor gives those of digs, the newest first, that are of an error.
func DigFor(digs []Dig, issue int64) Dug {
	return pickDig(digs, func(d Dig) bool { return slices.Contains(d.Issues, issue) })
}

// DigForFinding is DigFor of a finding of an analysis.
func DigForFinding(digs []Dig, analysisID int64, finding int) Dug {
	return pickDig(digs, func(d Dig) bool { return d.AnalysisID == analysisID && d.Finding == finding })
}

func pickDig(digs []Dig, of func(Dig) bool) (out Dug) {
	for _, d := range digs {
		if !of(d) {
			continue
		}
		if d.Busy() {
			out.Active = append(out.Active, d)
			continue
		}
		if out.Last.ID == 0 {
			out.Last = d
		}
		if out.Done.ID == 0 && d.State == AnalysisDone {
			out.Done = d
		}
	}
	return out
}
