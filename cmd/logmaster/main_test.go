package main

import (
	"os"
	"path/filepath"
	"testing"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The database from before the rename is used only while there is none at
// the new path, and never because a path could not be looked at.
func TestDefaultDB(t *testing.T) {
	paths := func(home string) (path, old string) {
		return filepath.Join(home, ".local", "share", "logmaster", "logmaster.db"),
			filepath.Join(home, ".local", "share", "loggmaster", "loggmaster.db")
	}
	check := func(t *testing.T, home, want string) {
		t.Helper()
		got, err := defaultDB(home)
		if err != nil || got != want {
			t.Fatalf("defaultDB = %q, %v; want %q", got, err, want)
		}
	}
	t.Run("neither is there", func(t *testing.T) {
		home := t.TempDir()
		path, _ := paths(home)
		check(t, home, path)
	})
	t.Run("only the old", func(t *testing.T) {
		home := t.TempDir()
		_, old := paths(home)
		touch(t, old)
		check(t, home, old)
	})
	t.Run("only the new", func(t *testing.T) {
		home := t.TempDir()
		path, _ := paths(home)
		touch(t, path)
		check(t, home, path)
	})
	t.Run("both", func(t *testing.T) {
		home := t.TempDir()
		path, old := paths(home)
		touch(t, path)
		touch(t, old)
		check(t, home, path)
	})

	closed := func(t *testing.T, file string) {
		t.Helper()
		if os.Getuid() == 0 {
			t.Skip("root reads a closed folder")
		}
		dir := filepath.Dir(file)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
	}
	t.Run("the new cannot be seen", func(t *testing.T) {
		home := t.TempDir()
		path, old := paths(home)
		touch(t, path)
		touch(t, old)
		closed(t, path)
		check(t, home, path) // opening it says why, the old data is not taken for it
	})
	t.Run("the old cannot be seen", func(t *testing.T) {
		home := t.TempDir()
		_, old := paths(home)
		touch(t, old)
		closed(t, old)
		if got, err := defaultDB(home); err == nil {
			t.Fatalf("defaultDB = %q with the old folder closed; want an error", got)
		}
	})
}

func TestEnvOldName(t *testing.T) {
	t.Setenv("LOGGMASTER_X", "old")
	if got := env("LOGMASTER_X", "def"); got != "old" {
		t.Fatalf("got %q, want the old name's value", got)
	}
	t.Setenv("LOGMASTER_X", "new")
	if got := env("LOGMASTER_X", "def"); got != "new" {
		t.Fatalf("got %q, want the new name's value", got)
	}
}
