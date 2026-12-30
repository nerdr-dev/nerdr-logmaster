package web

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
)

// highlight is what the user wants to have stand out: texts, one a line
// in the settings, that are looked for in the errors, in letters of
// either case. nil finds nothing.
type highlight struct {
	texts []string
	each  []*regexp.Regexp // of texts
	any   *regexp.Regexp   // the longest first
}

const (
	maxHighlights   = 50
	maxHighlightLen = 200
)

// highlightTexts reads the setting, each text once. It stops at the first
// thing wrong with it: a file taken in may have any number of lines.
func highlightTexts(setting string) (texts []string, err error) {
	for l := range strings.SplitSeq(setting, "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if !utf8.ValidString(l) || utf8.RuneCountInString(l) > maxHighlightLen {
			return nil, fmt.Errorf("a text to highlight cannot exceed %d characters", maxHighlightLen)
		}
		if slices.ContainsFunc(texts, func(t string) bool { return strings.EqualFold(t, l) }) {
			continue
		}
		if len(texts) == maxHighlights {
			return nil, fmt.Errorf("at most %d texts can be highlighted", maxHighlights)
		}
		texts = append(texts, l)
	}
	return texts, nil
}

func newHighlight(setting string) *highlight {
	texts, err := highlightTexts(setting)
	if err != nil || len(texts) == 0 {
		return nil
	}
	h := &highlight{texts: texts}
	for _, t := range texts {
		h.each = append(h.each, regexp.MustCompile(`(?i)`+regexp.QuoteMeta(t)))
	}
	long := slices.Clone(texts)
	slices.SortStableFunc(long, func(a, b string) int { return len(b) - len(a) })
	for i, t := range long {
		long[i] = regexp.QuoteMeta(t)
	}
	h.any = regexp.MustCompile(`(?i)` + strings.Join(long, "|"))
	return h
}

// found gives those of the texts that one of in has in it.
func (h *highlight) found(in ...string) (texts []string) {
	if h == nil {
		return nil
	}
	for i, re := range h.each {
		if slices.ContainsFunc(in, re.MatchString) {
			texts = append(texts, h.texts[i])
		}
	}
	return texts
}

// write puts s in the page, with what is looked for in it marked.
func (h *highlight) write(b *strings.Builder, s string) {
	at := 0
	if h != nil {
		for _, m := range h.any.FindAllStringIndex(s, -1) {
			esc(b, s[at:m[0]])
			b.WriteString("<mark>")
			esc(b, s[m[0]:m[1]])
			b.WriteString("</mark>")
			at = m[1]
		}
	}
	esc(b, s[at:])
}

// highlights gives what is to stand out, and of incs which do and for
// what. An error is looked for in what is known of it: its title,
// message and service, and the lines of the log kept of it, where the
// names and numbers are that its message leaves out. The store looks in
// the same for store.Filter.Has: a text found here is found there.
func (s *Server) highlights(incs []store.Incident, samples map[int64][]store.Sample, says map[int64]string) (*highlight, map[int64][]string) {
	h := newHighlight(s.Store.Setting(engine.KeyHighlight, ""))
	hits := map[int64][]string{}
	if h == nil {
		return nil, hits
	}
	for _, inc := range incs {
		in := []string{says[inc.ID], inc.Title, inc.Template, logs.Tidy(inc.Template), inc.Service}
		for _, x := range samples[inc.ID] {
			in = append(in, x.Text, logs.Said(x.Message, x.Text, inc.Template))
		}
		if texts := h.found(in...); len(texts) > 0 {
			hits[inc.ID] = texts
		}
	}
	return h, hits
}
