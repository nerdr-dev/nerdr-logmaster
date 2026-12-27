package source

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestReadToOfAFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.log")
	src, _ := New(Config{Kind: "file", URL: p})
	os.WriteFile(p, []byte("ERROR one\nhalf"), 0o644)
	before := time.Now()
	_, cur, err := src.Poll(context.Background(), "")
	if err != nil || !src.(ReadTo).ReadTo().IsZero() {
		t.Fatalf("%v: a line not yet ended is there, unread", err)
	}
	os.WriteFile(p, []byte("ERROR one\nhalf a line\n"), 0o644)
	src.Poll(context.Background(), cur)
	if _, gap := src.(Gap).Gap(); gap {
		t.Error("read on, and called a gap")
	}
	if at := src.(ReadTo).ReadTo(); at.Before(before) || at.After(time.Now()) {
		t.Fatalf("read whole, to %v", at)
	}
}

// Loki is read to a little before now, and no further than a page cut short.
func TestReadToOfLoki(t *testing.T) {
	defer func(n int) { lokiPage = n }(lokiPage)
	lokiPage = 1
	lines := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := ""
		if lines > 0 {
			lines--
			values = fmt.Sprintf(`{"stream":{"app":"a"},"values":[["%s","ERROR x"]]}`, r.FormValue("start"))
		}
		fmt.Fprintf(w, `{"data":{"resultType":"streams","result":[%s]}}`, values)
	}))
	defer srv.Close()
	src, err := New(Config{Kind: "loki", URL: srv.URL, Query: `{app="a"}`})
	if err != nil {
		t.Fatal(err)
	}
	lines = 1 << 20
	_, cur, err := src.Poll(context.Background(), "")
	if err != nil || !src.(More).More() || strconv.FormatInt(src.(ReadTo).ReadTo().UnixNano(), 10) != cur {
		t.Fatalf("%v: more is left, and it says it read to %v", err, src.(ReadTo).ReadTo())
	}
	lines = 0
	src.Poll(context.Background(), cur)
	if behind := time.Since(src.(ReadTo).ReadTo()); behind < lokiDelay || behind > lokiDelay+5*time.Second {
		t.Fatalf("read to %v ago", behind)
	}
}

// Of a file nothing was read of yet: whether it is still that one.
func TestGapOfAnEmptyFile(t *testing.T) {
	for how, want := range map[string]bool{"untouched": false, "written": false, "half a line": false, "half a line cut": true, "half a line cut short": true, "replaced": true, "cut": true} {
		p := filepath.Join(t.TempDir(), "app.log")
		os.WriteFile(p, nil, 0o644)
		src, _ := New(Config{Kind: "file", URL: p})
		ctx := context.Background()
		_, cur, err := src.Poll(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		lines := 0
		switch how {
		case "written":
			os.WriteFile(p, []byte("ERROR one\n"), 0o644)
			lines = 1
		case "half a line":
			os.WriteFile(p, []byte("ERROR"), 0o644)
			if _, cur, err = src.Poll(ctx, cur); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(p, []byte("ERROR one\n"), 0o644)
			lines = 1
		case "half a line cut", "half a line cut short":
			os.WriteFile(p, []byte("10:00 ERROR lo"), 0o644)
			if _, cur, err = src.Poll(ctx, cur); err != nil {
				t.Fatal(err)
			}
			// Ended, copied away and cut, and written anew: the same inode.
			anew := "11:00 ERROR another, and longer\n"
			if how == "half a line cut short" {
				anew = "INFO x\n"
			}
			os.WriteFile(p, []byte(anew), 0o644)
			lines = 1
		case "replaced":
			os.WriteFile(p, []byte("ERROR lost\n"), 0o644)
			os.Rename(p, p+".1")
			os.WriteFile(p, []byte("ERROR new\n"), 0o644)
			lines = 1
		case "cut":
			os.WriteFile(p, []byte("ERROR lost\n"), 0o644)
			os.Truncate(p, 0)
			os.Chtimes(p, time.Time{}, time.Now().Add(time.Second))
		}
		es, _, err := src.Poll(ctx, cur)
		if err != nil || len(es) != lines {
			t.Fatalf("%s: %v, %d lines", how, err, len(es))
		}
		if _, gap := src.(Gap).Gap(); gap != want {
			t.Errorf("%s: gap %v", how, gap)
		}
	}
}
