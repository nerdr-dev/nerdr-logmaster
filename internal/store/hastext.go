package store

import (
	"database/sql/driver"
	"regexp"
	"sync/atomic"

	"github.com/nerdr-dev/nerdr-logmaster/internal/logs"
	"modernc.org/sqlite"
)

// has_text(text, part) says in a query whether part is in text, in letters
// of either case. LIKE takes only a to z for the same in both, and what is
// highlighted in a page is found with any letter. tidy and said are
// logs.Tidy and logs.Said, for what a page shows and no column has.
func init() {
	type compiled struct {
		part string
		re   *regexp.Regexp
	}
	// A query asks for one part, of row after row.
	var last atomic.Pointer[compiled]
	sqlite.MustRegisterDeterministicScalarFunction("has_text", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		text, _ := args[0].(string)
		part, _ := args[1].(string)
		c := last.Load()
		if c == nil || c.part != part {
			re, err := regexp.Compile(`(?i)` + regexp.QuoteMeta(part))
			if err != nil {
				return nil, err
			}
			c = &compiled{part, re}
			last.Store(c)
		}
		if c.re.MatchString(text) {
			return int64(1), nil
		}
		return int64(0), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("tidy", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		template, _ := args[0].(string)
		return logs.Tidy(template), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("said", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		message, _ := args[0].(string)
		line, _ := args[1].(string)
		template, _ := args[2].(string)
		return logs.Said(message, line, template), nil
	})
}
