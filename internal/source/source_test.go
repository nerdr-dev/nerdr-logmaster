package source

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLokiPollAndSearch(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var got []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		got = append(got, map[string]string{"query": q.Get("query"), "start": q.Get("start"), "end": q.Get("end"), "auth": r.Header.Get("Authorization"), "org": r.Header.Get("X-Scope-OrgID")})
		ts := strconv.FormatInt(now.Add(-time.Minute).UnixNano(), 10)
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resultType": "streams", "result": []any{
			map[string]any{"stream": map[string]string{"app": "api", "level": "error"}, "values": [][]string{{ts, "boom 1"}}},
		}}})
	}))
	defer srv.Close()
	t.Setenv("LOKI_TOKEN_TEST", "tok")
	l, err := newLoki(Config{Kind: "loki", URL: srv.URL + "/", Query: `{app="api"}`, TokenEnv: "LOKI_TOKEN_TEST", Tenant: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	l.now = func() time.Time { return now }

	entries, next, err := l.Poll(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Service != "api" || entries[0].Level != "error" || entries[0].Line != "boom 1" {
		t.Fatalf("entries: %+v", entries)
	}
	wantNext := strconv.FormatInt(now.Add(-lokiDelay).UnixNano(), 10)
	if next != wantNext || got[0]["end"] != wantNext || got[0]["auth"] != "Bearer tok" || got[0]["org"] != "acme" {
		t.Errorf("next %s want %s; request %v", next, wantNext, got[0])
	}
	if _, _, err := l.Poll(context.Background(), next); err != nil || len(got) != 1 {
		t.Errorf("a poll with nothing new should not ask Loki: %v, %d requests", err, len(got))
	}
	if _, _, err := l.Search(context.Background(), Query{From: now.Add(-time.Hour), To: now, Contains: `say "hi"`}); err != nil {
		t.Fatal(err)
	}
	if want := `{app="api"} |= "say \"hi\""`; got[1]["query"] != want {
		t.Errorf("search query %q, want %q", got[1]["query"], want)
	}
}

func TestFilePollFollowsAndSurvivesRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	write := func(s string, flag int) {
		f, err := os.OpenFile(p, flag|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	write("2026-12-19T10:00:00Z ERROR one\n2026-12-19T10:00:01Z ERROR two\nhalf", os.O_TRUNC)
	src, _ := New(Config{Kind: "file", URL: p, ServiceLabel: "app"})
	ctx := context.Background()

	es, cur, err := src.Poll(ctx, "")
	if err != nil || len(es) != 2 || es[1].Service != "app" || es[0].Time.UTC().Hour() != 10 {
		t.Fatalf("first poll: %v %+v", err, es)
	}
	write(" line\n", os.O_APPEND)
	es, cur, _ = src.Poll(ctx, cur)
	if len(es) != 1 || es[0].Line != "half line" {
		t.Fatalf("second poll: %+v", es)
	}
	write("2026-12-19T11:00:00Z ERROR fresh\n", os.O_TRUNC)
	es, _, _ = src.Poll(ctx, cur)
	if len(es) != 1 || es[0].Line != "2026-12-19T11:00:00Z ERROR fresh" {
		t.Fatalf("after rotation: %+v", es)
	}
	found, more, _ := src.Search(ctx, Query{From: time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC), To: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), Contains: "fresh"})
	if len(found) != 1 || more {
		t.Fatalf("search: %+v, more %v", found, more)
	}
	write("2026-12-19T11:00:01Z ERROR fresh too\n", os.O_APPEND)
	found, more, _ = src.Search(ctx, Query{From: time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC), To: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC), Limit: 1})
	if len(found) != 1 || !more {
		t.Fatalf("search past its limit: %+v, more %v", found, more)
	}
}

// fakeLoki answers range queries as Loki does: the first limit lines of
// the range, with no promise of which when several share a timestamp.
func fakeLoki(t *testing.T, lines [][2]string) *loki {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("start"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("end"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		var result []any
		for i, l := range lines {
			ts, _ := strconv.ParseInt(l[0], 10, 64)
			if ts < start || ts >= end || len(result) == limit {
				continue
			}
			// A stream each, as lines of several containers are.
			result = append(result, map[string]any{"stream": map[string]string{"app": "api", "pod": strconv.Itoa(i)}, "values": [][]string{l[:]}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resultType": "streams", "result": result}})
	}))
	t.Cleanup(srv.Close)
	l, err := newLoki(Config{Kind: "loki", URL: srv.URL, Query: `{app="api"}`})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLokiSharedTimestampAcrossPages(t *testing.T) {
	defer func(n int) { lokiPage = n }(lokiPage)
	lokiPage = 2
	now := time.Unix(1_800_000_000, 0)
	at := func(d time.Duration) string { return strconv.FormatInt(now.Add(-time.Minute+d).UnixNano(), 10) }
	// Three lines share the timestamp the first page of two ends in.
	l := fakeLoki(t, [][2]string{{at(0), "a"}, {at(5), "b"}, {at(5), "c"}, {at(5), "d"}, {at(9), "e"}})
	l.now = func() time.Time { return now }

	entries, next, err := l.Poll(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, e := range entries {
		got += e.Line
	}
	if got != "abcde" {
		t.Fatalf("read %q, want abcde", got)
	}
	if more, _, _ := l.Poll(context.Background(), next); len(more) != 0 {
		t.Fatalf("read again: %+v", more)
	}

	// A search cut by its limit says so, and loses none of the instant it ends in.
	found, more, err := l.Search(context.Background(), Query{From: now.Add(-time.Hour), To: now, Limit: 2})
	if err != nil || len(found) != 2 || !more {
		t.Fatalf("search: %d entries, more %v, %v", len(found), more, err)
	}
}

// A rotation may leave a new file that is already longer than what was
// read of the old one: it is read from its start all the same.
func TestFileRotatedToALongerFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	src, _ := New(Config{Kind: "file", URL: p})
	ctx := context.Background()
	os.WriteFile(p, []byte("2026-12-19T10:00:00Z ERROR old one\n"), 0o644)
	es, cur, err := src.Poll(ctx, "")
	if err != nil || len(es) != 1 {
		t.Fatalf("first poll: %v %+v", err, es)
	}
	// Nothing new, and more of the same file: read on from where it was.
	if es, cur, _ = src.Poll(ctx, cur); len(es) != 0 {
		t.Fatalf("read again: %+v", es)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("2026-12-19T10:00:01Z ERROR old two\n")
	f.Close()
	if es, cur, _ = src.Poll(ctx, cur); len(es) != 1 || !strings.Contains(es[0].Line, "old two") {
		t.Fatalf("appended line: %+v", es)
	}
	os.WriteFile(p, []byte("2026-12-20T00:00:00Z ERROR new one\n2026-12-20T00:00:01Z ERROR new two\n2026-12-20T00:00:02Z ERROR new three\n"), 0o644)
	if es, _, _ = src.Poll(ctx, cur); len(es) != 3 || !strings.Contains(es[0].Line, "new one") {
		t.Fatalf("after a rotation to a longer file: %+v", es)
	}
}

// A file that takes the old one's place may be longer, and start with
// the same header: it is another file all the same.
func TestFileRotatedBehindTheSameHeader(t *testing.T) {
	header := strings.Repeat("# service log, format v1 ..............................\n", 8) // well over 256 bytes
	for _, how := range []string{"written over", "renamed in"} {
		p := filepath.Join(t.TempDir(), "app.log")
		src, _ := New(Config{Kind: "file", URL: p})
		ctx := context.Background()
		os.WriteFile(p, []byte(header+"2026-12-19T10:00:00Z ERROR old one\n"), 0o644)
		_, cur, err := src.Poll(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		fresh := header + "2026-12-20T00:00:00Z ERROR new one\n2026-12-20T00:00:01Z ERROR new two\n"
		if how == "renamed in" {
			// The same bytes up to the old offset even: only the file is another.
			fresh = header + "2026-12-19T10:00:00Z ERROR old one\n2026-12-20T00:00:01Z ERROR new two\n"
			os.WriteFile(p+".new", []byte(fresh), 0o644)
			os.Rename(p+".new", p)
		} else {
			os.WriteFile(p, []byte(fresh), 0o644)
		}
		es, _, err := src.Poll(ctx, cur)
		if err != nil || len(es) != 10 {
			t.Errorf("%s: %d lines read, want the whole new file (10): %v", how, len(es), err)
		}
	}
}

// A line longer than is read at a time is passed, and said to be: what
// comes after it is read.
func TestFileOverlongLine(t *testing.T) {
	defer func(n int64) { fileMaxRead = n }(fileMaxRead)
	fileMaxRead = 1000
	p := filepath.Join(t.TempDir(), "app.log")
	src, _ := New(Config{Kind: "file", URL: p})
	ctx := context.Background()
	os.WriteFile(p, []byte("2026-12-19T10:00:00Z ERROR first\n"), 0o644)
	_, cur, _ := src.Poll(ctx, "")

	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(strings.Repeat("x", 5000))
	f.Close()
	if es, next, err := src.Poll(ctx, cur); err != nil || len(es) != 0 || next != cur {
		t.Fatalf("a long line still being written: %d entries, cursor %s → %s, %v", len(es), cur, next, err)
	}
	f, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("\n2026-12-19T10:00:05Z ERROR after the long one\n")
	f.Close()
	es, cur, err := src.Poll(ctx, cur)
	if err != nil || len(es) != 1 || !strings.Contains(es[0].Line, "skipped a 5001-byte line") || es[0].Level != "error" {
		t.Fatalf("the long line: %+v, %v", es, err)
	}
	if es, _, _ = src.Poll(ctx, cur); len(es) != 1 || !strings.Contains(es[0].Line, "after the long one") {
		t.Fatalf("after the long line: %+v", es)
	}
}

// The file is cut and written anew (copytruncate) between the reading of
// its lines and the marking of the offset: the mark is then the new
// file's, and must not be kept with an offset in the old.
func TestFileCutBetweenReadAndMark(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	src, _ := New(Config{Kind: "file", URL: p})
	ctx := context.Background()
	os.WriteFile(p, []byte("2026-12-19T10:00:00Z ERROR old one\n"), 0o644)
	_, cur, _ := src.Poll(ctx, "")
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("2026-12-19T10:00:01Z ERROR old two\n")
	f.Close()

	fresh := "2026-12-20T00:00:00Z ERROR new one\n2026-12-20T00:00:01Z ERROR new two\n2026-12-20T00:00:02Z ERROR new three\n2026-12-20T00:00:03Z ERROR new four\n"
	afterRead = func() {
		f, _ := os.OpenFile(p, os.O_TRUNC|os.O_WRONLY, 0o644) // the same file, as copytruncate leaves it
		f.WriteString(fresh)
		f.Close()
	}
	es, cur, err := src.Poll(ctx, cur)
	afterRead = nil
	if err != nil || len(es) != 1 || !strings.Contains(es[0].Line, "old two") {
		t.Fatalf("the poll the cut came in: %+v, %v", es, err)
	}
	if es, _, _ = src.Poll(ctx, cur); len(es) != 4 || !strings.Contains(es[0].Line, "new one") {
		t.Fatalf("the new file is not read from its start: %+v", es)
	}
}

// The same with nothing new in the old file: no line was read whose end
// could be looked for, so the mark must be the one the poll came with.
func TestFileCutWithNothingRead(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	src, _ := New(Config{Kind: "file", URL: p})
	ctx := context.Background()
	os.WriteFile(p, []byte("2026-12-19T10:00:00Z ERROR old one\n"), 0o644)
	_, cur, _ := src.Poll(ctx, "")
	afterRead = func() {
		f, _ := os.OpenFile(p, os.O_TRUNC|os.O_WRONLY, 0o644)
		f.WriteString("2026-12-20T00:00:00Z ERROR new one\n2026-12-20T00:00:01Z ERROR new two\n")
		f.Close()
	}
	es, cur, err := src.Poll(ctx, cur)
	afterRead = nil
	if err != nil || len(es) != 0 {
		t.Fatalf("the poll the cut came in: %+v, %v", es, err)
	}
	if es, _, _ = src.Poll(ctx, cur); len(es) != 2 || !strings.Contains(es[0].Line, "new one") {
		t.Fatalf("the new file is not read from its start: %+v", es)
	}
}

// A search reads the end of a large file only: lines of the time asked
// for may stand before that, and it must say so, hits or not.
func TestFileSearchSaysWhatItDidNotRead(t *testing.T) {
	defer func(n int64) { fileMaxRead = n }(fileMaxRead)
	fileMaxRead = 400
	p := filepath.Join(t.TempDir(), "app.log")
	var b strings.Builder
	b.WriteString("2026-12-19T08:00:00Z ERROR the early one\n")
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "2026-12-19T12:00:%02dZ INFO later %d\n", i, i)
	}
	os.WriteFile(p, []byte(b.String()), 0o644)
	src, _ := New(Config{Kind: "file", URL: p})
	day := func(h int) time.Time { return time.Date(2026, 12, 19, h, 0, 0, 0, time.UTC) }
	found, more, err := src.Search(context.Background(), Query{From: day(7), To: day(9)})
	if err != nil || len(found) != 0 || !more {
		t.Fatalf("a time before what was read: %d entries, more %v, %v", len(found), more, err)
	}
	// All of the time asked for is in what was read: nothing is missing.
	if found, more, _ = src.Search(context.Background(), Query{From: time.Date(2026, 12, 19, 12, 0, 25, 0, time.UTC), To: day(13)}); len(found) != 5 || more {
		t.Fatalf("a time within what was read: %d entries, more %v", len(found), more)
	}
}

// Where the read starts just behind a line's end, the first line is
// whole and is read; where it starts inside a line, that line is left.
func TestFileReadFromALineStart(t *testing.T) {
	defer func(n int64) { fileMaxRead = n }(fileMaxRead)
	whole := "2026-12-19T10:00:01Z ERROR the first whole one\n2026-12-19T10:00:02Z ERROR the second\n"
	for name, before := range map[string]string{
		"at a line's start": "2026-12-19T09:00:00Z ERROR before\n",
		"inside a line":     "2026-12-19T09:00:00Z ERROR before\n2026-12-19T09:30:00Z ERROR cut in t",
	} {
		p := filepath.Join(t.TempDir(), "app.log")
		tail := whole
		want := 2
		if name == "inside a line" {
			tail = "wo\n" + whole
		}
		os.WriteFile(p, []byte(before+tail), 0o644)
		fileMaxRead = int64(len(tail))
		src, _ := New(Config{Kind: "file", URL: p})
		es, _, err := src.Search(context.Background(), Query{From: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)})
		if err != nil || len(es) != want || !strings.Contains(es[0].Line+es[len(es)-1].Line, "the first whole one") {
			t.Errorf("%s: %d lines, want %d with the first whole one: %v %+v", name, len(es), want, err, es)
		}
	}
}

// A first poll that begins inside a long line not yet ended leaves a
// cursor inside it: what the line ends in later is not a line of its own.
func TestFileFirstPollInsideAnUnendedLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(p, []byte("2026-12-19T09:00:00Z ERROR long "+strings.Repeat("x", fileFirstRead+100)), 0o644)
	src, _ := New(Config{Kind: "file", URL: p})
	ctx := context.Background()
	es, cur, err := src.Poll(ctx, "")
	if err != nil || len(es) != 0 {
		t.Fatalf("first poll: %d lines, %v", len(es), err)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(" ERROR the end of the long one\n2026-12-19T09:00:01Z ERROR a whole one\n")
	f.Close()
	es, _, err = src.Poll(ctx, cur)
	if err != nil || len(es) != 1 || !strings.Contains(es[0].Line, "a whole one") {
		t.Fatalf("second poll: %v %d lines, want the whole one only", err, len(es))
	}
}

// With a user name the token is the password of a basic sign-in, as
// Grafana Cloud takes it; with none it is a bearer token.
func TestLokiSignIn(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		w.Write([]byte(`{"data":{"resultType":"streams","result":[]}}`))
	}))
	defer srv.Close()
	t.Setenv("LM_TEST_TOKEN", "s3cr3t")
	search := func(cfg Config) error {
		cfg.Kind, cfg.URL, cfg.Query = "loki", srv.URL, `{app="api"}`
		s, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = s.Search(context.Background(), Query{From: time.Now().Add(-time.Minute), To: time.Now()})
		return err
	}
	if err := search(Config{TokenEnv: "LM_TEST_TOKEN"}); err != nil || got != "Bearer s3cr3t" {
		t.Fatalf("bearer: %q, %v", got, err)
	}
	if err := search(Config{TokenEnv: "LM_TEST_TOKEN", User: "123456"}); err != nil || got != "Basic MTIzNDU2OnMzY3IzdA==" {
		t.Fatalf("basic: %q, %v", got, err)
	}
	for _, bad := range []Config{{User: "123456"}, {User: "a:b", TokenEnv: "LM_TEST_TOKEN"}} {
		bad.Kind, bad.URL, bad.Query = "loki", srv.URL, `{app="api"}`
		if _, err := New(bad); err == nil {
			t.Fatalf("the sign-in %+v was taken", bad)
		}
	}
}
