package nerdr

import (
	"context"
	"testing"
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
