package nerdr

import (
	"context"
	"errors"
	"strings"
	"sync"
)

// Switch is a client for the nerdr of a folder that can be changed while
// it runs, or be none: the folder is a setting, not only something the
// program is started with. With no folder nothing is connected, and it
// answers as nerdr not set up.
type Switch struct {
	ctx    context.Context
	bin    string
	events chan Event

	// Lookup is given to a folder of task files: whether it looks pull
	// requests up with gh.
	Lookup func() bool

	mu     sync.Mutex
	folder string
	client backend
	stop   context.CancelFunc
	gone   <-chan struct{} // closed when client is stopped, as for another folder
}

// backend is what takes the tasks: a nerdr, or a folder of task files.
type backend interface {
	Call(ctx context.Context, op string, params map[string]any, out any) error
	Status() (connected bool, why string)
	Run(ctx context.Context)
	Events() <-chan Event
}

// NewSwitch makes one with no folder. Its connections end with ctx.
func NewSwitch(ctx context.Context, bin string) *Switch {
	return &Switch{ctx: ctx, bin: bin, events: make(chan Event)}
}

// SetFolder connects to the nerdr running for folder, or, for a folder
// named with FilesPrefix, hands tasks over as files there, in place of the one
// there was; "" connects to none. The same folder again changes nothing.
// What waited for an answer from the one there was is told it was lost.
func (s *Switch) SetFolder(folder string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if folder == s.folder {
		return
	}
	if s.stop != nil {
		s.stop()
	}
	s.folder, s.client, s.stop, s.gone = folder, nil, nil, nil
	if folder == "" {
		return
	}
	ctx, stop := context.WithCancel(s.ctx)
	var client backend = New(s.bin, folder)
	if dir, files := strings.CutPrefix(folder, FilesPrefix); files {
		f := NewFiles(dir)
		f.Lookup = s.Lookup
		client = f
	}
	s.client, s.stop, s.gone = client, stop, ctx.Done()
	go client.Run(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-client.Events():
				select {
				case <-ctx.Done():
					return
				case s.events <- ev:
				}
			}
		}
	}()
}

// Folder is the folder it is set to; "" for none.
func (s *Switch) Folder() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.folder
}

// Set says whether there is a folder: whether nerdr is set up at all.
func (s *Switch) Set() bool { return s.Folder() != "" }

// Events gives what the nerdr it is set to tells us. It must be read.
func (s *Switch) Events() <-chan Event { return s.events }

func (s *Switch) now() backend {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// Status says whether there is a connection, and if not, why.
func (s *Switch) Status() (connected bool, why string) {
	if c := s.now(); c != nil {
		return c.Status()
	}
	return false, "no task receiver is configured"
}

// AwaitTried waits until the first try at connecting to the folder it is
// set to has gone well or failed, or ctx ends. With no folder, or one of
// task files, there is nothing to wait for. When the folder is changed
// meanwhile, it is the new one that is waited for.
func (s *Switch) AwaitTried(ctx context.Context) {
	for {
		s.mu.Lock()
		client, gone := s.client, s.gone
		s.mu.Unlock()
		c, ok := client.(interface{ Tried() <-chan struct{} })
		if !ok {
			return
		}
		select {
		case <-c.Tried():
		case <-gone:
		case <-ctx.Done():
			return
		}
		// A client that is stopped also ends its try: only that of the
		// one there still is counts.
		if s.now() == client {
			return
		}
	}
}

// Problems gives what is wrong with what takes the tasks though it is
// reached, when it says: a folder of task files does.
func (s *Switch) Problems() []string {
	if p, ok := s.now().(interface{ Problems() []string }); ok {
		return p.Problems()
	}
	return nil
}

// GaveUp says whether the client of a task has said it failed or
// closed it, when what takes the tasks can say: a task folder can.
func (s *Switch) GaveUp(branch string) (string, bool) {
	if g, ok := s.now().(interface{ GaveUp(string) (string, bool) }); ok {
		return g.GaveUp(branch)
	}
	return "", false
}

// Call asks the nerdr it is set to.
func (s *Switch) Call(ctx context.Context, op string, params map[string]any, out any) error {
	if c := s.now(); c != nil {
		return c.Call(ctx, op, params, out)
	}
	return errors.New("no task receiver is configured")
}
