package source

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loggmaster/internal/logs"
)

const (
	// fileFirstRead is how much of a file's end the first poll reads.
	fileFirstRead = 1 << 20
	// fileMaxRead is the most one poll or search reads.
	fileMaxRead = 32 << 20
)

type file struct{ cfg Config }

// Poll reads from the byte offset in cursor. A file shorter than the
// offset was rotated, and is read from its start.
func (f *file) Poll(ctx context.Context, cursor string) ([]logs.Entry, string, error) {
	fh, err := os.Open(f.cfg.URL)
	if err != nil {
		return nil, cursor, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, cursor, err
	}
	off, err := strconv.ParseInt(cursor, 10, 64)
	skip := false
	switch {
	case err != nil:
		off = max(0, st.Size()-fileFirstRead)
		skip = off > 0
	case off > st.Size():
		off = 0
	}
	entries, n, err := f.read(fh, off, skip)
	if err != nil {
		return nil, cursor, err
	}
	return entries, strconv.FormatInt(off+n, 10), nil
}

func (f *file) Search(ctx context.Context, q Query) ([]logs.Entry, bool, error) {
	fh, err := os.Open(f.cfg.URL)
	if err != nil {
		return nil, false, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, false, err
	}
	off := max(0, st.Size()-fileMaxRead)
	all, _, err := f.read(fh, off, off > 0)
	if err != nil {
		return nil, false, err
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 1000
	}
	var out []logs.Entry
	for _, e := range all {
		if e.Time.Before(q.From) || !e.Time.Before(q.To) {
			continue
		}
		if q.Contains != "" && !strings.Contains(e.Line, q.Contains) {
			continue
		}
		if len(out) == limit {
			return out, true, nil
		}
		out = append(out, e)
	}
	return out, false, nil
}

var reLineTS = regexp.MustCompile(`^\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)`)

// read gives the whole lines from off on, and how many bytes they took. A
// line not yet ended is left out, and with skipFirst the first one, for an
// offset that may stand in the middle of a line.
func (f *file) read(fh *os.File, off int64, skipFirst bool) ([]logs.Entry, int64, error) {
	if _, err := fh.Seek(off, io.SeekStart); err != nil {
		return nil, 0, err
	}
	r := bufio.NewReaderSize(io.LimitReader(fh, fileMaxRead), 1<<16)
	var (
		out  []logs.Entry
		n    int64
		last = time.Now()
	)
	for first := true; ; first = false {
		line, err := r.ReadString('\n')
		if err != nil { // no newline: an unfinished line, read next time
			if err == io.EOF {
				return out, n, nil
			}
			return nil, 0, err
		}
		n += int64(len(line))
		if first && skipFirst { // the tail of a line the offset cut in two
			continue
		}
		line = strings.TrimRight(line, "\r\n")
		if t, ok := lineTime(line); ok {
			last = t
		}
		out = append(out, logs.Entry{Time: last, Line: line, Stream: f.cfg.URL, Service: f.cfg.ServiceLabel})
	}
}

func lineTime(line string) (time.Time, bool) {
	if strings.HasPrefix(line, "{") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			for _, k := range []string{"time", "ts", "timestamp", "@timestamp"} {
				switch v := m[k].(type) {
				case string:
					if t, ok := parseTime(v); ok {
						return t, true
					}
				case float64: // seconds, or milliseconds
					if v > 1e12 {
						return time.UnixMilli(int64(v)), true
					}
					return time.Unix(int64(v), 0), true
				}
			}
		}
		return time.Time{}, false
	}
	if m := reLineTS.FindStringSubmatch(line); m != nil {
		return parseTime(m[1])
	}
	return time.Time{}, false
}

func parseTime(s string) (time.Time, bool) {
	s = strings.Replace(strings.Replace(s, ",", ".", 1), " ", "T", 1)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
