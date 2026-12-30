package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBranchName(t *testing.T) {
	for _, c := range []struct {
		about   string
		id      int64
		attempt int
		want    string
	}{
		{"handle-missing-address", 12, 1, "handle-missing-address-12-k7qd"},
		{"handle-missing-address", 12, 3, "handle-missing-address-12-try3-k7qd"},
		{"Fix/Null  Address ../..;rm -rf $HOME", 1, 1, "fix-null-address-rm-rf-home-1-k7qd"},
		{"user <n> not found in <uuid>", 4, 1, "user-not-found-in-4-k7qd"},
		{"Feil på vêr", 4, 1, "feil-pa-v-r-4-k7qd"},
		{"--日本", 5, 1, "fix-error-5-k7qd"},
		{"", 5, 2, "fix-error-5-try2-k7qd"},
		{strings.Repeat("word ", 30), 6, 1, "word-word-word-word-word-word-word-word-word-word-6-k7qd"},
		{strings.Repeat("x", 80), 7, 1, strings.Repeat("x", 50) + "-7-k7qd"},
	} {
		if got := BranchName(c.about, c.id, c.attempt, "k7qd"); got != c.want {
			t.Errorf("%q: %s, want %s", c.about, got, c.want)
		}
	}
}

func TestShortSlug(t *testing.T) {
	for text, want := range map[string]string{
		"handle-missing-address":                                    "handle-missing-address",
		"Handle missing address in checkout":                        "handle-missing-address",
		"handle-missing-address-in-deserializationexceptionhandler": "handle-missing-address",
		"log in":                "log-in",
		strings.Repeat("x", 80): strings.Repeat("x", 30),
		"日本":                    "",
	} {
		if got := ShortSlug(text); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}

func TestBranchCode(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		code := branchCode()
		if len(code) != 4 || strings.ContainsAny(code, "aeiouy01l") || code[0] < 'a' {
			t.Fatalf("code %q", code)
		}
		seen[code] = true
	}
	if len(seen) < 950 {
		t.Errorf("only %d of 1000 codes differ", len(seen))
	}
}

// A limit for the day counts from its first second, that one with it.
func TestRunsAtTheStartOfTheDay(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	day := time.Date(2026, 3, 4, 0, 0, 0, 0, time.Local)
	defer func(was func() int64) { now = was }(now)
	for _, at := range []int64{day.Unix() - 1, day.Unix(), day.Unix() + 1} {
		now = func() int64 { return at }
		if err := st.LogTriage(1, "m", 1, 1, "unknown", "r", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`INSERT INTO spent(kind,at) VALUES(?,?)`, spentTriage, at); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.CountTriageRuns(day)
	if shown, _, _, _, _ := st.TriageStats(day); n != 4 || shown != 4 || err != nil {
		t.Errorf("%d counted, %d shown, %v; want 4", n, shown, err)
	}
}
