package store

import (
	"crypto/rand"
	"fmt"
	"regexp"
	"strings"
)

var (
	reHolder  = regexp.MustCompile(`<[a-z]+>`) // what a value is taken out of a message for
	rePlain   = regexp.MustCompile(`[^a-z0-9]+`)
	unaccents = strings.NewReplacer("æ", "ae", "ø", "o", "å", "a", "ä", "a", "ö", "o", "ü", "u", "é", "e", "è", "e", "ß", "ss")
)

const (
	maxSlug  = 50 // of a name somebody chose
	maxShort = 30 // of one logmaster suggests
)

// reDangling is what a name cut short is not to end with.
var reDangling = regexp.MustCompile(`(-(a|an|and|as|at|by|for|from|in|is|of|on|or|the|to|when|with))+$`)

// Slug makes words for a branch name of text: lowercase letters and
// digits with a hyphen between the words, not more of them than one takes
// in, and "" when there are none. The text may be a log's, or an agent's
// that read one: nothing else of it gets into a branch name.
func Slug(text string) string {
	s, _ := slug(text, maxSlug)
	return s
}

// ShortSlug is Slug for a name nobody chose, of a title or an agent's
// words: shorter, and with no "in" or "the" left last where it was cut.
func ShortSlug(text string) string {
	s, cut := slug(text, maxShort)
	if cut {
		s = reDangling.ReplaceAllString(s, "")
	}
	return s
}

// slug also says whether something was cut off.
func slug(text string, most int) (string, bool) {
	s := unaccents.Replace(reHolder.ReplaceAllString(strings.ToLower(text), " "))
	s = strings.Trim(rePlain.ReplaceAllString(s, "-"), "-")
	cut := len(s) > most
	if cut {
		// At the end of a word, when there is one.
		if i := strings.LastIndexByte(s[:most+1], '-'); i > 0 {
			s = s[:i]
		} else {
			s = s[:most]
		}
	}
	return s, cut
}

// codeFirst and codeRest are what a branch's code is made of. No vowels:
// it is never a word, nor the try2 of a second attempt.
const (
	codeFirst = "bcdfghjkmnpqrstvwxz"
	codeRest  = codeFirst + "23456789"
)

// branchCode makes four characters nobody can have had in a branch name.
func branchCode() string {
	b := make([]byte, 4)
	rand.Read(b)
	for i := range b {
		from := codeRest
		if i == 0 {
			from = codeFirst
		}
		b[i] = from[int(b[i])%len(from)]
	}
	return string(b)
}

// BranchName is the branch of an attempt at fixing an error: what it is
// about, the error's number, and a code made as it is approved. A task is
// known again by its branch, looked for before nerdr is asked for one: a
// branch somebody else made, for an error of another logmaster even, would
// be taken for it if it could have the same name. nerdr.TaskID reads the
// numbers out again.
func BranchName(about string, incidentID int64, attempt int, code string) string {
	if about = Slug(about); about == "" {
		about = "fix-error"
	}
	name := fmt.Sprintf("%s-%d", about, incidentID)
	if attempt > 1 {
		name += fmt.Sprintf("-try%d", attempt)
	}
	return name + "-" + code
}
