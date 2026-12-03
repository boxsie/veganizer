package app

import (
	"embed"
	"html/template"
)

// webFS is everything the page is made of. Nothing in it loads from outside.
//
//go:embed web
var webFS embed.FS

var page = template.Must(template.ParseFS(webFS, "web/index.html"))

// pageData is what web/index.html is rendered with.
type pageData struct {
	SetUp    bool   // show the strip, the chat and the settings, not setup: /setup is false always
	Demo     bool   // `seat -demo`: the page says what can be typed
	Name     string // the owner's first name, for the strip; empty is unknown
	Version  string
	SlackURL template.URL // creates the slack app under the manifest's own names
}
