package nerdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary stand in for `nerdr api`: run with
// FAKE_NERDR set, it speaks the protocol on stdin and stdout.
func TestMain(m *testing.M) {
	switch os.Getenv("FAKE_NERDR") {
	case "":
		os.Exit(m.Run())
	case "deaf": // answers subscribe, then reads no more
		fmt.Println(`{"api":1,"version":"test","root":"/x"}`)
		in := bufio.NewScanner(os.Stdin)
		in.Scan()
		var req map[string]any
		json.Unmarshal(in.Bytes(), &req)
		id, _ := json.Marshal(req["id"])
		fmt.Printf(`{"id":%s,"result":{}}`+"\n", id)
		time.Sleep(time.Hour)
	case "mute": // starts, and never says its first line
		time.Sleep(time.Hour)
	case "refuse":
		fmt.Println(`{"error":"programs nerdr runs are refused"}`)
		os.Exit(1)
	}
	fmt.Println(`{"api":1,"version":"test","root":"/x"}`)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var req map[string]any
		json.Unmarshal(in.Bytes(), &req)
		id, _ := json.Marshal(req["id"])
		switch req["op"] {
		case "subscribe":
			fmt.Printf(`{"id":%s,"result":{}}`+"\n", id)
		case "new_tab":
			fmt.Printf(`{"id":%s,"result":{"branch":%q}}`+"\n", id, req["branch"])
			fmt.Printf(`{"event":"tab_opened","tab":{"id":"t1","name":"n","dir":"/d","agents":[],"branches":[{"repo":"api","branch":%q,"pr_url":"http://pr/1","pr_state":"open"}]}}`+"\n", req["branch"])
		default:
			fmt.Printf(`{"id":%s,"error":"no such op"}`+"\n", id)
		}
	}
}

func next(t *testing.T, c *Client) Event {
	t.Helper()
	select {
	case ev := <-c.Events():
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return Event{}
	}
}

func TestClient(t *testing.T) {
	t.Setenv("FAKE_NERDR", "1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := New(os.Args[0], "/x")
	if err := c.Call(ctx, "state", nil, nil); err != ErrNotConnected {
		t.Fatalf("before Run: %v", err)
	}
	go c.Run(ctx)
	if ev := next(t, c); ev.Event != Connected {
		t.Fatalf("first event %+v", ev)
	}
	if ok, why := c.Status(); !ok {
		t.Fatalf("not connected: %s", why)
	}
	var res struct{ Branch string }
	if err := c.Call(ctx, "new_tab", map[string]any{"repos": []string{"api"}, "branch": "loggmaster/inc-1-1", "task": "fix"}, &res); err != nil || res.Branch != "loggmaster/inc-1-1" {
		t.Fatalf("new_tab: %v %+v", err, res)
	}
	ev := next(t, c)
	if ev.Event != "tab_opened" || ev.Tab == nil || ev.Tab.ID != "t1" || ev.Tab.Branches[0].PRURL != "http://pr/1" {
		t.Fatalf("event %+v", ev)
	}
	if err := c.Call(ctx, "bogus", nil, nil); err == nil || err.Error() != "no such op" {
		t.Fatalf("bogus: %v", err)
	}
}

func TestClientRefused(t *testing.T) {
	t.Setenv("FAKE_NERDR", "refuse")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := New(os.Args[0], "/x")
	go c.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, why := c.Status(); why == "programs nerdr runs are refused" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, why := c.Status()
	t.Fatalf("status %q", why)
}

// A reader that is behind must still learn that it missed events, and
// taking an event must never wait for it.
func TestSlowReaderGetsLost(t *testing.T) {
	c := New("unused", "/x")
	for i := 0; i < maxQueue+3; i++ { // nobody reads: none of these may block
		c.push(Event{Event: "tab_closed", TabID: "t"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.pump(ctx)
	if ev := next(t, c); ev.Event != "lost" {
		t.Fatalf("first event after an overflow is %+v, want lost", ev)
	}
	for i := 0; i < 2; i++ { // those that came after are kept, in order
		if ev := next(t, c); ev.Event != "tab_closed" {
			t.Fatalf("event %+v", ev)
		}
	}
}

// A nerdr that stops reading must not hang the client: the request that
// cannot be written ends the connection, and the rest goes on.
func TestNerdrStopsReading(t *testing.T) {
	t.Setenv("FAKE_NERDR", "deaf")
	defer func(d time.Duration) { writeTimeout = d }(writeTimeout)
	writeTimeout = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := New(os.Args[0], "/x")
	go c.Run(ctx)
	if ev := next(t, c); ev.Event != Connected {
		t.Fatalf("first event %+v", ev)
	}
	big := strings.Repeat("x", 1<<20) // more than a pipe holds
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "new_tab", map[string]any{"task": big}, nil) }()
	time.Sleep(50 * time.Millisecond) // the write is stuck now
	status := make(chan bool, 1)
	go func() { ok, _ := c.Status(); status <- ok }()
	select {
	case <-status:
	case <-time.After(2 * time.Second):
		t.Fatal("Status hangs behind a write nerdr does not read")
	}
	select {
	case err := <-done:
		var refused *AnswerError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("the call nerdr never read: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call hangs")
	}
	if ok, _ := c.Status(); ok {
		t.Fatal("still counted as connected")
	}
}

// A nerdr that starts and never says its first line must not hold the
// client for ever: the connection is given up, so that Run tries anew.
func TestNerdrNeverWelcomes(t *testing.T) {
	t.Setenv("FAKE_NERDR", "mute")
	defer func(d time.Duration) { welcomeTimeout = d }(welcomeTimeout)
	welcomeTimeout = 200 * time.Millisecond
	c := New(os.Args[0], "/x")
	done := make(chan error, 1)
	go func() { done <- c.session(context.Background()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error from a nerdr that said nothing")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session waits for ever for the first line")
	}
}
