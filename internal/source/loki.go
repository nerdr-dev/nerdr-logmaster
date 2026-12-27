package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
)

// lokiPage is how many lines are asked for at a time.
var lokiPage = 2000

const (
	lokiMaxPages = 10
	// lokiLookback is how far back the first poll of a new source reads.
	lokiLookback = 15 * time.Minute
	// lokiDelay keeps polls behind the present, so lines still on their
	// way in to Loki are not passed over.
	lokiDelay = 10 * time.Second
	// lokiInstant is the most lines sharing one timestamp that can be
	// read: Loki's own default limit for a query.
	lokiInstant = 5000
)

type loki struct {
	cfg    Config
	base   *url.URL
	client *http.Client
	now    func() time.Time
	more   bool
	readTo time.Time
	start  time.Time
	gap    bool
}

func (l *loki) More() bool { return l.more }

func (l *loki) Gap() (time.Time, bool) { return l.start, l.gap }

func (l *loki) ReadTo() time.Time { return l.readTo }

func newLoki(cfg Config) (*loki, error) {
	u, err := url.Parse(strings.TrimRight(cfg.URL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("Loki URL must use http or https, got %q", cfg.URL)
	}
	if strings.TrimSpace(cfg.Query) == "" {
		return nil, fmt.Errorf("Loki source requires a LogQL query, e.g. {app=\"api\"}")
	}
	switch {
	case strings.Contains(cfg.User, ":"):
		return nil, fmt.Errorf("username cannot contain a colon")
	case cfg.User != "" && cfg.TokenEnv == "":
		return nil, fmt.Errorf("username requires a token environment variable")
	}
	return &loki{cfg: cfg, base: u, client: &http.Client{Timeout: 30 * time.Second,
		// The token is for the server named, and goes nowhere else: an
		// answer that sends the request on is not followed.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("Loki redirected to another URL, which is not followed; enter the direct Loki URL")
		}}, now: time.Now}, nil
}

func (l *loki) Poll(ctx context.Context, cursor string) ([]logs.Entry, string, error) {
	l.readTo, l.gap = time.Time{}, true
	to := l.now().Add(-lokiDelay)
	from := to.Add(-lokiLookback)
	if ns, err := strconv.ParseInt(cursor, 10, 64); err == nil {
		from, l.gap = time.Unix(0, ns), false
	}
	l.start = from
	if !from.Before(to) {
		l.readTo = to
		return nil, cursor, nil
	}
	entries, full, err := l.rangeQuery(ctx, l.cfg.Query, from, to, lokiPage*lokiMaxPages)
	if err != nil {
		return nil, cursor, err
	}
	next := to
	l.more = full && len(entries) > 0
	if full && len(entries) > 0 {
		// More is waiting: go on after the last line read. rangeQuery has
		// read every line with that line's timestamp.
		next = entries[len(entries)-1].Time.Add(time.Nanosecond)
	}
	l.readTo = next
	return entries, strconv.FormatInt(next.UnixNano(), 10), nil
}

func (l *loki) Search(ctx context.Context, q Query) ([]logs.Entry, bool, error) {
	query := l.cfg.Query
	if strings.TrimSpace(q.Raw) != "" {
		query = q.Raw
	}
	if q.Contains != "" {
		query += " |= " + strconv.Quote(q.Contains)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 1000
	}
	entries, full, err := l.rangeQuery(ctx, query, q.From, q.To, limit)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries, full, err
}

// rangeQuery reads about limit entries in [from, to), oldest first. full
// says the limit cut it short: then it has read every line with the
// timestamp of the last one it gives, a few more than limit if need be,
// so that going on from the nanosecond after loses nothing.
func (l *loki) rangeQuery(ctx context.Context, query string, from, to time.Time, limit int) (out []logs.Entry, full bool, err error) {
	for len(out) < limit && from.Before(to) {
		n := min(lokiPage, limit-len(out))
		page, err := l.page(ctx, query, from, to, n)
		if err != nil {
			return nil, false, err
		}
		if len(page) < n {
			return append(out, page...), false, nil
		}
		// A full page ends somewhere among the lines of its last
		// timestamp, and which of them it took Loki does not say: lines
		// of several streams can share one. Read that instant whole.
		last := page[len(page)-1].Time
		for len(page) > 0 && page[len(page)-1].Time.Equal(last) {
			page = page[:len(page)-1]
		}
		instant, err := l.page(ctx, query, last, last.Add(time.Nanosecond), lokiInstant)
		if err != nil {
			return nil, false, err
		}
		if len(instant) >= lokiInstant {
			return nil, false, fmt.Errorf("%d or more log lines share the timestamp %s and cannot be paginated past; narrow the query", lokiInstant, last.Format(time.RFC3339Nano))
		}
		out = append(append(out, page...), instant...)
		from = last.Add(time.Nanosecond)
	}
	return out, from.Before(to), nil
}

func (l *loki) page(ctx context.Context, query string, from, to time.Time, limit int) ([]logs.Entry, error) {
	u := *l.base
	u.Path += "/loki/api/v1/query_range"
	u.RawQuery = url.Values{
		"query":     {query},
		"start":     {strconv.FormatInt(from.UnixNano(), 10)},
		"end":       {strconv.FormatInt(to.UnixNano(), 10)},
		"limit":     {strconv.Itoa(limit)},
		"direction": {"forward"},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return nil, err
	}
	if l.cfg.TokenEnv != "" {
		tok := os.Getenv(l.cfg.TokenEnv)
		if tok == "" {
			return nil, fmt.Errorf("token environment variable %s is empty", l.cfg.TokenEnv)
		}
		if l.cfg.User != "" { // as Grafana Cloud takes it: the instance's number and a token
			req.SetBasicAuth(l.cfg.User, tok)
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	} else if l.cfg.User != "" {
		return nil, fmt.Errorf("username is set without a token environment variable")
	}
	if l.cfg.Tenant != "" {
		req.Header.Set("X-Scope-OrgID", l.cfg.Tenant)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Loki returned %s: %s", resp.Status, strings.TrimSpace(string(body[:min(len(body), 300)])))
	}
	var r struct {
		Data struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Stream map[string]string   `json:"stream"`
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("Loki returned invalid JSON: %w", err)
	}
	if r.Data.ResultType != "streams" {
		return nil, fmt.Errorf("query returned %q instead of log streams; use a log query, not a metric query", r.Data.ResultType)
	}
	var out []logs.Entry
	for _, s := range r.Data.Result {
		stream := streamKey(s.Stream)
		service := l.service(s.Stream)
		level := logs.CanonLevel(firstOf(s.Stream, "level", "detected_level", "severity"))
		repo := ""
		if l.cfg.RepoLabel != "" {
			repo = s.Stream[l.cfg.RepoLabel]
		}
		for _, v := range s.Values {
			if len(v) < 2 {
				continue
			}
			var ts, line string
			if json.Unmarshal(v[0], &ts) != nil || json.Unmarshal(v[1], &line) != nil {
				continue
			}
			ns, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				continue
			}
			out = append(out, logs.Entry{Time: time.Unix(0, ns), Line: line, Stream: stream, Service: service, Repo: repo, Level: level})
		}
	}
	// Loki orders within a stream; the limit holds across them, so order all.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (l *loki) service(labels map[string]string) string {
	if l.cfg.ServiceLabel != "" {
		return labels[l.cfg.ServiceLabel]
	}
	return firstOf(labels, "service_name", "service", "app", "container", "job")
}

func firstOf(m map[string]string, keys ...string) string {
	for _, k := range keys {
		if m[k] != "" {
			return m[k]
		}
	}
	return ""
}

func streamKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "level" && k != "detected_level" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + labels[k] + ",")
	}
	return b.String()
}
