// Package store keeps logmaster's state in SQLite: the sources, the
// incidents found in their logs, the do-not-fix rules, what was sent to
// nerdr, and the settings.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"

	_ "modernc.org/sqlite"
)

// States of an incident.
const (
	StateNew        = "new"        // waits for triage
	StateProposed   = "proposed"   // in the error list, waits for a person
	StateOther      = "other"      // triage, or the agent that was to fix it, says it is not a bug in the code
	StateSuppressed = "suppressed" // a do-not-fix rule covers it
	StateApproved   = "approved"   // approved, not yet with nerdr
	StateSent       = "sent"       // a nerdr tab works on it
	StateWatching   = "watching"   // the fix's pull request is merged; it is not known yet that the error is gone
	StateMerged     = "merged"     // fixed: merged and not seen since, or a person or the settings say so
	StateFailed     = "failed"     // nerdr could not take it
	StateClosed     = "closed"     // the tab was closed with nothing merged
	StateManual     = "manual"     // a person is to do something by hand: triage or the agent of a fix says so, or a person
	StateHandled    = "handled"    // a person did, and said what; it comes back to StateManual when seen again
	StateDismissed  = "dismissed"  // a person put it away with no rule; it comes back when seen again
	StateJoined     = "joined"     // a person said it has the same cause as another, which stands for both: see Join
)

// States of a dispatch.
const (
	DispatchPending   = "pending"   // to be sent to nerdr
	DispatchRequested = "requested" // nerdr was asked for a tab
	DispatchOpen      = "open"      // the tab is there
	DispatchDone      = "done"      // its pull request is merged
	DispatchFailed    = "failed"
	DispatchClosed    = "closed"
	DispatchNoFix     = "no_fix" // its agent found that nothing in the code is to be changed
)

type Source struct {
	ID           int64
	Name         string
	Kind         string
	URL          string
	Query        string
	TokenEnv     string
	User         string // the user name of basic sign-in to Loki; "": the token is a bearer token
	Tenant       string
	ServiceLabel string
	Repo         string // the repositories its errors are fixed in when the logs and the map name none; comma separated
	TriageGuide  string // how triage is to judge its errors, added to what the settings say
	RepoLabel    string // the label of a log stream that names the repository (Loki)
	RepoMap      string // lines of "service pattern = repo, repo": which repositories a service's errors are fixed in
	MinLevel     string
	PollSeconds  int
	Enabled      bool
	Auto         bool   // auto mode may send this source's errors to nerdr
	TaskTemplate string // replaces the default task text when not empty
	Ignore       string // lines of text or /pattern/: log lines that fit one are passed over before anything is made of them
	// MaxBehindHours is how far back it reads after it has been off or
	// down: what is older is passed over. 0: all of it is read.
	MaxBehindHours int
	Cursor         string
	Version        int64 // goes up with every change the user makes to it
	LastPollAt     int64
	LastError      string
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
	TriageRepo      string // the repository triage thinks it is to be fixed in, of those nerdr had then; "" when it named none
	TriageBranch    string // what triage would call the branch of the fix, as it wrote it
	DismissedAt     int64
	SimilarID       int64 // the error handled by hand before that triage took this one for, and moved it for; 0 for none
	Gen             int64 // goes up each time it is sent to triage anew: a verdict is for the time it was asked
	JoinedTo        int64 // the error that stands for this one, when it is StateJoined; 0 else
	Joined          int64 // how many errors this one stands for besides itself: their occurrences are among its own
	Recent          int64 // how often it was seen the last 24 hours, by whole hours: this hour and the 23 before it
}

type Sample struct {
	TS      int64
	Text    string
	Message string // what the line says went wrong; "" for one kept before that was
	Context string // the lines its stream logged just before it, when they were read with it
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
	// Variants are the messages of the errors added to the rule later,
	// where they differ from Template, the latest added first.
	Variants []string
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
	PRs         string // with several repositories: a line each of "repo<tab>url<tab>state<tab>CI"
	AgentState  string
	ReviewSent  bool
	Error       string
	CreatedAt   int64
	RequestedAt int64
	Folder      string // the folder of the nerdr it was approved for; "" from before that was kept
	Seen        string // the repositories its tab was seen to have the branch in, comma separated
	Guessed     bool   // only triage named its repository, and no person has looked at it
	Status      string // what its agent last said of where the work stands; with DispatchNoFix, why there is nothing to fix
	AnalysisID  int64  // the analysis whose finding it was sent from; 0 when from none
	Finding     int    // and which of its findings, from 0
}

type Store struct {
	db *sql.DB
	// BackedUp is the copy made of the database before its layout was
	// changed for this version, when one was.
	BackedUp string
}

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
CREATE TABLE IF NOT EXISTS gaps(source_id INTEGER NOT NULL, since INTEGER NOT NULL, until INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS incident_hours(
  incident_id INTEGER NOT NULL, hour INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(incident_id, hour)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS incident_days(
  incident_id INTEGER NOT NULL, day INTEGER NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(incident_id, day)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS analyses(
  id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, started INTEGER NOT NULL DEFAULT 0, ended INTEGER NOT NULL DEFAULT 0,
  source_id INTEGER NOT NULL DEFAULT 0, sources TEXT NOT NULL DEFAULT '', days INTEGER NOT NULL, views TEXT NOT NULL DEFAULT '', scheduled INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL,
  agent TEXT NOT NULL DEFAULT '', errors INTEGER NOT NULL DEFAULT 0, left_out INTEGER NOT NULL DEFAULT 0,
  input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
  summary TEXT NOT NULL DEFAULT '', findings TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS digs(
  id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, started INTEGER NOT NULL DEFAULT 0, ended INTEGER NOT NULL DEFAULT 0,
  issues TEXT NOT NULL, analysis_id INTEGER NOT NULL DEFAULT 0, finding INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL,
  agent TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
  found TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS triage_wait(
  incident_id INTEGER PRIMARY KEY, tries INTEGER NOT NULL, retry_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS archive_pending(
  folder TEXT NOT NULL, branch TEXT NOT NULL, PRIMARY KEY(folder, branch)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS resolutions(
  id INTEGER PRIMARY KEY AUTOINCREMENT, incident_id INTEGER NOT NULL, at INTEGER NOT NULL, note TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS resolutions_incident ON resolutions(incident_id, id);
CREATE TABLE IF NOT EXISTS outbox(
  id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, incident_id INTEGER NOT NULL DEFAULT 0,
  source TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL);
`

// backfillVariants reads the errors once, however many fingerprints the
// rules have.
const backfillVariants = `UPDATE rule_fingerprints SET template=m.template FROM (
	SELECT i.rule_id, i.fingerprint, CASE
		WHEN max(i.template=r.template) THEN r.template
		WHEN min(i.template)=max(i.template) THEN min(i.template)
		ELSE '' END AS template
	FROM incidents i JOIN rules r ON r.id=i.rule_id GROUP BY i.rule_id, i.fingerprint) m
	WHERE m.rule_id=rule_fingerprints.rule_id AND m.fingerprint=rule_fingerprints.fingerprint AND rule_fingerprints.template=''`

// Open opens, and creates if need be, the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// One connection is tried before anything is made: a database of a
	// later program is not to be written to by this one, and one of an
	// earlier is copied before it is changed.
	var have, tables int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&have); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if have > SchemaVersion {
		db.Close()
		return nil, fmt.Errorf("%s was created by a newer version of logmaster (schema v%d, supported v%d); upgrade logmaster or specify another database with -db", path, have, SchemaVersion)
	}
	// Whether there is anything to copy must be known: one that cannot
	// be asked is not changed uncopied.
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	backedUp := ""
	if tables > 0 && have < SchemaVersion {
		if backedUp, err = backupBefore(db, path, have); err != nil {
			db.Close()
			return nil, err
		}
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
		`sources ADD COLUMN ignore TEXT NOT NULL DEFAULT ''`,
		// Errors already in the list when notices came are not new to anyone.
		`incidents ADD COLUMN notified INTEGER NOT NULL DEFAULT 1`,
		`incidents ADD COLUMN dismissed_at INTEGER NOT NULL DEFAULT 0`,
		`samples ADD COLUMN context TEXT NOT NULL DEFAULT ''`,
		`dispatches ADD COLUMN prs TEXT NOT NULL DEFAULT ''`,
		`incidents ADD COLUMN gen INTEGER NOT NULL DEFAULT 0`,
		`triage_runs ADD COLUMN reason TEXT NOT NULL DEFAULT ''`,
		`dispatches ADD COLUMN folder TEXT NOT NULL DEFAULT ''`,
		`incidents ADD COLUMN held INTEGER NOT NULL DEFAULT 0`,
		`sources ADD COLUMN down INTEGER NOT NULL DEFAULT 0`,
		`sources ADD COLUMN auth_user TEXT NOT NULL DEFAULT ''`,
		`sources ADD COLUMN max_behind_hours INTEGER NOT NULL DEFAULT 0`,
		`incidents ADD COLUMN triage_repo TEXT NOT NULL DEFAULT ''`,
		`sources ADD COLUMN triage_guide TEXT NOT NULL DEFAULT ''`,
		`dispatches ADD COLUMN guessed INTEGER NOT NULL DEFAULT 0`,
		`incidents ADD COLUMN triage_branch TEXT NOT NULL DEFAULT ''`,
		`rule_fingerprints ADD COLUMN template TEXT NOT NULL DEFAULT ''`,
		`samples ADD COLUMN message TEXT NOT NULL DEFAULT ''`,
		`sources ADD COLUMN read_to INTEGER NOT NULL DEFAULT 0`,
		`dispatches ADD COLUMN seen TEXT NOT NULL DEFAULT ''`,
		`incidents ADD COLUMN joined_to INTEGER NOT NULL DEFAULT 0`,
		`incidents ADD COLUMN joined_state TEXT NOT NULL DEFAULT ''`,
		// What is of the error itself, and not of those joined to it.
		`incidents ADD COLUMN own_level TEXT NOT NULL DEFAULT ''`,
		`incidents ADD COLUMN own_first INTEGER NOT NULL DEFAULT 0`,
		`incidents ADD COLUMN own_last INTEGER NOT NULL DEFAULT 0`,
		// What a scheduled analysis is not to do again: combine one that a
		// person separated, or bring one back that it brought back before.
		`incidents ADD COLUMN apart INTEGER NOT NULL DEFAULT 0`,
		`incidents ADD COLUMN raised INTEGER NOT NULL DEFAULT 0`,
		`dispatches ADD COLUMN status TEXT NOT NULL DEFAULT ''`,
		`incidents ADD COLUMN similar_id INTEGER NOT NULL DEFAULT 0`,
		// When an error that was called fixed, and then moved to those
		// handled by hand, was fixed; 0 for one handled in the first place.
		`resolutions ADD COLUMN fixed_at INTEGER NOT NULL DEFAULT 0`,
		// The regression of one joined to another was before that was fixed.
		`incidents ADD COLUMN settled INTEGER NOT NULL DEFAULT 0`,
		`dispatches ADD COLUMN analysis_id INTEGER NOT NULL DEFAULT 0`,
		`dispatches ADD COLUMN finding INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := db.Exec(`ALTER TABLE ` + col); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	// Before version 4 a rule did not keep the messages of its variants:
	// they are taken from the errors it holds back. Errors of several
	// sources can share a fingerprint and differ in message: the rule's
	// own is taken when it is among them, and none when it cannot be
	// known which one a person confirmed.
	if have < 4 {
		if _, err := db.Exec(backfillVariants); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	// Before version 5 what was unsure was told of as an error that needs
	// review. One who chose to hear of those hears of them still. It adds
	// nothing twice, should the program stop before the version is written.
	if have < 5 {
		if _, err := db.Exec(`UPDATE settings SET value=value||',` + NoticeManual + `,` + NoticeManualBack + `' WHERE key='notify_events' AND ','||value||',' LIKE '%,` + NoticeWaiting + `,%'
			AND ','||value||',' NOT LIKE '%,` + NoticeManual + `,%'`); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS incidents_joined ON incidents(joined_to)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// Before version 8 only the counts by the hour were kept: those by the
	// day start with what there is of them.
	if have < 8 {
		if _, err := db.Exec(`INSERT OR IGNORE INTO incident_days(incident_id,day,n) SELECT incident_id, hour/86400*86400, sum(n) FROM incident_hours GROUP BY 1,2`); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if have < 8 {
		if _, err := db.Exec(`UPDATE incidents SET own_level=level, own_first=first_seen, own_last=last_seen WHERE own_last=0`); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version=%d`, SchemaVersion)); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Store{db: db, BackedUp: backedUp}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// now is the time, in seconds; a variable so that tests can let time pass.
var now = func() int64 { return time.Now().Unix() }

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

// querier is what reads: the database as it is, or a transaction.
type querier interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// Snapshot reads what is stored as it was at one time.
type Snapshot struct{ tx *sql.Tx }

// View has fn read what is stored, all of it as at one time, whatever is
// changed meanwhile. It holds up no change.
func (s *Store) View(fn func(Snapshot) error) error {
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(Snapshot{tx})
}

// These are as those of Store, but each says when it could not read all.

func (x Snapshot) Settings(defs map[string]string) (map[string]string, error) {
	return settingsFrom(x.tx, defs)
}
func (x Snapshot) Sources() ([]Source, error)            { return sourcesFrom(x.tx) }
func (x Snapshot) Rules(activeFor int64) ([]Rule, error) { return rulesFrom(x.tx, activeFor) }
func (x Snapshot) ExportRules() (RuleFile, error)        { return exportRules(x.tx) }
func (x Snapshot) Find(f Filter, limit, offset int) ([]Incident, int, error) {
	return findFrom(x.tx, f, limit, offset)
}
func (x Snapshot) LatestDispatches(ids []int64) (map[int64]Dispatch, error) {
	return latestFrom(x.tx, ids)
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

// SettingsStrict reads several settings at one time, as they stand
// together: defs names them, with what each is when it is not set. As
// with SettingStrict, what could not be read is an error, never a default.
func (s *Store) SettingsStrict(defs map[string]string) (map[string]string, error) {
	return settingsFrom(s.db, defs)
}

func settingsFrom(q querier, defs map[string]string) (map[string]string, error) {
	keys, args := make([]string, 0, len(defs)), make([]any, 0, len(defs))
	out := make(map[string]string, len(defs))
	for k, def := range defs {
		keys, args = append(keys, "?"), append(args, k)
		out[k] = def
	}
	rows, err := q.Query(`SELECT key,value FROM settings WHERE key IN (`+strings.Join(keys, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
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

const sourceCols = `id,name,kind,url,query,token_env,tenant,service_label,repo,min_level,poll_seconds,enabled,auto,task_template,cursor,last_poll_at,last_error,version,repo_label,repo_map,ignore,auth_user,max_behind_hours,triage_guide`

type scanner interface{ Scan(...any) error }

func scanSource(r scanner) (Source, error) {
	var x Source
	err := r.Scan(&x.ID, &x.Name, &x.Kind, &x.URL, &x.Query, &x.TokenEnv, &x.Tenant, &x.ServiceLabel, &x.Repo, &x.MinLevel,
		&x.PollSeconds, &x.Enabled, &x.Auto, &x.TaskTemplate, &x.Cursor, &x.LastPollAt, &x.LastError, &x.Version, &x.RepoLabel, &x.RepoMap, &x.Ignore, &x.User, &x.MaxBehindHours, &x.TriageGuide)
	return x, err
}

func (s *Store) Sources() ([]Source, error) { return sourcesFrom(s.db) }

func sourcesFrom(q querier) ([]Source, error) {
	rows, err := q.Query(`SELECT ` + sourceCols + ` FROM sources ORDER BY name`)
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
func (s *Store) SaveSource(x Source) (id int64, err error) {
	id = x.ID
	err = s.tx(func(tx *sql.Tx) error {
		id, err = saveSource(tx, x)
		return err
	})
	return id, err
}

// SaveSourceSeen is SaveSource for one who edited x as it was at its
// Version: changed or deleted since, nothing is stored, and ErrStale is
// given. What was changed meanwhile, auto mode turned off by an import
// say, is not to be undone by a page from before it. With auto mode on,
// the settings it sends by are to be as they were seen too.
func (s *Store) SaveSourceSeen(x Source, seen Seen) error {
	return s.tx(func(tx *sql.Tx) error {
		if x.Auto {
			if err := seen.check(tx); err != nil {
				return err
			}
		}
		if x.ID != 0 {
			var version int64
			if err := tx.QueryRow(`SELECT version FROM sources WHERE id=?`, x.ID).Scan(&version); errors.Is(err, sql.ErrNoRows) || (err == nil && version != x.Version) {
				return ErrStale
			} else if err != nil {
				return err
			}
		}
		_, err := saveSource(tx, x)
		return err
	})
}

func saveSource(tx *sql.Tx, x Source) (int64, error) {
	if x.ID == 0 {
		r, err := tx.Exec(`INSERT INTO sources(name,kind,url,query,token_env,tenant,service_label,repo,min_level,poll_seconds,enabled,auto,task_template,repo_label,repo_map,ignore,auth_user,max_behind_hours,triage_guide)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, x.Name, x.Kind, x.URL, x.Query, x.TokenEnv, x.Tenant, x.ServiceLabel, x.Repo, x.MinLevel,
			x.PollSeconds, x.Enabled, x.Auto, x.TaskTemplate, x.RepoLabel, x.RepoMap, x.Ignore, x.User, x.MaxBehindHours, x.TriageGuide)
		if err != nil {
			return 0, err
		}
		return r.LastInsertId()
	}
	// Shadow mode's marks go with it, in one with the change: which repos
	// an error is fixed in, and so whether auto mode could send it, may be
	// another now. Those it would still take are marked again in the next
	// round, and a mark worked out from the source as it was is refused.
	if _, err := tx.Exec(`UPDATE incidents SET auto_would=0 WHERE source_id=? AND auto_would=1`, x.ID); err != nil {
		return x.ID, err
	}
	_, err := tx.Exec(`UPDATE sources SET version=version+1,
		cursor=CASE WHEN kind=? AND url=? THEN cursor ELSE '' END,
		read_to=CASE WHEN kind=? AND url=? THEN read_to ELSE 0 END,
		last_poll_at=CASE WHEN last_error<>'' THEN 0 ELSE last_poll_at END,
		name=?,kind=?,url=?,query=?,token_env=?,tenant=?,service_label=?,repo=?,min_level=?,poll_seconds=?,enabled=?,auto=?,task_template=?,repo_label=?,repo_map=?,ignore=?,auth_user=?,max_behind_hours=?,triage_guide=?,last_error=''
		WHERE id=?`, x.Kind, x.URL, x.Kind, x.URL, x.Name, x.Kind, x.URL, x.Query, x.TokenEnv, x.Tenant, x.ServiceLabel, x.Repo, x.MinLevel,
		x.PollSeconds, x.Enabled, x.Auto, x.TaskTemplate, x.RepoLabel, x.RepoMap, x.Ignore, x.User, x.MaxBehindHours, x.TriageGuide, x.ID)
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
			return fmt.Errorf("%d issues from this source are currently in progress", busy)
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
		// The files of its tasks are still to be put away: see ToArchive.
		if _, err := tx.Exec(`INSERT OR IGNORE INTO archive_pending(folder, branch) SELECT folder, branch FROM dispatches`+own+` AND folder<>''`, id); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM samples` + own,
			`DELETE FROM incident_hours` + own,
			`DELETE FROM incident_days` + own,
			// What was said of its errors goes too, also among others'.
			`DELETE FROM analyses WHERE source_id=?1 OR instr(sources, ','||?1||',')>0`,
			`DELETE FROM digs WHERE EXISTS (SELECT 1 FROM incidents i WHERE i.source_id=? AND instr(digs.issues, ','||i.id||',')>0)`,
			`DELETE FROM outbox` + own,
			`DELETE FROM resolutions` + own,
			`DELETE FROM dispatches` + own,
			`DELETE FROM triage_runs` + own,
			`DELETE FROM gaps WHERE source_id=?`,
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
	return s.tx(func(tx *sql.Tx) error {
		// down is kept apart from last_error, which a save of the source
		// clears: that it failed is remembered until it is read again.
		var name string
		var down bool
		if err := tx.QueryRow(`SELECT name,down FROM sources WHERE id=? AND version=?`, src.ID, src.Version).Scan(&name, &down); err != nil {
			return nil // changed or deleted meanwhile
		}
		if !down { // said once, when it starts to fail
			if err := notice(tx, NoticeSourceDown, 0, name); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE sources SET last_poll_at=?, last_error=?, down=1 WHERE id=?`, now(), pollErr.Error(), src.ID)
		return err
	})
}

// ErrStale is given when what was read of a source can not be recorded:
// the source was changed, deleted or read by another poll since.
var ErrStale = errors.New("source was modified or deleted concurrently")

// RecordPoll records what was read of src, and with cursor not nil that
// the poll went well and where the next one goes on: all of it or none.
// src is the source as it was when it was read: if the user has changed
// or deleted it since, nothing is recorded, and ErrStale is given. Lines
// from where it read before must not be counted for where it reads now,
// and a cursor for the old place means something else in the new.
func (s *Store) RecordPoll(src Source, occs []Occurrence, cursor *string, cooldown time.Duration) error {
	return s.RecordRead(src, occs, cursor, cooldown, Read{})
}

// Read is how far a poll read, for knowing later what was not seen.
type Read struct {
	To    int64 // all logged before this was read, but for the gaps; 0 when it is not known
	GapTo int64 // when it did not go on from where the last one ended: what was logged from then until this was not read
}

// RecordRead is RecordPoll with how far was read, kept with the lines.
func (s *Store) RecordRead(src Source, occs []Occurrence, cursor *string, cooldown time.Duration, read Read) error {
	return s.tx(func(tx *sql.Tx) error {
		var version int64
		var at, name string
		var down bool
		if err := tx.QueryRow(`SELECT version,cursor,name,down FROM sources WHERE id=?`, src.ID).Scan(&version, &at, &name, &down); err != nil || version != src.Version {
			return ErrStale
		}
		// Another poll from the same cursor got here first: these lines
		// are counted already.
		if cursor != nil && at != src.Cursor {
			return ErrStale
		}
		if read.GapTo > 0 {
			if err := gap(tx, src.ID, read.GapTo); err != nil {
				return err
			}
		}
		for _, o := range occs {
			if err := record(tx, src.ID, o, cooldown); err != nil {
				return err
			}
		}
		if cursor == nil {
			return nil
		}
		if down {
			if err := notice(tx, NoticeSourceUp, 0, name); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE sources SET cursor=?, last_poll_at=?, last_error='', down=0,
			read_to=max(read_to,?) WHERE id=?`, *cursor, now(), read.To, src.ID)
		return err
	})
}

// ---- incidents ----

// regressed says whether an incident, or one it stands for, came back after
// a fix. What those it stands for did before counts no more once it is
// itself fixed: when it comes back, it is a regression of its own. Those
// are settled when it is moved from there to those handled by hand.
const regressed = `(i.regression<>0 OR (i.state NOT IN ('` + StateMerged + `','` + StateWatching + `') AND EXISTS(SELECT 1 FROM incidents j WHERE j.joined_to=i.id AND j.regression<>0 AND j.settled=0)))`

const incidentCols = `i.id,i.source_id,coalesce(s.name,''),i.fingerprint,i.service,i.level,i.template,i.title,i.state,i.verdict,i.reason,
	i.suggested_rule_id,i.rule_id,i.count,i.first_seen,i.last_seen,` + regressed + `,i.auto_would,i.merged_at,i.repo,i.triage_repo,i.triage_branch,i.dismissed_at,i.gen,i.similar_id,i.joined_to,
	(SELECT count(*) FROM incidents j WHERE j.joined_to=i.id) AS joined,
	` + incidentRecent + ` AS recent`

// incidentRecent is how often an incident was seen in the last 24 hours.
const incidentRecent = `(SELECT coalesce(sum(h.n),0) FROM incident_hours h WHERE h.incident_id=i.id AND h.hour>(CAST(strftime('%s','now') AS INTEGER)/3600-24)*3600 AND h.hour<=CAST(strftime('%s','now') AS INTEGER))`
const incidentFrom = ` FROM incidents i LEFT JOIN sources s ON s.id=i.source_id `

func scanIncident(r scanner) (Incident, error) {
	var x Incident
	err := r.Scan(&x.ID, &x.SourceID, &x.SourceName, &x.Fingerprint, &x.Service, &x.Level, &x.Template, &x.Title, &x.State, &x.Verdict,
		&x.Reason, &x.SuggestedRuleID, &x.RuleID, &x.Count, &x.FirstSeen, &x.LastSeen, &x.Regression, &x.AutoWould, &x.MergedAt, &x.Repo, &x.TriageRepo, &x.TriageBranch, &x.DismissedAt, &x.Gen, &x.SimilarID, &x.JoinedTo, &x.Joined, &x.Recent)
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
	Repo                                          string          // what the log's own labels name as the repository; "" when none
	Message                                       string          // what the sample says went wrong, as it was read before it was cut
	Context                                       string          // the lines the sample's stream logged just before it
	Hours                                         map[int64]int64 // how many of them in each hour, by the hour's start
	Count                                         int64
	First, Last                                   int64
}

const samplesKept = 5

// record adds an occurrence to its incident, making the incident if this
// is the first. A new incident a rule covers starts suppressed, any other
// as new. One whose fix was merged comes back to the error list as a
// regression when it is seen later than cooldown after the merge.
func record(tx *sql.Tx, sourceID int64, o Occurrence, cooldown time.Duration) error {
	var id, joinedTo int64
	err := tx.QueryRow(`SELECT id,joined_to FROM incidents WHERE source_id=? AND fingerprint=?`, sourceID, o.Fingerprint).Scan(&id, &joinedTo)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		state, ruleID := StateNew, matchRule(tx, sourceID, o.Fingerprint)
		if ruleID != 0 {
			state = StateSuppressed
		}
		r, err := tx.Exec(`INSERT INTO incidents(source_id,fingerprint,service,level,template,state,rule_id,count,first_seen,last_seen,repo,notified,own_level,own_first,own_last)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,0,?,?,?)`, sourceID, o.Fingerprint, o.Service, o.Level, o.Template, state, ruleID, o.Count, o.First, o.Last, o.Repo, o.Level, o.First, o.Last)
		if err != nil {
			return err
		}
		id, _ = r.LastInsertId()
		if err := countHours(tx, id, o.Hours); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if err := seenAgain(tx, id, sourceID, o, cooldown); err != nil {
			return err
		}
		if err := seenItself(tx, id, o); err != nil {
			return err
		}
		// One that another stands for is counted by itself, so that the two
		// can be parted again, and seen as the other: that comes back when
		// this is seen. The samples stay with the error they are of.
		if joinedTo != 0 {
			if err := seenAgain(tx, joinedTo, sourceID, o, cooldown); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO samples(incident_id,ts,text,message,context) VALUES(?,?,?,?,?)`, id, o.Last, o.Sample, o.Message, o.Context); err != nil {
		return err
	}
	_, err = tx.Exec(`DELETE FROM samples WHERE incident_id=? AND id NOT IN (SELECT id FROM samples WHERE incident_id=? ORDER BY ts DESC, id DESC LIMIT ?)`, id, id, samplesKept)
	return err
}

// seenItself keeps when an incident was itself seen, and its worst level,
// apart from those of the ones it stands for.
func seenItself(tx *sql.Tx, id int64, o Occurrence) error {
	var level string
	if err := tx.QueryRow(`SELECT own_level FROM incidents WHERE id=?`, id).Scan(&level); err != nil {
		return err
	}
	if logs.Worse(o.Level, level) {
		level = o.Level
	}
	_, err := tx.Exec(`UPDATE incidents SET own_level=?, own_first=min(own_first,?), own_last=max(own_last,?) WHERE id=?`, level, o.First, o.Last, id)
	return err
}

// countHours adds occurrences to an incident's counts by the hour and by the day.
func countHours(tx *sql.Tx, id int64, hours map[int64]int64) error {
	for hour, n := range hours {
		if _, err := tx.Exec(`INSERT INTO incident_hours(incident_id,hour,n) VALUES(?,?,?) ON CONFLICT(incident_id,hour) DO UPDATE SET n=n+excluded.n`, id, hour, n); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO incident_days(incident_id,day,n) VALUES(?,?,?) ON CONFLICT(incident_id,day) DO UPDATE SET n=n+excluded.n`, id, hour/86400*86400, n); err != nil {
			return err
		}
	}
	return nil
}

// seenAgain adds an occurrence to an incident that is there, and brings
// it back if it was done with. The occurrence may be of another incident
// that this one stands for.
func seenAgain(tx *sql.Tx, id, sourceID int64, o Occurrence, cooldown time.Duration) error {
	var mergedAt, dismissedAt int64
	var state, level, fingerprint string
	if err := tx.QueryRow(`SELECT state,merged_at,dismissed_at,level,fingerprint FROM incidents WHERE id=?`, id).
		Scan(&state, &mergedAt, &dismissedAt, &level, &fingerprint); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE incidents SET count=count+?, last_seen=max(last_seen,?), first_seen=min(first_seen,?) WHERE id=?`, o.Count, o.Last, o.First, id); err != nil {
		return err
	}
	if (state == StateMerged || state == StateWatching) && o.Last > mergedAt+int64(cooldown.Seconds()) {
		// Back, as a regression: to the error list, unless a rule
		// made while it was merged covers it now. It stays a
		// regression there, should the rule go.
		back, ruleID := StateProposed, matchRule(tx, sourceID, fingerprint)
		if ruleID != 0 {
			back = StateSuppressed
		}
		if _, err := tx.Exec(`UPDATE incidents SET state=?, rule_id=?, regression=1, auto_would=0, notified=1 WHERE id=?`, back, ruleID, id); err != nil {
			return err
		}
		if back == StateProposed {
			if err := notice(tx, NoticeRegression, id, ""); err != nil {
				return err
			}
		}
	}
	// The level is that of the worst seen: a warning that later
	// comes as an error is an error.
	if logs.Worse(o.Level, level) {
		if _, err := tx.Exec(`UPDATE incidents SET level=? WHERE id=?`, o.Level, id); err != nil {
			return err
		}
	}
	// One handled by hand comes back as it was judged, with what
	// was done about it before: there is nothing to judge anew. The
	// time is looked at as for one put away, below. One that was called
	// fixed first may have been seen between that and the move, in lines
	// not read until now: they bring it back as they would have then.
	if state == StateHandled {
		var handledAt, fixedAt int64
		if err := tx.QueryRow(`SELECT at,fixed_at FROM resolutions WHERE incident_id=? ORDER BY id DESC LIMIT 1`, id).Scan(&handledAt, &fixedAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if o.Last >= handledAt || fixedAt != 0 && o.Last > fixedAt+int64(cooldown.Seconds()) {
			back, ruleID := StateManual, matchRule(tx, sourceID, fingerprint)
			if ruleID != 0 {
				back = StateSuppressed
			}
			if _, err := tx.Exec(`UPDATE incidents SET state=?, rule_id=?, notified=1, gen=gen+1 WHERE id=?`, back, ruleID, id); err != nil {
				return err
			}
			if back == StateManual {
				if err := notice(tx, NoticeManualBack, id, ""); err != nil {
					return err
				}
			}
		}
	}
	// One put away comes back when it is seen again, and is
	// triaged anew: what it was called before may have been with a
	// rule in sight that is gone now, and is no verdict to send it on.
	// Seen again is a line of that second or later, read after it
	// was put away: times are whole seconds, and one from the same
	// second is new. An older line, read late from a backlog, is
	// what was put away.
	if state == StateDismissed && o.Last >= dismissedAt {
		if err := reopen(tx, id, sourceID, fingerprint); err != nil {
			return err
		}
	}
	return countHours(tx, id, o.Hours)
}

// reopen takes an incident that was put away back: under the rule that
// covers it now, if one does, else to triage with no verdict.
func reopen(tx *sql.Tx, id, sourceID int64, fingerprint string) error {
	if ruleID := matchRule(tx, sourceID, fingerprint); ruleID != 0 {
		_, err := tx.Exec(`UPDATE incidents SET state=?, rule_id=? WHERE id=?`, StateSuppressed, ruleID, id)
		return err
	}
	_, err := tx.Exec(`UPDATE incidents SET state=?, rule_id=0, suggested_rule_id=0, auto_would=0, verdict='', title='', reason='', triage_repo='', triage_branch='', similar_id=0, notified=0, gen=gen+1 WHERE id=?`, StateNew, id)
	return err
}

// Reopen takes an incident a person put away back by hand: to triage.
func (s *Store) Reopen(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var src int64
		var fp, state string
		if err := tx.QueryRow(`SELECT source_id,fingerprint,state FROM incidents WHERE id=?`, id).Scan(&src, &fp, &state); err != nil {
			return err
		}
		if state != StateDismissed {
			return ErrState
		}
		return reopen(tx, id, src, fp)
	})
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
	rows, err := s.db.Query(`SELECT ts,text,message,context FROM samples WHERE incident_id=? ORDER BY ts DESC, id DESC`, incidentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sample
	for rows.Next() {
		var x Sample
		if err := rows.Scan(&x.TS, &x.Text, &x.Message, &x.Context); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// Triaged stores triage's judgement of an incident still waiting for it,
// as it waited when the judging began: gen is the incident's then. One
// put away and taken back meanwhile waits anew, for a judgement of what
// it is now. repo is where triage would fix it, or "".
func (s *Store) Triaged(id, gen int64, state, verdict, title, reason, repo, branch string, suggestedRule int64) error {
	return s.TriagedLike(id, gen, state, verdict, title, reason, repo, branch, suggestedRule, 0)
}

// TriagedLike is Triaged of an error taken for the same as similar, one
// handled by hand before; 0 for none. Such a one is held: moved on to
// those that need review it is for a person to send, whatever its verdict.
func (s *Store) TriagedLike(id, gen int64, state, verdict, title, reason, repo, branch string, suggestedRule, similar int64) error {
	_, err := triaged(s.db, id, gen, state, verdict, title, reason, repo, branch, suggestedRule, similar)
	return err
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

// triaged writes a judgement, and says whether it was: see TriagedLike.
func triaged(x execer, id, gen int64, state, verdict, title, reason, repo, branch string, suggestedRule, similar int64) (bool, error) {
	// A rule deleted, or run out, while the agent judged is not written
	// back: the error then stays new, and is judged again without it. So
	// with one handled by hand that is taken for something else meanwhile.
	r, err := x.Exec(`UPDATE incidents SET state=?, verdict=?, title=?, reason=?, triage_repo=?, triage_branch=?, suggested_rule_id=?, similar_id=?, notified=0, held=(?<>0) WHERE id=? AND state=? AND gen=?
		AND (?=0 OR EXISTS(SELECT 1 FROM rules WHERE id=? AND (expires_at=0 OR expires_at>?)))
		AND (?=0 OR EXISTS(SELECT 1 FROM incidents i WHERE i.id=? AND i.source_id=incidents.source_id AND `+handledBefore+`))`,
		state, verdict, title, reason, repo, branch, suggestedRule, similar, similar, id, StateNew, gen, suggestedRule, suggestedRule, now(),
		similar, similar, StateHandled, StateManual)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// SetState moves an incident from one of the states in from. Back to
// triage, the repo it named before is forgotten: it is to be named anew.
func (s *Store) SetState(id int64, to string, from ...string) error {
	return s.SetStateSeen(id, GenAny, to, from...)
}

// SetStateSeen is SetState of an incident as a page showed it, at gen.
func (s *Store) SetStateSeen(id, gen int64, to string, from ...string) error {
	args := []any{to, to, StateNew, id}
	for _, f := range from {
		args = append(args, f)
	}
	return s.tx(func(tx *sql.Tx) error {
		if err := asSeen(tx, id, gen); errors.Is(err, sql.ErrNoRows) {
			return ErrState
		} else if err != nil {
			return err
		}
		r, err := tx.Exec(`UPDATE incidents SET state=?, auto_would=0, gen=gen+1, triage_repo=CASE WHEN ?=? THEN '' ELSE triage_repo END WHERE id=? AND state IN (?`+strings.Repeat(",?", len(from)-1)+`)`, args...)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return ErrState
		}
		return nil
	})
}

// ErrState is given when an incident is not in a state the action is for:
// someone else, or auto mode, got there first.
var ErrState = errors.New("this issue's state has changed, so this action is no longer valid")

// MarkAutoWould is shadow mode's mark: auto mode would take the
// incident, by its source as it was at sourceVersion. A source changed
// since may name no repo for it now, and the mark is then not set.
func (s *Store) MarkAutoWould(id, sourceVersion int64) error {
	_, err := s.db.Exec(`UPDATE incidents SET auto_would=1 WHERE id=? AND (SELECT version FROM sources s WHERE s.id=incidents.source_id)=?`, id, sourceVersion)
	return err
}

// ---- rules ----

// decidable are the states a person can reject an incident from.
var decidable = []string{StateNew, StateProposed, StateManual, StateOther, StateFailed, StateClosed}

// Reject makes a do-not-fix rule from an incident and suppresses it, and
// every other waiting incident with the same fingerprint the rule covers.
func (s *Store) Reject(incidentID int64, reason string, allSources bool, expiresAt int64) error {
	return s.RejectSeen(incidentID, GenAny, reason, allSources, expiresAt)
}

// In place of the gen of an incident as it was shown to who decides on it.
const (
	GenUnknown = -1 // on a page that did not say
	GenAny     = -2 // it is not decided from a page: as it is now
)

// GenOf gives what gens, by id, says that a page showed of an incident.
func GenOf(gens map[int64]int64, id int64) int64 {
	if gen, said := gens[id]; said {
		return gen
	}
	return GenUnknown
}

// asSeen checks that an incident is as a page showed it, at gen: another
// may have been combined into it since, and what is decided of the one
// would be decided of both. ErrState when it is not. From a page that did
// not say, only one that stands for no others is taken.
func asSeen(tx *sql.Tx, id, gen int64) error {
	if gen == GenAny {
		return nil
	}
	var now int64
	var leads bool
	if err := tx.QueryRow(`SELECT gen, EXISTS(SELECT 1 FROM incidents j WHERE j.joined_to=i.id) FROM incidents i WHERE id=?`, id).Scan(&now, &leads); err != nil {
		return err
	}
	if gen == now || gen == GenUnknown && !leads {
		return nil
	}
	return ErrState
}

// RejectSeen is Reject of an incident as a page showed it, at gen.
func (s *Store) RejectSeen(incidentID, gen int64, reason string, allSources bool, expiresAt int64) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := asSeen(tx, incidentID, gen); err != nil {
			return err
		}
		_, err := reject(tx, incidentID, reason, allSources, expiresAt, 0)
		return err
	})
}

// reject does Reject in tx, and gives the rule. With intoRule not 0 no
// rule is made: the incident's fingerprint joins that one, which must be
// one for its source or for all.
func reject(tx *sql.Tx, incidentID int64, reason string, allSources bool, expiresAt, intoRule int64) (int64, error) {
	reason = orNoReason(reason)
	inc, err := scanIncident(tx.QueryRow(`SELECT `+incidentCols+incidentFrom+`WHERE i.id=?`, incidentID))
	if err != nil {
		return 0, err
	}
	if !contains(decidable, inc.State) {
		return 0, ErrState
	}
	scope := inc.SourceID
	if allSources {
		scope = 0
	}
	if intoRule != 0 {
		return intoRule, attachAll(tx, intoRule, scope, inc.ID)
	}
	title := inc.Title
	if title == "" {
		title = inc.Template
	}
	r, err := tx.Exec(`INSERT INTO rules(title,reason,source_id,template,expires_at,created_at) VALUES(?,?,?,?,?,?)`,
		title, reason, scope, inc.Template, expiresAt, now())
	if err != nil {
		return 0, err
	}
	ruleID, _ := r.LastInsertId()
	return ruleID, attachAll(tx, ruleID, scope, inc.ID)
}

// RejectMany rejects several incidents for one reason, all or none: one
// rule for all sources, or one for each source that has any of them.
// Those no longer in a state to be rejected, or not as they were shown
// (gens, by id), are passed over; done says how many were rejected.
func (s *Store) RejectMany(ids []int64, gens map[int64]int64, reason string, allSources bool, expiresAt int64) (done int, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		done = 0
		// A rule for each: a rule shows the error it was made for, and it
		// is by that that triage knows a new variant of it. One rule for
		// many would show the first of them alone.
		for _, id := range ids {
			err := asSeen(tx, id, GenOf(gens, id))
			if err == nil {
				_, err = reject(tx, id, reason, allSources, expiresAt, 0)
			}
			if errors.Is(err, ErrState) || errors.Is(err, sql.ErrNoRows) {
				continue // decided, or gone, meanwhile
			} else if err != nil {
				return err
			}
			done++
		}
		return nil
	})
	return done, err
}

// Resolve marks an incident as fixed by hand: as with a merged fix, it
// comes back as a regression if it is seen after the time a fix takes to
// roll out.
func (s *Store) Resolve(id int64) error { return s.ResolveSeen(id, GenAny) }

// ResolveSeen is Resolve of an incident as a page showed it, at gen.
func (s *Store) ResolveSeen(id, gen int64) error {
	return s.decide(id, gen, `state='`+StateMerged+`', merged_at=?, regression=0`)
}

// Dismiss puts an incident away with no rule made: it comes back the
// next time it is seen.
func (s *Store) Dismiss(id int64) error { return s.DismissSeen(id, GenAny) }

// DismissSeen is Dismiss of an incident as a page showed it, at gen.
func (s *Store) DismissSeen(id, gen int64) error {
	return s.decide(id, gen, `state='`+StateDismissed+`', dismissed_at=?`)
}

// decide moves an incident a person can decide on, at this time, with
// anything auto mode approved of it and has not sent taken back first.
func (s *Store) decide(id, gen int64, set string) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := asSeen(tx, id, gen); errors.Is(err, sql.ErrNoRows) {
			return ErrState
		} else if err != nil {
			return err
		}
		if _, err := recallWhere(tx, `i.id=?`, id); err != nil {
			return err
		}
		args := []any{now(), id}
		for _, st := range decidable {
			args = append(args, st)
		}
		r, err := tx.Exec(`UPDATE incidents SET `+set+`, auto_would=0, suggested_rule_id=0, gen=gen+1 WHERE id=? AND state IN (?`+strings.Repeat(",?", len(decidable)-1)+`)`, args...)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return ErrState
		}
		return nil
	})
}

// AddToRule confirms triage's suggestion: the incident's fingerprint joins
// the rule, with its message for triage to know the variant by, and the
// incident is suppressed.
func (s *Store) AddToRule(incidentID, ruleID int64) error {
	return s.AddToRuleSeen(incidentID, GenAny, ruleID)
}

// AddToRuleSeen is AddToRule of an incident as a page showed it, at gen.
func (s *Store) AddToRuleSeen(incidentID, gen, ruleID int64) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := asSeen(tx, incidentID, gen); err != nil {
			return err
		}
		return addToRule(tx, incidentID, ruleID)
	})
}

func addToRule(tx *sql.Tx, incidentID, ruleID int64) error {
	var state string
	if err := tx.QueryRow(`SELECT state FROM incidents WHERE id=?`, incidentID).Scan(&state); err != nil {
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
		return errors.New("rule no longer exists or has expired")
	}
	return attachAll(tx, ruleID, scope, incidentID)
}

// attachAll puts an incident under a rule, and with it those it stands
// for: they are the same problem, in other words.
func attachAll(tx *sql.Tx, ruleID, scope, incidentID int64) error {
	rows, err := tx.Query(`SELECT fingerprint,template FROM incidents WHERE id=?1 OR joined_to=?1 ORDER BY id=?1, id`, incidentID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var all [][2]string
	for rows.Next() {
		var x [2]string
		if err := rows.Scan(&x[0], &x[1]); err != nil {
			return err
		}
		all = append(all, x)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, x := range all {
		if err := attach(tx, ruleID, scope, x[0], x[1]); err != nil {
			return err
		}
	}
	return nil
}

// attach puts a fingerprint under a rule, and suppresses what waits of it.
// template is the message of the error; "" leaves one the rule has.
func attach(tx *sql.Tx, ruleID, scope int64, fp, template string) error {
	if _, err := tx.Exec(`INSERT INTO rule_fingerprints(rule_id,fingerprint,template) VALUES(?,?,?)
		ON CONFLICT(rule_id,fingerprint) DO UPDATE SET template=excluded.template WHERE template=''`, ruleID, fp, template); err != nil {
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
func (s *Store) Rules(activeFor int64) ([]Rule, error) { return rulesFrom(s.db, activeFor) }

func rulesFrom(db querier, activeFor int64) ([]Rule, error) {
	q := `SELECT r.id,r.title,r.reason,r.source_id,coalesce(s.name,''),r.template,r.expires_at,r.created_at,
		(SELECT count(*) FROM rule_fingerprints f WHERE f.rule_id=r.id)
		FROM rules r LEFT JOIN sources s ON s.id=r.source_id`
	var args []any
	if activeFor != 0 {
		q += ` WHERE r.source_id IN (0,?) AND (r.expires_at=0 OR r.expires_at>?)`
		args = []any{activeFor, now()}
	}
	rows, err := db.Query(q+` ORDER BY r.id DESC`, args...)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return out, variants(db, out)
}

// variants fills in the Variants of rules.
func variants(db querier, rules []Rule) error {
	at := make(map[int64]int, len(rules))
	for i, r := range rules {
		at[r.ID] = i
	}
	rows, err := db.Query(`SELECT f.rule_id,f.template FROM rule_fingerprints f JOIN rules r ON r.id=f.rule_id
		WHERE f.template<>'' AND f.template<>r.template GROUP BY f.rule_id,f.template ORDER BY max(f.rowid) DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var template string
		if err := rows.Scan(&id, &template); err != nil {
			return err
		}
		if i, there := at[id]; there {
			rules[i].Variants = append(rules[i].Variants, template)
		}
	}
	return rows.Err()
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

// NoReason is the reason of a rule when none was given. It is read by the
// triage agent too, and says no more than is known.
const NoReason = "Not selected for fixing (no reason given)"

func orNoReason(reason string) string {
	if reason = strings.TrimSpace(reason); reason == "" {
		return NoReason
	}
	return reason
}

// UpdateRule changes a rule's reason, and when it stops holding: 0 is
// never, and with keepExpiry it is left as it is, read here with the
// change. One that is in force after the change covers what waits of its
// fingerprints again, as when it was made: it may have been expired.
func (s *Store) UpdateRule(id int64, reason string, expiresAt int64, keepExpiry bool) error {
	reason = orNoReason(reason)
	return s.tx(func(tx *sql.Tx) error {
		var scope, was int64
		if err := tx.QueryRow(`SELECT source_id,expires_at FROM rules WHERE id=?`, id).Scan(&scope, &was); err != nil {
			return errors.New("rule no longer exists")
		}
		if keepExpiry {
			expiresAt = was
		}
		if _, err := tx.Exec(`UPDATE rules SET reason=?, expires_at=? WHERE id=?`, reason, expiresAt, id); err != nil {
			return err
		}
		if expiresAt != 0 && expiresAt <= now() {
			return nil
		}
		rows, err := tx.Query(`SELECT fingerprint FROM rule_fingerprints WHERE rule_id=?`, id)
		if err != nil {
			return err
		}
		var fps []string
		for rows.Next() {
			var fp string
			if err := rows.Scan(&fp); err != nil {
				rows.Close()
				return err
			}
			fps = append(fps, fp)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, fp := range fps {
			if err := attach(tx, id, scope, fp, ""); err != nil {
				return err
			}
		}
		return nil
	})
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
			_, err = tx.Exec(`UPDATE incidents SET state=?, rule_id=0, verdict='', reason='', triage_repo='', gen=gen+1 WHERE id=?`, StateNew, h.id)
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
	_, err := tx.Exec(`UPDATE incidents SET suggested_rule_id=0, auto_would=0, gen=gen+1, `+
		back("verdict", "''")+`, `+back("title", "''")+`, `+back("reason", "''")+`, `+back("triage_repo", "''")+`, `+back("triage_branch", "''")+`, `+back("state", "'"+StateNew+"'")+`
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

const dispatchCols = `id,incident_id,attempt,branch,repo,agent,model,task,review,actor,state,tab_id,pr_url,pr_state,ci,agent_state,review_sent,error,created_at,requested_at,prs,folder,guessed,seen,status,analysis_id,finding`

// ErrBusy is a setting not changed for what is under way.
var ErrBusy = errors.New("busy")

// SetSettingsIdle is SetSettings, but with idle only when nothing is
// with nerdr or on its way there: else ErrBusy, and nothing is stored.
// Seen as it is stored, so that nothing approved meanwhile slips between.
func (s *Store) SetSettingsIdle(values map[string]string, idle bool, seen Seen) error {
	return s.tx(func(tx *sql.Tx) error {
		if err := seen.check(tx); err != nil {
			return err
		}
		if idle {
			var busy int
			if err := tx.QueryRow(`SELECT count(*) FROM dispatches WHERE state IN (?,?,?)`, DispatchPending, DispatchRequested, DispatchOpen).Scan(&busy); err != nil {
				return err
			}
			if busy > 0 {
				return ErrBusy
			}
		}
		for k, v := range values {
			if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// TakeBack takes back the approval of an error that nerdr has not been
// asked for, whoever approved it: the task is gone and the error waits
// for a person again. ErrState when there is none such: once nerdr is
// asked, it is nerdr's. What auto mode approved still counts in its hour.
func (s *Store) TakeBack(incidentID int64) error {
	return s.tx(func(tx *sql.Tx) error {
		var id, created int64
		var actor string
		switch err := tx.QueryRow(`SELECT id, actor, created_at FROM dispatches WHERE incident_id=? AND state=?`, incidentID, DispatchPending).Scan(&id, &actor, &created); {
		case errors.Is(err, sql.ErrNoRows):
			return ErrState
		case err != nil:
			return err
		}
		if actor == "auto" {
			if _, err := tx.Exec(`INSERT INTO spent(kind,at) VALUES(?,?)`, spentApproved, created); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM dispatches WHERE id=?`, id); err != nil {
			return err
		}
		// Held: a person took it back, and it is for a person to say what
		// becomes of it. Auto mode leaves it until it is judged anew.
		_, err := tx.Exec(`UPDATE incidents SET state=?, auto_would=0, held=1 WHERE id=? AND state=?`, StateProposed, incidentID, StateApproved)
		return err
	})
}

// AdoptDispatches gives the tasks that are with nerdr from before it was
// kept which nerdr a task is for, the folder: once, the first time a
// folder is known. Those not yet sent are left as they are, to be
// approved again.
func (s *Store) AdoptDispatches(folder string) error {
	return s.tx(func(tx *sql.Tx) error {
		var done string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key='dispatches_adopted'`).Scan(&done); err == nil && done == "1" {
			return nil
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(`UPDATE dispatches SET folder=? WHERE folder='' AND state IN (?,?)`, folder, DispatchRequested, DispatchOpen); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO settings(key,value) VALUES('dispatches_adopted','1') ON CONFLICT(key) DO UPDATE SET value='1'`)
		return err
	})
}

// AutoMarked gives the errors shadow mode has marked as ones auto mode
// would have sent.
func (s *Store) AutoMarked() ([]Incident, error) {
	rows, err := s.db.Query(`SELECT ` + incidentCols + incidentFrom + `WHERE i.auto_would=1`)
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

// ClearAutoWould takes shadow mode's mark from an error.
func (s *Store) ClearAutoWould(id int64) error {
	_, err := s.db.Exec(`UPDATE incidents SET auto_would=0 WHERE id=?`, id)
	return err
}

func scanDispatch(r scanner) (Dispatch, error) {
	var x Dispatch
	err := r.Scan(&x.ID, &x.IncidentID, &x.Attempt, &x.Branch, &x.Repo, &x.Agent, &x.Model, &x.Task, &x.Review, &x.Actor, &x.State,
		&x.TabID, &x.PRURL, &x.PRState, &x.CI, &x.AgentState, &x.ReviewSent, &x.Error, &x.CreatedAt, &x.RequestedAt, &x.PRs, &x.Folder, &x.Guessed, &x.Seen, &x.Status, &x.AnalysisID, &x.Finding)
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
	// Gen is the incident's, as it was when they were: one judged anew
	// since may be for another repository.
	Gen int64
}

// settingTx reads a whole number setting in a transaction; def when it is not set.
func settingTx(tx queryer, key string, def int) (int, error) {
	var v string
	switch err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v); {
	case errors.Is(err, sql.ErrNoRows):
		return def, nil
	case err != nil:
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("setting %s has invalid number %q", key, v)
	}
	return n, nil
}

// autoWhere is what an incident must be for auto mode to send it: one
// triage called a bug in the code, covered by no rule that triage
// suggested, not a regression, from a source that allows it.
const autoWhere = `i.state='` + StateProposed + `' AND i.verdict='code_bug' AND i.suggested_rule_id=0 AND NOT ` + regressed + ` AND i.held=0
	AND EXISTS (SELECT 1 FROM sources s WHERE s.id=i.source_id AND s.auto=1)`

// The settings that keep auto mode from what is not worth a fix: the
// lowest level it takes, and how often an error must have been seen.
const (
	KeyAutoMinLevel     = "auto_min_level"
	DefaultAutoMinLevel = "error"
	KeyAutoMinCount     = "auto_min_count"
)

// autoCond is autoWhere with those two settings, read now.
func autoCond(q queryer) (string, error) {
	guard, err := autoGuard(q)
	return autoWhere + ` AND ` + guard, err
}

// autoGuard is what those two settings, read now, ask of an incident i.
func autoGuard(q queryer) (string, error) {
	level := DefaultAutoMinLevel
	switch err := q.QueryRow(`SELECT value FROM settings WHERE key=?`, KeyAutoMinLevel).Scan(&level); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", err
	}
	count, err := settingTx(q, KeyAutoMinCount, 1)
	if err != nil {
		return "", err
	}
	cond := fmt.Sprintf(`i.count>=%d`, count)
	switch level {
	case "warn": // whatever the source reads
	case "fatal":
		cond += ` AND i.level='fatal'`
	default:
		cond += ` AND i.level IN ('error','fatal')`
	}
	return cond, nil
}

// AutoCandidates lists what auto mode may send, the longest waiting
// first. With unmarked, only those shadow mode has not marked yet.
//
// after is the last one of the page before, the zero Incident for the
// first page: the list is gone through in pages, so that many it turns
// out cannot be sent never stand in the way of those behind them.
func (s *Store) AutoCandidates(unmarked bool, limit int, after Incident) ([]Incident, error) {
	cond, err := autoCond(s.db)
	if err != nil {
		return nil, err
	}
	q := `SELECT ` + incidentCols + incidentFrom + `WHERE ` + cond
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

// UnmarkAuto takes shadow mode's mark from the errors auto mode would no
// longer take: the level or the count it asks for was raised, the source
// no longer allows it, or the error is no longer one of its kind.
func (s *Store) UnmarkAuto() error {
	return s.tx(func(tx *sql.Tx) error {
		cond, err := autoCond(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE incidents AS i SET auto_would=0 WHERE i.auto_would=1 AND NOT (` + cond + `)`)
		return err
	})
}

// AutoUntold lists the errors auto mode may send that no one has been
// told of, by ID from after on: among them are those it cannot send, for
// want of a repo, which a person must hear of.
func (s *Store) AutoUntold(limit int, after int64) ([]Incident, error) {
	cond, err := autoCond(s.db)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT `+incidentCols+incidentFrom+`WHERE `+cond+` AND i.notified=0 AND i.id>? ORDER BY i.id LIMIT ?`, after, limit)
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
var ErrAutoFull = errors.New("auto mode concurrency or hourly limit reached")

// Approve queues an incident for nerdr: the incident becomes approved and
// its dispatch pending in one transaction, so that a crash can neither
// lose the approval nor send it twice. The branch name
// is fixed here, from what d.Branch calls it.
//
// With auto, it is auto mode that approves, and all it goes by is looked
// at again here, in the transaction: between its choosing the incident
// and this, a person may have asked for a new triage, turned auto mode
// off or changed the source.
func (s *Store) Approve(incidentID int64, d Dispatch, auto *Auto) (Dispatch, error) {
	return s.ApproveSeen(incidentID, GenAny, d, auto)
}

// ApproveSeen is Approve of an incident as a page showed it, at gen.
func (s *Store) ApproveSeen(incidentID, gen int64, d Dispatch, auto *Auto) (Dispatch, error) {
	err := s.tx(func(tx *sql.Tx) (err error) {
		d, err = approve(tx, incidentID, gen, d, auto)
		return err
	})
	return d, err
}

// ApproveJoining combines others into an incident and approves it, both or
// neither, by a person who saw all of them on a page, at gens.
func (s *Store) ApproveJoining(lead int64, others []int64, gens map[int64]int64, d Dispatch) (Dispatch, error) {
	err := s.tx(func(tx *sql.Tx) (err error) {
		if err := joinSeen(tx, lead, others, gens); err != nil {
			return err
		}
		d, err = approve(tx, lead, GenAny, d, nil)
		return err
	})
	return d, err
}

func approve(tx *sql.Tx, incidentID, gen int64, d Dispatch, auto *Auto) (Dispatch, error) {
	err := func() error {
		if err := asSeen(tx, incidentID, gen); err != nil {
			return err
		}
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
			cond, err := autoCond(tx)
			if err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT count(*) FROM incidents i WHERE i.id=? AND `+cond+`
				AND (SELECT version FROM sources s WHERE s.id=i.source_id)=? AND i.gen=?`, incidentID, auto.SourceVersion, auto.Gen).Scan(&ok); err != nil {
				return err
			}
			if mode == "" {
				mode = DefaultAutoMode
			}
			guesses, err := guessesAllowed(tx)
			if err != nil {
				return err
			}
			if mode != "on" || ok != 1 || (d.Guessed && !guesses) {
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
		d.Branch = BranchName(d.Branch, incidentID, d.Attempt, branchCode())
		r, err := tx.Exec(`INSERT INTO dispatches(incident_id,attempt,branch,repo,agent,model,task,review,actor,state,created_at,folder,guessed,analysis_id,finding) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.IncidentID, d.Attempt, d.Branch, d.Repo, d.Agent, d.Model, d.Task, d.Review, d.Actor, d.State, d.CreatedAt, d.Folder, d.Guessed, d.AnalysisID, d.Finding)
		if err != nil {
			return err
		}
		d.ID, _ = r.LastInsertId()
		// Taken back, it is in the state it was in, and yet not as it was.
		_, err = tx.Exec(`UPDATE incidents SET state=?, auto_would=0, suggested_rule_id=0, held=0, gen=gen+1 WHERE id=?`, StateApproved, incidentID)
		return err
	}()
	return d, err
}

// Dispatches lists those in any of states, oldest first; of one incident
// when incidentID is not 0, and then whatever their state.
func (s *Store) Dispatches(incidentID int64, states ...string) ([]Dispatch, error) {
	q, args := `SELECT `+dispatchCols+` FROM dispatches`, []any{}
	if incidentID != 0 {
		q += ` WHERE incident_id=?`
		args = append(args, incidentID)
	} else if len(states) == 0 {
		return nil, nil // of no error and no state: none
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

// NoFix is what an error becomes when the agent that was to fix it found
// nothing to change in the code: its state and its verdict.
type NoFix struct{ State, Verdict string }

// DispatchUpdate is a change to a dispatch; nil fields are left alone.
type DispatchUpdate struct {
	State, TabID, PRURL, PRState, CI, PRs, Seen, AgentState, Error, Status *string
	// NoFix goes with State DispatchNoFix: what becomes of the error.
	NoFix NoFix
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
var ErrRecalled = errors.New("issue is no longer eligible for auto mode")

// RecallAuto takes back what auto mode approved and nerdr has not yet
// been asked for, when auto mode is no longer on, the error's source no
// longer allows it, or only triage named the repo and that is no longer
// enough: the errors wait for a person again.
func (s *Store) RecallAuto() error {
	return s.tx(func(tx *sql.Tx) error {
		_, err := recallAuto(tx, 0)
		return err
	})
}

// guessesAllowed says whether auto mode may send to a repo only triage named.
func guessesAllowed(tx *sql.Tx) (bool, error) {
	var v string
	err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, KeyAutoGuessed).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return v == "1", err
}

// KeyAutoGuessed is the setting of it, "1" for yes.
const KeyAutoGuessed = "auto_triage_repo"

// recallAuto does RecallAuto for the dispatch id, or for all with id 0,
// and says how many went back.
func recallAuto(tx *sql.Tx, id int64) (int, error) {
	var mode string
	if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, KeyAutoMode).Scan(&mode); errors.Is(err, sql.ErrNoRows) {
		mode = DefaultAutoMode
	} else if err != nil {
		return 0, err
	}
	// And when the level or the count auto mode asks for was raised past it.
	guard, err := autoGuard(tx)
	if err != nil {
		return 0, err
	}
	guesses, err := guessesAllowed(tx)
	if err != nil {
		return 0, err
	}
	return recallWhere(tx, `(?=0 OR d.id=?) AND (?<>'on' OR (d.guessed=1 AND NOT ?) OR NOT EXISTS (SELECT 1 FROM sources s WHERE s.id=i.source_id AND s.auto=1) OR NOT (`+guard+`))`, id, id, mode, guesses)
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
		add("prs", u.PRs)
		add("seen", u.Seen)
		add("agent_state", u.AgentState)
		add("error", u.Error)
		add("status", u.Status)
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
		if *u.State == DispatchNoFix {
			// As with a verdict of triage, whether it is to be told of
			// goes by the state it is given.
			_, err := tx.Exec(`UPDATE incidents SET state=?, verdict=?, auto_would=0, suggested_rule_id=0, notified=0, gen=gen+1
				WHERE id=(SELECT incident_id FROM dispatches d WHERE id=? AND NOT EXISTS (SELECT 1 FROM dispatches n WHERE n.incident_id=d.incident_id AND n.id>d.id)) AND state IN (?,?)`,
				u.NoFix.State, u.NoFix.Verdict, id, StateApproved, StateSent)
			return err
		}
		incState := map[string]string{DispatchOpen: StateSent, DispatchDone: StateMerged, DispatchFailed: StateFailed, DispatchClosed: StateClosed}[*u.State]
		if incState == "" {
			return nil
		}
		merged, closed := int64(0), StateSent
		if incState == StateMerged {
			merged = now()
			if incState, err = mergedState(tx); err != nil {
				return err
			}
			// Merged after its tab was closed: the error waits for a person
			// as one with no fix, if this was the last try at it.
			if u.OnlyIf == DispatchClosed {
				closed = StateClosed
			}
		}
		r, err = tx.Exec(`UPDATE incidents SET state=?, merged_at=CASE WHEN ?<>0 THEN ? ELSE merged_at END, regression=CASE WHEN ?<>0 THEN 0 ELSE regression END
			WHERE id=(SELECT incident_id FROM dispatches d WHERE id=? AND NOT EXISTS (SELECT 1 FROM dispatches n WHERE n.incident_id=d.incident_id AND n.id>d.id)) AND state IN (?,?,?)`,
			incState, merged, merged, merged, id, StateApproved, StateSent, closed)
		if err != nil {
			return err
		}
		kind := map[string]string{StateWatching: NoticeMerged, StateMerged: NoticeMerged, StateFailed: NoticeFailed, StateClosed: NoticeFailed}[incState]
		if n, _ := r.RowsAffected(); n == 0 || kind == "" {
			return nil
		}
		var incident int64
		if err := tx.QueryRow(`SELECT incident_id FROM dispatches WHERE id=?`, id).Scan(&incident); err != nil {
			return err
		}
		return notice(tx, kind, incident, "")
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

func (s *Store) LogTriage(incidentID int64, model string, in, out int64, verdict, reason, errText string) error {
	_, err := s.db.Exec(`INSERT INTO triage_runs(incident_id,at,model,input_tokens,output_tokens,verdict,reason,error) VALUES(?,?,?,?,?,?,?,?)`,
		incidentID, now(), model, in, out, verdict, reason, errText)
	return err
}

// TriageRun is one run of the triage agent, as it was logged.
type TriageRun struct {
	At         int64
	IncidentID int64
	Title      string // of the error as it is now; "" when it is deleted since
	Reason     string // what the agent said in this run; none for runs from before it was kept
	Model      string
	In, Out    int64
	Verdict    string
	Error      string
}

// TriageRuns gives the latest runs of the triage agent, the newest first.
func (s *Store) TriageRuns(limit int) ([]TriageRun, error) {
	rows, err := s.db.Query(`SELECT r.at, r.incident_id, coalesce(nullif(i.title,''), i.template, ''), r.reason,
		r.model, r.input_tokens, r.output_tokens, r.verdict, r.error
		FROM triage_runs r LEFT JOIN incidents i ON i.id=r.incident_id ORDER BY r.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TriageRun
	for rows.Next() {
		var x TriageRun
		if err := rows.Scan(&x.At, &x.IncidentID, &x.Title, &x.Reason, &x.Model, &x.In, &x.Out, &x.Verdict, &x.Error); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// CountTriageRuns counts the runs from t on, those of its very second too, for a limit to be held: what cannot
// be read is an error, and not none.
func (s *Store) CountTriageRuns(t time.Time) (runs int, err error) {
	err = s.db.QueryRow(`SELECT (SELECT count(*) FROM triage_runs WHERE at>=?1) + (SELECT count(*) FROM spent WHERE kind=?2 AND at>=?1)`, t.Unix(), spentTriage).Scan(&runs)
	return runs, err
}

// TriageStats gives the runs and tokens used since t, and the last error with its time.
func (s *Store) TriageStats(t time.Time) (runs int, in, out int64, lastErr string, lastErrAt int64) {
	s.db.QueryRow(`SELECT count(*), coalesce(sum(input_tokens),0), coalesce(sum(output_tokens),0) FROM triage_runs WHERE at>=?`, t.Unix()).Scan(&runs, &in, &out)
	var gone int
	s.db.QueryRow(`SELECT count(*) FROM spent WHERE kind=? AND at>=?`, spentTriage, t.Unix()).Scan(&gone)
	runs += gone
	s.db.QueryRow(`SELECT error, at FROM triage_runs WHERE id=(SELECT max(id) FROM triage_runs) AND error<>''`).Scan(&lastErr, &lastErrAt)
	return
}

// ---- the error list ----

// Filter picks incidents for the error list.
type Filter struct {
	States   []string
	SourceID int64  // 0: every source
	Verdict  string // "": any
	Text     string // in the title, the message or the service; "": any
	Has      string // anywhere in what is known of it, all its samples too, in letters of either case; "": any
	Sort     string // "count", "recent" (the last 24 hours), "first"; else last seen
}

// where gives the condition f sets on an incident i, with its arguments.
// f has a state at least.
func (f Filter) where() (where string, args []any) {
	where = `i.state IN (?` + strings.Repeat(",?", len(f.States)-1) + `)`
	for _, st := range f.States {
		args = append(args, st)
	}
	if f.SourceID != 0 {
		where, args = where+` AND i.source_id=?`, append(args, f.SourceID)
	}
	if f.Verdict != "" {
		where, args = where+` AND i.verdict=?`, append(args, f.Verdict)
	}
	if t := strings.TrimSpace(f.Text); t != "" {
		like := "%" + strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(t) + "%"
		// The list shows what the latest sample says, which need not be
		// what the errors are grouped by. One from before the messages of
		// samples were kept is looked for in its line.
		where += ` AND (i.title LIKE ? ESCAPE '\' OR i.template LIKE ? ESCAPE '\' OR i.service LIKE ? ESCAPE '\' OR
			(SELECT coalesce(nullif(x.message,''),x.text) FROM samples x WHERE x.incident_id=i.id ORDER BY x.ts DESC, x.id DESC LIMIT 1) LIKE ? ESCAPE '\')`
		args = append(args, like, like, like, like)
	}
	if f.Has != "" {
		where += ` AND (has_text(i.title,?) OR has_text(i.template,?) OR has_text(tidy(i.template),?) OR has_text(i.service,?) OR
			EXISTS (SELECT 1 FROM samples x WHERE x.incident_id=i.id AND (has_text(x.text,?) OR has_text(said(x.message,x.text,i.template),?))))`
		args = append(args, f.Has, f.Has, f.Has, f.Has, f.Has, f.Has)
	}
	return where, args
}

// order gives what f sorts by, with no two alike.
func (f Filter) order() string {
	switch f.Sort {
	case "count":
		return `i.count DESC, i.id DESC`
	case "recent":
		return incidentRecent + ` DESC, i.last_seen DESC, i.id DESC`
	case "first":
		return `i.first_seen DESC, i.id DESC`
	}
	return `i.last_seen DESC, i.id DESC`
}

// Around gives the numbers of all the incidents f picks, in the order of
// the list, with that of id among them even when f does not pick it: in
// the place it would have. in says whether f picks it.
func (s *Store) Around(f Filter, id int64) (ids []int64, in bool, err error) {
	if len(f.States) == 0 {
		return nil, false, nil
	}
	where, args := f.where()
	args = append(append(append([]any{}, args...), args...), id)
	rows, err := s.db.Query(`SELECT i.id, (`+where+`) FROM incidents i WHERE (`+where+`) OR i.id=? ORDER BY `+f.order(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var picked bool
		if err := rows.Scan(&n, &picked); err != nil {
			return nil, false, err
		}
		ids = append(ids, n)
		in = in || n == id && picked
	}
	return ids, in, rows.Err()
}

// Find lists the incidents f picks, a page of them, and says how many
// there are in all.
func (s *Store) Find(f Filter, limit, offset int) (out []Incident, total int, err error) {
	return findFrom(s.db, f, limit, offset)
}

func findFrom(db querier, f Filter, limit, offset int) (out []Incident, total int, err error) {
	if len(f.States) == 0 {
		return nil, 0, nil // of no state there are none
	}
	where, args := f.where()
	if err := db.QueryRow(`SELECT count(*) FROM incidents i WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.Query(`SELECT `+incidentCols+incidentFrom+`WHERE `+where+` ORDER BY `+f.order()+` LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		x, err := scanIncident(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, x)
	}
	return out, total, rows.Err()
}

// Hours gives how often an incident was seen in each of the last n
// hours, the oldest first and the hour now last.
func (s *Store) Hours(incidentID int64, n int) []int64 {
	out := make([]int64, n)
	this := now() / 3600
	rows, err := s.db.Query(`SELECT hour,n FROM incident_hours WHERE incident_id=? AND hour>?`, incidentID, (this-int64(n))*3600)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hour, seen int64
		if rows.Scan(&hour, &seen) == nil {
			if i := int64(n) - 1 - (this - hour/3600); i >= 0 && i < int64(n) {
				out[i] += seen
			}
		}
	}
	return out
}

// SamplesOf gives the samples of each of the incidents, without their
// context, the latest first.
func (s *Store) SamplesOf(ids []int64) map[int64][]Sample {
	out := map[int64][]Sample{}
	if len(ids) == 0 {
		return out
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.db.Query(`SELECT incident_id,ts,text,message FROM samples WHERE incident_id IN (?`+strings.Repeat(",?", len(ids)-1)+`) ORDER BY ts DESC, id DESC`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var x Sample
		if rows.Scan(&id, &x.TS, &x.Text, &x.Message) == nil {
			out[id] = append(out[id], x)
		}
	}
	return out
}

// LatestDispatches gives the last dispatch of each of the incidents that has one.
func (s *Store) LatestDispatches(ids []int64) map[int64]Dispatch {
	out, _ := latestFrom(s.db, ids) // those that could be read
	return out
}

func latestFrom(db querier, ids []int64) (map[int64]Dispatch, error) {
	out := map[int64]Dispatch{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := db.Query(`SELECT `+dispatchCols+` FROM dispatches WHERE id IN
		(SELECT max(id) FROM dispatches WHERE incident_id IN (?`+strings.Repeat(",?", len(ids)-1)+`) GROUP BY incident_id)`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		if d, scanErr := scanDispatch(rows); scanErr == nil {
			out[d.IncidentID] = d
		} else if err == nil {
			err = scanErr
		}
	}
	if err == nil {
		err = rows.Err()
	}
	return out, err
}

// ---- notices ----

// The kinds of notice: what a person is told of when a webhook is set.
const (
	NoticeWaiting    = "waiting"     // an error waits for a person
	NoticeManual     = "manual"      // an error waits for a person to do something by hand
	NoticeManualBack = "manual_back" // an error handled by hand came back
	NoticeRegression = "regression"  // an error came back after its fix
	NoticeFailed     = "failed"      // a fix was not sent, or its tab closed with nothing merged
	NoticeMerged     = "merged"      // a fix was merged
	NoticeSourceDown = "source_down" // a source can no longer be read
	NoticeSourceUp   = "source_up"   // and can again
)

// Notice is one thing to tell: of an incident, or of a source by name.
type Notice struct {
	ID         int64
	Kind       string
	IncidentID int64
	Source     string
	At         int64
}

// notice queues one, in the transaction of what it tells of.
func notice(tx *sql.Tx, kind string, incidentID int64, source string) error {
	_, err := tx.Exec(`INSERT INTO outbox(kind,incident_id,source,at) VALUES(?,?,?,?)`, kind, incidentID, source, now())
	return err
}

// NoticeWaitingErrors queues a notice for each error that newly waits
// for a person. With auto mode on, those it may send are not among them:
// they wait for auto mode, not for anyone.
func (s *Store) NoticeWaitingErrors(autoOn bool) error {
	return s.tx(func(tx *sql.Tx) error {
		where := `i.state='` + StateProposed + `' AND i.notified=0`
		if autoOn {
			cond, err := autoCond(tx)
			if err != nil {
				return err
			}
			where += ` AND NOT (` + cond + `)`
		}
		if _, err := tx.Exec(`INSERT INTO outbox(kind,incident_id,source,at) SELECT ?, i.id, '', ? FROM incidents i WHERE `+where, NoticeWaiting, now()); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE incidents AS i SET notified=1 WHERE ` + where); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO outbox(kind,incident_id,source,at) SELECT ?, id, '', ? FROM incidents WHERE state=? AND notified=0`, NoticeManual, now(), StateManual); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE incidents SET notified=1 WHERE state=? AND notified=0`, StateManual)
		return err
	})
}

// NoticeWaitingError queues the notice for one error that waits for a
// person, if it has not been told of: one auto mode would take, and cannot.
func (s *Store) NoticeWaitingError(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		r, err := tx.Exec(`UPDATE incidents SET notified=1 WHERE id=? AND state=? AND notified=0`, id, StateProposed)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return nil
		}
		return notice(tx, NoticeWaiting, id, "")
	})
}

// Notices gives the oldest notices not yet delivered, with the name of
// the incident's source.
func (s *Store) Notices(limit int) ([]Notice, error) {
	rows, err := s.db.Query(`SELECT o.id,o.kind,o.incident_id,CASE WHEN o.source<>'' THEN o.source ELSE coalesce(
		(SELECT s.name FROM incidents i JOIN sources s ON s.id=i.source_id WHERE i.id=o.incident_id),'') END,o.at FROM outbox o ORDER BY o.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notice
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.ID, &n.Kind, &n.IncidentID, &n.Source, &n.At); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DropNotice removes one: delivered, or not to be.
func (s *Store) DropNotice(id int64) error {
	_, err := s.db.Exec(`DELETE FROM outbox WHERE id=?`, id)
	return err
}

// DropNotices removes them all: there is nowhere to deliver them.
func (s *Store) DropNotices(unlessSet string) error {
	// Whether the setting is still empty is seen as they are deleted: one
	// who saved an address since keeps the notices queued after that.
	_, err := s.db.Exec(`DELETE FROM outbox WHERE NOT EXISTS (SELECT 1 FROM settings WHERE key=? AND trim(value)<>'')`, unlessSet)
	return err
}

// ---- housekeeping ----

const (
	hoursKept  = 14 * 86400                 // seconds the counts by the hour are kept
	daysKept   = (MaxTrendDays + 1) * 86400 // and those by the day
	runsKept   = 30 * 86400                 // and the log of triage runs
	noticeKept = 86400                      // and a notice that cannot be delivered
)

// MaxRetainDays is the longest errors that are done with can be set to
// be kept: more is no time at all, and is taken as never.
const MaxRetainDays = 36500

// Prune removes what is no longer of use: old counts by the hour, old
// triage runs, notices never delivered; and, with retainDays not 0, the
// errors that are done with (not code bugs, under a rule, put away) and
// were last seen that many days ago, with all that was theirs. The rules
// stay, so an error under one is kept away when it comes again, and so
// do the errors that were fixed.
func (s *Store) Prune(retainDays int) (gone int64, err error) {
	return s.prune(func(*sql.Tx) int { return retainDays })
}

// PruneBy is Prune by the days the named setting gives, read where the
// errors are deleted, after what it writes first: one who just saved
// more days, or none, loses nothing by the number that was. A setting
// that cannot be read, or is no number, deletes no error.
func (s *Store) PruneBy(retainKey string) (gone int64, err error) {
	return s.prune(func(tx *sql.Tx) int {
		var v string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key=?`, retainKey).Scan(&v); err != nil {
			return 0
		}
		days, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0
		}
		return days
	})
}

func (s *Store) prune(days func(*sql.Tx) int) (gone int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		t := now()
		for q, before := range map[string]int64{
			`DELETE FROM incident_hours WHERE hour<?`: t - hoursKept,
			`DELETE FROM incident_days WHERE day<?`:   t - daysKept,
			`DELETE FROM triage_runs WHERE at<?`:      t - runsKept,
			`DELETE FROM spent WHERE at<=?`:           t - spentKept,
			`DELETE FROM outbox WHERE at<?`:           t - noticeKept,
		} {
			if _, err := tx.Exec(q, before); err != nil {
				return err
			}
		}
		retainDays := days(tx)
		if retainDays <= 0 || retainDays > MaxRetainDays {
			return nil
		}
		before := t - int64(retainDays)*86400
		// Not those that were fixed, nor those that ever were, whatever
		// state they are in now: that an error was fixed is what makes
		// it a regression when it comes again, which auto mode never
		// takes, and deleting it would let it pass as a new error. Nor
		// those once handled by hand: what was done is kept for next time.
		// Those an error stands for go when it goes, and keep it as they
		// would themselves be kept: none is left pointing at nothing.
		const own = `merged_at=0 AND x.regression=0 AND NOT EXISTS (SELECT 1 FROM resolutions r WHERE r.incident_id=x.id)`
		const lead = `SELECT x.id FROM incidents x WHERE x.state IN ('` + StateOther + `','` + StateSuppressed + `','` + StateDismissed + `')
			AND x.last_seen<?1 AND x.dismissed_at<?1 AND x.` + own + `
			AND x.id NOT IN (SELECT x.joined_to FROM incidents x WHERE x.joined_to<>0 AND NOT (x.` + own + `))`
		const old = ` IN (` + lead + ` UNION SELECT id FROM incidents WHERE joined_to IN (` + lead + `))`
		// What they spent of the hour's sends stays spent, as when a
		// source is deleted: an error may be old and its fix new.
		for kind, q := range map[string]string{
			spentApproved:  `SELECT ?2, created_at FROM dispatches WHERE created_at>?3 AND incident_id` + old,
			spentRequested: `SELECT ?2, requested_at FROM dispatches WHERE actor='auto' AND requested_at>?3 AND incident_id` + old,
		} {
			if _, err := tx.Exec(`INSERT INTO spent(kind,at) `+q, before, kind, t-spentKept); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO archive_pending(folder, branch) SELECT folder, branch FROM dispatches WHERE folder<>'' AND incident_id`+old, before); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM samples WHERE incident_id` + old,
			`DELETE FROM incident_hours WHERE incident_id` + old,
			`DELETE FROM incident_days WHERE incident_id` + old,
			`DELETE FROM dispatches WHERE incident_id` + old,
			`DELETE FROM triage_runs WHERE incident_id` + old + ` AND at<?1`,
			`DELETE FROM outbox WHERE incident_id` + old,
			`DELETE FROM digs WHERE EXISTS (SELECT 1 FROM incidents i WHERE instr(digs.issues, ','||i.id||',')>0 AND i.id` + old + `)`,
		} {
			if _, err := tx.Exec(q, before); err != nil {
				return err
			}
		}
		r, err := tx.Exec(`DELETE FROM incidents WHERE id`+old, before)
		if err != nil {
			return err
		}
		gone, _ = r.RowsAffected()
		return nil
	})
	return gone, err
}
