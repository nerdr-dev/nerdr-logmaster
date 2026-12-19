// Package nerdr talks to a running nerdr through `nerdr api FOLDER`: JSON,
// one object a line, on the command's standard input and output. The
// command says hello itself; the core's welcome is the first line out,
// then come answers to our requests and, once subscribed, events.
package nerdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type Branch struct {
	Repo    string `json:"repo"`
	Branch  string `json:"branch"`
	CI      string `json:"ci"`
	PR      int    `json:"pr"`
	PRState string `json:"pr_state"`
	PRURL   string `json:"pr_url"`
}

type Agent struct {
	ID       string `json:"id"`
	Num      int    `json:"num"`
	Kind     string `json:"kind"`
	State    string `json:"state"`
	Reviewer bool   `json:"reviewer"`
}

type Tab struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Agents   []Agent  `json:"agents"`
	Branches []Branch `json:"branches"`
}

type State struct {
	Tabs   []Tab    `json:"tabs"`
	Agents []string `json:"agents"` // the kinds of agent that can be started
}

type Repo struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// Event is something nerdr tells a subscribed client. Connected is our
// own: it comes each time a connection is made, when what was missed
// meanwhile has to be read from the state.
type Event struct {
	Event string `json:"event"` // tab_opened, tab, tab_closed, agent, notice, lost, …; "connected"
	Tab   *Tab   `json:"tab"`
	TabID string `json:"tab_id"`
	Agent *Agent `json:"agent"`
	Text  string `json:"text"`
}

const Connected = "connected"

// Client keeps a connection to nerdr's API, making it again when it is lost.
type Client struct {
	bin, folder string
	events      chan Event

	// Events wait in queue for the reader of Events, so that reading
	// nerdr's answers never waits for it.
	qmu   sync.Mutex
	queue []Event
	wake  chan struct{}

	mu      sync.Mutex
	stdin   io.Writer
	nextID  int
	waiting map[int]chan answer
	status  string // why there is no connection; "" when there is one
}

type answer struct {
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
	lost   bool            // no answer came: the connection went first
}

// AnswerError is nerdr refusing a request, in its own words. Any other
// error from Call means it is not known whether nerdr took the request.
type AnswerError struct{ Text string }

func (e *AnswerError) Error() string { return e.Text }

// New makes a client for the nerdr running for folder. Run connects it.
func New(bin, folder string) *Client {
	return &Client{bin: bin, folder: folder, events: make(chan Event), wake: make(chan struct{}, 1), waiting: map[int]chan answer{}, status: "not connected yet"}
}

// Events gives what nerdr tells us. It must be read.
func (c *Client) Events() <-chan Event { return c.events }

// Status says whether there is a connection, and if not, why.
func (c *Client) Status() (connected bool, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status == "", c.status
}

// maxQueue is how many events may wait for the reader.
const maxQueue = 1024

// push queues an event. When the reader is too far behind, all that
// waits is replaced by one "lost", as nerdr itself says it: the reader
// then reads the state, which holds what the events said. That one is
// never dropped, so a slow reader always learns that it missed something.
func (c *Client) push(ev Event) {
	c.qmu.Lock()
	if len(c.queue) >= maxQueue {
		c.queue = append(c.queue[:0], Event{Event: "lost"})
	} else {
		c.queue = append(c.queue, ev)
	}
	c.qmu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// pump hands the queued events to the reader, in order.
func (c *Client) pump(ctx context.Context) {
	for {
		c.qmu.Lock()
		if len(c.queue) == 0 {
			c.qmu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-c.wake:
			}
			continue
		}
		ev := c.queue[0]
		c.queue = c.queue[1:]
		c.qmu.Unlock()
		select {
		case <-ctx.Done():
			return
		case c.events <- ev:
		}
	}
}

// Run keeps the connection up until ctx ends.
func (c *Client) Run(ctx context.Context) {
	go c.pump(ctx)
	for ctx.Err() == nil {
		err := c.session(ctx)
		c.mu.Lock()
		c.stdin = nil
		if err != nil {
			c.status = err.Error()
		} else {
			c.status = "the connection to nerdr ended"
		}
		for id, ch := range c.waiting {
			ch <- answer{Error: "the connection was lost before nerdr answered", lost: true}
			delete(c.waiting, id)
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Second):
		}
	}
}

func (c *Client) session(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, "api", c.folder)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start %s: %w", c.bin, err)
	}
	defer cmd.Wait()
	defer stdin.Close()

	r := bufio.NewReaderSize(stdout, 1<<16)
	fail := func(err error) error {
		cancel()
		cmd.Wait()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	line, err := r.ReadBytes('\n')
	if err != nil {
		return fail(fmt.Errorf("nerdr api gave no welcome: %w", err))
	}
	var welcome struct {
		API   int    `json:"api"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(line, &welcome); err != nil {
		return fail(fmt.Errorf("nerdr api's first line is not JSON: %s", strings.TrimSpace(string(line))))
	}
	if welcome.Error != "" {
		return fail(errors.New(welcome.Error))
	}

	c.mu.Lock()
	c.stdin, c.status = stdin, ""
	c.mu.Unlock()

	// Read in the background: subscribing below needs its answer read.
	done := make(chan error, 1)
	go func() {
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				c.handle(line)
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()
	if err := c.Call(ctx, "subscribe", nil, nil); err != nil {
		return fail(fmt.Errorf("subscribe: %w", err))
	}
	c.push(Event{Event: Connected})
	err = <-done
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return fail(err)
}

func (c *Client) handle(line []byte) {
	var head struct {
		Event string `json:"event"`
		ID    *int   `json:"id"`
		answer
	}
	if json.Unmarshal(line, &head) != nil {
		return
	}
	if head.Event != "" {
		var ev Event
		if json.Unmarshal(line, &ev) == nil {
			c.push(ev)
		}
		return
	}
	if head.ID == nil {
		return
	}
	c.mu.Lock()
	ch := c.waiting[*head.ID]
	delete(c.waiting, *head.ID)
	c.mu.Unlock()
	if ch != nil {
		ch <- head.answer
	}
}

// ErrNotConnected is what Call gives while there is no connection.
var ErrNotConnected = errors.New("not connected to nerdr")

// Call sends the request op with params and waits for its answer, which
// is decoded into out when out is not nil.
func (c *Client) Call(ctx context.Context, op string, params map[string]any, out any) error {
	req := map[string]any{}
	for k, v := range params {
		req[k] = v
	}
	req["op"] = op
	ch := make(chan answer, 1)

	c.mu.Lock()
	if c.stdin == nil {
		c.mu.Unlock()
		return ErrNotConnected
	}
	c.nextID++
	id := c.nextID
	req["id"] = id
	line, err := json.Marshal(req)
	if err == nil {
		c.waiting[id] = ch
		_, err = c.stdin.Write(append(line, '\n'))
		if err != nil {
			delete(c.waiting, id)
		}
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	select {
	case a := <-ch:
		if a.Error != "" {
			if a.lost {
				return fmt.Errorf("%w: %s", ErrNotConnected, a.Error)
			}
			return &AnswerError{a.Error}
		}
		if out != nil && len(a.Result) > 0 {
			return json.Unmarshal(a.Result, out)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.waiting, id)
		c.mu.Unlock()
		return fmt.Errorf("nerdr did not answer %s: %w", op, ctx.Err())
	}
}
