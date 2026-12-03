package app

import (
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// reference is a src=, href=, url(, @import or fetch( whose target names another
// host. The first group is the attribute, if it is one; the second the target.
var reference = regexp.MustCompile("(?i)(?:\\b(src|href)\\s*=|url\\(|@import|fetch\\()\\s*[\"'`]?\\s*((?:https?:|//)[^\\s\"'`<>]*)")

// inLink is the text from a tag's "<" up to an attribute of an <a>.
var inLink = regexp.MustCompile(`(?i)^<a\s(?:[^<>]*\s)?$`)

// homeNetwork is a .lan host, an op:// reference or a private (RFC1918) address.
var homeNetwork = regexp.MustCompile(`(?i)\.lan\b|op://|\b(?:10(?:\.\d{1,3}){3}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){2}|192\.168(?:\.\d{1,3}){2})\b`)

// externalRefs is every place doc points off the page, apart from links to
// slack that somebody has to follow.
func externalRefs(doc string) []string {
	var found []string
	for _, m := range reference.FindAllStringSubmatchIndex(doc, -1) {
		if m[2] >= 0 && strings.EqualFold(doc[m[2]:m[3]], "href") {
			open := strings.LastIndexByte(doc[:m[0]], '<')
			if open >= 0 && inLink.MatchString(doc[open:m[0]]) && toSlack(doc[m[4]:m[5]]) {
				continue
			}
		}
		found = append(found, doc[m[0]:m[1]])
	}
	return found
}

func toSlack(target string) bool {
	u, err := url.Parse(target)
	return err == nil && (u.Host == "slack.com" || u.Host == "api.slack.com")
}

// embedded is every file in webFS by name.
func embedded(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(webFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(webFS, path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["web/index.html"]; !ok {
		t.Fatalf("no web/index.html among %d files", len(files))
	}
	return files
}

func TestNoExternalLoads(t *testing.T) {
	for _, bad := range []string{
		`<script src="https://example.com/a.js"></script>`,
		`<script defer src=//example.com/a.js></script>`,
		`<link rel="stylesheet" href="http://example.com/a.css">`,
		`<style>@import "https://example.com/a.css";</style>`,
		`<style>@import url(https://example.com/a.css);</style>`,
		`<style>body{background:url(//example.com/a.png)}</style>`,
		`<script>fetch('https://example.com/x')</script>`,
		"<script>fetch(`//example.com/x`)</script>",
		`<a href="https://example.com/">x</a>`,
		`<a href="https://slack.com.example.com/">x</a>`,
		`<a href="https://slack.com@example.com/">x</a>`,
		`<a data-href="https://slack.com/">x</a>`,
		// slack may be linked to, never loaded from
		`<link rel="stylesheet" href="https://slack.com/a.css">`,
		`<area href="https://slack.com/">`,
		`<img src="https://api.slack.com/a.png">`,
		`<a href="#x"></a><script>fetch("https://slack.com/api")</script>`,
	} {
		if len(externalRefs(bad)) == 0 {
			t.Errorf("the check misses %s", bad)
		}
	}
	for _, fine := range []string{
		`<a href="https://api.slack.com/apps">your apps</a>`,
		`<a class="btn" target="_blank" href="https://slack.com/x">x</a>`,
		`<a href="#settings">settings</a>`,
		`<script>fetch('/api/health')</script>`,
	} {
		if found := externalRefs(fine); len(found) != 0 {
			t.Errorf("the check refuses %s: %q", fine, found)
		}
	}

	for _, bad := range []string{"http://printer.lan/x", "op://vault/item", "192.168.1.20:8080"} {
		if !homeNetwork.MatchString(bad) {
			t.Errorf("the check misses %s", bad)
		}
	}

	for name, doc := range embedded(t) {
		if found := externalRefs(doc); len(found) != 0 {
			t.Errorf("%s points off the page: %q", name, found)
		}
		if found := homeNetwork.FindAllString(doc, -1); found != nil {
			t.Errorf("%s names the home network: %q", name, found)
		}
	}
}

// A tab left open by a seat that stopped reloads once /api/health answers again.
// Nothing here runs the script, so this holds on to its text, spacing aside.
func TestPageReloadsWhenTheSeatAnswersAgain(t *testing.T) {
	doc := strings.Join(strings.Fields(embedded(t)["web/index.html"]), " ")
	for _, want := range []string{
		`var overlay = document.getElementById("stopped");`,
		`fetch('/api/health', {cache: 'no-store'}).then(function(res){ if (!res.ok) throw`,
		// an answer while the overlay shows reloads
		`misses = 0; if (!overlay.hidden) location.reload(); }).catch(function(){ misses++;`,
		// misses show the overlay
		`if (misses >= 2 && overlay.hidden) {`,
		`overlay.hidden = false;`,
		// the poll goes on after a miss as after an answer
		`}).then(function(){ setTimeout(poll, 3000); }); } setTimeout(poll, 3000);`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
}

// nextHandler is where one of the script's event handlers begins.
func nextHandler() *regexp.Regexp {
	return regexp.MustCompile(`\b(?:` + strings.Join(kinds, "|") + `): function\(`)
}

func TestRenderers(t *testing.T) {
	srv := serve(t, setUpDone(&server{}))
	res, doc := send(t, srv, http.MethodGet, "/", withCookie(testKey))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, doc)
	}
	_, script, found := strings.Cut(doc, "var on = {")
	handlers, rest, registered := strings.Cut(script, "Object.keys(on).forEach")
	if !found || !registered {
		t.Fatalf("no `var on = {` followed by Object.keys(on).forEach:\n%s", doc)
	}
	if !strings.Contains(rest, "seatEvents.addEventListener(kind,") {
		t.Error("the handlers aren't put on the event stream")
	}
	for _, kind := range kinds {
		if !regexp.MustCompile(`\b` + kind + `: function\(`).MatchString(handlers) {
			t.Errorf("no handler for %s", kind)
		}
	}
	// what an event says is only ever text
	for _, markup := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"} {
		if strings.Contains(doc, markup) {
			t.Errorf("the page uses %s", markup)
		}
	}
}

// Drafts are approved, edited and rejected in slack only: the card links there
// and does nothing else.
func TestDraftCard(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	_, rest, found := strings.Cut(doc, `<template id="t-draft">`)
	card, _, closed := strings.Cut(rest, `</template>`)
	if !found || !closed {
		t.Fatal("no t-draft template")
	}
	if n := len(regexp.MustCompile(`(?i)<a\b`).FindAllString(card, -1)); n != 1 {
		t.Errorf("%d links on the card, want 1:\n%s", n, card)
	}
	link := regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`).FindStringSubmatch(card)
	switch {
	case link == nil:
		t.Fatalf("no link on the card:\n%s", card)
	case link[2] != "approve in slack ↗":
		t.Errorf("the link says %q", link[2])
	case !strings.Contains(link[1], "data-approve") || strings.Contains(link[1], "href"):
		t.Errorf("the link is %q, want data-approve and no href of its own", link[1])
	}
	control := regexp.MustCompile(`(?i)<(?:button|input|form|select|textarea)\b|\son[a-z]+\s*=`)
	if found := control.FindAllString(card, -1); found != nil {
		t.Errorf("the card has controls of its own: %q", found)
	}

	_, rest, found = strings.Cut(doc, "draft: function(")
	next := nextHandler().FindStringIndex(rest)
	if !found || next == nil {
		t.Fatal("no draft handler with another after it")
	}
	handler := rest[:next[0]]
	if strings.Contains(handler, "createElement") {
		t.Errorf("the draft handler makes elements:\n%s", handler)
	}
	if strings.Count(handler, "clone(") != 1 || !strings.Contains(handler, `clone("t-draft")`) {
		t.Errorf("the draft handler clones more than its card:\n%s", handler)
	}
}

// handlerBody is the text of the script's handler for kind, up to the next one.
func handlerBody(t *testing.T, doc, kind string) string {
	t.Helper()
	_, rest, found := strings.Cut(doc, " "+kind+": function(")
	next := nextHandler().FindStringIndex(rest)
	if !found || next == nil {
		t.Fatalf("no %s handler with another after it", kind)
	}
	return rest[:next[0]]
}

// functionBody is the text of the chat script's function name, up to the brace
// that closes it at the script's own indent.
func functionBody(t *testing.T, doc, name string) string {
	t.Helper()
	_, rest, found := strings.Cut(doc, "\n  function "+name+"(")
	body, _, closed := strings.Cut(rest, "\n  }\n")
	if !found || !closed {
		t.Fatalf("no function %s", name)
	}
	return body
}

// A permission card is asked mid-turn, so stop is offered while it is open.
func TestAskKeepsStop(t *testing.T) {
	body := handlerBody(t, embedded(t)["web/index.html"], KindAsk)
	if !strings.Contains(body, "working(true)") {
		t.Errorf("the ask handler doesn't call working(true):\n%s", body)
	}
}

// spanInner is what is inside the <span> that s begins with.
func spanInner(t *testing.T, s string) string {
	t.Helper()
	depth := 0
	for _, m := range regexp.MustCompile(`<span\b[^>]*>|</span>`).FindAllStringIndex(s, -1) {
		if s[m[0]+1] != '/' {
			depth++
			continue
		}
		if depth--; depth == 0 {
			return s[strings.IndexByte(s, '>')+1 : m[0]]
		}
	}
	t.Fatalf("a span that doesn't close:\n%s", s)
	return ""
}

// At 900px slack stays beside the name; claude and the folder start the second
// line, with the version and settings on its right.
func TestStripWraps(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	_, rest, found := strings.Cut(doc, `<div class="strip">`)
	strip, _, closed := strings.Cut(rest, `</div>`)
	if !found || !closed {
		t.Fatal("no strip")
	}
	first, second, found := strings.Cut(strip, `<span class="rest">`)
	if !found || !strings.Contains(first, `id="strip-slack"`) {
		t.Fatalf("no slack ahead of the rest:\n%s", strip)
	}
	group := spanInner(t, `<span class="rest">`+second)
	// slack's span is closed by then, and nothing follows the group
	if strings.Count(first, "<span") != strings.Count(first, "</span>") {
		t.Errorf("the rest is inside something of the first line:\n%s", first)
	}
	if after := strings.TrimSpace(strings.TrimPrefix(second, group)); after != "</span>" {
		t.Errorf("after the rest: %q", after)
	}

	_, at, found := strings.Cut(group, `<span class="at">`)
	if !found {
		t.Fatalf("no .at in the rest:\n%s", group)
	}
	inner := spanInner(t, `<span class="at">`+at)
	for _, tc := range []struct {
		where, in string
		want      []string
	}{
		{"claude's group", inner, []string{`id="strip-claude"`, `id="folder"`}},
		{"what follows it", strings.TrimPrefix(at, inner), []string{
			`class="sp"`, `id="strip-version"`, `class="gear" href="#settings">⚙ settings</a>`,
		}},
	} {
		left := tc.in
		for _, want := range tc.want {
			var ok bool
			if _, left, ok = strings.Cut(left, want); !ok {
				t.Errorf("%s: no %q in its place:\n%s", tc.where, want, tc.in)
			}
		}
	}

	if !strings.Contains(doc, ".strip .rest{display:flex;flex:1 1 auto;") {
		t.Error("the rest doesn't wrap as one")
	}
	_, rest, found = strings.Cut(doc, "@media (max-width:900px){")
	narrow, _, closed := strings.Cut(rest, "\n}")
	if !found || !closed || !strings.Contains(narrow, ".strip .rest{flex-basis:100%}") {
		t.Errorf("at 900px the rest doesn't take its own line:\n%s", narrow)
	}
}

// Backtick spans show as code and tool lines bold what they work on, both built
// from text. Nothing here runs the script, so this holds on to its text.
func TestInlineCode(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	for name, wants := range map[string][]string{
		"inline":   {"split(\"`\")", `createElement("code")`, ".textContent =", "replaceChildren"},
		"toolLine": {`createElement("b")`, ".textContent =", "replaceChildren"},
		"end":      {"toolLine("},
	} {
		body := functionBody(t, doc, name)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q:\n%s", name, want, body)
			}
		}
		for _, markup := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML"} {
			if strings.Contains(body, markup) {
				t.Errorf("%s uses %s", name, markup)
			}
		}
	}
	for kind, want := range map[string]string{
		KindClaudeDelta: "inline(",
		KindClaudeText:  "inline(",
		KindDraft:       `inline(part(card, "text"), d.text)`,
		KindToolStart:   "toolLine(",
	} {
		if body := handlerBody(t, doc, kind); !strings.Contains(body, want) {
			t.Errorf("%s: no %q:\n%s", kind, want, body)
		}
	}
	if body := handlerBody(t, doc, KindDraft); strings.Contains(body, `fill(card, "text"`) {
		t.Errorf("the draft's text skips inline:\n%s", body)
	}

	// the demo has spans to show
	span := regexp.MustCompile("`[^`]+`")
	said := map[string]string{}
	for _, st := range demoChat("") {
		switch d := st.ev.Data.(type) {
		case ClaudeText:
			said[st.ev.Kind] = d.Text
		case Draft:
			said[st.ev.Kind] = d.Text
		}
	}
	for _, kind := range []string{KindClaudeText, KindDraft} {
		if !span.MatchString(said[kind]) {
			t.Errorf("the demo's %s has no backtick span: %q", kind, said[kind])
		}
	}
}

// A ``` fence shows as a code block, built from text. Nothing here runs the
// script, so this holds on to its text.
func TestFencedCode(t *testing.T) {
	body := functionBody(t, embedded(t)["web/index.html"], "inline")
	// the fences are split off before the single backticks are looked for in what
	// is outside them
	left := body
	for _, want := range []string{
		`var blocks = String(text).split("` + "```" + `");`,
		`blocks.forEach(`,
		`if (i % 2 === 0) { parts.push.apply(parts, spans(block)); return; }`,
		`var pre = document.createElement("pre");`,
		`var code = document.createElement("code");`,
		`code.textContent = block.`,
		`pre.appendChild(code);`,
		`parts.push(pre);`,
		`node.replaceChildren.apply(node, parts);`,
	} {
		var found bool
		if _, left, found = strings.Cut(left, want); !found {
			t.Fatalf("inline: no %q in its place:\n%s", want, body)
		}
	}
	for _, markup := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML"} {
		if strings.Contains(body, markup) {
			t.Errorf("inline uses %s", markup)
		}
	}
	if !strings.Contains(embedded(t)["web/index.html"], ".words pre{") {
		t.Error("a code block has no look")
	}
}

// Setup's ✗ rows link to #e2 and #e2b: both are on the setup screen, and the
// chat's cards for the same troubles take the same ids and can ask again.
func TestClaudeTroubleScreens(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	// the {{else}} on its own line parts the chat from setup
	chat, setup, found := strings.Cut(doc, "\n{{else}}\n")
	if !found {
		t.Fatal("no setup half")
	}
	setup, _, _ = strings.Cut(setup, "<script>")
	for id, wants := range map[string][]string{
		"e2":  {"claude code isn't on this laptop.", "check again"},
		"e2b": {"open a terminal once and run <code>claude auth login</code>"},
	} {
		element(t, setup, id)
		_, rest, _ := strings.Cut(setup, `id="`+id+`">`)
		body, _, closed := strings.Cut(rest, `</section>`)
		if !closed {
			t.Fatalf("no section %s:\n%s", id, setup)
		}
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q:\n%s", id, want, body)
			}
		}
	}
	// the interim login step is the same words on both
	words := strings.NewReplacer("`claude auth login`", "<code>claude auth login</code>").Replace(loginStep)
	if !strings.Contains(setup, words) {
		t.Errorf("setup doesn't say %q", words)
	}

	_, rest, found := strings.Cut(chat, `<template id="t-trouble">`)
	card, _, closed := strings.Cut(rest, `</template>`)
	if !found || !closed || !strings.Contains(card, `data-check hidden>check again</button>`) {
		t.Errorf("no check again on the trouble card:\n%s", card)
	}
	body := handlerBody(t, doc, KindTrouble)
	for _, want := range []string{
		`var id = d.key === "no_claude" ? "e2" : (d.key === "not_logged_in" ? "e2b" : "");`,
		`card.id = id;`, `again.hidden = false;`, `post("/api/chat/check", {})`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("trouble: no %q:\n%s", want, body)
		}
	}
}

// The folder popover lists the recent folders and posts the one picked, and a
// history takes the chat's place. Nothing here runs the script, so this holds on
// to the page's text.
func TestFolderPopover(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	for _, want := range []string{
		`<div class="pick" id="pop-recent"></div>`,
		`id="pop-choose" type="button">choose another folder…</button>`,
		`each folder keeps its own conversation. switching doesn't end this one.</p>`,
		`post("/api/chat/folder", {choose: true})`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
	rows := functionBody(t, doc, "showRecents")
	for _, want := range []string{
		`span("mono", dir)`, `if (dir === room) row.append(span("roomtag", "room"));`,
		`if (dir === folder) row.append(span("q", "this chat"));`, `post("/api/chat/folder", {dir: dir});`,
	} {
		if !strings.Contains(rows, want) {
			t.Errorf("showRecents: no %q:\n%s", want, rows)
		}
	}
	if body := functionBody(t, doc, "span"); !strings.Contains(body, "e.textContent = text;") {
		t.Errorf("span doesn't put its words on as text:\n%s", body)
	}
	if body := handlerBody(t, doc, KindStatus); !strings.Contains(body, `showRecents(d.recent || [], d.room_folder);`) {
		t.Errorf("the status handler doesn't show the recent folders:\n%s", body)
	}
	past := handlerBody(t, doc, KindHistory)
	for _, want := range []string{"reset();", "on[e.kind](e.data)", `e.kind !== "history"`} {
		if !strings.Contains(past, want) {
			t.Errorf("history: no %q:\n%s", want, past)
		}
	}
	cleared := functionBody(t, doc, "reset")
	for _, want := range []string{
		"clearInterval(", "tools = ", "live = null;", "asks = ", "askers = ", "replies = ", "drafts = [];",
		"held = [];", "shown = ", "log.replaceChildren();", `byId("needs").replaceChildren();`,
	} {
		if !strings.Contains(cleared, want) {
			t.Errorf("reset: no %q:\n%s", want, cleared)
		}
	}
}

// The ended session's card picks claude up, or starts it fresh, and copies what
// claude said.
func TestSessionEndedCard(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	for _, want := range []string{
		`data-fresh hidden>start a fresh chat</button>`, `data-copy hidden>copy what claude said</button>`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
	body := handlerBody(t, doc, KindTrouble)
	for _, want := range []string{
		`restarts(button, [button, fresh], d.fresh ? "/api/chat/fresh" : "/api/chat/resume");`,
		`restarts(fresh, [button, fresh], "/api/chat/fresh");`,
		`fresh.hidden = !!d.fresh;`, `copy.hidden = !d.said;`,
		`if (navigator.clipboard) {`, `navigator.clipboard.writeText(d.said)`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("trouble: no %q:\n%s", want, body)
		}
	}
}

// With no rule to save, the card doesn't offer "always allow".
func TestAskHidesAlwaysWithNoRule(t *testing.T) {
	body := handlerBody(t, embedded(t)["web/index.html"], KindAsk)
	for _, want := range []string{
		`var always = card.querySelector('[data-answer="always"]');`,
		`always.hidden = !d.rule;`,
		`always.textContent = "always allow " + d.rule;`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ask: no %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `"always allow " + (d.rule || d.tool)`) {
		t.Errorf("the ask handler offers the tool's name as a rule:\n%s", body)
	}
}

// The strip names the bot and the room once slack is connected, slack's cards
// then go, a refused token's card names that one only, and the rail offers the
// teammate's bot. Nothing here runs the script, so this holds on to its text.
func TestSlackOnThePage(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	status := handlerBody(t, doc, KindStatus)
	trouble := handlerBody(t, doc, KindTrouble)
	for _, tc := range []struct {
		where, body string
		wants       []string
	}{
		{"status", status, []string{
			`if (d.slack === "connected") {`, `word += " · @" + d.slack_bot;`, `word += " · #" + d.slack_room;`,
			`clear("no_slack");`, `clear("token_refused");`,
			`light("strip-slack", word, d.slack === "connected");`, `showTeammate(d.teammate);`,
		}},
		{"trouble", trouble, []string{
			`since.textContent = "since " + d.since + " · retry " + d.retry;`,
			`if (d.key === "token_refused") showTokens(card, d);`, `shown[d.key].card.replaceWith(card);`,
		}},
		{"showTokens", functionBody(t, doc, "showTokens"), []string{
			`(both ? ["bot", "app"] : [d.token]).forEach(`, `link(d.link, `, `if (both) return;`,
			`span("ok", "still works.")`,
		}},
		{"link", functionBody(t, doc, "link"), []string{
			`if (href && href.indexOf("https://api.slack.com/apps/") === 0) a.href = href;`,
			`a.target = "_blank";`, `a.rel = "noopener";`, `a.textContent = text;`,
		}},
		{"showTeammate", functionBody(t, doc, "showTeammate"), []string{
			`title = name + "'s bot: not added";`, `title = "teammate's bot: added";`, `"nothing known yet."`,
			`mateAdd.textContent = "add " + name + "'s bot";`, `mateAdd.hidden = state !== "offer";`,
			`byId("mate-name").textContent = title;`,
		}},
	} {
		for _, want := range tc.wants {
			if !strings.Contains(tc.body, want) {
				t.Errorf("%s: no %q:\n%s", tc.where, want, tc.body)
			}
		}
	}
	if !strings.Contains(doc, `post("/api/teammate/accept", {user: offered})`) {
		t.Error("the page doesn't post the accept")
	}
	for _, id := range []string{"mate", "mate-name", "mate-note"} {
		element(t, doc, id)
	}
	if tag := element(t, doc, "mate-add"); !strings.HasSuffix(tag, ` hidden>`) {
		t.Errorf("the add button doesn't start hidden: %s", tag)
	}
}

// At 900px the chips hide the TEAMMATE row, so the offer is a needs-you item
// too, which they don't hide. Nothing here runs the script, so this holds on to
// the page's text.
func TestTeammateOfferWhenNarrow(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	tag := element(t, doc, "mate-need")
	if !strings.HasPrefix(tag, `<button class="q need" `) || !strings.HasSuffix(tag, ` hidden>`) {
		t.Errorf("not a needs-you button that starts hidden: %s", tag)
	}
	// under needs you, after its rows, which a history empties: so outside the
	// teammate's row too
	_, rest, found := strings.Cut(doc, `id="needs"></div>`)
	under, _, closed := strings.Cut(rest, `<h3>in flight`)
	if !found || !closed || !strings.Contains(under, tag) {
		t.Errorf("the offer isn't between the needs-you rows and in flight:\n%s", under)
	}
	_, rest, found = strings.Cut(doc, "@media (max-width:900px){")
	narrow, _, closed := strings.Cut(rest, "\n}")
	if !found || !closed {
		t.Fatal("no 900px block")
	}
	if strings.Contains(narrow, "mate-need") || strings.Contains(narrow, ".need") {
		t.Errorf("the 900px block is about the offer:\n%s", narrow)
	}
	const hides = "\n  .rail2 .stat,.rail2 .lock,.rail2 h3:nth-of-type(4){display:none}"
	if !strings.Contains(narrow, hides) || strings.Count(narrow, "display:none") != 1 {
		t.Errorf("at 900px more or less is hidden than %q:\n%s", hides, narrow)
	}
	// .q shows as a block: this is what keeps a hidden one away
	if !strings.Contains(doc, "\n.desk [hidden]{display:none}") {
		t.Error("nothing hides the offer while it is hidden")
	}

	for name, wants := range map[string][]string{
		"showTeammate": {`mateNeed.textContent = mateAdd.textContent;`, `mateNeed.hidden = mateAdd.hidden;`, `count();`},
		"count":        {`byId("needs").children.length + (mateNeed.hidden ? 0 : 1);`},
		"accept": {`mateAdd.disabled = mateNeed.disabled = true;`,
			`post("/api/teammate/accept", {user: offered})`, `mateAdd.disabled = mateNeed.disabled = false;`},
	} {
		body := functionBody(t, doc, name)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q:\n%s", name, want, body)
			}
		}
	}
	for _, want := range []string{
		`mateNeed = byId("mate-need")`,
		`mateAdd.addEventListener("click", accept);`, `mateNeed.addEventListener("click", accept);`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
}

// The rail lists what waits on the other claude and what is held for ours, as
// text only, and a draft's button falls back on the web's way into slack. Nothing
// here runs the script, so this holds on to its text.
func TestRoomOnTheRail(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	for _, tc := range []struct {
		where, body string
		wants       []string
	}{
		{"status", handlerBody(t, doc, KindStatus), []string{
			`showInFlight(d.in_flight || []);`, `showHeld(d.held || []);`,
		}},
		{"showRows", functionBody(t, doc, "showRows"), []string{
			`row.className = "q";`, `byId(list).replaceChildren.apply(byId(list), made);`,
			`byId(none).hidden = made.length > 0;`,
		}},
		{"showInFlight", functionBody(t, doc, "showInFlight"), []string{
			`showRows("flight", "flight-none", rows, `, `row.append("🤖 your claude → " + r.who, `,
			`span("quiet", "“" + r.text + "” · waiting" + turn));`, `" · " + r.turn.n + "/" + r.turn.of`,
		}},
		{"showHeld", functionBody(t, doc, "showHeld"), []string{
			`showRows("held-rows", "held-none", rows, `, `row.textContent = "❓ " + r.who + " · " + r.text;`,
			`byId("held-n").textContent = String(rows.length);`, `byId("held-n").hidden = rows.length === 0;`,
		}},
		{"span", functionBody(t, doc, "span"), []string{`e.textContent = text;`}},
		{"draft", handlerBody(t, doc, KindDraft), []string{
			`card.setAttribute("data-url", d.approve_url || d.approve_web || "");`,
		}},
	} {
		for _, want := range tc.wants {
			if !strings.Contains(tc.body, want) {
				t.Errorf("%s: no %q:\n%s", tc.where, want, tc.body)
			}
		}
		if strings.Contains(tc.body, "innerHTML") {
			t.Errorf("%s uses innerHTML", tc.where)
		}
	}
	for _, id := range []string{"flight", "held-rows", "held-n"} {
		element(t, doc, id)
	}
	for _, id := range []string{"flight-none", "held-none"} {
		if _, rest, _ := strings.Cut(doc, element(t, doc, id)); !strings.HasPrefix(rest, "nothing.</p>") {
			t.Errorf("%s doesn't say nothing.", id)
		}
	}
}

// The side rail turns into chips above the chat at 900px.
func TestChipsBreakpoint(t *testing.T) {
	before, _, found := strings.Cut(embedded(t)["web/index.html"], ".rail2{position:static")
	at := strings.LastIndex(before, "@media")
	if !found || at < 0 || strings.Contains(before[at:], "\n}") {
		t.Fatal("no @media block with the chips in it")
	}
	if !strings.HasPrefix(before[at:], "@media (max-width:900px){") {
		t.Errorf("the chips are under %q", before[at:])
	}
}

// The settings are the mock's "set": one row per setting, label, value, action.
// Nothing here runs the script, so this holds on to the page's text.
func TestSettingsPage(t *testing.T) {
	srv := serve(t, setUpDone(&server{}))
	res, doc := send(t, srv, http.MethodGet, "/", withCookie(testKey))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, doc)
	}
	_, rest, found := strings.Cut(doc, `<main class="prefs" id="prefs" hidden>`)
	screen, _, closed := strings.Cut(rest, `</main>`)
	if !found || !closed {
		t.Fatal("no hidden settings screen")
	}
	if !strings.Contains(screen, `<div class="card settings">`) || !strings.Contains(screen, `href="#">← chat</a>`) {
		t.Errorf("no list, or no way back to the chat:\n%s", screen)
	}
	// the rows, in order
	left := screen
	for _, label := range []string{
		"slack app", "bot token", "app token", "me", "room", "reviews", "teammate's bot", "project folder",
		"room folder", "claude", "always allowed", "quit veganizer",
	} {
		var ok bool
		if _, left, ok = strings.Cut(left, `<span class="k">`+label+`</span>`); !ok {
			t.Errorf("no %q row in its place", label)
		}
	}
	for want, times := range map[string]int{
		`href="/setup?step=2">change</a>`:       1,
		`href="/setup?step=2">replace</a>`:      2,
		`href="/setup?step=3">change</a>`:       4,
		`>check again</button>`:                 1,
		`>quit veganizer</button>`:              1,
		`>choose another folder…</button>`:      1,
		`room questions are always read-only<`:  1,
		`id="set-room-change"`:                  1,
		`<div id="set-fixed"></div>`:            1,
		`<div id="set-rules"></div>`:            1,
		`<span class="v mono" id="set-bot">`:    1,
		`<div class="pick" id="set-recent">`:    1,
		`<div class="set" id="set-reviews">`:    1,
		`<span class="was line" id="set-review`: 1,
	} {
		if got := strings.Count(screen, want); got != times {
			t.Errorf("%q is on the screen %d times, want %d", want, got, times)
		}
	}

	for _, tc := range []struct {
		name  string
		wants []string
	}{
		{"showValues", []string{
			`var gh = d.gh.found && d.gh.loggedIn;`,
			`byId("set-reviews").classList.toggle("greyed", !gh);`,
			`put("set-gh", gh ? "gh found and logged in" : "install gh and log in");`,
			`put("set-bot", d.bot_token || "none saved");`, `put("set-app", d.app_token || "none saved");`,
			`put("set-room-dir", d.room_dir || "none yet");`, `showRoomChoices(d.recent || [], d.room_dir);`,
			`showAllowed(d.fixed || [], d.rules || {});`,
			`put("set-me", d.owner_name || d.owner_user_id || "nobody picked");`,
			`put("set-review", d.review_name || d.review_channel_id || "no reviews for now");`,
		}},
		{"showRoomChoices", []string{`send(null, "/api/settings/room", {dir: dir})`, `made("span", "mono", dir)`}},
		{"showAllowed", []string{
			`made("span", "quiet", "fixed")`, `made("button", "aslink", "remove")`,
			`send(remove, "/api/settings/rule", {folder: folder, rule: rule});`,
		}},
		{"made", []string{`e.textContent = words;`}},
		{"put", []string{`.textContent = words;`}},
		{"route", []string{
			`var open = location.hash === "#settings";`, `desk.hidden = open;`, `prefs.hidden = !open;`,
			`send(null, "/api/settings");`,
		}},
	} {
		// put is a line long: the others close at the script's own indent
		var body string
		if tc.name == "put" {
			_, rest, _ := strings.Cut(doc, "\n  function put(")
			body, _, _ = strings.Cut(rest, "\n")
		} else {
			body = functionBody(t, doc, tc.name)
		}
		for _, want := range tc.wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q:\n%s", tc.name, want, body)
			}
		}
	}
	// the fixed rules have no way to be removed
	fixed, _, found := strings.Cut(functionBody(t, doc, "showAllowed"), "var rows = [];")
	if !found || strings.Contains(fixed, "remove\"") || strings.Contains(fixed, "/api/settings/rule") {
		t.Errorf("the fixed rules:\n%s", fixed)
	}
	for _, want := range []string{
		`send(byId("set-choose"), "/api/settings/room", {choose: true})`,
		`send(byId("set-check"), "/api/settings/check", {});`,
		`send(button, "/api/quit", {})`,
		`window.addEventListener("hashchange", route);`,
		".desk[hidden],.set[hidden]{display:none}",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
}

// Setup opened again from the settings asks the seat to take what is saved first.
func TestSetupOpenedAgain(t *testing.T) {
	srv := serve(t, &server{})
	res, doc := send(t, srv, http.MethodGet, "/", withCookie(testKey))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", res.StatusCode, doc)
	}
	body := functionBody(t, doc, "opening")
	for _, want := range []string{
		`if (location.pathname !== "/setup") return ask("/api/setup");`,
		`new URLSearchParams(location.search).get("step")`,
		`return ask("/api/setup/reopen", {step: step});`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("opening: no %q:\n%s", want, body)
		}
	}
	if !strings.Contains(doc, "opening().then(function(s){") {
		t.Error("the page doesn't render what opening answers")
	}
}

// element is the opening tag in doc of what has the id.
func element(t *testing.T, doc, id string) string {
	t.Helper()
	tag := regexp.MustCompile(`<[a-z0-9]+\b[^<>]*\sid="` + id + `"[^<>]*>`).FindString(doc)
	if tag == "" {
		t.Fatalf("nothing has the id %s", id)
	}
	return tag
}

// screen is what the setup section with the id holds.
func screen(t *testing.T, doc, id string) string {
	t.Helper()
	_, rest, found := strings.Cut(doc, `<section id="`+id+`" hidden>`)
	body, _, closed := strings.Cut(rest, `</section>`)
	if !found || !closed {
		t.Fatalf("no hidden section %s", id)
	}
	return body
}

// The third and fourth steps are the mock's s3, s3b and s4. Nothing here runs the
// script, so this holds on to the page's text.
func TestSetupScreens(t *testing.T) {
	doc := embedded(t)["web/index.html"]
	for id, wants := range map[string][]string{
		"step-3": {`<h2>pick your room</h2>`, `<div class="pickgrid">`, `<h3>that's me</h3>`, `<h3>the room</h3>`,
			`<h3>pr reviews `, `<h3>your teammate's bot `, `<input class="t search" id="search"`,
			`<div class="pick" id="pick-owner"`, `<div class="pick" id="pick-room"`,
			`<div class="pick" id="pick-review"`, `<div class="pick" id="pick-other"`, `fine to skip.`,
			`next → your project`},
		"step-3b": {`<h2>your bot isn't in any channels</h2>`, `<div class="block">`, `/invite @`,
			`id="copy">copy</button>`, `watching for it… this page moves on by itself.`, `no room yet?`},
		"step-4": {`<h2>which project does claude work in?</h2>`, `projects found on this laptop`,
			`choose another folder…`, `claude code on this laptop`, `id="claude-installed"`, `id="claude-login"`,
			`<a href="#e2">not installed</a>`, `<a href="#e2b">not logged in</a>`, `<code>claude auth login</code>`,
			`id="claude-said"`, `>check again</button>`, `>open the shop</button>`},
	} {
		body := screen(t, doc, id)
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %q", id, want)
			}
		}
	}
	for _, id := range []string{"shop", "to-project"} {
		if tag := element(t, doc, id); !strings.HasPrefix(tag, `<button class="btn off" `) ||
			!strings.HasSuffix(tag, ` disabled>`) {
			t.Errorf("%s doesn't start off: %s", id, tag)
		}
	}
	// only a picked folder turns the shop's button on
	show := functionBody(t, doc, "showShop")
	for _, want := range []string{"var ready = !!state && !!state.picks.folder;", "shop.disabled = !ready;"} {
		if !strings.Contains(show, want) {
			t.Errorf("showShop: no %q:\n%s", want, show)
		}
	}
	if strings.Contains(show, "claude") || strings.Contains(show, "project") {
		t.Errorf("showShop looks past the folder:\n%s", show)
	}
	for _, want := range []string{
		`["1", "2", "3", "3b", "4"]`,
		`note("nobody else's bot is in the room yet")`, `["no reviews for now"]`,
		`searched = true`, `narrow(lists.me, search.value)`,
		`navigator.clipboard.writeText(`, `range.selectNodeContents(byId("invite"));`,
		`ask("/api/setup/lists")`, `ask("/api/setup/pick", body)`, `ask("/api/setup/project")`,
		`ask("/api/setup/folder", body)`, `pickFolder({choose: true})`, `ask("/api/setup/save", {})`,
		`location.replace("/");`, `}, 2000);`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Contains(doc, "isn't built yet") {
		t.Error("a screen still says it isn't built")
	}
}

func TestEmbeddedPage(t *testing.T) {
	var all strings.Builder
	for _, doc := range embedded(t) {
		all.WriteString(doc)
	}
	doc := all.String()
	for _, want := range []string{
		"double-click", "veganizer", "again", "open the shop", "awning", "scallop",
		".awning{height:14px;",
		// without this the overlay's display:grid would show it all the time
		".dead[hidden]{display:none}",
		// docs/style.md's palette
		"--paper:#f4ecdc", "--wrap:#eadfc8", "--tile:#fbf8f1", "--rule:#cbbd9f", "--ink:#231f1a",
		"--ink-2:#5c5348", "--green:#2f5d3a", "--green-d:#1f3f28", "--red:#b23a2a",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q", want)
		}
	}
	// system font stacks only
	if strings.Contains(doc, "@font-face") {
		t.Error("the page brings its own font")
	}
}
