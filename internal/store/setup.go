package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
)

// Setup is what a setup file is laid over, as it was when it was read:
// the settings, with what each is when not set, and each source's version.
type Setup struct {
	Defaults, Settings map[string]string
	Versions           map[int64]int64
}

// ErrSetupChanged is a setup not stored: what it was to be laid over is
// no longer what the one who confirmed it saw.
var ErrSetupChanged = errors.New("the settings, sources, or rules were changed since the import was shown; nothing was imported, choose the file again")

// ApplySetup stores settings and sources, all of them or none, and only
// while what is stored is as seen has it. With rules, those are taken in
// along with them, as ImportRules does, for the sources as they then are.
// The rules made must be those of expect, or nothing is stored.
func (s *Store) ApplySetup(values map[string]string, sources []Source, rules *RuleFile, expect []FileRule, seen Setup) error {
	return s.tx(func(tx *sql.Tx) error {
		now, err := settingsFrom(tx, seen.Defaults)
		if err != nil {
			return err
		}
		versions := map[int64]int64{}
		rows, err := tx.Query(`SELECT id,version FROM sources`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, version int64
			if err := rows.Scan(&id, &version); err != nil {
				return err
			}
			versions[id] = version
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !maps.Equal(now, seen.Settings) || !maps.Equal(versions, seen.Versions) {
			return ErrSetupChanged
		}
		for k, v := range values {
			if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
				return err
			}
		}
		for _, x := range sources {
			if _, err := saveSource(tx, x); err != nil {
				return err
			}
		}
		if rules == nil {
			return nil
		}
		_, made, err := importRules(tx, *rules)
		if err == nil && !reflect.DeepEqual(made, expect) {
			err = ErrSetupChanged
		}
		return err
	})
}

// PreviewRules says what would come of taking in rules once sources are
// stored, and which rules would be made. Nothing is stored.
func (s *Store) PreviewRules(sources []Source, rules RuleFile) (res Imported, made []FileRule, err error) {
	undo := errors.New("only tried")
	err = s.tx(func(tx *sql.Tx) error {
		for _, x := range sources {
			if _, err := saveSource(tx, x); err != nil {
				return err
			}
		}
		if res, made, err = importRules(tx, rules); err != nil {
			return err
		}
		return undo
	})
	if err == undo {
		err = nil
	}
	return res, made, err
}

// Seen is the settings a page was made from, by a mark of them: what is
// saved from the page is stored only while they are still so. An import
// in another tab, say, is not to be undone, or gone by unseen, by a page
// from before it. The zero Seen asks nothing.
type Seen struct {
	Defaults map[string]string // the settings it is of, with what each is when not set
	Mark     string            // MarkOf them, as the page had them
}

// MarkOf gives a mark of settings: that of others is another.
func MarkOf(settings map[string]string) string {
	b, _ := json.Marshal(settings) // in the order of the keys
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ErrSettingsChanged is given when the settings are not as they were seen.
var ErrSettingsChanged = errors.New("settings were changed since the page was opened; nothing was saved. Reload the page and make your change again")

func (x Seen) check(tx *sql.Tx) error {
	if x.Defaults == nil {
		return nil
	}
	now, err := settingsFrom(tx, x.Defaults)
	if err == nil && MarkOf(now) != x.Mark {
		err = ErrSettingsChanged
	}
	return err
}
