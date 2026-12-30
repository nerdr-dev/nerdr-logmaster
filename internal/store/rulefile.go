package store

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// RuleFile is the do-not-fix list as a file, for another logmaster to
// take in: what each rule is for, why, and the fingerprints it covers. A
// fingerprint is made of the service's name and the error, so the rules
// fit where the services are named the same.
type RuleFile struct {
	Format int        `json:"logmaster_rules"` // RuleFileFormat
	Rules  []FileRule `json:"rules"`
}

type FileRule struct {
	Title        string   `json:"title"`
	Reason       string   `json:"reason"`
	Template     string   `json:"template"`
	Source       string   `json:"source,omitempty"`  // the source's name; none for every source
	Expires      string   `json:"expires,omitempty"` // RFC 3339; none for never
	Fingerprints []string `json:"fingerprints"`
	// Messages are those of the fingerprints, where they are known and
	// differ from Template. A file from before they were kept has none.
	Messages map[string]string `json:"messages,omitempty"`
}

// ErrFingerprint is what Check says of a rule with one that is none.
var ErrFingerprint = errors.New("has an invalid fingerprint")

// IsFingerprint says whether fp can be one.
func IsFingerprint(fp string) bool { return reFingerprint.MatchString(fp) }

// Check says what is wrong with a rule of a file, if anything is.
func (r FileRule) Check() error {
	switch {
	case strings.TrimSpace(r.Title) == "" && strings.TrimSpace(r.Template) == "":
		return errors.New("is missing both title and template")
	case len(r.Fingerprints) == 0:
		return errors.New("has no fingerprints")
	}
	for _, fp := range r.Fingerprints {
		if !IsFingerprint(fp) {
			return ErrFingerprint
		}
	}
	if r.Expires != "" {
		if _, err := time.Parse(time.RFC3339, r.Expires); err != nil {
			return errors.New("has an invalid expiration timestamp")
		}
	}
	return nil
}

// RuleFileFormat is the kind of file made here. What may be in a rule
// that is taken in is what may be in one made here, so that a list that
// was exported can always be taken in: no text is too long and no rule
// covers too many. The size of the file is what bounds them.
const RuleFileFormat = 1

var reFingerprint = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// ExportRules gives the rules in force, with their fingerprints. Those
// that have run out are left: they hold nothing back here either.
func (s *Store) ExportRules() (file RuleFile, err error) {
	err = s.View(func(x Snapshot) error {
		file, err = x.ExportRules()
		return err
	})
	return file, err
}

func exportRules(tx *sql.Tx) (RuleFile, error) {
	file := RuleFile{Format: RuleFileFormat, Rules: []FileRule{}}
	rows, err := tx.Query(`SELECT r.id,r.title,r.reason,r.template,coalesce(s.name,''),r.expires_at
			FROM rules r LEFT JOIN sources s ON s.id=r.source_id
			WHERE r.expires_at=0 OR r.expires_at>? ORDER BY r.id`, now())
	if err != nil {
		return file, err
	}
	var ids []int64
	for rows.Next() {
		var id, expires int64
		var x FileRule
		if err := rows.Scan(&id, &x.Title, &x.Reason, &x.Template, &x.Source, &expires); err != nil {
			rows.Close()
			return file, err
		}
		if expires != 0 {
			x.Expires = time.Unix(expires, 0).UTC().Format(time.RFC3339)
		}
		x.Fingerprints = []string{}
		file.Rules, ids = append(file.Rules, x), append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return file, err
	}
	for i, id := range ids {
		prints, err := tx.Query(`SELECT fingerprint,template FROM rule_fingerprints WHERE rule_id=? ORDER BY fingerprint`, id)
		if err != nil {
			return file, err
		}
		for prints.Next() {
			var fp, message string
			if err := prints.Scan(&fp, &message); err != nil {
				prints.Close()
				return file, err
			}
			x := &file.Rules[i]
			x.Fingerprints = append(x.Fingerprints, fp)
			if message != "" && message != x.Template {
				if x.Messages == nil {
					x.Messages = map[string]string{}
				}
				x.Messages[fp] = message
			}
		}
		if err := errors.Join(prints.Err(), prints.Close()); err != nil {
			return file, err
		}
	}
	return file, nil
}

// Imported says what came of taking in a file of rules.
type Imported struct {
	Added    int // rules made
	Known    int // rules left out: all they cover is covered here already
	Expired  int // rules left out: they had run out
	Widened  int // of those made, the ones for a source there is none of that name here, made for every source
	Suppress int // errors that waited here and now fall under a rule
}

// ImportRules takes in a file of rules, all of it or none. A rule is for
// the source of the same name here, or for every source when there is
// none; what a rule in force here, for the same sources, already covers
// is not covered twice. The errors that wait and fall under a new rule
// are put under it, as when one is rejected.
func (s *Store) ImportRules(file RuleFile) (res Imported, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		res, _, err = importRules(tx, file)
		return err
	})
	return res, err
}

// importRules is ImportRules as part of a larger change. made are the
// rules it made, as they are here: for which source, and for the
// fingerprints not covered before.
func importRules(tx *sql.Tx, file RuleFile) (res Imported, made []FileRule, err error) {
	if file.Format != RuleFileFormat {
		return res, nil, fmt.Errorf("unsupported rules file format (expected logmaster_rules: %d)", RuleFileFormat)
	}
	for i, r := range file.Rules {
		if err := r.Check(); err != nil {
			return res, nil, fmt.Errorf("rule %d %w", i+1, err)
		}
	}
	t := now()
	before := 0
	if err := tx.QueryRow(`SELECT count(*) FROM incidents WHERE state=?`, StateSuppressed).Scan(&before); err != nil {
		return res, nil, err
	}
	for _, r := range file.Rules {
		var expires int64
		if r.Expires != "" {
			at, _ := time.Parse(time.RFC3339, r.Expires)
			if expires = at.Unix(); expires <= t {
				res.Expired++
				continue
			}
		}
		var scope int64
		widened := false
		if r.Source != "" {
			switch err := tx.QueryRow(`SELECT id FROM sources WHERE name=? ORDER BY id LIMIT 1`, r.Source).Scan(&scope); {
			case errors.Is(err, sql.ErrNoRows):
				widened = true
			case err != nil:
				return res, nil, err
			}
		}
		// Covered here already is covered for as long: by a rule that
		// holds at least until the one taken in would run out.
		var fresh []string
		messages, twice := map[string]string{}, map[string]bool{}
		for _, fp := range r.Fingerprints {
			if twice[fp] {
				continue
			}
			twice[fp] = true
			var one int
			switch err := tx.QueryRow(`SELECT 1 FROM rule_fingerprints f JOIN rules r ON r.id=f.rule_id
					WHERE f.fingerprint=? AND r.source_id IN (0,?) AND (r.expires_at=0 OR (?<>0 AND r.expires_at>=?)) LIMIT 1`, fp, scope, expires, expires).Scan(&one); {
			case errors.Is(err, sql.ErrNoRows):
				fresh = append(fresh, fp)
				if m := r.Messages[fp]; m != "" {
					messages[fp] = m
				}
			case err != nil:
				return res, nil, err
			}
		}
		if len(fresh) == 0 {
			res.Known++
			continue
		}
		title, reason := strings.TrimSpace(r.Title), strings.TrimSpace(r.Reason)
		if title == "" {
			title = r.Template
		}
		if reason == "" {
			reason = "imported from rules file"
		}
		row, err := tx.Exec(`INSERT INTO rules(title,reason,source_id,template,expires_at,created_at) VALUES(?,?,?,?,?,?)`,
			title, reason, scope, r.Template, expires, t)
		if err != nil {
			return res, nil, err
		}
		id, _ := row.LastInsertId()
		for _, fp := range fresh {
			if err := attach(tx, id, scope, fp, r.Messages[fp]); err != nil {
				return res, nil, err
			}
		}
		if res.Added++; widened {
			res.Widened++
			r.Source = ""
		}
		r.Title, r.Reason, r.Fingerprints, r.Messages = title, reason, fresh, messages
		made = append(made, r)
	}
	after := 0
	if err := tx.QueryRow(`SELECT count(*) FROM incidents WHERE state=?`, StateSuppressed).Scan(&after); err != nil {
		return res, nil, err
	}
	res.Suppress = after - before
	return res, made, nil
}
