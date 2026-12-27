// Package source reads logs from where they are kept: a Loki server or a
// file. A source is polled for what is new, and searched on request.
package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
)

// Config is how a source is reached, as stored and edited by the user.
type Config struct {
	Kind         string // "loki" or "file"
	URL          string // Loki base URL, or the file's path
	Query        string // LogQL selector and filters (Loki)
	TokenEnv     string // name of an environment variable holding a bearer token, or with User the password (Loki)
	User         string // the user name of basic sign-in; "": the token is sent as a bearer token (Loki)
	Tenant       string // X-Scope-OrgID (Loki)
	ServiceLabel string // the label naming the service (Loki); a fixed service name (file)
	RepoLabel    string // the label naming the repository the stream's code lives in (Loki)
	// Dirs are the folders file sources are held to. A file in one of
	// them is opened within it, each time: no link in its path, there
	// when it was set up or put there since, leads out of the folder.
	// A file in none of them is opened as it is named: it was set up
	// before the folders were, or by "*".
	Dirs []string
}

// Under says whether path is in the folder dir, by their names alone,
// and gives its path from there. A path that is not whole, or has ".."
// or the like in it, is in no folder: with links, what such a path
// names is not what its cleaned name names.
func Under(dir, path string) (rel string, ok bool) {
	if !filepath.IsAbs(path) || !filepath.IsAbs(dir) || filepath.Clean(path) != path {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// open opens the file of a file source: a file, not a pipe or a device
// put in its place. It is opened so that nothing is waited for, and what
// was opened is looked at, not the name before it was: a pipe put there
// between the two would else hold whatever opens it for ever.
func (c Config) open() (fh *os.File, err error) {
	const flags = os.O_RDONLY | syscall.O_NONBLOCK
	plain := true
	for _, dir := range c.Dirs {
		if dir == "*" {
			break
		}
		if rel, ok := Under(dir, c.URL); ok {
			root, err := os.OpenRoot(dir)
			if err != nil {
				return nil, err
			}
			defer root.Close()
			if fh, err = root.OpenFile(rel, flags, 0); err != nil {
				return nil, err
			}
			plain = false
			break
		}
	}
	if plain {
		if fh, err = os.OpenFile(c.URL, flags, 0); err != nil {
			return nil, err
		}
	}
	if info, err := fh.Stat(); err != nil || !info.Mode().IsRegular() {
		fh.Close()
		if err == nil {
			err = fmt.Errorf("%s is not a regular file", c.URL)
		}
		return nil, err
	}
	return fh, nil
}

// Readable says whether the file of a file source can be opened, as a
// poll opens it.
func (c Config) Readable() error {
	fh, err := c.open()
	if err == nil {
		fh.Close()
	}
	return err
}

// CheckFile says whether a file source may be set up to read path, with
// dirs the folders it is held to: it is to be in one of them, and no
// link in its path may lead out. A file not yet there may be set up.
func CheckFile(dirs []string, path string) error {
	for _, dir := range dirs {
		if dir == "*" {
			return nil
		}
		if _, ok := Under(dir, path); ok {
			fh, err := Config{URL: path, Dirs: dirs}.open()
			if err == nil {
				fh.Close()
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("cannot open file within %s: %w", dir, err)
			}
			return nil
		}
	}
	return fmt.Errorf("log files must be inside %s and use a clean absolute path without \"..\"; start logmaster with -allow-file-dir to allow another folder", strings.Join(dirs, ", "))
}

// Query is a search of a source. It never changes anything.
type Query struct {
	From, To time.Time
	Contains string
	Raw      string // replaces the source's own query (Loki)
	Limit    int
}

// Source is one place logs are read from.
type Source interface {
	// Poll gives the entries that came after cursor, oldest first, and the
	// cursor to pass next time. An empty cursor starts a little back in time.
	Poll(ctx context.Context, cursor string) (entries []logs.Entry, next string, err error)
	// Search gives the entries matching q, oldest first, at most q.Limit
	// of them. more says there were more than it gave.
	Search(ctx context.Context, q Query) (entries []logs.Entry, more bool, err error)
}

// More is a source that can say its last poll did not reach the end of
// what there was to read: there is more, and it is worth reading at once.
type More interface{ More() bool }

// ReadTo is a source that can say how far its last poll read: all that
// was logged before the time it gives. Zero when that is not known.
type ReadTo interface{ ReadTo() time.Time }

// Gap is a source that can say where its last poll started, and whether
// that was somewhere else than at the cursor it was given: what was
// logged between the two is not read, and may be lost.
type Gap interface {
	Gap() (start time.Time, gap bool)
}

// Bare says whether a Loki address is only where Loki is: with no ? and
// no #, written out or empty, after which a token may stand.
func Bare(address string) bool { return !strings.ContainsAny(address, "?#") }

// Lag says how far behind a source's cursor is: for Loki the time from
// it to now, for a file the bytes not yet read. Zero when it cannot be
// told.
func Lag(cfg Config, cursor string) (behind time.Duration, unread int64) {
	switch cfg.Kind {
	case "loki":
		if ns, err := strconv.ParseInt(cursor, 10, 64); err == nil && ns > 0 {
			behind = max(0, time.Since(time.Unix(0, ns))-lokiDelay)
		}
	case "file":
		at, was, marked := strings.Cut(cursor, ":")
		off, err := strconv.ParseInt(at, 10, 64)
		if err != nil || off < 0 {
			break // never read, or no cursor: the file is not opened to say so
		}
		if fh, oerr := cfg.open(); oerr == nil {
			if st, serr := fh.Stat(); serr == nil {
				// As a poll sees it: a file shorter than the offset, or
				// with another mark for it, is another file put in this
				// one's place, and all of it is unread.
				if off > st.Size() {
					off = 0
				} else if marked && off > 0 {
					if m, merr := mark(fh, st, off); merr != nil || m != was {
						off = 0
					}
				}
				unread = max(0, st.Size()-off)
			}
			fh.Close()
		}
	}
	return behind, unread
}

// New makes the source cfg describes.
func New(cfg Config) (Source, error) {
	switch cfg.Kind {
	case "loki":
		return newLoki(cfg)
	case "file":
		if cfg.URL == "" {
			return nil, fmt.Errorf("file source requires a path")
		}
		return &file{cfg: cfg}, nil
	}
	return nil, fmt.Errorf("unknown source type %q", cfg.Kind)
}

// Now gives the cursor that reads cfg from the present on: what is
// there and not read is passed over.
func Now(cfg Config) (string, error) {
	switch cfg.Kind {
	case "loki":
		return strconv.FormatInt(time.Now().Add(-lokiDelay).UnixNano(), 10), nil
	case "file":
		// As a poll leaves it: the offset with the mark of the file it
		// is in, so that a file put in this one's place is read from
		// its start.
		fh, err := cfg.open()
		if err != nil {
			return "", err
		}
		defer fh.Close()
		st, err := fh.Stat()
		if err != nil {
			return "", err
		}
		if st.Size() == 0 {
			m, err := markStart(fh, st)
			return "0:" + m, err
		}
		m, err := mark(fh, st, st.Size())
		if err != nil {
			return "", err
		}
		return strconv.FormatInt(st.Size(), 10) + ":" + m, nil
	}
	return "", fmt.Errorf("unknown source type %q", cfg.Kind)
}

// NotBefore gives, for a cursor further back than limit, the cursor
// that is limit back, and says that it moved it. Only a source read by
// time has one: Loki. No limit, or a cursor that is none, moves nothing.
func NotBefore(cfg Config, cursor string, limit time.Duration) (string, bool) {
	if cfg.Kind != "loki" || limit <= 0 {
		return cursor, false
	}
	ns, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || ns <= 0 {
		return cursor, false
	}
	if earliest := time.Now().Add(-limit); time.Unix(0, ns).Before(earliest) {
		return strconv.FormatInt(earliest.UnixNano(), 10), true
	}
	return cursor, false
}
