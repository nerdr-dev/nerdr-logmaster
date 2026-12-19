package source

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"loggmaster/internal/logs"
)

// fileFirstRead is how much of a file's end the first poll reads.
const fileFirstRead = 1 << 20

// fileMaxRead is the most one poll or search reads.
var fileMaxRead int64 = 32 << 20

type file struct{ cfg Config }

// fileEdge is how much of a file's start, and of what stands just before
// the offset, tells it from a file that takes its place at a rotation.
const fileEdge = 256

// mark says which file an offset is in: a hash of the file's first bytes
// and of those just before off, and the file's identity where the system
// gives one. A file put in the old one's place differs in one of them,
// even when it is longer and starts with the same header.
func mark(fh *os.File, st os.FileInfo, off int64) (string, error) {
	n := min(off, fileEdge)
	buf := make([]byte, 2*n)
	if _, err := fh.ReadAt(buf[:n], 0); err != nil {
		return "", err
	}
	if _, err := fh.ReadAt(buf[n:], off-n); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8]) + "/" + fileID(st), nil
}

// Poll reads from the byte offset in cursor, "offset:mark". A file that
// is shorter than the offset, or whose mark for it is another, is another
// file, put in the old one's place by a rotation, and is read from its
// start.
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
	at, was, marked := strings.Cut(cursor, ":")
	off, err := strconv.ParseInt(at, 10, 64)
	skip := false
	switch {
	case err != nil || off < 0:
		off = max(0, st.Size()-fileFirstRead)
		skip = off > 0
	case off > st.Size():
		off = 0
	case marked && off > 0:
		if m, err := mark(fh, st, off); err != nil || m != was {
			off = 0
		}
	}
	entries, n, err := f.read(fh, off, skip)
	if err != nil {
		return nil, cursor, err
	}
	off += n
	next := strconv.FormatInt(off, 10)
	if off > 0 {
		m, err := mark(fh, st, off)
		if err != nil {
			return nil, cursor, err
		}
		next += ":" + m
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
		if err != nil && err != io.EOF {
			return nil, 0, err
		}
		if err != nil { // no newline
			if n > 0 || int64(len(line)) < fileMaxRead {
				return out, n, nil // an unfinished line, or the most read at a time: read on from it next time
			}
			// One line, longer than is read at a time: waiting for its end
			// would be waiting for ever, with nothing after it read. Pass
			// it, and say so where errors are seen.
			long, ended, err := toLineEnd(fh)
			if err != nil || !ended {
				return out, 0, err // still being written
			}
			n = int64(len(line)) + long
			return append(out, logs.Entry{Time: time.Now(), Stream: f.cfg.URL, Service: f.cfg.ServiceLabel, Level: "error",
				Line: fmt.Sprintf("loggmaster: skipped a line of %d bytes in %s: longer than the %d bytes read at a time", n, f.cfg.URL, fileMaxRead)}), n, nil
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

// toLineEnd reads fh to the end of the line it stands in, and gives how
// many bytes that was, the newline included; ended is false when the file
// ended first.
func toLineEnd(fh *os.File) (n int64, ended bool, err error) {
	r := bufio.NewReaderSize(fh, 1<<16)
	for {
		part, err := r.ReadSlice('\n')
		n += int64(len(part))
		switch err {
		case nil:
			return n, true, nil
		case bufio.ErrBufferFull:
		case io.EOF:
			return n, false, nil
		default:
			return n, false, err
		}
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
