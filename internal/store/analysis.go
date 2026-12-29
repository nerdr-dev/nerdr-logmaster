package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// MaxTrendDays is the longest stretch the counts by the day are kept for.
const MaxTrendDays = 90

// Trend is an incident with how it went over a stretch of days.
type Trend struct {
	Incident
	Days     []int64 // how often it was seen each day (UTC), the oldest first and today last
	SeenDays int     // on how many of them it was seen
	InPeriod int64   // how often in all of them
	Attempts int     // how many times it was sent for a fix
	Handled  int     // and how many times a person handled it by hand
}

// Trends gives the incidents in any of states that were seen in the last
// days, of one source or with 0 of all: those seen on the most days first.
func (s *Store) Trends(states []string, sourceID int64, days int) ([]Trend, error) {
	if len(states) == 0 || days < 1 {
		return nil, nil
	}
	today := now() / 86400
	since := (today - int64(days) + 1) * 86400
	where, args := `i.last_seen>=? AND i.state IN (?`+strings.Repeat(",?", len(states)-1)+`)`, []any{since}
	for _, st := range states {
		args = append(args, st)
	}
	if sourceID != 0 {
		where, args = where+` AND i.source_id=?`, append(args, sourceID)
	}
	return s.trends(where, args, days)
}

// TrendsOf is Trends of the incidents named, whatever their state and
// whenever they were seen, in the order of ids. Those that are gone are left out.
func (s *Store) TrendsOf(ids []int64, days int) ([]Trend, error) {
	if len(ids) == 0 || days < 1 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	out, err := s.trends(`i.id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args, days)
	slices.SortFunc(out, func(x, y Trend) int { return slices.Index(ids, x.ID) - slices.Index(ids, y.ID) })
	return out, err
}

func (s *Store) trends(where string, args []any, days int) ([]Trend, error) {
	today := now() / 86400
	since := (today - int64(days) + 1) * 86400
	// All of it as it stood at one time: errors combined between two of the
	// reads would be counted twice, or not at all.
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+incidentCols+incidentFrom+`WHERE `+where+` ORDER BY i.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Trend
	at := map[int64]int{}
	for rows.Next() {
		x, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		at[x.ID] = len(out)
		out = append(out, Trend{Incident: x, Days: make([]int64, days)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	each := func(q string, set func(t *Trend, a, b int64), args ...any) error {
		rows, err := tx.Query(q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, a, b int64
			if err := rows.Scan(&id, &a, &b); err != nil {
				return err
			}
			if i, there := at[id]; there {
				set(&out[i], a, b)
			}
		}
		return rows.Err()
	}
	if err := each(`SELECT incident_id,day,n FROM incident_days WHERE day>=?`, func(t *Trend, day, n int64) {
		// A log with its clock ahead can be of tomorrow: it counts as today.
		i := min(int64(days)-1-(today-day/86400), int64(days)-1)
		if t.Days[i] == 0 {
			t.SeenDays++
		}
		t.Days[i] += n
		t.InPeriod += n
	}, since); err != nil {
		return nil, err
	}
	if err := each(`SELECT incident_id,count(*),0 FROM dispatches GROUP BY 1`, func(t *Trend, n, _ int64) { t.Attempts = int(n) }); err != nil {
		return nil, err
	}
	if err := each(`SELECT incident_id,count(*),0 FROM resolutions GROUP BY 1`, func(t *Trend, n, _ int64) { t.Handled = int(n) }); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SeenDays != out[j].SeenDays {
			return out[i].SeenDays > out[j].SeenDays
		}
		return out[i].InPeriod > out[j].InPeriod
	})
	return out, nil
}

// States of an analysis.
const (
	AnalysisWaiting = "waiting" // asked for, not begun
	AnalysisRunning = "running"
	AnalysisDone    = "done"
	AnalysisFailed  = "failed" // or stopped: Error says which
)

// The kinds of finding something can be done about.
const (
	FindingSameCause = "same_cause" // several errors that one cause gives: to be combined
	FindingMisplaced = "misplaced"  // is not what it was judged to be, and is overlooked where it is
)

// Finding is one thing an analysis found.
type Finding struct {
	Kind     string  `json:"kind"`
	Severity string  `json:"severity"`
	Title    string  `json:"title"`
	Reason   string  `json:"reason"`
	Action   string  `json:"action"`
	Errors   []int64 `json:"errors"` // for errors with the same cause, the one to stand for the others first
	// What was done about it with no person asked, for a scheduled one.
	Into     int64   `json:"into,omitempty"` // the error that Combined were combined into
	Combined []int64 `json:"combined,omitempty"`
	Raised   []int64 `json:"raised,omitempty"` // brought back to be reviewed
}

// Analysis is an agent's look at many errors together.
type Analysis struct {
	ID                 int64
	At, Started, Ended int64
	SourceID           int64    // 0: every source
	Days               int      // how far back it looks
	Views              []string // the lists it looks at, by their keys
	Scheduled          bool     // begun by the clock, and not by a person
	State              string
	Agent              string // and its model, as it was run
	Errors, LeftOut    int    // how many errors it was given, and how many there was no room for
	In, Out            int64
	Summary            string
	Findings           []Finding
	Error              string
}

// ErrAnalysisBusy is given when one is asked for while another is not done.
var ErrAnalysisBusy = errors.New("an analysis is already running; wait for it to finish or stop it")

// analysesKept is how many of them are kept.
const analysesKept = 50

const analysisCols = `id,at,started,ended,source_id,days,views,scheduled,state,agent,errors,left_out,input_tokens,output_tokens,summary,findings,error`

func scanAnalysis(r scanner) (Analysis, error) {
	var a Analysis
	var views, findings string
	if err := r.Scan(&a.ID, &a.At, &a.Started, &a.Ended, &a.SourceID, &a.Days, &views, &a.Scheduled, &a.State, &a.Agent, &a.Errors, &a.LeftOut, &a.In, &a.Out, &a.Summary, &findings, &a.Error); err != nil {
		return a, err
	}
	a.Views = strings.Split(views, ",")
	if findings == "" {
		return a, nil
	}
	return a, json.Unmarshal([]byte(findings), &a.Findings)
}

// KeyAnalysisLast is when the clock last began an analysis. It is not in
// the analyses themselves: those can be deleted.
const KeyAnalysisLast = "analysis_last"

// AskAnalysis queues an analysis, if none waits or runs.
func (s *Store) AskAnalysis(sourceID int64, days int, views []string, scheduled bool) (id int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		var busy int
		if err := tx.QueryRow(`SELECT count(*) FROM analyses WHERE state IN (?,?)`, AnalysisWaiting, AnalysisRunning).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return ErrAnalysisBusy
		}
		r, err := tx.Exec(`INSERT INTO analyses(at,source_id,days,views,scheduled,state) VALUES(?,?,?,?,?,?)`, now(), sourceID, days, strings.Join(views, ","), scheduled, AnalysisWaiting)
		if err != nil {
			return err
		}
		id, _ = r.LastInsertId()
		if scheduled {
			if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, KeyAnalysisLast, strconv.FormatInt(now(), 10)); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM analyses WHERE id<=?`, id-analysesKept)
		return err
	})
	return id, err
}

// BeginAnalysis takes the analysis that waits, to be run with agent;
// sql.ErrNoRows when none does.
func (s *Store) BeginAnalysis(agent string) (Analysis, error) {
	return scanAnalysis(s.db.QueryRow(`UPDATE analyses SET state=?, started=?, agent=? WHERE state=? RETURNING `+analysisCols, AnalysisRunning, now(), agent, AnalysisWaiting))
}

// AnalysisOf keeps which sources the errors given to a running analysis
// are of: it goes when one of them is deleted. ErrState when it no longer runs.
func (s *Store) AnalysisOf(id int64, sources []int64) error {
	list := ","
	for _, src := range sources {
		list += strconv.FormatInt(src, 10) + ","
	}
	r, err := s.db.Exec(`UPDATE analyses SET sources=? WHERE id=? AND state=?`, list, id, AnalysisRunning)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrState
	}
	return nil
}

// EndAnalysis writes what came of a run. One stopped or deleted meanwhile
// stays so, but for the tokens it used.
func (s *Store) EndAnalysis(a Analysis) error {
	return s.tx(func(tx *sql.Tx) error { return endAnalysis(tx, a) })
}

// Leave is what may be done about the findings of an analysis with no
// person asked, and the errors as they were when it read them.
type Leave struct {
	Combine, Raise bool
	Was            map[int64]Incident
}

// EndAnalysisActing is EndAnalysis of one that does something about its
// findings: errors misjudged as no bug go back to be reviewed, and those
// with the same cause are combined. What is done and the word of it are
// written together, or neither: nothing changes that no one can see why.
// One that was stopped or deleted meanwhile does nothing. Errors that
// changed since are left alone, one this itself changed among them.
func (s *Store) EndAnalysisActing(a Analysis, may Leave) error {
	return s.tx(func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRow(`SELECT state FROM analyses WHERE id=?`, a.ID).Scan(&state); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		a.Findings = slices.Clone(a.Findings) // what is given stays as it is, should this fail
		if state == AnalysisRunning {
			if err := act(tx, a.Findings, may); err != nil {
				return err
			}
		}
		return endAnalysis(tx, a)
	})
}

func act(tx *sql.Tx, found []Finding, may Leave) error {
	for i := range found {
		f := &found[i]
		if !may.Raise || f.Kind != FindingMisplaced {
			continue
		}
		for _, id := range f.Errors {
			was, there := may.Was[id]
			if !there {
				continue
			}
			done, err := raise(tx, was, strings.TrimSpace("An analysis found this possibly misjudged: "+f.Title+"\n"+f.Reason))
			if err != nil {
				return err
			}
			if done {
				f.Raised = append(f.Raised, id)
			}
		}
	}
	for i := range found {
		f := &found[i]
		if !may.Combine || f.Kind != FindingSameCause {
			continue
		}
		var err error
		if f.Into, f.Combined, err = joinFound(tx, f.Errors, may.Was); err != nil {
			return err
		}
	}
	return nil
}

func endAnalysis(tx *sql.Tx, a Analysis) error {
	findings, err := json.Marshal(a.Findings)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE analyses SET errors=?, left_out=?, input_tokens=?, output_tokens=? WHERE id=?`, a.Errors, a.LeftOut, a.In, a.Out, a.ID); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE analyses SET state=?, ended=?, summary=?, findings=?, error=? WHERE id=? AND state=?`,
		a.State, now(), a.Summary, string(findings), a.Error, a.ID, AnalysisRunning)
	return err
}

// StopAnalysis ends one that waits or runs, and says why.
func (s *Store) StopAnalysis(id int64, why string) error {
	r, err := s.db.Exec(`UPDATE analyses SET state=?, ended=?, error=? WHERE id=? AND state IN (?,?)`, AnalysisFailed, now(), why, id, AnalysisWaiting, AnalysisRunning)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return errors.New("this analysis has already ended")
	}
	return nil
}

// InterruptAnalyses ends those that ran when the program last stopped.
func (s *Store) InterruptAnalyses() error {
	_, err := s.db.Exec(`UPDATE analyses SET state=?, ended=?, error='logmaster was stopped while it ran' WHERE state=?`, AnalysisFailed, now(), AnalysisRunning)
	return err
}

func (s *Store) Analysis(id int64) (Analysis, error) {
	return scanAnalysis(s.db.QueryRow(`SELECT `+analysisCols+` FROM analyses WHERE id=?`, id))
}

// Analyses lists them, the newest first.
func (s *Store) Analyses() ([]Analysis, error) {
	rows, err := s.db.Query(`SELECT ` + analysisCols + ` FROM analyses ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Analysis
	for rows.Next() {
		a, err := scanAnalysis(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
