package store

import (
	"database/sql"
	"time"
)

// KeyFixedWhen is the setting for when an error is called fixed:
// FixedWhenQuiet or FixedAtMerge.
const (
	KeyFixedWhen   = "fixed_when"
	FixedWhenQuiet = "quiet" // merged, and not seen for the rollout cooldown
	FixedAtMerge   = "merge" // as soon as its fix is merged
)

// mergedState is the state an error goes to when its fix is merged.
func mergedState(tx *sql.Tx) (string, error) {
	v, err := settingsFrom(tx, map[string]string{KeyFixedWhen: FixedWhenQuiet})
	if err != nil {
		return "", err
	}
	if v[KeyFixedWhen] == FixedAtMerge {
		return StateMerged, nil
	}
	return StateWatching, nil
}

// span is a time some of a source's logs were from that were not read.
type span struct{ since, until int64 }

// spans gives the gaps in the reading of a source, in order, those that
// overlap made one: a stretch passed over twice is one not read once.
func spans(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, sourceID int64) ([]span, error) {
	rows, err := q.Query(`SELECT since,until FROM gaps WHERE source_id=? ORDER BY since,until`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []span
	for rows.Next() {
		var g span
		if err := rows.Scan(&g.since, &g.until); err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && g.since <= out[n-1].until {
			out[n-1].until = max(out[n-1].until, g.until)
			continue
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// quietAt is the time at which cooldown of logs have been read since from:
// the parts of gaps that come before it is over make it that much later.
func quietAt(from, cooldown int64, gaps []span) int64 {
	at := from + cooldown
	for _, g := range gaps {
		if since := max(g.since, from); since < at && g.until > since {
			at += g.until - since
		}
	}
	return at
}

// QuietAt is when a watched error is called fixed if it is not seen again:
// when cooldown of its source's logs have been read since its fix was
// merged, or since it was last seen if that is later. One still seen as
// the cooldown ends is not known to be gone.
func (s *Store) QuietAt(x Incident, cooldown time.Duration) (int64, error) {
	gaps, err := spans(s.db, x.SourceID)
	return quietAt(max(x.MergedAt, x.LastSeen), int64(cooldown.Seconds()), gaps), err
}

// Confirm calls a watched error fixed for a person who says so, of the
// merge they were shown: if it has come back since, or another fix was
// merged, that is not what they said, and ErrState is given.
func (s *Store) Confirm(id, mergedAt int64) error {
	r, err := s.db.Exec(`UPDATE incidents SET state=? WHERE id=? AND state=? AND merged_at=?`, StateMerged, id, StateWatching, mergedAt)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrState
	}
	return nil
}

// ConfirmFixed calls the watched errors fixed that have been quiet long
// enough: see QuietAt. That nothing was seen says something only of what
// was read, so the logs must have been read past that time. With the
// setting changed to FixedAtMerge, all that are watched are fixed.
func (s *Store) ConfirmFixed(cooldown time.Duration) error {
	return s.tx(func(tx *sql.Tx) error {
		to, err := mergedState(tx)
		if err != nil {
			return err
		}
		if to == StateMerged {
			_, err := tx.Exec(`UPDATE incidents SET state=? WHERE state=?`, StateMerged, StateWatching)
			return err
		}
		type watched struct{ id, source, from, readTo int64 }
		var due []watched // those it is time for if nothing was passed over
		rows, err := tx.Query(`SELECT i.id,i.source_id,max(i.merged_at,i.last_seen),s.read_to FROM incidents i JOIN sources s ON s.id=i.source_id
			WHERE i.state=? AND s.read_to>max(i.merged_at,i.last_seen)+?`, StateWatching, int64(cooldown.Seconds()))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w watched
			if err := rows.Scan(&w.id, &w.source, &w.from, &w.readTo); err != nil {
				return err
			}
			due = append(due, w)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		gaps := map[int64][]span{}
		for _, w := range due {
			if _, ok := gaps[w.source]; !ok {
				if gaps[w.source], err = spans(tx, w.source); err != nil {
					return err
				}
			}
			if w.readTo <= quietAt(w.from, int64(cooldown.Seconds()), gaps[w.source]) {
				continue
			}
			if _, err := tx.Exec(`UPDATE incidents SET state=? WHERE id=?`, StateMerged, w.id); err != nil {
				return err
			}
		}
		return nil
	})
}

// gap says that a source's logs from where they were last read to until
// the time given are passed over. Its watched errors may have been in
// them. Gaps from before any of those was merged or last seen matter no
// more, and are forgotten: neither time goes back.
func gap(tx *sql.Tx, sourceID, until int64) error {
	if _, err := tx.Exec(`INSERT INTO gaps(source_id,since,until) SELECT id,read_to,?1 FROM sources WHERE id=?2 AND read_to<?1`, until, sourceID); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM gaps WHERE source_id=?1 AND until<=(SELECT coalesce(min(max(merged_at,last_seen)),?2) FROM incidents WHERE source_id=?1 AND state=?3)`, sourceID, now(), StateWatching)
	return err
}

// ClosedWithPull gives the dispatches whose tab was closed with a pull
// request there, made after since, where that was the last try at an
// error which still waits for a person because of it.
func (s *Store) ClosedWithPull(since int64) ([]Dispatch, error) {
	rows, err := s.db.Query(`SELECT `+dispatchCols+` FROM dispatches WHERE state=? AND pr_url<>'' AND created_at>?
		AND incident_id IN (SELECT id FROM incidents WHERE state=?)
		AND id IN (SELECT max(id) FROM dispatches GROUP BY incident_id) ORDER BY id`, DispatchClosed, since, StateClosed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Dispatch
	for rows.Next() {
		d, err := scanDispatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
