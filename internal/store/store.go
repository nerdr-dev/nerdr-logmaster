// Package store keeps loggmaster's state in SQLite: the sources, the
// incidents found in their logs, the do-not-fix rules, what was sent to
// nerdr, and the settings.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// States of an incident.
const (
	StateNew        = "new"        // waits for triage
	StateProposed   = "proposed"   // in the error list, waits for a person
	StateOther      = "other"      // triage says it is not a bug in the code
	StateSuppressed = "suppressed" // a do-not-fix rule covers it
	StateApproved   = "approved"   // approved, not yet with nerdr
	StateSent       = "sent"       // a nerdr tab works on it
	StateMerged     = "merged"     // the fix's pull request is merged
	StateFailed     = "failed"     // nerdr could not take it
	StateClosed     = "closed"     // the tab was closed with nothing merged
)

// States of a dispatch.
const (
	DispatchPending   = "pending"   // to be sent to nerdr
	DispatchRequested = "requested" // nerdr was asked for a tab
	DispatchOpen      = "open"      // the tab is there
	DispatchDone      = "done"      // its pull request is merged
	DispatchFailed    = "failed"
	DispatchClosed    = "closed"
)

type Source struct {
	ID           int64
	Name         string
	Kind         string
	URL          string
	Query        string
	TokenEnv     string
	Tenant       string
	ServiceLabel string
	Repo         string // the repositories its errors are fixed in when the logs and the map name none; comma separated
	RepoLabel    string // the label of a log stream that names the repository (Loki)
	RepoMap      string // lines of "service pattern = repo, repo": which repositories a service's errors are fixed in
	MinLevel     string
	PollSeconds  int
	Enabled      bool
	Auto         bool   // auto mode may send this source's errors to nerdr
	TaskTemplate string // replaces the default task text when not empty
	Cursor       string
	Version      int64 // goes up with every change the user makes to it
	LastPollAt   int64
	LastError    string
}

type Incident struct {
	ID              int64
	SourceID        int64
	SourceName      string
	Fingerprint     string
	Service         string
	Level           string
	Template        string // the normalized message
	Title           string
	State           string
	Verdict         string // code_bug, operational, not_an_error, unknown, untriaged
	Reason          string
	SuggestedRuleID int64 // a rule triage thinks covers it, for a person to confirm
	RuleID          int64
	Count           int64
	FirstSeen       int64
	LastSeen        int64
	Regression      bool
	AutoWould       bool // auto mode would have sent it (shadow mode)
	MergedAt        int64
	Repo            string // the repository the log's own labels named, when the source has a repo label
}

type Sample struct {
	TS   int64
	Text string
}

type Rule struct {
	ID         int64
	Title      string
	Reason     string
	SourceID   int64 // 0: every source
	SourceName string
	Template   string
	ExpiresAt  int64 // 0: never
	CreatedAt  int64
	Prints     int
}

type Dispatch struct {
	ID          int64
	IncidentID  int64
	Attempt     int
	Branch      string
	Repo        string // the repositories of the tab, comma separated
	Agent       string
	Model       string
	Task        string
	Review      bool
	Actor       string // "user" or "auto"
	State       string
	TabID       string
	PRURL       string
	PRState     string
	CI          string
	AgentState  string
	ReviewSent  bool
	Error       string
	CreatedAt   int64
	RequestedAt int64
}

type Store struct{ db *sql.DB }

// The IDs of sources, incidents, rules and dispatches are never used
// again (AUTOINCREMENT): a branch name, an open form or a stored
// reference made for a deleted one can not come to mean a new one.
const schema = `
CREATE TABLE IF NOT EXISTS sources(
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, kind TEXT NOT NULL, url TEXT NOT NULL,
  query TEXT NOT NULL DEFAULT '', token_env TEXT NOT NULL DEFAULT '', tenant TEXT NOT NULL DEFAULT '',
  service_label TEXT NOT NULL DEFAULT '', repo TEXT NOT NULL DEFAULT '', min_level TEXT NOT NULL DEFAULT 'error',
  poll_seconds INTEGER NOT NULL DEFAULT 30, enabled INTEGER NOT NULL DEFAULT 1, auto INTEGER NOT NULL DEFAULT 0,
  task_template TEXT NOT NULL DEFAULT '', cursor TEXT NOT NULL DEFAULT '', last_poll_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '', version INTEGER NOT NULL DEFAULT 0,
  repo_label TEXT NOT NULL DEFAULT '', repo_map TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS incidents(
  id INTEGER PRIMARY KEY AUTOINCREMENT, source_id INTEGER NOT NULL, fingerprint TEXT NOT NULL, service TEXT NOT NULL DEFAULT '',
  level TEXT NOT NULL DEFAULT '', template TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL, verdict TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '',
  suggested_rule_id INTEGER NOT NULL DEFAULT 0, rule_id INTEGER NOT NULL DEFAULT 0,
  count INTEGER NOT NULL DEFAULT 0, first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL,
  regression INTEGER NOT NULL DEFAULT 0, auto_would INTEGER NOT NULL DEFAULT 0, merged_at INTEGER NOT NULL DEFAULT 0,
  repo TEXT NOT NULL DEFAULT '',
  UNIQUE(source_id, fingerprint));
CREATE INDEX IF NOT EXISTS incidents_state ON incidents(state, last_seen);
CREATE TABLE IF NOT EXISTS samples(
  id INTEGER PRIMARY KEY, incident_id INTEGER NOT NULL, ts INTEGER NOT NULL, text TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS samples_incident ON samples(incident_id, id);
CREATE TABLE IF NOT EXISTS rules(
  id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', source_id INTEGER NOT NULL DEFAULT 0,
  template TEXT NOT NULL DEFAULT '', expires_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS rule_fingerprints(
  rule_id INTEGER NOT NULL, fingerprint TEXT NOT NULL, PRIMARY KEY(rule_id, fingerprint));
CREATE TABLE IF NOT EXISTS dispatches(
  id INTEGER PRIMARY KEY AUTOINCREMENT, incident_id INTEGER NOT NULL, attempt INTEGER NOT NULL, branch TEXT NOT NULL UNIQUE,
  repo TEXT NOT NULL, agent TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', task TEXT NOT NULL,
  review INTEGER NOT NULL DEFAULT 0, actor TEXT NOT NULL, state TEXT NOT NULL, tab_id TEXT NOT NULL DEFAULT '',
  pr_url TEXT NOT NULL DEFAULT '', pr_state TEXT NOT NULL DEFAULT '', ci TEXT NOT NULL DEFAULT '',
  agent_state TEXT NOT NULL DEFAULT '', review_sent INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL, requested_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS spent(kind TEXT NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS triage_runs(
  id INTEGER PRIMARY KEY, incident_id INTEGER NOT NULL, at INTEGER NOT NULL, model TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
  verdict TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '');
`

// Open opens, and creates if need be, the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Columns added since the first version, for a database made by it.
	for _, col := range []string{
		`sources ADD COLUMN repo_label TEXT NOT NULL DEFAULT ''`,
		`sources ADD COLUMN repo_map TEXT NOT NULL DEFAULT ''`,
		`incidents ADD COLUMN repo TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.Exec(`ALTER TABLE ` + col); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func now() int64 { return time.Now().Unix() }

func (s *Store) tx(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ---- settings ----

// Setting gives the value stored for key, or def.
func (s *Store) Setting(key, def string) string {
	var v string
	if s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v) != nil {
		return def
	}
	return v
}

// SettingStrict is Setting for where a wrong answer does harm: def is
// given only when the setting is not there, never when it could not be
// read.
func (s *Store) SettingStrict(key, def string) (string, error) {
	var v string
	switch err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); {
	case errors.Is(err, sql.ErrNoRows):
		return def, nil
	case err != nil:
		return "", err
	}
	return v, nil
}

func (s *Store) SettingInt(key string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s.Setting(key, ""))); err == nil {
		return n
	}
	return def
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// SetSettings stores all of values, or none of them.
func (s *Store) SetSettings(values map[string]string) error {
	return s.tx(func(tx *sql.Tx) error {
		for k, v := range values {
			if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- sources ----

const sourceCols = `id,name,kind,url,query,token_env,tenant,service_label,repo,min_level,poll_seconds,enabled,auto,task_template,cursor,last_poll_at,last_error,version,repo_label,repo_map`

type scanner interface{ Scan(...any) error }

func scanSource(r scanner) (Source, error) {
	var x Source
	err := r.Scan(&x.ID, &x.Name, &x.Kind, &x.URL, &x.Query, &x.TokenEnv, &x.Tenant, &x.ServiceLabel, &x.Repo, &x.MinLevel,
		&x.PollSeconds, &x.Enabled, &x.Auto, &x.TaskTemplate, &x.Cursor, &x.LastPollAt, &x.LastError, &x.Version, &x.RepoLabel, &x.RepoMap)
	return x, err
}

func (s *Store) Sources() ([]Source, error) {
	rows, err := s.db.Query(`SELECT ` + sourceCols + ` FROM sources ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Source
	for rows.Next() {
		x, err := scanSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) Source(id int64) (Source, error) {
	return scanSource(s.db.QueryRow(`SELECT `+sourceCols+` FROM sources WHERE id=?`, id))
}

// SaveSource creates x, or with an ID updates what the user edits of it.
// A change of where it reads from starts its cursor afresh. Every change
// gives the source a new version, so that a poll begun before it is not
// recorded after it.
func (s *Store) SaveSource(x Source) (int64, error) {
	if x.ID == 0 {
		r, err := s.db.Exec(`INSERT INTO sources(name,kind,url,query,token_env,tenant,service_label,repo,min_level,poll_seconds,enabled,auto,task_template,repo_label,repo_map)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, x.Name, x.Kind, x.URL, x.Query, x.TokenEnv, x.Tenant, x.ServiceLabel, x.Repo, x.MinLevel,
			x.PollSeconds, x.Enabled, x.Auto, x.TaskTemplate, x.RepoLabel, x.RepoMap)
		if err != nil {
			return 0, err
		}
		return r.LastInsertId()
	}
	_, err := s.db.Exec(`UPDATE sources SET version=version+1,
		cursor=CASE WHEN kind=? AND url=? THEN cursor ELSE '' END,
		name=?,kind=?,url=?,query=?,token_env=?,tenant=?,service_label=?,repo=?,min_level=?,poll_seconds=?,enabled=?,auto=?,task_template=?,repo_label=?,repo_map=?,last_error=''
		WHERE id=?`, x.Kind, x.URL, x.Name, x.Kind, x.URL, x.Query, x.TokenEnv, x.Tenant, x.ServiceLabel, x.Repo, x.MinLevel,
		x.PollSeconds, x.Enabled, x.Auto, x.TaskTemplate, x.RepoLabel, x.RepoMap, x.ID)
	return x.ID, err
}

// DeleteSource removes a source with all that was its own: its incidents,
// what was sent to nerdr for them, and the do-not-fix rules made for this
// source alone. Rules for every source stay. One with work at nerdr is
// refused.
func (s *Store) DeleteSource(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var busy int
		tx.QueryRow(`SELECT count(*) FROM incidents WHERE source_id=? AND state IN (?,?)`, id, StateApproved, StateSent).Scan(&busy)
		if busy > 0 {
			return fmt.Errorf("%d errors of this source are with nerdr", busy)
		}
		if err := releaseRules(tx, `source_id=?`, id); err != nil {
			return err
		}
		const own = ` WHERE incident_id IN (SELECT id FROM incidents WHERE source_id=?)`
		// What the source's errors spent of the day's triage runs and the
		// hour's sends stays spent, as times with nothing of the source
		// in them: deleting a source must not make room for more.
		for kind, q := range map[string]string{
			spentTriage:    `SELECT ?, at FROM triage_runs` + own + ` AND at>?`,
			spentApproved:  `SELECT ?, created_at FROM dispatches` + own + ` AND created_at>?`,
			spentRequested: `SELECT ?, requested_at FROM dispatches` + own + ` AND actor='auto' AND requested_at>?`,
		} {
			if _, err := tx.Exec(`INSERT INTO spent(kind,at) `+q, kind, id, now()-spentKept); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM spent WHERE at<=?`, now()-spentKept); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM samples` + own,
			`DELETE FROM dispatches` + own,
			`DELETE FROM triage_runs` + own,
			`DELETE FROM incidents WHERE source_id=?`,
			`DELETE FROM sources WHERE id=?`,
		} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// The kinds of spent: what deleted sources used of the limits.
const (
	spentTriage    = "triage"    // a triage run
	spentApproved  = "approved"  // a dispatch made
	spentRequested = "requested" // nerdr asked for one auto mode approved
	spentKept      = 2 * 86400   // seconds: longer than any limit looks back
)

// PollFailed records that a poll of src failed. The cursor stays.
func (s *Store) PollFailed(src Source, pollErr error) error {
	_, err := s.db.Exec(`UPDATE sources SET last_poll_at=?, last_error=? WHERE id=? AND version=?`, now(), pollErr.Error(), src.ID, src.Version)
	return err
}

// ErrStale is given when what was read of a source can not be recorded:
// the source was changed, deleted or read by another poll since.
var ErrStale = errors.New("the source was changed or deleted meanwhile")

// RecordPoll records what was read of src, and with cursor not nil that
// the poll went well and where the next one goes on: all of it or none.
// src is the source as it was when it was read: if the user has changed
// or deleted it since, nothing is recorded, and ErrStale is given. Lines
// from where it read before must not be counted for where it reads now,
// and a cursor for the old place means something else in the new.
func (s *Store) RecordPoll(src Source, occs []Occurrence, cursor *string, cooldown time.Duration) error {
	return s.tx(func(tx *sql.Tx) error {
		var version int64
		var at string
		if err := tx.QueryRow(`SELECT version,cursor FROM sources WHERE id=?`, src.ID).Scan(&version, &at); err != nil || version != src.Version {
			return ErrStale
		}
		// Another poll from the same cursor got here first: these lines
		// are counted already.
		if cursor != nil && at != src.Cursor {
			return ErrStale
		}
		for _, o := range occs {
			if err := record(tx, src.ID, o, cooldown); err != nil {
				return err
			}
		}
		if cursor == nil {
			return nil
		}
		_, err := tx.Exec(`UPDATE sources SET cursor=?, last_poll_at=?, last_error='' WHERE id=?`, *cursor, now(), src.ID)
		return err
	})
}

// ---- incidents ----

const incidentCols = `i.id,i.source_id,coalesce(s.name,''),i.fingerprint,i.service,i.level,i.template,i.title,i.state,i.verdict,i.reason,
	i.suggested_rule_id,i.rule_id,i.count,i.first_seen,i.last_seen,i.regression,i.auto_would,i.merged_at,i.repo`
const incidentFrom = ` FROM incidents i LEFT JOIN sources s ON s.id=i.source_id `

func scanIncident(r scanner) (Incident, error) {
	var x Incident
	err := r.Scan(&x.ID, &x.SourceID, &x.SourceName, &x.Fingerprint, &x.Service, &x.Level, &x.Template, &x.Title, &x.State, &x.Verdict,
		&x.Reason, &x.SuggestedRuleID, &x.RuleID, &x.Count, &x.FirstSeen, &x.LastSeen, &x.Regression, &x.AutoWould, &x.MergedAt, &x.Repo)
	return x, err
}

func (s *Store) Incident(id int64) (Incident, error) {
	return scanIncident(s.db.QueryRow(`SELECT `+incidentCols+incidentFrom+`WHERE i.id=?`, id))
}

// Incidents lists those in any of states, last seen first.
func (s *Store) Incidents(states []string, limit, offset int) ([]Incident, error) {
	args := make([]any, 0, len(states)+2)
	for _, st := range states {
		args = append(args, st)
	}
	args = append(args, limit, offset)
	rows, err := s.db.Query(`SELECT `+incidentCols+incidentFrom+`WHERE i.state IN (?`+strings.Repeat(",?", len(states)-1)+`)
		ORDER BY i.last_seen DESC, i.id DESC LIMIT ? OFFSET ?`, args...)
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

// StateCounts gives how many incidents each state has.
func (s *Store) StateCounts() map[string]int {
	out := map[string]int{}
	rows, err := s.db.Query(`SELECT state, count(*) FROM incidents GROUP BY state`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int
		if rows.Scan(&st, &n) == nil {
			out[st] = n
		}
	}
	return out
}

// Occurrence is what one poll saw of one fingerprint.
type Occurrence struct {
	Fingerprint, Service, Level, Template, Sample string
	Repo                                          string // what the log's own labels name as the repository; "" when none
	Count                                         int64
	First, Last                                   int64
}

const samplesKept = 5

// record adds an occurrence to its incident, making the incident if this
// is the first. A new incident a rule covers starts suppressed, any other
// as new. One whose fix was merged comes back to the error list as a
// regression when it is seen later than cooldown after the merge.
func record(tx *sql.Tx, sourceID int64, o Occurrence, cooldown time.Duration) error {
	{
		var id, mergedAt int64
		var state string
		err := tx.QueryRow(`SELECT id,state,merged_at FROM incidents WHERE source_id=? AND fingerprint=?`, sourceID, o.Fingerprint).Scan(&id, &state, &mergedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			state, ruleID := StateNew, matchRule(tx, sourceID, o.Fingerprint)
			if ruleID != 0 {
				state = StateSuppressed
			}
			r, err := tx.Exec(`INSERT INTO incidents(source_id,fingerprint,service,level,template,state,rule_id,count,first_seen,last_seen,repo)
				VALUES(?,?,?,?,?,?,?,?,?,?,?)`, sourceID, o.Fingerprint, o.Service, o.Level, o.Template, state, ruleID, o.Count, o.First, o.Last, o.Repo)
			if err != nil {
				return err
			}
			id, _ = r.LastInsertId()
		case err != nil:
			return err
		default:
			if _, err := tx.Exec(`UPDATE incidents SET count=count+?, last_seen=max(last_seen,?), first_seen=min(first_seen,?) WHERE id=?`, o.Count, o.Last, o.First, id); err != nil {
				return err
			}
			if state == StateMerged && o.Last > mergedAt+int64(cooldown.Seconds()) {
				// Back, as a regression: to the error list, unless a rule
				// made while it was merged covers it now. It stays a
				// regression there, should the rule go.
				back, ruleID := StateProposed, matchRule(tx, sourceID, o.Fingerprint)
				if ruleID != 0 {
					back = StateSuppressed
				}
				if _, err := tx.Exec(`UPDATE incidents SET state=?, rule_id=?, regression=1, auto_would=0 WHERE id=?`, back, ruleID, id); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(`INSERT INTO samples(incident_id,ts,text) VALUES(?,?,?)`, id, o.Last, o.Sample); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM samples WHERE incident_id=? AND id NOT IN (SELECT id FROM samples WHERE incident_id=? ORDER BY id DESC LIMIT ?)`, id, id, samplesKept)
		return err
	}
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
}

// matchRule gives the rule in force that names fingerprint for the source, or 0.
func matchRule(q queryer, sourceID int64, fingerprint string) int64 {
	var id int64
	q.QueryRow(`SELECT r.id FROM rules r JOIN rule_fingerprints f ON f.rule_id=r.id
		WHERE f.fingerprint=? AND r.source_id IN (0,?) AND (r.expires_at=0 OR r.expires_at>?) LIMIT 1`, fingerprint, sourceID, now()).Scan(&id)
	return id
}

func (s *Store) Samples(incidentID int64) ([]Sample, error) {
	rows, err := s.db.Query(`SELECT ts,text FROM samples WHERE incident_id=? ORDER BY id DESC`, incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sample
	for rows.Next() {
		var x Sample
		if err := rows.Scan(&x.TS, &x.Text); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Triaged stores triage's judgement of an incident still waiting for it.
func (s *Store) Triaged(id int64, state, verdict, title, reason string, suggestedRule int64) error {
	// A rule deleted, or run out, while the agent judged is not written
	// back: the error then stays new, and is judged again without it.
	_, err := s.db.Exec(`UPDATE incidents SET state=?, verdict=?, title=?, reason=?, suggested_rule_id=? WHERE id=? AND state=?
		AND (?=0 OR EXISTS(SELECT 1 FROM rules WHERE id=? AND (expires_at=0 OR expires_at>?)))`,
		state, verdict, title, reason, suggestedRule, id, StateNew, suggestedRule, suggestedRule, now())
	return err
}

// SetState moves an incident from one of the states in from.
func (s *Store) SetState(id int64, to string, from ...string) error {
	args := []any{to, id}
	for _, f := range from {
		args = append(args, f)
	}
	r, err := s.db.Exec(`UPDATE incidents SET state=?, auto_would=0 WHERE id=? AND state IN (?`+strings.Repeat(",?", len(from)-1)+`)`, args...)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrState
	}
	return nil
}

// ErrState is given when an incident is not in a state the action is for:
// someone else, or auto mode, got there first.
var ErrState = errors.New("the error is no longer in a state where this can be done")

func (s *Store) MarkAutoWould(id int64) error {
	_, err := s.db.Exec(`UPDATE incidents SET auto_would=1 WHERE id=?`, id)
	return err
}

// ---- rules ----

// decidable are the states a person can reject an incident from.
var decidable = []string{StateNew, StateProposed, StateOther, StateFailed, StateClosed}

// Reject makes a do-not-fix rule from an incident and suppresses it, and
// every other waiting incident with the same fingerprint the rule covers.
func (s *Store) Reject(incidentID int64, reason string, allSources bool, expiresAt int64) error {
	return s.tx(func(tx *sql.Tx) error {
		inc, err := scanIncident(tx.QueryRow(`SELECT `+incidentCols+incidentFrom+`WHERE i.id=?`, incidentID))
		if err != nil {
			return err
		}
		if !contains(decidable, inc.State) {
			return ErrState
		}
		scope := inc.SourceID
		if allSources {
			scope = 0
		}
		title := inc.Title
		if title == "" {
			title = inc.Template
		}
		r, err := tx.Exec(`INSERT INTO rules(title,reason,source_id,template,expires_at,created_at) VALUES(?,?,?,?,?,?)`,
			title, reason, scope, inc.Template, expiresAt, now())
		if err != nil {
			return err
		}
		ruleID, _ := r.LastInsertId()
		return attach(tx, ruleID, scope, inc.Fingerprint)
	})
}

// AddToRule confirms triage's suggestion: the incident's fingerprint joins
// the rule, and the incident is suppressed.
func (s *Store) AddToRule(incidentID, ruleID int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var fp, state string
		if err := tx.QueryRow(`SELECT fingerprint,state FROM incidents WHERE id=?`, incidentID).Scan(&fp, &state); err != nil {
			return err
		}
		if !contains(decidable, state) {
			return ErrState
		}
		// The rule must be in force still, and one for this source: the
		// page it was confirmed on may be old.
		var scope, src int64
		if err := tx.QueryRow(`SELECT r.source_id, i.source_id FROM rules r, incidents i
			WHERE r.id=? AND i.id=? AND r.source_id IN (0, i.source_id) AND (r.expires_at=0 OR r.expires_at>?)`, ruleID, incidentID, now()).Scan(&scope, &src); err != nil {
			return errors.New("the rule is gone or has expired")
		}
		return attach(tx, ruleID, scope, fp)
	})
}

func attach(tx *sql.Tx, ruleID, scope int64, fp string) error {
	if _, err := tx.Exec(`INSERT OR IGNORE INTO rule_fingerprints(rule_id,fingerprint) VALUES(?,?)`, ruleID, fp); err != nil {
		return err
	}
	// What auto mode approved of this and nerdr has not been asked for
	// is taken back first, and so falls under the rule too.
	if _, err := recallWhere(tx, `i.fingerprint=? AND (?=0 OR i.source_id=?)`, fp, scope, scope); err != nil {
		return err
	}
	args := []any{StateSuppressed, ruleID, fp, scope, scope}
	for _, st := range decidable {
		args = append(args, st)
	}
	_, err := tx.Exec(`UPDATE incidents SET state=?, rule_id=?, suggested_rule_id=0, auto_would=0
		WHERE fingerprint=? AND (?=0 OR source_id=?) AND state IN (?`+strings.Repeat(",?", len(decidable)-1)+`)`, args...)
	return err
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Rules lists the do-not-fix rules, newest first; with activeFor only
// those in force for that source.
func (s *Store) Rules(activeFor int64) ([]Rule, error) {
	q := `SELECT r.id,r.title,r.reason,r.source_id,coalesce(s.name,''),r.template,r.expires_at,r.created_at,
		(SELECT count(*) FROM rule_fingerprints f WHERE f.rule_id=r.id)
		FROM rules r LEFT JOIN sources s ON s.id=r.source_id`
	var args []any
	if activeFor != 0 {
		q += ` WHERE r.source_id IN (0,?) AND (r.expires_at=0 OR r.expires_at>?)`
		args = []any{activeFor, now()}
	}
	rows, err := s.db.Query(q+` ORDER BY r.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Rule
	for rows.Next() {
		var x Rule
		if err := rows.Scan(&x.ID, &x.Title, &x.Reason, &x.SourceID, &x.SourceName, &x.Template, &x.ExpiresAt, &x.CreatedAt, &x.Prints); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) Rule(id int64) (Rule, error) {
	rules, err := s.Rules(0)
	if err != nil {
		return Rule{}, err
	}
	for _, r := range rules {
		if r.ID == id {
			return r, nil
		}
	}
	return Rule{}, sql.ErrNoRows
}

// SetRuleExpiry changes when a rule stops holding; 0 is never.
func (s *Store) SetRuleExpiry(id, expiresAt int64) error {
	_, err := s.db.Exec(`UPDATE rules SET expires_at=? WHERE id=?`, expiresAt, id)
	return err
}

// DeleteRule removes a rule; what it suppressed is judged again.
func (s *Store) DeleteRule(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		return releaseRules(tx, `id=?`, id)
	})
}

// ExpireRules releases what rules past their time suppressed. The rules
// stay listed, as expired.
func (s *Store) ExpireRules() error {
	return s.tx(func(tx *sql.Tx) error {
		held, err := suppressedBy(tx, `expires_at<>0 AND expires_at<=?`, now())
		if err != nil {
			return err
		}
		if err := unsuggest(tx, `expires_at<>0 AND expires_at<=?`, now()); err != nil || len(held) == 0 {
			return err
		}
		return rematch(tx, held)
	})
}

// held is an incident a rule suppresses.
type held struct {
	id, sourceID int64
	fingerprint  string
}

// suppressedBy gives the incidents suppressed by the rules that where selects.
func suppressedBy(tx *sql.Tx, where string, args ...any) ([]held, error) {
	rows, err := tx.Query(`SELECT id,source_id,fingerprint FROM incidents WHERE state=? AND rule_id IN (SELECT id FROM rules WHERE `+where+`)`,
		append([]any{StateSuppressed}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.id, &h.sourceID, &h.fingerprint); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// rematch is for incidents whose rule is gone or out of time: one that
// another rule in force covers stays suppressed, by that rule, and only
// the others are judged again. Two rules can cover one error, one made
// for its source and one for every source.
func rematch(tx *sql.Tx, incidents []held) error {
	for _, h := range incidents {
		var err error
		if other := matchRule(tx, h.sourceID, h.fingerprint); other != 0 {
			_, err = tx.Exec(`UPDATE incidents SET rule_id=? WHERE id=?`, other, h.id)
		} else {
			_, err = tx.Exec(`UPDATE incidents SET state=?, rule_id=0, verdict='', reason='' WHERE id=?`, StateNew, h.id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// unsuggest sends the errors triage held up against one of the rules
// that where selects back to triage: what an error was called with the
// rule in sight is no verdict without it, and must neither let auto mode
// send it nor leave it pointing at a rule no one is shown. The verdict
// goes with it, title and reason too, so that no one approves the error
// on it while it waits to be judged anew: also from one a person has
// already asked to have judged again, which is new with the old verdict.
func unsuggest(tx *sql.Tx, where string, args ...any) error {
	back := func(col, to string) string {
		return col + `=CASE WHEN state IN ('` + StateProposed + `','` + StateNew + `') THEN ` + to + ` ELSE ` + col + ` END`
	}
	_, err := tx.Exec(`UPDATE incidents SET suggested_rule_id=0, auto_would=0, `+
		back("verdict", "''")+`, `+back("title", "''")+`, `+back("reason", "''")+`, `+back("state", "'"+StateNew+"'")+`
		WHERE suggested_rule_id IN (SELECT id FROM rules WHERE `+where+`)`, args...)
	return err
}

func releaseRules(tx *sql.Tx, where string, args ...any) error {
	sub := `(SELECT id FROM rules WHERE ` + where + `)`
	held, err := suppressedBy(tx, where, args...)
	if err != nil {
		return err
	}
	if err := unsuggest(tx, where, args...); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM rule_fingerprints WHERE rule_id IN `+sub, args...); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM rules WHERE `+where, args...); err != nil {
		return err
	}
	return rematch(tx, held) // with the rules gone: they cover nothing now
}

// ---- dispatches ----

const dispatchCols = `id,incident_id,attempt,branch,repo,agent,model,task,review,actor,state,tab_id,pr_url,pr_state,ci,agent_state,review_sent,error,created_at,requested_at`

func scanDispatch(r scanner) (Dispatch, error) {
	var x Dispatch
	err := r.Scan(&x.ID, &x.IncidentID, &x.Attempt, &x.Branch, &x.Repo, &x.Agent, &x.Model, &x.Task, &x.Review, &x.Actor, &x.State,
		&x.TabID, &x.PRURL, &x.PRState, &x.CI, &x.AgentState, &x.ReviewSent, &x.Error, &x.CreatedAt, &x.RequestedAt)
	return x, err
}

// The settings of auto mode: whether it is off, shadow or on, how many
// fixes it may have under way, and how many it may send an hour.
const (
	KeyAutoMode = "auto_mode"
	// DefaultAutoMode is the mode until another is set: code bugs are
	// sent to nerdr without asking.
	DefaultAutoMode = "on"
	KeyAutoMaxOpen  = "auto_max_open"
	KeyAutoPerHour  = "auto_per_hour"
)

// Auto marks an approval as auto mode's. It holds what the two limits
// are when the settings have none; the settings themselves are read as
// it approves.
type Auto struct {
	MaxOpen, PerHour int
	// SourceVersion is the version of the source the repositories and
	// the task were worked out from: a source changed since is not sent
	// from on what it was.
	SourceVersion int64
}

// settingTx reads a whole number setting in a transaction; def when it is not set.
func settingTx(tx *sql.Tx, key string, def int) (int, error) {
	var v string
	switch err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); {
	case errors.Is(err, sql.ErrNoRows):
		return def, nil
	case err != nil:
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("the setting %s is %q, not a number", key, v)
	}
	return n, nil
}

// autoWhere is what an incident must be for auto mode to send it: one
// triage called a bug in the code, covered by no rule that triage
// suggested, not a regression, from a source that allows it.
const autoWhere = `i.state='` + StateProposed + `' AND i.verdict='code_bug' AND i.suggested_rule_id=0 AND i.regression=0
	AND EXISTS (SELECT 1 FROM sources s WHERE s.id=i.source_id AND s.auto=1)`

// AutoCandidates lists what auto mode may send, the longest waiting
// first. With unmarked, only those shadow mode has not marked yet.
//
// after is the last one of the page before, the zero Incident for the
// first page: the list is gone through in pages, so that many it turns
// out cannot be sent never stand in the way of those behind them.
func (s *Store) AutoCandidates(unmarked bool, limit int, after Incident) ([]Incident, error) {
	q := `SELECT ` + incidentCols + incidentFrom + `WHERE ` + autoWhere
	if unmarked {
		q += ` AND i.auto_would=0`
	}
	rows, err := s.db.Query(q+` AND (i.last_seen>?1 OR (i.last_seen=?1 AND i.id>?2)) ORDER BY i.last_seen, i.id LIMIT ?3`, after.LastSeen, after.ID, limit)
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

// ErrAutoFull is given when auto mode has as many fixes under way, or
// has sent as many this hour, as it may.
var ErrAutoFull = errors.New("auto mode has as much under way as it may")

// Approve queues an incident for nerdr: the incident becomes approved and
// its dispatch pending in one transaction, so that a crash can neither
// lose the approval nor send it twice. The branch name is fixed here.
//
// With auto, it is auto mode that approves, and all it goes by is looked
// at again here, in the transaction: between its choosing the incident
// and this, a person may have asked for a new triage, turned auto mode
// off or changed the source.
func (s *Store) Approve(incidentID int64, d Dispatch, auto *Auto) (Dispatch, error) {
	err := s.tx(func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRow(`SELECT state FROM incidents WHERE id=?`, incidentID).Scan(&state); err != nil {
			return err
		}
		if !contains(decidable, state) {
			return ErrState
		}
		if auto != nil {
			// Whatever cannot be read stops it: auto mode sends nothing
			// it is not sure it may.
			var ok, open, hour int
			var mode string // "" when never set
			if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, KeyAutoMode).Scan(&mode); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err := tx.QueryRow(`SELECT count(*) FROM incidents i WHERE i.id=? AND `+autoWhere+`
				AND (SELECT version FROM sources s WHERE s.id=i.source_id)=?`, incidentID, auto.SourceVersion).Scan(&ok); err != nil {
				return err
			}
			if mode == "" {
				mode = DefaultAutoMode
			}
			if mode != "on" || ok != 1 {
				return ErrState
			}
			maxOpen, err := settingTx(tx, KeyAutoMaxOpen, auto.MaxOpen)
			if err != nil {
				return err
			}
			perHour, err := settingTx(tx, KeyAutoPerHour, auto.PerHour)
			if err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT count(*) FROM incidents WHERE state IN (?,?)`, StateApproved, StateSent).Scan(&open); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT (SELECT count(*) FROM dispatches WHERE created_at>?1) + (SELECT count(*) FROM spent WHERE kind=?2 AND at>?1)`, now()-3600, spentApproved).Scan(&hour); err != nil {
				return err
			}
			if open >= maxOpen || hour >= perHour {
				return ErrAutoFull
			}
		}
		tx.QueryRow(`SELECT coalesce(max(attempt),0)+1 FROM dispatches WHERE incident_id=?`, incidentID).Scan(&d.Attempt)
		d.IncidentID, d.State, d.CreatedAt = incidentID, DispatchPending, now()
		d.Branch = fmt.Sprintf("loggmaster/inc-%d-%d", incidentID, d.Attempt)
		r, err := tx.Exec(`INSERT INTO dispatches(incident_id,attempt,branch,repo,agent,model,task,review,actor,state,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			d.IncidentID, d.Attempt, d.Branch, d.Repo, d.Agent, d.Model, d.Task, d.Review, d.Actor, d.State, d.CreatedAt)
		if err != nil {
			return err
		}
		d.ID, _ = r.LastInsertId()
		_, err = tx.Exec(`UPDATE incidents SET state=?, auto_would=0, suggested_rule_id=0 WHERE id=?`, StateApproved, incidentID)
		return err
	})
	return d, err
}

// Dispatches lists those in any of states, oldest first; of one incident
// when incidentID is not 0, and then whatever their state.
func (s *Store) Dispatches(incidentID int64, states ...string) ([]Dispatch, error) {
	q, args := `SELECT `+dispatchCols+` FROM dispatches`, []any{}
	if incidentID != 0 {
		q += ` WHERE incident_id=?`
		args = append(args, incidentID)
	} else {
		q += ` WHERE state IN (?` + strings.Repeat(",?", len(states)-1) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	rows, err := s.db.Query(q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dispatch
	for rows.Next() {
		x, err := scanDispatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// DispatchUpdate is a change to a dispatch; nil fields are left alone.
type DispatchUpdate struct {
	State, TabID, PRURL, PRState, CI, AgentState, Error *string
	// OnlyIf, when not empty, is the state the dispatch must still be in
	// for the change to be made.
	OnlyIf string
}

// Request writes down that nerdr is about to be asked for a pending
// dispatch. One that auto mode approved is held to auto mode's sends per
// hour here too, by when nerdr was asked: those approved while nerdr was
// away must not all go at once when it is back. ErrAutoFull then, and
// the dispatch waits; ErrState when it is no longer pending.
func (s *Store) Request(id int64, maxOpen, perHour int) error {
	recalled := false
	err := s.tx(func(tx *sql.Tx) error {
		var actor string
		if err := tx.QueryRow(`SELECT actor FROM dispatches WHERE id=? AND state=?`, id, DispatchPending).Scan(&actor); errors.Is(err, sql.ErrNoRows) {
			return ErrState
		} else if err != nil {
			return err
		}
		if actor == "auto" {
			// Auto mode turned off, or the source's leave taken away,
			// since it was approved: it is not sent, and goes back.
			// (The recall is to stand: said only once it is written.)
			if back, err := recallAuto(tx, id); err != nil {
				return err
			} else if back > 0 {
				recalled = true
				return nil
			}
			limit, err := settingTx(tx, KeyAutoPerHour, perHour)
			if err != nil {
				return err
			}
			var hour int
			if err := tx.QueryRow(`SELECT (SELECT count(*) FROM dispatches WHERE actor='auto' AND requested_at>?1) + (SELECT count(*) FROM spent WHERE kind=?2 AND at>?1)`, now()-3600, spentRequested).Scan(&hour); err != nil {
				return err
			}
			if hour >= limit {
				return ErrAutoFull
			}
			// And to how many fixes may be under way, as it is set now.
			if limit, err = settingTx(tx, KeyAutoMaxOpen, maxOpen); err != nil {
				return err
			}
			var open int
			if err := tx.QueryRow(`SELECT count(*) FROM dispatches WHERE state IN (?,?)`, DispatchRequested, DispatchOpen).Scan(&open); err != nil {
				return err
			}
			if open >= limit {
				return ErrAutoFull
			}
		}
		_, err := tx.Exec(`UPDATE dispatches SET state=?, requested_at=? WHERE id=?`, DispatchRequested, now(), id)
		return err
	})
	if err == nil && recalled {
		return ErrRecalled
	}
	return err
}

// ErrRecalled is given for a dispatch auto mode approved and may no
// longer send: it is gone, and its error waits for a person again.
var ErrRecalled = errors.New("auto mode may no longer send this")

// RecallAuto takes back what auto mode approved and nerdr has not yet
// been asked for, when auto mode is no longer on or the error's source no
// longer allows it: the errors wait for a person again.
func (s *Store) RecallAuto() error {
	return s.tx(func(tx *sql.Tx) error {
		_, err := recallAuto(tx, 0)
		return err
	})
}

// recallAuto does RecallAuto for the dispatch id, or for all with id 0,
// and says how many went back.
func recallAuto(tx *sql.Tx, id int64) (int, error) {
	var mode string
	if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, KeyAutoMode).Scan(&mode); errors.Is(err, sql.ErrNoRows) {
		mode = DefaultAutoMode
	} else if err != nil {
		return 0, err
	}
	return recallWhere(tx, `(?=0 OR d.id=?) AND (?<>'on' OR NOT EXISTS (SELECT 1 FROM sources s WHERE s.id=i.source_id AND s.auto=1))`, id, id, mode)
}

// recallWhere takes back the dispatches auto mode approved and nerdr has
// not been asked for that where holds of (d the dispatch, i its error).
func recallWhere(tx *sql.Tx, where string, args ...any) (int, error) {
	rows, err := tx.Query(`SELECT d.id, d.incident_id, d.created_at FROM dispatches d JOIN incidents i ON i.id=d.incident_id
		WHERE d.state=? AND d.actor='auto' AND `+where, append([]any{DispatchPending}, args...)...)
	if err != nil {
		return 0, err
	}
	var back [][3]int64
	for rows.Next() {
		var b [3]int64
		if err := rows.Scan(&b[0], &b[1], &b[2]); err != nil {
			rows.Close()
			return 0, err
		}
		back = append(back, b)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, b := range back {
		// The approval still counts in the hour's quota.
		if _, err := tx.Exec(`INSERT INTO spent(kind,at) VALUES(?,?)`, spentApproved, b[2]); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM dispatches WHERE id=?`, b[0]); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`UPDATE incidents SET state=?, auto_would=0 WHERE id=? AND state=?`, StateProposed, b[1], StateApproved); err != nil {
			return 0, err
		}
	}
	return len(back), nil
}

// UpdateDispatch changes a dispatch, and moves its incident along with
// the dispatch's new state.
func (s *Store) UpdateDispatch(id int64, u DispatchUpdate) error {
	return s.tx(func(tx *sql.Tx) error {
		set, args := []string{}, []any{}
		add := func(col string, v *string) {
			if v != nil {
				set, args = append(set, col+"=?"), append(args, *v)
			}
		}
		add("state", u.State)
		add("tab_id", u.TabID)
		add("pr_url", u.PRURL)
		add("pr_state", u.PRState)
		add("ci", u.CI)
		add("agent_state", u.AgentState)
		add("error", u.Error)
		if len(set) == 0 {
			return nil
		}
		q, args := `UPDATE dispatches SET `+strings.Join(set, ",")+` WHERE id=?`, append(args, id)
		if u.OnlyIf != "" {
			q, args = q+` AND state=?`, append(args, u.OnlyIf)
		}
		r, err := tx.Exec(q, args...)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 || u.State == nil {
			return nil
		}
		incState := map[string]string{DispatchOpen: StateSent, DispatchDone: StateMerged, DispatchFailed: StateFailed, DispatchClosed: StateClosed}[*u.State]
		if incState == "" {
			return nil
		}
		merged := int64(0)
		if incState == StateMerged {
			merged = now()
		}
		_, err = tx.Exec(`UPDATE incidents SET state=?, merged_at=CASE WHEN ?<>0 THEN ? ELSE merged_at END, regression=CASE WHEN ?<>0 THEN 0 ELSE regression END
			WHERE id=(SELECT incident_id FROM dispatches WHERE id=?) AND state IN (?,?)`, incState, merged, merged, merged, id, StateApproved, StateSent)
		return err
	})
}

// ClaimReview marks the dispatch's code review as asked for, and says
// whether this call was the one that did: only that one may ask nerdr.
func (s *Store) ClaimReview(id int64) bool {
	r, err := s.db.Exec(`UPDATE dispatches SET review_sent=1 WHERE id=? AND review_sent=0`, id)
	if err != nil {
		return false
	}
	n, _ := r.RowsAffected()
	return n == 1
}

// ---- triage log ----

func (s *Store) LogTriage(incidentID int64, model string, in, out int64, verdict, errText string) {
	s.db.Exec(`INSERT INTO triage_runs(incident_id,at,model,input_tokens,output_tokens,verdict,error) VALUES(?,?,?,?,?,?,?)`,
		incidentID, now(), model, in, out, verdict, errText)
}

// TriageStats gives the runs and tokens used since t, and the last error with its time.
func (s *Store) TriageStats(t time.Time) (runs int, in, out int64, lastErr string, lastErrAt int64) {
	s.db.QueryRow(`SELECT count(*), coalesce(sum(input_tokens),0), coalesce(sum(output_tokens),0) FROM triage_runs WHERE at>?`, t.Unix()).Scan(&runs, &in, &out)
	var gone int
	s.db.QueryRow(`SELECT count(*) FROM spent WHERE kind=? AND at>?`, spentTriage, t.Unix()).Scan(&gone)
	runs += gone
	s.db.QueryRow(`SELECT error, at FROM triage_runs WHERE id=(SELECT max(id) FROM triage_runs) AND error<>''`).Scan(&lastErr, &lastErrAt)
	return
}
