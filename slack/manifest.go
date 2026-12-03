// Package slackapp is the slack app each seat gets: its manifest, the name a
// person's copy takes and the link that creates it. cmd/site and the seat's own
// setup page share it.
package slackapp

import (
	_ "embed"
	"net/url"
	"regexp"
	"strings"
)

// Manifest is manifest.yaml, the app as slack is asked to create it.
//
//go:embed manifest.yaml
var Manifest string

// maxName is the longest name slack takes for an app.
const maxName = 35

// accented is the lowercase letters of latin-1 and latin extended-a that unicode
// takes apart into an ascii letter and a mark, under that letter. Other letters
// the site's NFKD would take apart aren't here.
var accented = map[rune]string{
	'a': "àáâãäåāăą",
	'c': "çćĉċč",
	'd': "ď",
	'e': "èéêëēĕėęě",
	'g': "ĝğġģ",
	'h': "ĥ",
	'i': "ìíîïĩīĭį",
	'j': "ĵ",
	'k': "ķ",
	'l': "ĺļľ",
	'n': "ñńņň",
	'o': "òóôõöōŏő",
	'r': "ŕŗř",
	's': "śŝşš",
	't': "ţť",
	'u': "ùúûüũūŭůűų",
	'w': "ŵ",
	'y': "ýÿŷ",
	'z': "źżž",
}

// base is r without its accent, if it is in accented.
var base = func() map[rune]rune {
	out := map[rune]rune{}
	for letter, with := range accented {
		for _, r := range with {
			out[r] = letter
		}
	}
	return out
}()

// Name is what a person's app and bot are called, veganizer-<slug> in at most 35
// characters of a-z, 0-9 and -. It is empty when first has nothing to make a slug
// from. The site's script has the same rules; testdata/names.json is their table.
func Name(first string) string {
	s := slug(first)
	if s == "" {
		return ""
	}
	name := "veganizer-" + s
	return strings.TrimRight(name[:min(len(name), maxName)], "-")
}

// slug is first in lowercase ascii letters and digits, with one - for each run of
// anything else between them. Accents are dropped.
func slug(first string) string {
	var b strings.Builder
	gap := false
	for _, r := range strings.ToLower(first) {
		if r >= 0x300 && r <= 0x36f { // an accent typed as a mark of its own
			continue
		}
		if letter, ok := base[r]; ok {
			r = letter
		}
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			gap = true
			continue
		}
		if gap && b.Len() > 0 {
			b.WriteByte('-')
		}
		gap = false
		b.WriteRune(r)
	}
	return b.String()
}

// The two lines of the manifest that name the app and its bot.
var (
	appLine = regexp.MustCompile(`(?m)^  name: .*$`)
	botLine = regexp.MustCompile(`(?m)^    display_name: .*$`)
)

// Rename is manifest with its app and bot called name. An empty name keeps the
// manifest's names. name goes in as it is, so it has to come from Name.
func Rename(manifest, name string) string {
	if name == "" {
		return manifest
	}
	manifest = appLine.ReplaceAllLiteralString(manifest, "  name: "+name)
	return botLine.ReplaceAllLiteralString(manifest, "    display_name: "+name)
}

// NewAppURL is the link that opens slack's new-app page filled in from manifest.
// Spaces are %20, as the site's encodeURIComponent writes them.
func NewAppURL(manifest string) string {
	encoded := strings.ReplaceAll(url.QueryEscape(manifest), "+", "%20")
	return "https://api.slack.com/apps?new_app=1&manifest_yaml=" + encoded
}
