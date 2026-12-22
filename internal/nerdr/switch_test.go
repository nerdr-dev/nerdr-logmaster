package nerdr

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// With no folder it is not set up and asks no one; with one it is, and
// goes back to none when the folder is taken away.
func TestSwitchFolder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewSwitch(ctx, "/no/such/nerdr")
	if ok, _ := s.Status(); s.Set() || ok || s.Call(ctx, "state", nil, nil) == nil {
		t.Fatal("with no folder it is set up")
	}
	s.SetFolder("/tmp/a")
	first := s.now()
	s.SetFolder("/tmp/a")
	if !s.Set() || s.Folder() != "/tmp/a" || s.now() != first {
		t.Fatal("the same folder again made another connection")
	}
	s.SetFolder("/tmp/b")
	if s.now() == first || s.Folder() != "/tmp/b" {
		t.Fatal("another folder kept the connection there was")
	}
	s.SetFolder("")
	if s.Set() || s.now() != nil {
		t.Fatal("with the folder taken away it is still set up")
	}
}

// Once the first try is awaited, the status tells of nerdr itself: that
// it is connected, or why it is not, and never that nothing was tried.
func TestSwitchAwaitTried(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bin := filepath.Join(t.TempDir(), "nerdr")
	script := "#!/bin/sh\nsleep 0.2\n[ \"$2\" = /good ] || { echo no nerdr there >&2; exit 1; }\necho '{\"api\":1}'\nread line\necho '{\"id\":1,\"result\":{}}'\ncat >/dev/null\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewSwitch(ctx, bin)
	s.AwaitTried(ctx) // no folder: nothing to wait for
	s.SetFolder("/bad")
	s.AwaitTried(ctx)
	if ok, why := s.Status(); ok || why != "no nerdr there" {
		t.Fatalf("a folder with no nerdr: %v, %q", ok, why)
	}
	s.SetFolder("/good")
	s.AwaitTried(ctx)
	if ok, why := s.Status(); !ok {
		t.Fatalf("not connected after the first try: %q", why)
	}
	if ctx.Err() != nil {
		t.Fatal("the wait ended by the time, not by the try")
	}
}

// A folder changed while its first try is awaited: the wait goes on for
// the new one, and does not end with the try that was cut short.
func TestSwitchAwaitTriedFollowsFolder(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bin := filepath.Join(t.TempDir(), "nerdr")
	script := "#!/bin/sh\n[ \"$2\" = /slow ] && exec sleep 30\nsleep 0.5\necho '{\"api\":1}'\nread line\necho '{\"id\":1,\"result\":{}}'\ncat >/dev/null\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewSwitch(ctx, bin)
	s.SetFolder("/slow")
	done := make(chan struct{})
	go func() {
		s.AwaitTried(ctx)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the wait ended before anything was tried")
	case <-time.After(200 * time.Millisecond):
	}
	s.SetFolder("/good")
	<-done
	if ok, why := s.Status(); !ok || ctx.Err() != nil {
		t.Fatalf("the wait ended before the new folder was tried: %q, %v", why, ctx.Err())
	}
}
