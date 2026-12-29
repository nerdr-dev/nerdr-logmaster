package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"
)

// SchemaVersion is the version of the database's layout this program
// reads and writes. It goes up with every change to the layout: a
// database of an earlier one is copied before it is changed.
const SchemaVersion = 10

// backupBefore copies the database at path, whole and as it stands, to a
// file beside it before its layout is changed, and reads the copy to see
// that it is one: a change that goes wrong, or a wish to go back to the
// program as it was, has what was there to go back to.
func backupBefore(db *sql.DB, path string, have int) (string, error) {
	copyTo := fmt.Sprintf("%s.before-v%d-%s", path, SchemaVersion, time.Now().Format("20060102-150405"))
	if err := vacuumInto(db, copyTo); err != nil {
		return "", fmt.Errorf("could not back up database before migrating from schema v%d: %w", have, err)
	}
	return copyTo, nil
}

// vacuumInto writes a whole copy of the database to a new file, and
// checks it.
func vacuumInto(db *sql.DB, to string) error {
	// Made first, empty and for this user alone, and by no name that
	// was there: the copy holds logs and webhook addresses, and is not
	// to be readable by others while it is filled. SQLite writes a copy
	// into a file that is empty.
	fh, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists", to)
	} else if err != nil {
		return err
	}
	fh.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, to); err != nil {
		os.Remove(to) // empty still, or half a copy: neither is one
		return err
	}
	c, err := sql.Open("sqlite", "file:"+to+"?mode=ro")
	if err != nil {
		return err
	}
	defer c.Close()
	var ok string
	if err := c.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil {
		return err
	} else if ok != "ok" {
		return fmt.Errorf("backup %s failed integrity check: %s", to, ok)
	}
	return nil
}

// Backup writes a whole copy of the database, as it stands now, to the
// new file to. It can be done while the program runs.
func (s *Store) Backup(to string) error { return vacuumInto(s.db, to) }

// TriageWait is how often the triage agent has failed on an error, and
// when it is tried again.
type TriageWait struct {
	Tries int
	At    int64
}

// TriageWaits gives the errors the agent failed on. They are kept here,
// not in the program: a restart in the middle of an outage at the
// agent's must not have every one of them tried again at once.
func (s *Store) TriageWaits() (map[int64]TriageWait, error) {
	rows, err := s.db.Query(`SELECT incident_id, tries, retry_at FROM triage_wait`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]TriageWait{}
	for rows.Next() {
		var id int64
		var w TriageWait
		if err := rows.Scan(&id, &w.Tries, &w.At); err != nil {
			return nil, err
		}
		out[id] = w
	}
	return out, rows.Err()
}

// TriageFailed writes that the agent failed on an error once more, and
// gives how many times it has: it is tried again after wait(times).
// Those whose time came a day ago and more are forgotten with it.
func (s *Store) TriageFailed(incidentID int64, wait func(tries int) time.Duration) (tries int, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		if err := tx.QueryRow(`SELECT tries FROM triage_wait WHERE incident_id=?`, incidentID).Scan(&tries); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		tries++
		if _, err := tx.Exec(`INSERT INTO triage_wait(incident_id, tries, retry_at) VALUES(?,?,?)
			ON CONFLICT(incident_id) DO UPDATE SET tries=excluded.tries, retry_at=excluded.retry_at`, incidentID, tries, now()+int64(wait(tries).Seconds())); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM triage_wait WHERE retry_at<?`, now()-86400)
		return err
	})
	return tries, err
}

// ClearTriageWait forgets that the agent failed on an error: it was
// judged, or a person asked for it to be judged anew.
func (s *Store) ClearTriageWait(incidentID int64) error {
	_, err := s.db.Exec(`DELETE FROM triage_wait WHERE incident_id=?`, incidentID)
	return err
}

// TriageOrder lists the errors that wait for triage in the order they
// are judged: the gravest first, of those the ones seen most, and of
// those the latest seen. A fatal error seen a thousand times does not
// wait behind a warning seen once.
func (s *Store) TriageOrder(limit, offset int) ([]Incident, error) {
	rows, err := s.db.Query(`SELECT `+incidentCols+incidentFrom+`WHERE i.state=?
		ORDER BY CASE i.level WHEN 'fatal' THEN 0 WHEN 'error' THEN 1 ELSE 2 END, i.count DESC, i.last_seen DESC, i.id DESC LIMIT ? OFFSET ?`, StateNew, limit, offset)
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

// SetCursor moves where a source is read from, as a change the user
// makes: a poll begun before it is not recorded after it.
//
// The place was worked out for src as it was read: if the source was
// changed, or read on, since, nothing is moved and ErrStale is given. A
// place in a Loki server is none in a file the source was pointed to
// meanwhile, and a poll must not have its place moved back.
func (s *Store) SetCursor(src Source, cursor string) error {
	return s.tx(func(tx *sql.Tx) error {
		r, err := tx.Exec(`UPDATE sources SET cursor=?, version=version+1 WHERE id=? AND version=? AND cursor=?`, cursor, src.ID, src.Version, src.Cursor)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return ErrStale
		}
		return gap(tx, src.ID, now())
	})
}

// Held says whether a person took the error back from being sent: auto
// mode leaves such a one alone.
func (s *Store) Held(incidentID int64) bool {
	var held bool
	s.db.QueryRow(`SELECT held FROM incidents WHERE id=?`, incidentID).Scan(&held)
	return held
}

// Room is what auto mode's two limits are held against when it
// approves: the errors approved and not yet done, and the approvals of
// the last hour, a person's among them.
type Room struct{ Open, Hour int }

// AutoRoom counts them as Approve does.
func (s *Store) AutoRoom() (r Room, err error) {
	if err = s.db.QueryRow(`SELECT count(*) FROM incidents WHERE state IN (?,?)`, StateApproved, StateSent).Scan(&r.Open); err != nil {
		return r, err
	}
	err = s.db.QueryRow(`SELECT (SELECT count(*) FROM dispatches WHERE created_at>?1) + (SELECT count(*) FROM spent WHERE kind=?2 AND at>?1)`, now()-3600, spentApproved).Scan(&r.Hour)
	return r, err
}

// ToArchive lists, by folder, the branches of the tasks that are over
// and were sent to a folder named with prefix: merged, failed or
// closed, or found to need no fix, and those whose errors were deleted since.
func (s *Store) ToArchive(prefix string) (map[string][]string, error) {
	rows, err := s.db.Query(`SELECT folder, branch FROM dispatches WHERE substr(folder,1,length(?1))=?1 AND state IN (?2,?3,?4,?5)
		UNION SELECT folder, branch FROM archive_pending WHERE substr(folder,1,length(?1))=?1`, prefix, DispatchDone, DispatchFailed, DispatchClosed, DispatchNoFix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var folder, branch string
		if err := rows.Scan(&folder, &branch); err != nil {
			return nil, err
		}
		out[folder] = append(out[folder], branch)
	}
	return out, rows.Err()
}

// Archived says that the files of those tasks are put away.
func (s *Store) Archived(folder string, branches []string) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, b := range branches {
			if _, err := tx.Exec(`DELETE FROM archive_pending WHERE folder=? AND branch=?`, folder, b); err != nil {
				return err
			}
		}
		return nil
	})
}

// BackupFile writes a whole copy of the database at from to the new
// file to. The database is neither made nor changed: one that is not
// there is an error.
func BackupFile(from, to string) error {
	if info, err := os.Stat(from); err != nil {
		return err
	} else if info.IsDir() {
		return fmt.Errorf("%s is a folder, not a database file", from)
	}
	db, err := sql.Open("sqlite", "file:"+from+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		return err
	}
	defer db.Close()
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='incidents'`).Scan(&tables); err != nil {
		return fmt.Errorf("cannot read %s as a database: %w", from, err)
	} else if tables == 0 {
		return fmt.Errorf("%s is not a logmaster database", from)
	}
	return vacuumInto(db, to)
}

// TriageFailedSince gives the last triage run after t that failed: its
// error and when. "" when none did, whatever came before t.
func (s *Store) TriageFailedSince(t time.Time) (lastErr string, at int64) {
	s.db.QueryRow(`SELECT error, at FROM triage_runs WHERE error<>'' AND at>? ORDER BY id DESC LIMIT 1`, t.Unix()).Scan(&lastErr, &at)
	return
}

// ErrOff says that a source is turned off.
var ErrOff = errors.New("source is disabled")

// ReadSoon has a source read in the next round, not when its time
// comes: it is made to look as if it was never read. Nothing else of it
// is changed, and a poll under way is recorded as it would have been.
func (s *Store) ReadSoon(id int64) error {
	var enabled bool
	if err := s.db.QueryRow(`SELECT enabled FROM sources WHERE id=?`, id).Scan(&enabled); err != nil {
		return err
	} else if !enabled {
		return ErrOff
	}
	_, err := s.db.Exec(`UPDATE sources SET last_poll_at=0 WHERE id=?`, id)
	return err
}
