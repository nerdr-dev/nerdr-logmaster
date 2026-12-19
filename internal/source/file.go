package source

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// fileHead is how much of a file's start tells it from the one that
// takes its place at a rotation.
const fileHead = 256

// head gives a hash of the first n bytes of fh.
func head(fh *os.File, n int64) (string, error) {
	buf := make([]byte, n)
	if _, err := fh.ReadAt(buf, 0); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8]), nil
}

// Poll reads from the byte offset in cursor, which also holds what the
// file started with when the offset was taken: "offset:n:hash of the
// first n bytes". A file shorter than the offset, or starting with
// something else, is another file, put in its place by a rotation, and is
// read from its start.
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
	parts := strings.Split(cursor, ":")
	off, err := strconv.ParseInt(parts[0], 10, 64)
	skip := false
	switch {
	case err != nil || off < 0:
		off = max(0, st.Size()-fileFirstRead)
		skip = off > 0
	case off > st.Size():
		off = 0
	case len(parts) == 3:
		n, _ := strconv.ParseInt(parts[1], 10, 64)
		if n > 0 && n <= off {
			if h, err := head(fh, n); err != nil || h != parts[2] {
				off = 0
			}
		}
	}
	entries, n, err := f.read(fh, off, skip)
	if err != nil {
		return nil, cursor, err
	}
	off += n
	next := strconv.FormatInt(off, 10)
	if hn := min(off, fileHead); hn > 0 {
		h, err := head(fh, hn)
		if err != nil {
			return nil, cursor, err
		}
		next += ":" + strconv.FormatInt(hn, 10) + ":" + h
	}
	return entries, next, nil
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
