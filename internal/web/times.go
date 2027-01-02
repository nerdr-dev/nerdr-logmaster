package web

import (
	"html/template"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
)

// choice is a format to choose in the settings. Short is a date without its
// year, for where many times of the same days are listed.
type choice struct{ Key, Label, Layout, Short string }

// dateFormats and timeFormats are what there is to choose from, the first
// of each being what is used when none is chosen.
var (
	dateFormats = []choice{
		{"ymd", "Year-month-day", "2006-01-02", "01-02"},
		{"dmy_dot", "Day.month.year", "02.01.2006", "02.01."},
		{"dmy_slash", "Day/month/year", "02/01/2006", "02/01"},
		{"mdy_slash", "Month/day/year", "01/02/2006", "01/02"},
		{"dmy_text", "Day month year", "2 Jan 2006", "2 Jan"},
	}
	timeFormats = []choice{
		{Key: "24", Label: "24-hour", Layout: "15:04"},
		{Key: "12", Label: "12-hour (AM/PM)", Layout: "3:04 PM"},
	}
)

// Example shows the format with a day whose parts cannot be mixed up.
func (c choice) Example() string {
	return time.Date(2026, time.January, 31, 14, 30, 0, 0, time.UTC).Format(c.Layout)
}

// formatOf gives the format of that key, or the first when there is none.
func formatOf(from []choice, key string) choice {
	for _, c := range from {
		if c.Key == key {
			return c
		}
	}
	return from[0]
}

// layouts are how times are written on the pages: At with the date, and
// Line, to the second and without the year, for log lines.
type layouts struct{ At, Line string }

func layoutsOf(date, clock string) layouts {
	d, t := formatOf(dateFormats, date), formatOf(timeFormats, clock)
	line := "15:04:05"
	if t.Key == "12" {
		line = "3:04:05 PM"
	}
	return layouts{At: d.Layout + " " + t.Layout, Line: d.Short + " " + line}
}

// funcs are the template functions that write times this way.
func (l layouts) funcs() template.FuncMap {
	return template.FuncMap{
		"ts": func(t int64) string {
			if t == 0 {
				return "–"
			}
			return time.Unix(t, 0).Format(l.At)
		},
		"clock": func(t time.Time) string { return t.Format(l.Line) },
	}
}

// layouts reads the formats that are chosen, both as of one time. When they
// cannot be read the page is still shown, with the default ones.
func (s *Server) layouts() layouts {
	v, err := s.Store.SettingsStrict(map[string]string{engine.KeyDateFormat: "", engine.KeyTimeFormat: ""})
	if err != nil {
		s.Engine.Log.Error("read date and time format", "err", err)
		return layoutsOf("", "") // v may have one of the two
	}
	return layoutsOf(v[engine.KeyDateFormat], v[engine.KeyTimeFormat])
}
