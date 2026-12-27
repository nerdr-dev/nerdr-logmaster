package source

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The token goes to the server named and no further: an answer that
// sends the request on is not followed.
func TestLokiFollowsNoRedirect(t *testing.T) {
	var got atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("the token was sent on to another server")
		}
		w.Write([]byte(`{"data":{"result":[]}}`))
	}))
	defer other.Close()
	named := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	defer named.Close()
	t.Setenv("LOGMASTER_TEST_TOKEN", "s3cret")
	src, err := New(Config{Kind: "loki", URL: named.URL, Query: `{app="x"}`, TokenEnv: "LOGMASTER_TEST_TOKEN"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.Search(context.Background(), Query{From: time.Now().Add(-time.Hour), To: time.Now(), Limit: 10}); err == nil || !strings.Contains(err.Error(), "not followed") {
		t.Fatalf("a server that sends the request on: %v", err)
	}
	if _, _, err := src.Poll(context.Background(), ""); err == nil {
		t.Fatal("a poll was sent on")
	}
	if got.Load() != 0 {
		t.Fatalf("the other server was asked %d times", got.Load())
	}
}

// The place "now" in a file is one a poll takes as its own: with the
// mark of the file, so that a file put in its place is read from the start.
func TestNowInAFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	stamp := time.Now().Format("2006-01-02T15:04:05")
	os.WriteFile(p, []byte(stamp+" ERROR old one\n"+stamp+" ERROR old two\n"), 0o600)
	cfg := Config{Kind: "file", URL: p}
	at, err := Now(cfg)
	if err != nil || !strings.Contains(at, ":") {
		t.Fatalf("now: %q, %v", at, err)
	}
	src, _ := New(cfg)
	if entries, next, err := src.Poll(context.Background(), at); err != nil || len(entries) != 0 || next != at {
		t.Fatalf("nothing new: %d entries, %q, %v", len(entries), next, err)
	}
	// Another file in its place, as long and longer: read from its start.
	os.Remove(p)
	os.WriteFile(p, []byte(stamp+" ERROR new one, in a file that took the place\n"+stamp+" ERROR new two\n"), 0o600)
	entries, _, err := src.Poll(context.Background(), at)
	if err != nil || len(entries) != 2 {
		t.Fatalf("a file in its place: %d entries, %v", len(entries), err)
	}
	// An empty file is read from its start.
	os.WriteFile(p, nil, 0o600)
	at, err = Now(cfg)
	if err != nil || !strings.HasPrefix(at, "0:") {
		t.Fatalf("now in an empty file: %q, %v", at, err)
	}
	// And known again as the same one: nothing was lost of it.
	if _, next, err := src.Poll(context.Background(), at); err != nil || next != at {
		t.Fatalf("an empty file, untouched: %q after %q, %v", next, at, err)
	}
	if _, gap := src.(Gap).Gap(); gap {
		t.Fatal("an empty file, untouched, is called another")
	}
}

// A pipe put in the file's place holds nothing up: it is opened without
// waiting, seen to be no file, and refused. So within a folder the
// source is held to, and with none.
func TestAPipeInTheFilesPlace(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "app.log")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skip("no pipes here:", err)
	}
	for _, cfg := range []Config{{Kind: "file", URL: p}, {Kind: "file", URL: p, Dirs: []string{dir}}} {
		done := make(chan error, 1)
		go func() {
			src, _ := New(cfg)
			_, _, err := src.Poll(context.Background(), "")
			if err == nil {
				err = cfg.Readable()
			}
			if _, unread := Lag(cfg, "0"); unread != 0 {
				t.Error("a pipe has a size")
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "not a regular file") {
				t.Fatalf("a pipe was read: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("opening a pipe waited for one to write to it")
		}
	}
	// A file is read as before.
	os.Remove(p)
	os.WriteFile(p, []byte(time.Now().Format("2006-01-02T15:04:05")+" ERROR boom\n"), 0o600)
	src, _ := New(Config{Kind: "file", URL: p, Dirs: []string{dir}})
	if entries, _, err := src.Poll(context.Background(), "0"); err != nil || len(entries) != 1 {
		t.Fatalf("a file: %d entries, %v", len(entries), err)
	}
}

// Of a file source never read, how far behind it is opens no file.
func TestLagOfAFileNeverRead(t *testing.T) {
	before, _ := os.ReadDir("/proc/self/fd")
	for i := 0; i < 50; i++ {
		Lag(Config{Kind: "file", URL: "/proc/self/status", Dirs: []string{"*"}}, "")
		if _, unread := Lag(Config{Kind: "file", URL: "/proc/self/status", Dirs: []string{"*"}}, "-1"); unread != 0 {
			t.Fatalf("with a cursor before the file's start, %d bytes are unread", unread)
		}
	}
	if after, _ := os.ReadDir("/proc/self/fd"); len(after) > len(before)+5 {
		t.Fatalf("%d files open before, %d after", len(before), len(after))
	}
}

// A file put in the place of the one read is all unread: one shorter
// than the offset, and one longer with another mark.
func TestLagAfterRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	cfg := Config{Kind: "file", URL: path, Dirs: []string{"*"}}
	os.WriteFile(path, []byte(strings.Repeat("first file line\n", 100)), 0o600)
	cursor, err := Now(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, unread := Lag(cfg, cursor); unread != 0 {
		t.Fatalf("read to its end, %d bytes are unread", unread)
	}
	os.WriteFile(path, []byte("short\n"), 0o600)
	if _, unread := Lag(cfg, cursor); unread != 6 {
		t.Fatalf("of a shorter file in its place, %d bytes are unread", unread)
	}
	long := strings.Repeat("another file's line\n", 200)
	os.WriteFile(path, []byte(long), 0o600)
	if _, unread := Lag(cfg, cursor); unread != int64(len(long)) {
		t.Fatalf("of a longer file in its place, %d of %d bytes are unread", unread, len(long))
	}
}
