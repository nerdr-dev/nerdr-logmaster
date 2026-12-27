package source

import (
	"bufio"
	"bytes"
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

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
)

// fileFirstRead is how much of a file's end the first poll reads.
const fileFirstRead = 1 << 20

// fileMaxRead is the most one poll or search reads.
var fileMaxRead int64 = 32 << 20

type file struct {
	cfg    Config
	more   bool
	readTo time.Time
	start  time.Time
	gap    bool
}

func (f *file) More() bool { return f.more }

func (f *file) Gap() (time.Time, bool) { return f.start, f.gap }

func (f *file) ReadTo() time.Time { return f.readTo }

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

// markStart is the mark of an offset at a file's start, where no line has
// been read to know the file by: its identity, and of an empty file when
// it was last written, or cut. One with a line begun and not ended has the
// first bytes of that, up to fileEdge, and how many they are.
func markStart(fh *os.File, st os.FileInfo) (string, error) {
	id, err := mark(fh, st, 0)
	if err != nil {
		return "", err
	}
	if st.Size() == 0 {
		return id + "@" + strconv.FormatInt(st.ModTime().UnixNano(), 10), nil
	}
	n := min(st.Size(), fileEdge)
	begun, err := begins(fh, n)
	return id + "#" + strconv.FormatInt(n, 10) + "#" + begun, err
}

// begins is a hash of a file's first n bytes.
func begins(fh *os.File, n int64) (string, error) {
	buf := make([]byte, n)
	if _, err := fh.ReadAt(buf, 0); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:8]), nil
}

// sameStart says whether the file is the one markStart gave was for, with
// nothing done to it but written on.
func sameStart(fh *os.File, st os.FileInfo, was string) bool {
	id, err := mark(fh, st, 0)
	if err != nil {
		return false
	}
	if _, empty := strings.CutPrefix(was, id+"@"); empty {
		if st.Size() > 0 {
			return true
		}
		now, err := markStart(fh, st)
		return err == nil && now == was
	}
	rest, ok := strings.CutPrefix(was, id+"#")
	size, begun, _ := strings.Cut(rest, "#")
	n, err := strconv.ParseInt(size, 10, 64)
	if !ok || err != nil || n <= 0 || n > fileEdge || n > st.Size() {
		return false
	}
	now, err := begins(fh, n)
	return err == nil && now == begun
}

// Poll reads from the byte offset in cursor, "offset:mark". A file that
// is shorter than the offset, or whose mark for it is another, is another
// file, put in the old one's place by a rotation, and is read from its
// start.
func (f *file) Poll(ctx context.Context, cursor string) ([]logs.Entry, string, error) {
	f.readTo, f.gap = time.Time{}, false
	began := time.Now()
	fh, err := f.cfg.open()
	if err != nil {
		return nil, cursor, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, cursor, err
	}
	// What is lost of a file that is gone was written before now.
	f.start = time.Now()
	at, was, marked := strings.Cut(cursor, ":")
	off, err := strconv.ParseInt(at, 10, 64)
	skip := false
	switch {
	case err != nil || off < 0:
		off = max(0, st.Size()-fileFirstRead)
		skip, f.gap = off > 0, true
	case off > st.Size():
		off, f.gap = 0, true // another file, or cut: how the old one ended is not read
	case !marked:
		f.gap = true // which file it is an offset in is not known
	case off == 0:
		// Nothing was read of the file, and it may be gone with all that
		// was written to it since.
		f.gap = !sameStart(fh, st, was)
	default:
		if m, err := mark(fh, st, off); err != nil || m != was {
			off, f.gap = 0, true
		}
	}
	from := off
	// Taken before the lines are read: a file cut and written anew while
	// they are is then seen to be another by the next poll.
	start, startErr := markStart(fh, st)
	// Any offset may stand inside a line: one kept from a poll that began
	// inside a line not yet ended does. read sees which by the byte before.
	skip = off > 0
	entries, n, tail, err := f.read(fh, off, skip)
	if err != nil {
		return nil, cursor, err
	}
	if afterRead != nil {
		afterRead()
	}
	off += n
	// More than a line or two is left: the most read at a time was read.
	f.more = n > 0 && st.Size()-off > 1<<16
	next := strconv.FormatInt(off, 10)
	if off > 0 {
		m, err := mark(fh, st, off)
		// The mark is read from the file after the lines were, and the
		// file may have been cut and written anew in between (logrotate's
		// copytruncate): a mark of the new file must not go with an
		// offset in the old. So what the lines ended in must still stand
		// before the offset, and the file must still be the one that was
		// read on from; if not, the next poll reads from the start.
		same := err == nil && (len(tail) == 0 || stands(fh, off, tail))
		// Nothing read leaves no tail to look for: then the mark itself
		// must be the one the poll came with.
		if same && from > 0 && marked {
			old := m
			if off != from {
				old, err = mark(fh, st, from)
			}
			same = err == nil && old == was
		}
		if !same {
			f.start, f.gap = time.Now(), true
			return entries, "0", nil
		}
		next += ":" + m
	} else if startErr == nil {
		next += ":" + start
	}
	// Read whole, to where it ended as it was opened: with a line there
	// not yet ended, what that says is still to be read.
	if off >= st.Size() {
		f.readTo = began
	}
	return entries, next, nil
}

// afterRead, when set, is called between reading the lines and marking
// the offset: for tests.
var afterRead func()

// stands says whether tail is what the file holds just before off.
func stands(fh *os.File, off int64, tail []byte) bool {
	buf := make([]byte, len(tail))
	_, err := fh.ReadAt(buf, off-int64(len(tail)))
	return err == nil && bytes.Equal(buf, tail)
}

func (f *file) Search(ctx context.Context, q Query) ([]logs.Entry, bool, error) {
	fh, err := f.cfg.open()
	if err != nil {
		return nil, false, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, false, err
	}
	off := max(0, st.Size()-fileMaxRead)
	all, _, _, err := f.read(fh, off, off > 0)
	if err != nil {
		return nil, false, err
	}
	// Only the file's end is read: lines of the time asked for may stand
	// before it, unread. That is more than was given, hits or not.
	unread := off > 0 && (len(all) == 0 || q.From.Before(all[0].Time))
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
	return out, unread, nil
}

var reLineTS = regexp.MustCompile(`^\[?(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?)`)

// read gives the whole lines from off on, how many bytes they took, and
// the last of those bytes, up to fileEdge of them. A line not yet ended
// is left out, and with skipFirst the first one, for an offset that may
// stand in the middle of a line.
func (f *file) read(fh *os.File, off int64, skipFirst bool) (out []logs.Entry, n int64, tail []byte, err error) {
	// An offset just behind a line's end cut no line in two: the first
	// line from it is whole, and read.
	if skipFirst && off > 0 && stands(fh, off, []byte("\n")) {
		skipFirst = false
	}
	if _, err := fh.Seek(off, io.SeekStart); err != nil {
		return nil, 0, nil, err
	}
	r := bufio.NewReaderSize(io.LimitReader(fh, fileMaxRead), 1<<16)
	last := time.Now()
	for first := true; ; first = false {
		line, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return nil, 0, nil, err
		}
		if err != nil { // no newline
			if n > 0 || int64(len(line)) < fileMaxRead {
				return out, n, tail, nil // an unfinished line, or the most read at a time: read on from it next time
			}
			// One line, longer than is read at a time: waiting for its end
			// would be waiting for ever, with nothing after it read. Pass
			// it, and say so where errors are seen.
			long, ended, err := toLineEnd(fh)
			if err != nil || !ended {
				return out, 0, nil, err // still being written
			}
			n = int64(len(line)) + long
			return append(out, logs.Entry{Time: time.Now(), Stream: f.cfg.URL, Service: f.cfg.ServiceLabel, Level: "error",
				Line: fmt.Sprintf("logmaster: skipped a %d-byte line in %s (exceeds %d-byte read limit)", n, f.cfg.URL, fileMaxRead)}), n, nil, nil
		}
		n += int64(len(line))
		if tail = append(tail, line...); len(tail) > fileEdge {
			tail = tail[len(tail)-fileEdge:]
		}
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
