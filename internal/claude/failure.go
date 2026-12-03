package claude

import (
	"regexp"
	"slices"
	"strings"
)

// Failure is why a turn failed.
type Failure int

const (
	Other     Failure = iota // none of the below
	Auth                     // claude is logged out
	Transient                // worth trying again
)

var transientStatus = regexp.MustCompile(`API Error: (429|5\d\d)`)

// Classify is what the text of a failed turn says went wrong; the first match
// wins.
func Classify(text string) Failure {
	switch {
	case strings.HasPrefix(strings.TrimSpace(text), "Failed to authenticate"),
		strings.Contains(text, "API Error: 401"):
		return Auth
	case transientStatus.MatchString(text),
		strings.Contains(strings.ToLower(text), "overloaded"):
		return Transient
	}
	return Other
}

// Failure classifies the text and errors of a result that Failed.
func (r Result) Failure() Failure {
	return Classify(strings.Join(slices.Concat([]string{r.Text}, r.Errors), "\n"))
}

// goneSayings are how claude says it has no session to resume, in lower case.
var goneSayings = []string{
	"no conversation found",
	"no session found",
	"session not found",
	"could not find session",
}

// SessionGone reports whether claude's stderr says the session it was to resume
// is gone.
func SessionGone(stderr []string) bool {
	return slices.ContainsFunc(stderr, func(line string) bool {
		line = strings.ToLower(line)
		return slices.ContainsFunc(goneSayings, func(saying string) bool { return strings.Contains(line, saying) })
	})
}
