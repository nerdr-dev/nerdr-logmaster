// Package source reads logs from where they are kept: a Loki server or a
// file. A source is polled for what is new, and searched on request.
package source

import (
	"context"
	"fmt"
	"time"

	"loggmaster/internal/logs"
)

// Config is how a source is reached, as stored and edited by the user.
type Config struct {
	Kind         string // "loki" or "file"
	URL          string // Loki base URL, or the file's path
	Query        string // LogQL selector and filters (Loki)
	TokenEnv     string // name of an environment variable holding a bearer token (Loki)
	Tenant       string // X-Scope-OrgID (Loki)
	ServiceLabel string // the label naming the service (Loki); a fixed service name (file)
	RepoLabel    string // the label naming the repository the stream's code lives in (Loki)
}

// Query is a search of a source. It never changes anything.
type Query struct {
	From, To time.Time
	Contains string
	Raw      string // replaces the source's own query (Loki)
	Limit    int
}

// Source is one place logs are read from.
type Source interface {
	// Poll gives the entries that came after cursor, oldest first, and the
	// cursor to pass next time. An empty cursor starts a little back in time.
	Poll(ctx context.Context, cursor string) (entries []logs.Entry, next string, err error)
	// Search gives the entries matching q, oldest first, at most q.Limit
	// of them. more says there were more than it gave.
	Search(ctx context.Context, q Query) (entries []logs.Entry, more bool, err error)
}

// New makes the source cfg describes.
func New(cfg Config) (Source, error) {
	switch cfg.Kind {
	case "loki":
		return newLoki(cfg)
	case "file":
		if cfg.URL == "" {
			return nil, fmt.Errorf("file source needs a path")
		}
		return &file{cfg: cfg}, nil
	}
	return nil, fmt.Errorf("unknown kind of source %q", cfg.Kind)
}
